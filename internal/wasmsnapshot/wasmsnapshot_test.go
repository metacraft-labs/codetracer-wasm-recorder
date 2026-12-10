package wasmsnapshot

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/internal/boundarylog"
	"github.com/tetratelabs/wazero/internal/boundarylog/ctbltest"
	"github.com/tetratelabs/wazero/internal/ctfs"
	"github.com/tetratelabs/wazero/internal/ctfsffi"
	"github.com/tetratelabs/wazero/internal/wasm"
	"github.com/tetratelabs/wazero/internal/xxh3"
)

// No mocks. The page tiers, stream encoders and container writer are all
// exercised against real bytes on a real filesystem; the only synthesised
// inputs are memory images, which are just bytes by construction.

// ---------------------------------------------------------------------------
// Quiescent points
// ---------------------------------------------------------------------------

// writeRecording emits a minimal but *real* browser-shaped `.ct` with `n`
// top-level export crossings: a CTFS container whose boundary log is the
// record sequence `browser_stream_host.rs` writes. The richer producer
// replica lives in `internal/boundarylog` and is used by the end-to-end
// tests there.
func writeRecording(t *testing.T, n int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prog.ct")
	var events []map[string]any
	events = append(events, map[string]any{"Path": "/src/x.rs"})
	events = append(events, map[string]any{
		"Function": map[string]any{"name": "run", "path_id": float64(0), "line": float64(1)},
	})
	for i := 0; i < n; i++ {
		events = append(events,
			map[string]any{"Call": map[string]any{"function_id": float64(0), "args": []any{}}},
			map[string]any{"Return": map[string]any{
				"return_value": map[string]any{"kind": "None", "type_id": float64(0)},
			}},
		)
	}
	log := ctbltest.Encode(ctbltest.DefaultHeader("prog", "/w"), events, true)
	if err := ctbltest.WriteRecording(path, log); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestQuiescentPointsAreDerivedFromTheLogAlone(t *testing.T) {
	for _, n := range []int{0, 1, 5} {
		rec, err := boundarylog.LoadRecording(writeRecording(t, n))
		if err != nil {
			t.Fatalf("LoadRecording: %v", err)
		}
		points, err := QuiescentPoints(rec)
		if err != nil {
			t.Fatalf("QuiescentPoints: %v", err)
		}
		// N exported calls give N+1 quiescent points: one before each call
		// and one after the last.
		if len(points) != n+1 {
			t.Fatalf("%d exported call(s) gave %d quiescent point(s), want %d",
				n, len(points), n+1)
		}
		for i, p := range points {
			if p.Ordinal != i || p.ExportsBefore != i {
				t.Errorf("point %d is %+v", i, p)
			}
		}
		if last := points[len(points)-1]; last.CrossingSeq != -1 {
			t.Errorf("the final point has CrossingSeq %d, want -1", last.CrossingSeq)
		}
		for i := 0; i < n; i++ {
			// Each non-final point precedes the crossing of the call it
			// comes before; with no import crossings the seq is the index.
			if points[i].CrossingSeq != i {
				t.Errorf("point %d precedes crossing %d, want %d", i, points[i].CrossingSeq, i)
			}
			if points[i].NextExport != "run" {
				t.Errorf("point %d names %q", i, points[i].NextExport)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Page CAS
// ---------------------------------------------------------------------------

func page(seed int64) []byte {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, PageSize)
	r.Read(b)
	return b
}

// memoryOf concatenates pages, repeating a page where the same seed appears
// twice — which is what makes the run-length encoding worth having.
func memoryOf(seeds ...int64) []byte {
	var out []byte
	for _, s := range seeds {
		if s < 0 {
			out = append(out, make([]byte, PageSize)...)
			continue
		}
		out = append(out, page(s)...)
	}
	return out
}

func TestMemoryRoundTripsThroughThePerTraceTier(t *testing.T) {
	mem := memoryOf(1, 2, -1, 2, 3, -1, -1)
	tiers := NewTiers(false)

	regions, inline, err := EncodeMemory(mem, tiers, 0, EncodeOptions{})
	if err != nil {
		t.Fatalf("EncodeMemory: %v", err)
	}
	if len(inline) != 0 {
		t.Errorf("the default mode inlined %d byte(s); misses should go to the per-trace tier", len(inline))
	}
	// Four distinct pages (seeds 1, 2, 3 and the zero page).
	if got := tiers.PerTrace.Len(); got != 4 {
		t.Errorf("the per-trace tier holds %d page(s), want 4 distinct ones", got)
	}
	// One region, one run: every page resolved in the same tier.
	if len(regions) != 1 || regions[0].Kind != KindRunHashRef || len(regions[0].Runs) != 1 {
		t.Fatalf("expected one kind=2 region with one run, got %+v", regions)
	}
	if n := len(regions[0].Runs[0].Hashes); n != len(mem)/PageSize {
		t.Errorf("the run covers %d page(s), want %d", n, len(mem)/PageSize)
	}

	back, err := MaterialiseMemory(regions, inline, tiers, uint64(len(mem)))
	if err != nil {
		t.Fatalf("MaterialiseMemory: %v", err)
	}
	if !bytes.Equal(back, mem) {
		t.Error("the materialised memory differs from the original")
	}
}

func TestInlineModeProducesKindZeroRegions(t *testing.T) {
	mem := memoryOf(1, 2, 1)
	tiers := NewTiers(false)

	regions, inline, err := EncodeMemory(mem, tiers, 0, EncodeOptions{InlineMissedPages: true})
	if err != nil {
		t.Fatalf("EncodeMemory: %v", err)
	}
	if tiers.PerTrace.Len() != 0 {
		t.Errorf("inline mode populated the per-trace tier with %d page(s); that would "+
			"store every introduced page twice", tiers.PerTrace.Len())
	}
	// Every page is a miss, so every page becomes its own kind=0 region.
	if len(regions) != 3 {
		t.Fatalf("expected three kind=0 regions, got %d", len(regions))
	}
	for i, r := range regions {
		if r.Kind != KindFull {
			t.Errorf("region %d has kind %d", i, r.Kind)
		}
	}
	if len(inline) != len(mem) {
		t.Errorf("the inline stream is %d bytes, want %d", len(inline), len(mem))
	}
	back, err := MaterialiseMemory(regions, inline, tiers, uint64(len(mem)))
	if err != nil {
		t.Fatalf("MaterialiseMemory: %v", err)
	}
	if !bytes.Equal(back, mem) {
		t.Error("the materialised memory differs from the original")
	}
}

// TestRunsSplitWhenTheResolvingTierChanges is CAS spec §3's "close the current
// run when a cache miss flips the resolution tier".
func TestRunsSplitWhenTheResolvingTierChanges(t *testing.T) {
	root := t.TempDir()
	t.Setenv(CASRootEnv, root)
	sys := OpenSystemCache()

	// Seed the system tier with page 2 only.
	p2 := page(2)
	if err := sys.Insert(HashPage(p2), p2); err != nil {
		t.Fatalf("seeding the system cache: %v", err)
	}

	mem := memoryOf(1, 2, 3)
	tiers := NewTiers(true)
	regions, _, err := EncodeMemory(mem, tiers, 0, EncodeOptions{})
	if err != nil {
		t.Fatalf("EncodeMemory: %v", err)
	}
	if len(regions) != 1 {
		t.Fatalf("expected one region, got %d", len(regions))
	}
	runs := regions[0].Runs
	if len(runs) != 3 {
		t.Fatalf("expected three runs (per-trace, system, per-trace), got %d: %+v", len(runs), runs)
	}
	want := []uint64{CacheIDPerTrace, CacheIDSystem, CacheIDPerTrace}
	for i, r := range runs {
		if r.CacheID != want[i] {
			t.Errorf("run %d resolved in tier %d, want %d", i, r.CacheID, want[i])
		}
		if len(r.Hashes) != 1 {
			t.Errorf("run %d covers %d page(s), want 1", i, len(r.Hashes))
		}
	}
}

// TestAMissAtEveryTierIsFatal is the CAS spec §5 rule that makes the whole
// design safe: "never a silent fallback to best effort".
func TestAMissAtEveryTierIsFatal(t *testing.T) {
	mem := memoryOf(1)
	tiers := NewTiers(false)
	regions, inline, err := EncodeMemory(mem, tiers, 0, EncodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Materialise against an *empty* tier stack — the cold-cache case.
	empty := NewTiers(false)
	_, err = MaterialiseMemory(regions, inline, empty, uint64(len(mem)))
	if err == nil {
		t.Fatal("a page missing from every tier was materialised anyway")
	}
	if !strings.Contains(err.Error(), "present in no cache tier") {
		t.Errorf("unhelpful diagnostic: %v", err)
	}
}

func TestRemoteTierIsRefusedRatherThanGuessed(t *testing.T) {
	mem := memoryOf(1)
	tiers := NewTiers(false)
	regions, _, err := EncodeMemory(mem, tiers, 0, EncodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Rewrite the run's tier to a remote id, as a commercially produced
	// container that pulled pages from a trace server would.
	regions[0].Runs[0].CacheID = CacheIDFirstRemote
	_, err = MaterialiseMemory(regions, nil, NewTiers(false), uint64(len(mem)))
	if err == nil {
		t.Fatal("a remote-tier reference resolved without a remote")
	}
	if !strings.Contains(err.Error(), "remote cache") {
		t.Errorf("the diagnostic does not mention the remote tier: %v", err)
	}
}

func TestSystemCacheRejectsCorruptedEntries(t *testing.T) {
	root := t.TempDir()
	t.Setenv(CASRootEnv, root)
	sys := OpenSystemCache()
	p := page(9)
	h := HashPage(p)
	if err := sys.Insert(h, p); err != nil {
		t.Fatal(err)
	}
	if _, ok := sys.Lookup(h); !ok {
		t.Fatal("the page was not found straight after insertion")
	}
	// Corrupt it on disk. A cache that served this back would inject wrong
	// bytes into a replay.
	path := sys.pathFor(h)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[123] ^= 0xff
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := sys.Lookup(h); ok {
		t.Error("a corrupted system-cache entry was served")
	}
}

func TestPageStoreRoundTripsAndDetectsCorruption(t *testing.T) {
	c := NewPerTraceCache()
	for i := int64(1); i <= 4; i++ {
		p := page(i)
		if err := c.Insert(HashPage(p), p); err != nil {
			t.Fatal(err)
		}
	}
	raw := encodePageStore(c)
	back, err := decodePageStore(raw)
	if err != nil {
		t.Fatalf("decodePageStore: %v", err)
	}
	if back.Len() != c.Len() {
		t.Fatalf("round trip yielded %d page(s), want %d", back.Len(), c.Len())
	}
	for h, want := range c.pages {
		got, ok := back.Lookup(h)
		if !ok || !bytes.Equal(got, want) {
			t.Fatalf("page %x did not survive the round trip", h.Lo)
		}
	}

	raw[len(raw)-1] ^= 0xff
	if _, err := decodePageStore(raw); err == nil {
		t.Error("a corrupted page store decoded without complaint")
	}
}

// ---------------------------------------------------------------------------
// Stream encodings
// ---------------------------------------------------------------------------

func TestRegionStreamRoundTripsEveryKind(t *testing.T) {
	h := func(n uint64) xxh3.Uint128 { return xxh3.Uint128{Lo: n, Hi: n * 7} }
	regions := []Region{
		{Base: 0, Size: PageSize, Kind: KindFull, FileOffset: 4096},
		{
			Base: PageSize, Size: 2 * PageSize, Kind: KindHashRef,
			Hashes: []xxh3.Uint128{h(1), h(2)},
		},
		{Base: 3 * PageSize, Size: 3 * PageSize, Kind: KindRunHashRef, Runs: []HashRun{
			{CacheID: CacheIDPerTrace, Hashes: []xxh3.Uint128{h(3)}},
			{CacheID: CacheIDSystem, Hashes: []xxh3.Uint128{h(4), h(5)}},
		}},
	}
	raw := encodeRegions(regions)
	back, err := decodeRegions(raw)
	if err != nil {
		t.Fatalf("decodeRegions: %v", err)
	}
	if fmt.Sprint(back) != fmt.Sprint(regions) {
		t.Errorf("round trip changed the regions:\n got %v\nwant %v", back, regions)
	}
}

func TestTruncatedStreamsAreReportedNotPanicked(t *testing.T) {
	raw := encodeRegions([]Region{
		{Base: 0, Size: PageSize, Kind: KindRunHashRef, Runs: []HashRun{
			{CacheID: 0, Hashes: []xxh3.Uint128{{Lo: 1}}},
		}},
	})
	for cut := 1; cut < len(raw); cut++ {
		if _, err := decodeRegions(raw[:cut]); err == nil {
			t.Fatalf("a stream truncated to %d of %d bytes decoded cleanly", cut, len(raw))
		}
	}
}

func TestGlobalAndTableStreamsRoundTrip(t *testing.T) {
	gs := []GlobalValue{
		{ValueType: api.ValueTypeI32, Mutable: true, Lo: 0x1234},
		{ValueType: api.ValueTypeF64, Lo: 0xdeadbeefcafe},
		{ValueType: wasm.ValueTypeV128, Mutable: true, Lo: 1, Hi: 2},
	}
	back, err := decodeGlobals(encodeGlobals(gs))
	if err != nil {
		t.Fatalf("decodeGlobals: %v", err)
	}
	if fmt.Sprint(back) != fmt.Sprint(gs) {
		t.Errorf("globals round trip: got %v, want %v", back, gs)
	}

	ts := []TableValue{
		{RefType: 0x70, Elements: []int32{0, NullElement, 3}},
		{RefType: 0x70, Elements: nil},
	}
	tback, err := decodeTables(encodeTables(ts))
	if err != nil {
		t.Fatalf("decodeTables: %v", err)
	}
	if len(tback) != len(ts) {
		t.Fatalf("tables round trip gave %d table(s), want %d", len(tback), len(ts))
	}
	if fmt.Sprint(tback[0]) != fmt.Sprint(ts[0]) {
		t.Errorf("table 0 round trip: got %v, want %v", tback[0], ts[0])
	}
}

// TestSegmentDropStateRoundTrips holds the `snapseg.dat` slice to its
// encoder: every bit lands on its own segment (counts that are, and are not, a
// multiple of eight, and data bits that run into the element bits mid-byte),
// and a slice that is short, long, or sets a bit past its last segment is
// reported rather than misread.
func TestSegmentDropStateRoundTrips(t *testing.T) {
	for _, tc := range []struct {
		name        string
		data, elems []bool
	}{
		{"no segments", []bool{}, []bool{}},
		{"one dropped data segment", []bool{true}, []bool{}},
		{"one dropped element segment", []bool{}, []bool{true}},
		{
			"exactly a byte",
			[]bool{false, true, false, false, true, true, false, true},
			[]bool{true, false},
		},
		{
			"past a byte boundary",
			[]bool{true, false, false, false, false, false, false, false, false, true},
			[]bool{false, false, false, false, false, false, false, false, true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := encodeSegments(tc.data, tc.elems)
			data, elems, err := decodeSegments(raw)
			if err != nil {
				t.Fatalf("decodeSegments: %v", err)
			}
			if fmt.Sprint(data) != fmt.Sprint(tc.data) {
				t.Errorf("dropped data: got %v, want %v", data, tc.data)
			}
			if fmt.Sprint(elems) != fmt.Sprint(tc.elems) {
				t.Errorf("dropped elements: got %v, want %v", elems, tc.elems)
			}
			for cut := 1; cut <= len(raw); cut++ {
				if _, _, err := decodeSegments(raw[:len(raw)-cut]); err == nil {
					t.Errorf("a slice %d byte(s) short decoded without error", cut)
				}
			}
			if _, _, err := decodeSegments(append(raw, 0)); err == nil {
				t.Error("a slice with a trailing byte decoded without error")
			}
		})
	}

	// Three data segments, so bits 3..7 of the bitmap byte are padding.
	raw := encodeSegments([]bool{false, false, false}, nil)
	raw[len(raw)-1] |= 1 << 3
	if _, _, err := decodeSegments(raw); err == nil ||
		!strings.Contains(err.Error(), "bits set past segment 2") {
		t.Errorf("a padding bit set in the bitmap was not reported: %v", err)
	}
}

// TestSnapsegLayoutIsPinned holds `snapseg.dat` to its documented bytes. A
// round trip through encodeSegments / decodeSegments cannot catch a layout
// change, since both sides would move together; these literals can.
func TestSnapsegLayoutIsPinned(t *testing.T) {
	for _, tc := range []struct {
		name        string
		data, elems []bool
		want        []byte
	}{
		{
			name: "no passive segments",
			want: []byte{0, 0, 0, 0, 0, 0, 0, 0},
		},
		{
			// Data bits first, then element bits in the same bit sequence,
			// least significant bit first: d0 d1 d2 e0 e1 = 1 0 1 0 1.
			name:  "data then elements in one byte",
			data:  []bool{true, false, true},
			elems: []bool{false, true},
			want:  []byte{3, 0, 0, 0, 2, 0, 0, 0, 0b0001_0101},
		},
		{
			// Seven data bits, then the element bits cross into byte two.
			name:  "elements crossing a byte boundary",
			data:  []bool{false, false, false, false, false, false, true},
			elems: []bool{true, false, true},
			want:  []byte{7, 0, 0, 0, 3, 0, 0, 0, 0b1100_0000, 0b0000_0010},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := encodeSegments(tc.data, tc.elems)
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("snapseg.dat slice: got % x, want % x", got, tc.want)
			}
			data, elems, err := decodeSegments(tc.want)
			if err != nil {
				t.Fatalf("decodeSegments: %v", err)
			}
			if fmt.Sprint(data) != fmt.Sprint(append([]bool{}, tc.data...)) ||
				fmt.Sprint(elems) != fmt.Sprint(append([]bool{}, tc.elems...)) {
				t.Errorf("decoded %v / %v, want %v / %v", data, elems, tc.data, tc.elems)
			}
		})
	}

	// The slice's offset and length live in the index record, after the
	// `snaptab.dat` pair.
	raw := encodeIndex([]IndexRecord{{SegOffset: 0x1122, SegLength: 0x33}})
	rec := raw[indexHeaderSize:]
	if len(rec) != 88 {
		t.Fatalf("an index record is %d bytes, want 88", len(rec))
	}
	if got := binary.LittleEndian.Uint64(rec[72:]); got != 0x1122 {
		t.Errorf("SegOffset at record byte 72 is %#x", got)
	}
	if got := binary.LittleEndian.Uint64(rec[80:]); got != 0x33 {
		t.Errorf("SegLength at record byte 80 is %#x", got)
	}
}

// TestASegmentSliceWithAHostileCountIsRefusedBeforeAllocating: the counts
// come from the file, so a slice claiming four billion segments must be
// refused by the length check, not by running out of memory.
func TestASegmentSliceWithAHostileCountIsRefusedBeforeAllocating(t *testing.T) {
	raw := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	var err error
	allocs := testing.AllocsPerRun(10, func() { _, _, err = decodeSegments(raw) })
	if err == nil || !strings.Contains(err.Error(), "4294967295 passive data") {
		t.Fatalf("a hostile count was not refused: %v", err)
	}
	// Only the error itself is allocated; nothing sized by the count.
	if allocs > 5 {
		t.Errorf("refusing a hostile count made %v allocations", allocs)
	}
}

// heapBytesAllocatedBy reports how many heap bytes fn allocates. No test in
// this package runs in parallel, so nothing else allocates enough meanwhile to
// matter against the bounds it is used with.
func heapBytesAllocatedBy(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestEveryCountIsCheckedBeforeItSizesAnAllocation: every count these streams
// carry comes from the file, so a decoder must check it against the bytes that
// would have to hold what it counts before it sizes anything by it, and refuse
// a count they cannot hold with an error naming the stream.
//
// `decodeTables` reserved room for its tables before any such check, so a
// `snaptab.dat` slice opening with FF FF FF FF asked for about 137 GB and the
// process died instead of reporting a corrupt stream. The other counts are the
// 32-bit half: 0x80000000 and 0x40000000 are the counts whose products with a
// record size wrap a 32-bit int to a small or negative value, which on a
// 32-bit build passed the length checks and then sized an allocation —
// negative (a panic) or gigabytes. Run this on GOARCH=386 as well as amd64.
func TestEveryCountIsCheckedBeforeItSizesAnAllocation(t *testing.T) {
	// withCount returns raw with the little-endian u32 at offset `at` replaced.
	withCount := func(raw []byte, at int, count uint32) []byte {
		out := append([]byte(nil), raw...)
		binary.LittleEndian.PutUint32(out[at:], count)
		return out
	}
	oneTable := encodeTables([]TableValue{{RefType: wasm.RefTypeFuncref}})
	oneHashRegion := encodeRegions([]Region{{Size: PageSize, Kind: KindHashRef}})
	oneRunRegion := encodeRegions([]Region{{Size: PageSize, Kind: KindRunHashRef}})
	decoders := []struct {
		count  string
		raw    func(uint32) []byte
		decode func([]byte) error
	}{
		{
			NamespaceTables + " table count",
			func(c uint32) []byte { return withCount(oneTable, 0, c) },
			func(b []byte) error { _, err := decodeTables(b); return err },
		},
		{
			NamespaceTables + " element count",
			func(c uint32) []byte { return withCount(oneTable, 8, c) },
			func(b []byte) error { _, err := decodeTables(b); return err },
		},
		{
			NamespaceGlobals + " global count",
			func(c uint32) []byte { return withCount(make([]byte, 4), 0, c) },
			func(b []byte) error { _, err := decodeGlobals(b); return err },
		},
		{
			NamespaceIndex + " record count",
			func(c uint32) []byte { return withCount(encodeIndex(nil), 12, c) },
			func(b []byte) error { _, err := decodeIndex(b); return err },
		},
		{
			NamespaceLayout + " region count",
			func(c uint32) []byte { return withCount(oneHashRegion, 0, c) },
			func(b []byte) error { _, err := decodeRegions(b); return err },
		},
		{
			NamespaceLayout + " page hash count",
			func(c uint32) []byte { return withCount(oneHashRegion, len(oneHashRegion)-4, c) },
			func(b []byte) error { _, err := decodeRegions(b); return err },
		},
		{
			NamespaceLayout + " run count",
			func(c uint32) []byte { return withCount(oneRunRegion, len(oneRunRegion)-4, c) },
			func(b []byte) error { _, err := decodeRegions(b); return err },
		},
		{
			NamespaceSegments + " passive data count",
			func(c uint32) []byte { return withCount(encodeSegments(nil, nil), 0, c) },
			func(b []byte) error { _, _, err := decodeSegments(b); return err },
		},
		{
			NamespaceSegments + " passive element count",
			func(c uint32) []byte { return withCount(encodeSegments(nil, nil), 4, c) },
			func(b []byte) error { _, _, err := decodeSegments(b); return err },
		},
	}
	for _, d := range decoders {
		for _, count := range []uint32{0xffffffff, 0x80000000, 0x40000000} {
			t.Run(fmt.Sprintf("%s %#x", d.count, count), func(t *testing.T) {
				raw := d.raw(count)
				var err error
				allocated := heapBytesAllocatedBy(func() { err = d.decode(raw) })
				stream := strings.Fields(d.count)[0]
				if err == nil || !strings.Contains(err.Error(), stream) ||
					!strings.Contains(err.Error(), fmt.Sprint(count)) {
					t.Fatalf("a %d-byte slice declaring %d was not refused by name: %v",
						len(raw), count, err)
				}
				// The error and its message, and nothing sized by the count.
				if allocated > 64<<10 {
					t.Errorf("refusing the count allocated %d bytes", allocated)
				}
			})
		}
	}
}

func TestIndexStreamRoundTrips(t *testing.T) {
	recs := []IndexRecord{
		{
			Ordinal: 0, ExportsBefore: 0, CrossingSeq: 0, Flags: flagHasSnapshot | flagBaseSnapshot,
			MemoryBytes: PageSize, LayLength: 12,
		},
		{Ordinal: 1, ExportsBefore: 1, CrossingSeq: -1},
	}
	back, err := decodeIndex(encodeIndex(recs))
	if err != nil {
		t.Fatalf("decodeIndex: %v", err)
	}
	if fmt.Sprint(back) != fmt.Sprint(recs) {
		t.Errorf("index round trip: got %v, want %v", back, recs)
	}
	if !back[0].HasSnapshot() || !back[0].IsBase() {
		t.Error("flags did not survive the round trip")
	}
	if back[1].HasSnapshot() {
		t.Error("a point with no snapshot came back claiming one")
	}
}

// TestUnknownVersionIsADiagnosticNotAnError is the narrowed version gate of
// snapshot spec §6, at the stream level.
func TestUnknownVersionIsADiagnosticNotAnError(t *testing.T) {
	raw := encodeIndex([]IndexRecord{{Ordinal: 0, CrossingSeq: -1}})
	raw[4] = byte(SnapshotFormatVersion + 1)
	_, err := decodeIndex(raw)
	uv, ok := err.(*UnsupportedVersionError)
	if !ok {
		t.Fatalf("an unknown version produced %T: %v", err, err)
	}
	if !strings.Contains(uv.Error(), "linear replay") {
		t.Errorf("the diagnostic does not say what happens instead: %v", uv)
	}
}

// TestThePreviousVersionIsRefused: format version 2 stored the drop state
// inside `snaptab.dat`, for every segment. Its index and its page-store
// sidecar must both hit the version gate — a diagnostic that sends the caller
// to linear replay — rather than be read as the current layout.
func TestThePreviousVersionIsRefused(t *testing.T) {
	if SnapshotFormatVersion != 3 {
		t.Fatalf("SnapshotFormatVersion is %d; this test pins the refusal of 2", SnapshotFormatVersion)
	}
	idx := encodeIndex([]IndexRecord{{Ordinal: 0, CrossingSeq: -1}})
	binary.LittleEndian.PutUint16(idx[4:], 2)
	_, err := decodeIndex(idx)
	if uv, ok := err.(*UnsupportedVersionError); !ok || uv.Version != 2 || uv.Stream != NamespaceIndex {
		t.Errorf("a version-2 index produced %T: %v", err, err)
	}

	c := NewPerTraceCache()
	p := page(1)
	if err := c.Insert(HashPage(p), p); err != nil {
		t.Fatal(err)
	}
	pages := encodePageStore(c)
	binary.LittleEndian.PutUint16(pages[pageStoreSidecarOffset+4:], 2)
	_, err = decodePageStore(pages)
	if uv, ok := err.(*UnsupportedVersionError); !ok || uv.Version != 2 || uv.Stream != NamespacePages {
		t.Errorf("a version-2 page store produced %T: %v", err, err)
	}
}

// TestLoadReportsAVersionTwoContainerAsAVersionNotAsIncomplete: a version-2
// container has no `snapseg.dat`. `Load` must read the index version before it
// demands that stream, or it would call the set "incomplete" — still a
// fallback to linear replay, but for the wrong stated reason.
func TestLoadReportsAVersionTwoContainerAsAVersionNotAsIncomplete(t *testing.T) {
	b, err := NewBuilder([]QuiescentPoint{{Ordinal: 0, CrossingSeq: -1}}, NewTiers(false), EncodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Add(&Snapshot{Point: 0, MemoryBytes: PageSize, Memory: page(7)}); err != nil {
		t.Fatal(err)
	}
	streams := b.Streams()
	delete(streams, NamespaceSegments)
	binary.LittleEndian.PutUint16(streams[NamespaceIndex][4:], 2)
	binary.LittleEndian.PutUint16(streams[NamespacePages][pageStoreSidecarOffset+4:], 2)

	path := filepath.Join(t.TempDir(), "v2.ct")
	if err := ctfsffi.Create(path, 4096); err != nil {
		t.Fatal(err)
	}
	if err := ctfsffi.Append(path, streams); err != nil {
		t.Fatal(err)
	}
	set, diag, err := Load(path, false)
	if err != nil {
		t.Fatalf("a version-2 container is an error, not a diagnostic: %v", err)
	}
	if set != nil {
		t.Fatal("a version-2 container was loaded as a usable snapshot set")
	}
	if !strings.Contains(diag, "version 2") || !strings.Contains(diag, "linear replay") {
		t.Errorf("the diagnostic does not name the version and the fallback: %q", diag)
	}
}

// ---------------------------------------------------------------------------
// Container attachment
// ---------------------------------------------------------------------------

func TestBuilderAttachesAdditiveNamespaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.ct")
	if err := ctfsffi.Create(path, 4096); err != nil {
		t.Fatal(err)
	}
	original := map[string][]byte{"meta.dat": []byte("hello"), "steps.dat": bytes.Repeat([]byte{7}, 9000)}
	if err := ctfsffi.Append(path, original); err != nil {
		t.Fatal(err)
	}

	points := []QuiescentPoint{{Ordinal: 0, CrossingSeq: 0}, {Ordinal: 1, CrossingSeq: -1}}
	b, err := NewBuilder(points, NewTiers(false), EncodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mem := memoryOf(1, 2)
	if err := b.Add(&Snapshot{
		Point: 0, MemoryBytes: uint64(len(mem)), Memory: mem,
		Globals: []GlobalValue{{ValueType: api.ValueTypeI32, Mutable: true, Lo: 5}},
	}); err != nil {
		t.Fatal(err)
	}
	mem2 := memoryOf(1, 3)
	if err := b.Add(&Snapshot{
		Point: 1, MemoryBytes: uint64(len(mem2)), Memory: mem2,
		Globals: []GlobalValue{{ValueType: api.ValueTypeI32, Mutable: true, Lo: 9}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.MarkBase(0); err != nil {
		t.Fatal(err)
	}
	if err := b.AttachTo(path); err != nil {
		t.Fatalf("AttachTo: %v", err)
	}

	// Additive: nothing pre-existing changed.
	re, err := ctfs.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range original {
		got, err := re.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%q changed when the snapshot namespaces were attached", name)
		}
	}

	set, diag, err := Load(path, false)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if diag != "" {
		t.Fatalf("unexpected diagnostic: %s", diag)
	}
	if set.SnapshotCount() != 2 {
		t.Errorf("Load found %d snapshot(s), want 2", set.SnapshotCount())
	}
	// The three distinct pages (seeds 1, 2, 3) are each stored once, even
	// though page 1 appears in both snapshots — the point of the CAS.
	rec, ok := set.Nearest(1)
	if !ok || rec.Ordinal != 1 {
		t.Fatalf("Nearest(1) = %+v, %v", rec, ok)
	}
	snap, err := set.Snapshot(rec)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if !bytes.Equal(snap.Memory, mem2) {
		t.Error("the second snapshot's memory did not round-trip")
	}
	if len(snap.Globals) != 1 || snap.Globals[0].Lo != 9 {
		t.Errorf("globals did not round-trip: %+v", snap.Globals)
	}
	first, ok := set.Nearest(0)
	if !ok || !first.IsBase() {
		t.Error("the slice base flag did not survive")
	}
}

// TestLoadOnAContainerWithoutSnapshotsIsNotAnError: a `.ct` with no `snap*`
// namespaces is a complete, valid recording (snapshot spec §6).
func TestLoadOnAContainerWithoutSnapshotsIsNotAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.ct")
	if err := ctfsffi.Create(path, 4096); err != nil {
		t.Fatal(err)
	}
	if err := ctfsffi.Append(path, map[string][]byte{"meta.dat": []byte("x")}); err != nil {
		t.Fatal(err)
	}
	set, diag, err := Load(path, false)
	if err != nil {
		t.Fatalf("Load returned an error for a snapshot-free container: %v", err)
	}
	if set != nil {
		t.Error("Load invented a snapshot set")
	}
	if !strings.Contains(diag, "linear replay") {
		t.Errorf("the diagnostic does not say what happens instead: %q", diag)
	}
}

// TestMarkBaseRefusesAPointWithoutASnapshot: a slice is only independently
// materialisable because its base is a complete resume point.
func TestMarkBaseRefusesAPointWithoutASnapshot(t *testing.T) {
	b, err := NewBuilder([]QuiescentPoint{{Ordinal: 0, CrossingSeq: -1}}, NewTiers(false), EncodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.MarkBase(0); err == nil {
		t.Error("a point carrying no snapshot was marked as a slice base")
	}
}

func TestNamespaceNamesFitBase40(t *testing.T) {
	for _, n := range NamespaceNames() {
		if _, err := ctfs.EncodeName(n); err != nil {
			t.Errorf("namespace %q cannot be a CTFS internal filename: %v", n, err)
		}
	}
}
