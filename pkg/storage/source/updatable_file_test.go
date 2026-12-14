package source

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bldsoft/geos/pkg/utils"
	"github.com/stretchr/testify/require"
)

const oldUpdateContents = "last good file"
const newUpdateContents = "new file"

func TestUpdateRejectsHTTPError(t *testing.T) {
	body := &updateTestReadCloser{Reader: strings.NewReader("temporarily unavailable")}
	file := newUpdateTestFile(t, func() (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Body:       body,
		}, nil
	})

	require.ErrorContains(t, file.Update(t.Context(), false), "503")
	require.True(t, body.closed, "rejected response body must be closed")
	require.NoFileExists(t, file.tmpFilePath())
	got, err := os.ReadFile(file.LocalPath)
	require.NoError(t, err)
	require.Equal(t, oldUpdateContents, string(got))
}

func TestUpdateCanRetryAfterDownloadFailure(t *testing.T) {
	failure := errors.New("temporary download failure")
	for _, stage := range []string{"remote open", "remote read", "remote close", "local close"} {
		t.Run(stage, func(t *testing.T) {
			attempts := 0
			file := newUpdateTestFile(t, func() (*http.Response, error) {
				attempts++
				body := &updateTestReadCloser{Reader: strings.NewReader(newUpdateContents)}
				if attempts == 1 {
					switch stage {
					case "remote open":
						return nil, failure
					case "remote read":
						body.Reader = io.MultiReader(strings.NewReader("partial content"), updateTestErrorReader{failure})
					case "remote close":
						body.closeErr = failure
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
			})
			if stage == "local close" {
				file.LocalFileRepository = &updateTestLocalRepository{
					FileRepository: file.LocalFileRepository,
					closeErr:       failure,
				}
			}

			require.ErrorIs(t, file.Update(t.Context(), false), failure)
			require.NoFileExists(t, file.tmpFilePath())
			got, err := os.ReadFile(file.LocalPath)
			require.NoError(t, err)
			require.Equal(t, oldUpdateContents, string(got))

			require.NoError(t, file.Update(t.Context(), false))
			require.Equal(t, 2, attempts)
			got, err = os.ReadFile(file.LocalPath)
			require.NoError(t, err)
			require.Equal(t, newUpdateContents, string(got))
		})
	}
}

func TestReaderDoesNotRemoveActiveDownload(t *testing.T) {
	started := make(chan struct{})
	finish := make(chan struct{})
	file := newUpdateTestFile(t, func() (*http.Response, error) {
		select {
		case <-started:
			return nil, errors.New("competing download")
		default:
			close(started)
			<-finish
			body := io.NopCloser(strings.NewReader(newUpdateContents))
			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
		}
	})
	require.NoError(t, os.Remove(file.LocalPath))
	require.NoError(t, os.WriteFile(file.tmpFilePath(), []byte("interrupted download"), 0o600))

	updateDone := make(chan error, 1)
	go func() { updateDone <- file.Update(t.Context(), true) }()
	select {
	case <-started:
	case err := <-updateDone:
		t.Fatalf("download returned before reading the remote body: %v", err)
	}

	reader, readErr := file.Reader(t.Context())
	if reader != nil {
		t.Cleanup(func() { _ = reader.Close() })
	}
	close(finish)

	require.NoError(t, <-updateDone)
	require.ErrorIs(t, readErr, utils.ErrUpdateInProgress)
	require.NoFileExists(t, file.tmpFilePath())
	got, err := os.ReadFile(file.LocalPath)
	require.NoError(t, err)
	require.Equal(t, newUpdateContents, string(got))
}

func newUpdateTestFile(t *testing.T, get func() (*http.Response, error)) *TSUpdatableFile {
	t.Helper()

	path := filepath.Join(t.TempDir(), "cities.txt")
	oldTime := time.Unix(1_750_000_000, 0)
	require.NoError(t, os.WriteFile(path, []byte(oldUpdateContents), 0600))
	require.NoError(t, os.Chtimes(path, oldTime, oldTime))

	previous := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: updateTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodHead {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Last-Modified": []string{oldTime.Add(time.Hour).UTC().Format(http.TimeFormat)}},
				Body:       http.NoBody,
			}, nil
		}
		return get()
	})}
	t.Cleanup(func() { http.DefaultClient = previous })

	return NewTSUpdatableFile(path, "https://example.test/cities.txt")
}

type updateTestTransport func(*http.Request) (*http.Response, error)

func (f updateTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type updateTestReadCloser struct {
	io.Reader
	closeErr error
	closed   bool
}

func (r *updateTestReadCloser) Close() error {
	r.closed = true
	return r.closeErr
}

type updateTestErrorReader struct {
	err error
}

func (r updateTestErrorReader) Read([]byte) (int, error) {
	return 0, r.err
}

type updateTestLocalRepository struct {
	FileRepository
	closeErr error
}

func (r *updateTestLocalRepository) CreateIfNotExists(ctx context.Context, path string) (io.WriteCloser, error) {
	writer, err := r.FileRepository.CreateIfNotExists(ctx, path)
	if err != nil {
		return nil, err
	}
	if r.closeErr == nil {
		return writer, nil
	}
	wrapped := &updateTestWriteCloser{WriteCloser: writer, closeErr: r.closeErr}
	r.closeErr = nil
	return wrapped, nil
}

type updateTestWriteCloser struct {
	io.WriteCloser
	closeErr error
}

func (w *updateTestWriteCloser) Close() error {
	return errors.Join(w.WriteCloser.Close(), w.closeErr)
}
