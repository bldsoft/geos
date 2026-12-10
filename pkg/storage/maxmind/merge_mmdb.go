package maxmind

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"net/netip"

	"github.com/bldsoft/geos/pkg/storage/maxmind/mmdb"
	"github.com/oschwald/maxminddb-golang/v2"
)

type patchSpanLayers []iter.Seq2[networkSpan, error]

func (layers patchSpanLayers) merged() iter.Seq2[networkSpan, error] {
	if len(layers) == 1 {
		return layers[0]
	}
	mid := len(layers) / 2
	return overlayNetworkSpans(layers[:mid].merged(), layers[mid:].merged())
}

func (db *MultiMaxMindDB) mergeMMDB(ctx context.Context, databases []Database, meta maxminddb.Metadata) ([]byte, error) {
	var baseSpans iter.Seq2[networkSpan, error]
	patchLayers := make(patchSpanLayers, 0, len(databases)-1)
	var data bytes.Buffer
	copiers := make([]*mmdb.DataCopier, 0, len(databases))
	var tree *mmdb.SearchTree
	ipv4Only := meta.IPVersion == 4
	for i, database := range databases {
		raw, err := db.databaseBytes(ctx, database)
		if err != nil {
			return nil, err
		}
		reader, err := maxminddb.OpenBytes(raw, maxminddb.DisableStringCache())
		if err != nil {
			return nil, err
		}
		copier, err := mmdb.NewDataCopier(raw, reader.Metadata)
		if err != nil {
			return nil, err
		}
		copiers = append(copiers, copier)
		records := networkSpans(reader.Networks(), ipv4Only, i)

		if i == 0 {
			baseSpans = records
			tree = mmdb.NewSearchTree(meta, reader.Metadata.NodeCount)
			data.Grow(copier.Size())
		} else {
			patchLayers = append(patchLayers, records)
		}
	}

	// Combine the patch layers before scanning the base, so untouched base
	// ranges only pass through one overlay.
	spans := baseSpans
	if len(patchLayers) > 0 {
		spans = overlayNetworkSpans(baseSpans, patchLayers.merged())
	}
	var prefixBuf [2]netip.Prefix
	prefixes := prefixBuf[:0]
	for span, err := range spans {
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		offset, err := copiers[span.source].CopyRecord(&data, span.Offset())
		if err != nil {
			return nil, fmt.Errorf("copy MMDB record for %s: %w", span.IPRange, err)
		}
		prefixes = span.AppendPrefixes(prefixes[:0])
		for _, prefix := range prefixes {
			tree.InsertPrefix(prefix, offset)
		}
	}

	return tree.Encode(data.Bytes())
}
