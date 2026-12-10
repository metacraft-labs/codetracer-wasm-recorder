package ctfs

import (
	"encoding/binary"
	"strings"
	"testing"
)

// Boundary cases of what `Open` and `EncodeName` refuse. Each one sits exactly
// on an edge the existing cases straddle from a distance (block 1000 of a
// two-block container, a block size of zero), so an off-by-one in the bound
// would pass them and still accept a damaged container.

// TestAnEntryNamingTheFirstBlockPastTheEndIsRefusedAtOpen: `Open` refuses an
// entry whose block is `>= nextFreeBlock`, and the first block past the end —
// block N of an N-block container — is the case that distinguishes `>=` from
// `>`. It is also the block a partial tail leaves half-written, which is the
// case the container's safety argument for accepting a partial tail rests on:
// the incomplete final block must be unaddressable, so an entry naming it is
// refused rather than served short.
func TestAnEntryNamingTheFirstBlockPastTheEndIsRefusedAtOpen(t *testing.T) {
	for _, tc := range []struct {
		name     string
		size     uint64
		mapBlock uint64
		tail     int
	}{
		{"a direct member at block N", 3, Direct | 2, 0},
		{"a mapping root at block N", 2 * v5BlockSize, 2, 0},
		{"a direct member at the partial block", 3, Direct | 2, 100},
		{"a mapping root at the partial block", 2 * v5BlockSize, 2, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Two blocks: the root and "small.dat"'s one data block.
			raw := buildV5Container(t, v5Member{"small.dat", []byte("abc")})
			if len(raw) != 2*v5BlockSize {
				t.Fatalf("fixture is %d bytes, want two %d-byte blocks", len(raw), v5BlockSize)
			}
			patchEntry(raw, 0, tc.size, tc.mapBlock)
			raw = append(raw, make([]byte, tc.tail)...)

			_, err := Open(writeContainer(t, raw))
			if err == nil {
				t.Fatal("Open accepted an entry naming block 2 of a container with 2 whole blocks")
			}
			if !strings.Contains(err.Error(), "only has 2 blocks") {
				t.Errorf("the refusal does not say the block is past the end: %v", err)
			}
		})
	}
}

// TestTheLastWholeBlockIsAddressable is the other side of the bound above: an
// entry naming block N-1 of an N-block container is in range and is read.
func TestTheLastWholeBlockIsAddressable(t *testing.T) {
	raw := buildV5Container(t,
		v5Member{"first.dat", []byte("first")},
		v5Member{"last.dat", []byte("last")})
	if len(raw) != 3*v5BlockSize {
		t.Fatalf("fixture is %d bytes, want three %d-byte blocks", len(raw), v5BlockSize)
	}
	c := openV5(t, raw)
	got, err := c.ReadFile("last.dat")
	if err != nil {
		t.Fatalf("ReadFile(last.dat), stored in block 2 of 3: %v", err)
	}
	if string(got) != "last" {
		t.Errorf("last.dat read back %q", got)
	}
}

// TestABlockSizeThatIsNotAMultipleOfEightIsRefused: every mapping block is an
// array of u64 block pointers, so a block size that is not a multiple of eight
// cannot hold a whole number of them. `Open` refuses it by name, even when it
// is large enough to hold the header.
func TestABlockSizeThatIsNotAMultipleOfEightIsRefused(t *testing.T) {
	for _, size := range []uint32{v5BlockSize + 4, v5BlockSize + 1, headerSize + 1} {
		raw := buildV5Container(t, v5Member{"small.dat", []byte("abc")})
		binary.LittleEndian.PutUint32(raw[offsetBlockSz:], size)
		_, err := Open(writeContainer(t, raw))
		if err == nil {
			t.Fatalf("a block size of %d was accepted", size)
		}
		if !strings.Contains(err.Error(), "unusable block size") {
			t.Errorf("block size %d was refused, but not for its size: %v", size, err)
		}
	}
}

// TestBase40RefusesThePaddingCharacter: index 0 of the base40 alphabet is the
// padding character that ends a name (`DecodeName` stops at it), so it cannot
// appear inside one. Accepting it would make "a\x00b" encode to a value that
// decodes as "a" — two names for one entry.
func TestBase40RefusesThePaddingCharacter(t *testing.T) {
	for _, bad := range []string{"\x00", "a\x00b", "trace\x00"} {
		if enc, err := EncodeName(bad); err == nil {
			t.Errorf("EncodeName(%q) was accepted as %#x, which decodes as %q",
				bad, enc, DecodeName(enc))
		}
	}
}

// TestAnEntryNameWithEmbeddedPaddingIsRefused: base40 decoding stops at the
// first padding digit, so a `FileEntry.Name` with a zero digit followed by
// non-zero ones decodes to a shorter name than it encodes. Such an entry has
// no name a reader could look it up by without colliding with another
// spelling, and `Open` refuses it rather than serving it as the prefix.
func TestAnEntryNameWithEmbeddedPaddingIsRefused(t *testing.T) {
	raw := buildV5Container(t, v5Member{"small.dat", []byte("abc")})
	a, err := EncodeName("a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := EncodeName("b")
	if err != nil {
		t.Fatal(err)
	}
	// "a", then a padding digit, then "b": digits a, 0, b in base 40.
	embedded := a + b*40*40
	if DecodeName(embedded) != "a" {
		t.Fatalf("fixture: %#x decodes as %q, want the truncated %q", embedded, DecodeName(embedded), "a")
	}
	binary.LittleEndian.PutUint64(raw[headerSize+16:], embedded)

	_, err = Open(writeContainer(t, raw))
	if err == nil {
		t.Fatal("an entry whose name decodes to a prefix of its encoding was accepted")
	}
	if !strings.Contains(err.Error(), "not a valid base40 encoding") {
		t.Errorf("refused for the wrong reason: %v", err)
	}
}
