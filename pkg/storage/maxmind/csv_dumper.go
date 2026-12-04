package maxmind

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"io"

	"github.com/bldsoft/gost/log"
)

type MaxmindCSVDumper[T CSVEntity] struct {
	Database
}

func NewCSVDumper[T CSVEntity](db Database) *MaxmindCSVDumper[T] {
	return &MaxmindCSVDumper[T]{db}
}

func (db MaxmindCSVDumper[T]) WriteCSVTo(ctx context.Context, w io.Writer) error {
	meta, err := db.MetaData(ctx)
	if err != nil {
		return err
	}

	networks, err := csvNetworks(ctx, db.Database, meta)
	if err != nil {
		return err
	}
	writtenRows := 0
	precent := 1 + int(meta.NodeCount)/100

	csvWriter := csv.NewWriter(w)
	writeRow := func(row []string) error {
		err := csvWriter.Write(row)
		writtenRows++
		if writtenRows%(precent) == 0 {
			percents := writtenRows / (precent)
			log.FromContext(ctx).Debugf("CSV writing: %d%%", percents)
		}
		return err
	}

	var csvRow []string
	first := true
	for network, err := range networks {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var record T
		if err := network.Result.Decode(&record); err != nil {
			return err
		}
		names, row, err := record.MarshalCSV()
		if err != nil {
			return err
		}
		if first {
			header := make([]string, 0, len(names)+1)
			header = append(header, "network")
			header = append(header, names...)
			if err := csvWriter.Write(header); err != nil {
				return err
			}
			csvRow = make([]string, len(header))
			first = false
		}
		csvRow[0] = network.prefix.String()
		copy(csvRow[1:], row)
		if err := writeRow(csvRow); err != nil {
			return err
		}
	}

	csvWriter.Flush()
	if err := csvWriter.Error(); err != nil {
		return err
	}

	log.FromContext(ctx).Debugf("CSV writing: 100%%")
	return nil
}

func (db MaxmindCSVDumper[T]) CSV(ctx context.Context, gzipCompress bool) (io.Reader, error) {
	var buf bytes.Buffer
	if gzipCompress {
		gz := gzip.NewWriter(&buf)
		if err := db.WriteCSVTo(ctx, gz); err != nil {
			return nil, err
		}
		if err := gz.Close(); err != nil {
			return nil, err
		}
		return &buf, nil
	}
	if err := db.WriteCSVTo(ctx, &buf); err != nil {
		return nil, err
	}
	return &buf, nil
}
