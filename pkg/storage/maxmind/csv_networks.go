package maxmind

import (
	"context"
	"iter"
	"net/netip"

	"github.com/oschwald/maxminddb-golang/v2"
	"go4.org/netipx"
)

type csvNetwork struct {
	prefix netip.Prefix
	maxminddb.Result
}

type networkSpan struct {
	netipx.IPRange
	maxminddb.Result
	source int
}

func csvNetworks(ctx context.Context, db Database) (iter.Seq2[csvNetwork, error], error) {
	spans, err := patchedNetworkSpans(ctx, db)
	if err != nil {
		return nil, err
	}
	if spans == nil {
		records, err := databaseNetworkRecords(ctx, db)
		if err != nil {
			return nil, err
		}
		return func(yield func(csvNetwork, error) bool) {
			for record, err := range records {
				if err != nil {
					yield(csvNetwork{}, err)
					return
				}
				if !yield(csvNetwork{prefix: record.Prefix(), Result: record}, nil) {
					return
				}
			}
		}, nil
	}

	return func(yield func(csvNetwork, error) bool) {
		var tmp [2]netip.Prefix
		prefixes := tmp[:0]
		for span, err := range spans {
			if err != nil {
				yield(csvNetwork{}, err)
				return
			}

			prefixes = span.AppendPrefixes(prefixes[:0])
			for _, prefix := range prefixes {
				if !yield(csvNetwork{prefix: csvPrefix(prefix), Result: span.Result}, nil) {
					return
				}
			}
		}
	}, nil
}

// NetworkRecords yields effective records in address order. Result.Prefix is the source prefix.
func NetworkRecords(ctx context.Context, db Database) (iter.Seq2[maxminddb.Result, error], error) {
	spans, err := patchedNetworkSpans(ctx, db)
	if err != nil {
		return nil, err
	}
	if spans == nil {
		return databaseNetworkRecords(ctx, db)
	}
	return func(yield func(maxminddb.Result, error) bool) {
		for span, err := range spans {
			if !yield(span.Result, err) {
				return
			}
		}
	}, nil
}

func databaseNetworkRecords(ctx context.Context, db Database) (iter.Seq2[maxminddb.Result, error], error) {
	networks, err := db.Networks(ctx)
	if err != nil {
		return nil, err
	}
	return func(yield func(maxminddb.Result, error) bool) {
		for network := range networks {
			err := network.Err()
			if !yield(network, err) || err != nil {
				return
			}
		}
	}, nil
}

func patchedNetworkSpans(ctx context.Context, db Database) (iter.Seq2[networkSpan, error], error) {
	patched, ok := db.(*PatchedDatabase)
	if !ok || patched.custom == nil {
		return nil, nil
	}
	patches := patched.custom.db().databases()
	if len(patches) == 0 {
		return nil, nil
	}

	base := patched.db.reader.Load()
	ipv4Only := base.Metadata.IPVersion == 4
	spans := networkSpans(base.Networks(), ipv4Only, 0)
	for i, patch := range patches {
		patchNetworks, err := patch.Networks(ctx)
		if err != nil {
			return nil, err
		}
		spans = overlayNetworkSpans(spans, networkSpans(patchNetworks, ipv4Only, i+1))
	}
	return spans, nil
}

var ipv4Tree = netip.MustParsePrefix("::/96")

func networkSpans(networks iter.Seq[maxminddb.Result], ipv4Only bool, source int) iter.Seq2[networkSpan, error] {
	return func(yield func(networkSpan, error) bool) {
		for result := range networks {
			if err := result.Err(); err != nil {
				yield(networkSpan{}, err)
				return
			}

			prefix := result.Prefix()
			if prefix.Addr().Is4() {
				// MMDB stores IPv4 networks in ::/96, including when a patch spans both families.
				addr := prefix.Addr().As16()
				clear(addr[:12])
				prefix = netip.PrefixFrom(netip.AddrFrom16(addr), prefix.Bits()+96)
			} else if ipv4Only {
				if !prefix.Overlaps(ipv4Tree) {
					continue
				}
				if prefix.Bits() < ipv4Tree.Bits() {
					prefix = ipv4Tree
				}
			}

			if !yield(networkSpan{IPRange: netipx.RangeOfPrefix(prefix), Result: result, source: source}, nil) {
				return
			}
		}
	}
}

func csvPrefix(prefix netip.Prefix) netip.Prefix {
	if prefix.Bits() >= 96 && ipv4Tree.Contains(prefix.Addr()) {
		addr := prefix.Addr().As16()
		return netip.PrefixFrom(netip.AddrFrom4([4]byte(addr[12:])), prefix.Bits()-96)
	}

	return prefix
}

// Each input yields non-overlapping spans in increasing MMDB address order.
func overlayNetworkSpans(base, patch iter.Seq2[networkSpan, error]) iter.Seq2[networkSpan, error] {
	return func(yield func(networkSpan, error) bool) {
		nextBase, stopBase := iter.Pull2(base)
		defer stopBase()
		nextPatch, stopPatch := iter.Pull2(patch)
		defer stopPatch()

		lower, lowerErr, hasLower := nextBase()
		upper, upperErr, hasUpper := nextPatch()
		for hasLower || hasUpper {
			if lowerErr != nil {
				yield(networkSpan{}, lowerErr)
				return
			}
			if upperErr != nil {
				yield(networkSpan{}, upperErr)
				return
			}

			switch {
			case !hasUpper || hasLower && lower.To().Less(upper.From()):
				if !yield(lower, nil) {
					return
				}
				lower, lowerErr, hasLower = nextBase()

			case !hasLower || upper.To().Less(lower.From()):
				if !yield(upper, nil) {
					return
				}
				upper, upperErr, hasUpper = nextPatch()

			default:
				if lower.From().Less(upper.From()) {
					before := lower
					before.IPRange = netipx.IPRangeFrom(lower.From(), upper.From().Prev())
					if !yield(before, nil) {
						return
					}
				}
				if !upper.To().Less(lower.To()) {
					lower, lowerErr, hasLower = nextBase()
					continue
				}

				lower.IPRange = netipx.IPRangeFrom(upper.To().Next(), lower.To())
			}
		}
	}
}
