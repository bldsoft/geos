package mmdb

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"

	"github.com/oschwald/maxminddb-golang/v2"
)

// SearchTree builds an MMDB search tree from non-overlapping prefixes.
// Each node has two 32-bit references. Zero marks an empty branch. Child
// indices grow upward from one, while record references count down from
// MaxUint32. The file's record capacity guarantees the two ranges stay apart.
type SearchTree struct {
	nodes    [][2]uint32
	firstBit int
	metadata maxminddb.Metadata
}

// NewSearchTree initializes a tree with the given metadata and estimated node count.
func NewSearchTree(metadata maxminddb.Metadata, estimatedNodes uint) *SearchTree {
	tree := &SearchTree{
		nodes:    make([][2]uint32, 1, max(1, int(estimatedNodes))),
		metadata: metadata,
	}
	if metadata.IPVersion == 4 {
		tree.firstBit = 96
	}
	return tree
}

// InsertPrefix associates a non-overlapping prefix with a data section offset.
// Prefixes use the MMDB address space, with IPv4 stored in ::/96.
func (tree *SearchTree) InsertPrefix(prefix netip.Prefix, offset uint32) {
	nodes := tree.nodes
	firstBit := tree.firstBit
	record := math.MaxUint32 - offset
	if prefix.Bits() == firstBit {
		nodes[0] = [2]uint32{record, record}
		return
	}
	addr := prefix.Addr().As16()
	node := uint32(0)
	lastBit := prefix.Bits() - 1
	for bit := firstBit; bit < lastBit; bit++ {
		side := (addr[bit/8] >> (7 - bit%8)) & 1
		child := nodes[node][side]
		if child == 0 {
			child = uint32(len(nodes))
			nodes[node][side] = child
			nodes = append(nodes, [2]uint32{})
		}
		node = child
	}
	side := (addr[lastBit/8] >> (7 - lastBit%8)) & 1
	nodes[node][side] = record
	tree.nodes = nodes
}

// Encode assembles the search tree, data section, and metadata into an MMDB file.
func (tree *SearchTree) Encode(data []byte) ([]byte, error) {
	meta := tree.metadata
	nodes := tree.nodes
	nodeCount := uint64(len(nodes))
	dataStart := nodeCount + DataSectionSeparatorSize
	lastRecord := dataStart + uint64(len(data))
	recordSize := meta.RecordSize
	switch recordSize {
	case 24, 28, 32:
	default:
		return nil, fmt.Errorf("unsupported MMDB record size %d", recordSize)
	}
	for lastRecord > 1<<recordSize && recordSize < 32 {
		recordSize += 4
	}
	if lastRecord > 1<<recordSize {
		return nil, fmt.Errorf("merged MMDB exceeds %d-bit record capacity", recordSize)
	}

	nodeSize := int(recordSize / 4)
	treeSize := len(nodes) * nodeSize
	raw := make([]byte, treeSize+DataSectionSeparatorSize+len(data), treeSize+DataSectionSeparatorSize+len(data)+1024)
	nodeCount32 := uint32(nodeCount)
	for i, node := range nodes {
		left := mmdbReference(node[0], nodeCount32)
		right := mmdbReference(node[1], nodeCount32)
		at := i * nodeSize
		switch recordSize {
		case 24:
			write24(raw[at:], left)
			write24(raw[at+3:], right)
		case 28:
			write24(raw[at:], left)
			raw[at+3] = byte(left>>24)<<4 | byte(right>>24)
			write24(raw[at+4:], right)
		case 32:
			binary.BigEndian.PutUint32(raw[at:], left)
			binary.BigEndian.PutUint32(raw[at+4:], right)
		}
	}
	copy(raw[treeSize+DataSectionSeparatorSize:], data)
	buf := bytes.NewBuffer(raw)
	meta.NodeCount = uint(nodeCount)
	meta.RecordSize = recordSize
	if err := WriteMetadata(buf, meta); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func write24(dst []byte, value uint32) {
	dst[0] = byte(value >> 16)
	dst[1] = byte(value >> 8)
	dst[2] = byte(value)
}

func mmdbReference(ref, nodeCount uint32) uint32 {
	switch {
	case ref == 0:
		return nodeCount
	case ref < nodeCount:
		return ref
	default:
		return nodeCount + DataSectionSeparatorSize + (math.MaxUint32 - ref)
	}
}
