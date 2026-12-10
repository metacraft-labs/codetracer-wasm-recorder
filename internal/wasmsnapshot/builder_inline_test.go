package wasmsnapshot

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/internal/ctfsffi"
)

// TestEveryInlineSnapshotReadsBackItsOwnPages: in inline mode a snapshot's
// missed pages are written as `kind=0` regions, whose file offsets are relative
// to the start of the whole `snapshot.mem` stream (CAS spec §3). Every snapshot
// after the first therefore lands after the bytes its predecessors already
// put there, and its offsets must be rebased onto them. The single-snapshot
// inline test cannot see that; three snapshots of disjoint pages, read back
// through a real container, do — a snapshot that read its predecessor's bytes
// would restore a memory from a different point in the execution.
func TestEveryInlineSnapshotReadsBackItsOwnPages(t *testing.T) {
	mems := [][]byte{memoryOf(11, 12), memoryOf(21, 22, 23), memoryOf(31)}
	points := make([]QuiescentPoint, len(mems))
	for i := range points {
		points[i] = QuiescentPoint{Ordinal: i, CrossingSeq: -1}
	}
	b, err := NewBuilder(points, NewTiers(false), EncodeOptions{InlineMissedPages: true})
	if err != nil {
		t.Fatal(err)
	}
	for i, mem := range mems {
		if err := b.Add(&Snapshot{
			Point: i, MemoryBytes: uint64(len(mem)), Memory: mem,
			Globals: []GlobalValue{{ValueType: api.ValueTypeI32, Mutable: true, Lo: uint64(i)}},
		}); err != nil {
			t.Fatalf("Add(%d): %v", i, err)
		}
	}
	if err := b.MarkBase(0); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "inline.ct")
	if err := ctfsffi.Create(path, 4096); err != nil {
		t.Fatal(err)
	}
	if err := ctfsffi.Append(path, map[string][]byte{"meta.dat": []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if err := b.AttachTo(path); err != nil {
		t.Fatalf("AttachTo: %v", err)
	}

	set, diag, err := Load(path, false)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if diag != "" {
		t.Fatalf("unexpected diagnostic: %s", diag)
	}
	for i, want := range mems {
		rec, ok := set.Nearest(i)
		if !ok || int(rec.Ordinal) != i {
			t.Fatalf("Nearest(%d) = %+v, %v", i, rec, ok)
		}
		snap, err := set.Snapshot(rec)
		if err != nil {
			t.Fatalf("Snapshot(%d): %v", i, err)
		}
		if !bytes.Equal(snap.Memory, want) {
			t.Errorf("snapshot %d did not read back its own memory", i)
		}
	}
}

// TestAMissDiagnosticNamesEveryTierConsulted: a page found in no tier is
// unrecoverable, and the refusal says where it looked — the container's own
// per-trace store as well as the system cache — so a user can tell a damaged
// container from a cold cache.
func TestAMissDiagnosticNamesEveryTierConsulted(t *testing.T) {
	mem := memoryOf(1)
	regions, inline, err := EncodeMemory(mem, NewTiers(false), 0, EncodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = MaterialiseMemory(regions, inline, NewTiers(false), uint64(len(mem)))
	if err == nil {
		t.Fatal("a page missing from every tier was materialised anyway")
	}
	for _, tier := range []string{"per-trace cache (snappages.ns)", "system cache"} {
		if !strings.Contains(err.Error(), tier) {
			t.Errorf("the diagnostic does not name the %s: %v", tier, err)
		}
	}
}
