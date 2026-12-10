package wasmsnapshot

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

// The §10 bulk-load recipe's two promises that the round-trip and cross-read
// tests do not pin on their own: how full an internal node is packed, and that
// a batch with a repeated key is refused. Both are read back through the
// transcription of the producer's reader in `nsb1_crossread_test.go`, not
// through this package's own decoder.

// typeBEntries returns n ascending Leaf Type B entries whose descriptors are a
// function of their key, so a lookup that lands on the wrong entry is visible.
func typeBEntries(n int) []nsEntry {
	entries := make([]nsEntry, n)
	for i := range entries {
		k := uint64(i)*5 + 1
		d := make([]byte, nsDescSizeTypeB)
		binary.LittleEndian.PutUint64(d[0:], k*13+7)
		binary.LittleEndian.PutUint64(d[8:], ^k)
		entries[i] = nsEntry{key: k, desc: d}
	}
	return entries
}

// TestABulkLoadGroupsOrderPlusOneChildrenPerInternalNode: §10's recipe groups
// "up to `order + 1` children per node". An order-170 tree whose leaves number
// exactly 171 therefore needs a single internal node — the root — holding 170
// separators, and the tree is two levels deep; one more leaf needs a second
// internal node and a third level. The 60 000-key cross-read test cannot tell
// a narrower grouping apart: its 354 leaves need three levels either way.
func TestABulkLoadGroupsOrderPlusOneChildrenPerInternalNode(t *testing.T) {
	order := nsOrder(nsDescSizeTypeB)
	if order != 170 {
		t.Fatalf("Leaf Type B order is %d, want §10's 170", order)
	}
	for _, tc := range []struct {
		name      string
		leaves    int
		extra     int
		depth     int
		rootKeys  int
		pageCount int
	}{
		// header + 171 leaves + 1 root
		{"171 full leaves fit under one root", order + 1, 0, 2, order, 1 + (order + 1) + 1},
		// header + 172 leaves + 2 internal nodes + 1 root
		{"a 172nd leaf needs a third level", order + 1, 1, 3, 1, 1 + (order + 2) + 2 + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := typeBEntries(tc.leaves*order + tc.extra)
			image, err := nsBulkLoad(entries, nsDescSizeTypeB, pageStoreFlags)
			if err != nil {
				t.Fatalf("nsBulkLoad: %v", err)
			}
			if got := len(image) / nsPageSize; got != tc.pageCount {
				t.Errorf("the image is %d pages, want %d", got, tc.pageCount)
			}

			tree, err := nimLoadCowBTree(image, nimCltTypeB)
			if err != nil {
				t.Fatalf("the producer's reader rejected the image: %v", err)
			}
			root := tree.nimCommittedRoot()
			if tree.nimNodeIsLeaf(root) {
				t.Fatal("the root of a multi-leaf tree is a leaf")
			}
			if got := tree.nimNodeCount(root); got != tc.rootKeys {
				t.Errorf("the root holds %d separator(s), want %d", got, tc.rootKeys)
			}
			depth := 1
			for p := root; !tree.nimNodeIsLeaf(p); depth++ {
				p = tree.nimNodeChild(p, tree.nimNodeCount(p), 0)
			}
			if depth != tc.depth {
				t.Errorf("the tree is %d level(s) deep, want %d", depth, tc.depth)
			}
			for _, e := range entries {
				got, err := tree.nimLookup(e.key)
				if err != nil {
					t.Fatalf("key %#x: %v", e.key, err)
				}
				if !bytes.Equal(got, e.desc) {
					t.Fatalf("key %#x resolved to the wrong descriptor", e.key)
				}
			}
		})
	}
}

// TestABulkLoadRefusesARepeatedKey: §10 requires the keys within a node to be
// sorted *and unique*. A batch that repeats a key would publish two leaf
// entries a lookup cannot choose between, so it is refused, wherever in the
// batch the repeat falls — including across a leaf boundary.
func TestABulkLoadRefusesARepeatedKey(t *testing.T) {
	order := nsOrder(nsDescSizeTypeB)
	for _, at := range []int{1, 2, order, order + 1} {
		entries := typeBEntries(2 * order)
		entries[at].key = entries[at-1].key
		_, err := nsBulkLoad(entries, nsDescSizeTypeB, pageStoreFlags)
		if err == nil {
			t.Fatalf("a batch repeating the key at entry %d was accepted", at)
		}
		if !strings.Contains(err.Error(), "not strictly ascending") {
			t.Errorf("entry %d: refused for the wrong reason: %v", at, err)
		}
	}
}
