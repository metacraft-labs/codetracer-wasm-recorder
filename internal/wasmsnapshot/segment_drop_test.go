package wasmsnapshot_test

// Passive-segment drop state across a snapshot.
//
// `data.drop` and `elem.drop` change a module's state as surely as a store or
// a `table.set` does: afterwards, `memory.init` / `table.init` on the dropped
// segment trap. That state lives in neither linear memory, the globals nor the
// tables, so a snapshot that carries only those three restores a module in
// which a dropped segment is live again — and a replay resumed from it runs
// an `memory.init` the original execution trapped on.
//
// NO MOCKS: a real interpreter executes the real bulk-memory instructions, and
// the snapshot is round-tripped through the real streams and a real `.ct`
// container before it is restored.
//
// The module is hand-encoded below rather than committed as a binary: it is
// small, `wat2wasm` is not part of the toolchain this repository's tests may
// assume, and `internal/testing/binaryencoding` cannot encode passive element
// segments. The equivalent text format is:
//
//	(module
//	  (type $v (func))
//	  (type $i (func (result i32)))
//	  (table 1 funcref)
//	  (memory 1)
//	  (elem $e0 func $target)                       ;; passive
//	  (data $d0 "\2a\00\00\00")                     ;; passive
//	  (data $d1 "\07\00\00\00")                     ;; passive
//	  (func (export "drop_data0") (data.drop $d0))
//	  (func (export "read_data0") (result i32)
//	    (memory.init $d0 (i32.const 0) (i32.const 0) (i32.const 4))
//	    (i32.load (i32.const 0)))
//	  (func (export "read_data1") (result i32)
//	    (memory.init $d1 (i32.const 0) (i32.const 0) (i32.const 4))
//	    (i32.load (i32.const 0)))
//	  (func (export "drop_elem0") (elem.drop $e0))
//	  (func (export "init_elem0") (table.init $e0 (i32.const 0) (i32.const 0) (i32.const 1)))
//	  (func $target (export "target") (result i32) (i32.const 42))
//	  (func (export "call_slot0") (result i32) (call_indirect (type $i) (i32.const 0))))

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/internal/ctfsffi"
	"github.com/tetratelabs/wazero/internal/leb128"
	"github.com/tetratelabs/wazero/internal/testing/require"
	"github.com/tetratelabs/wazero/internal/wasmruntime"
	"github.com/tetratelabs/wazero/internal/wasmsnapshot"
)

// wasmSection frames one section body with its id and LEB128 size.
func wasmSection(id byte, body ...byte) []byte {
	out := append([]byte{id}, leb128.EncodeUint32(uint32(len(body)))...)
	return append(out, body...)
}

// wasmVec prefixes the concatenated items with their count.
func wasmVec(items ...[]byte) []byte {
	out := leb128.EncodeUint32(uint32(len(items)))
	for _, it := range items {
		out = append(out, it...)
	}
	return out
}

// wasmName encodes a name as a length-prefixed UTF-8 string.
func wasmName(s string) []byte {
	return append(leb128.EncodeUint32(uint32(len(s))), s...)
}

// wasmBody encodes a function body with no locals; `code` must not include
// the trailing `end`.
func wasmBody(code ...byte) []byte {
	b := append([]byte{0x00}, code...) // zero local declarations
	b = append(b, 0x0b)                // end
	return append(leb128.EncodeUint32(uint32(len(b))), b...)
}

// segmentDropModule encodes the module described in this file's header.
// Section order follows the binary format: the data-count section (12) must
// precede the code section, because `memory.init` / `data.drop` in the code
// refer to data segments by index.
// https://webassembly.github.io/spec/core/binary/modules.html#binary-module
//
// With activeFirst, the module also carries an active data segment and an
// active element segment, each placed *before* the passive ones, so a passive
// segment's module index differs from its position among passive segments —
// the position the snapshot's drop bits are indexed by. Every instruction in
// the code is retargeted to the shifted indices, so the exports behave the
// same in both variants.
func segmentDropModule(activeFirst bool) []byte {
	var shift byte
	if activeFirst {
		shift = 1
	}
	const (
		typeVoid = 0
		typeI32  = 1
	)
	i32Const0 := []byte{0x41, 0x00}
	memInit := func(seg byte) []byte {
		// dest, src, len, then memory.init seg mem0; then i32.load offset 0.
		code := append(append([]byte{}, i32Const0...), i32Const0...)
		code = append(code, 0x41, 0x04, 0xfc, 0x08, seg+shift, 0x00)
		return append(code, 0x41, 0x00, 0x28, 0x02, 0x00)
	}

	exports := []struct {
		name string
		fn   byte
	}{
		{"drop_data0", 0},
		{"read_data0", 1},
		{"read_data1", 2},
		{"drop_elem0", 3},
		{"init_elem0", 4},
		{"target", 5},
		{"call_slot0", 6},
	}
	var exportItems [][]byte
	for _, e := range exports {
		exportItems = append(exportItems, append(wasmName(e.name), 0x00, e.fn))
	}

	mod := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	mod = append(mod, wasmSection(1, wasmVec(
		[]byte{0x60, 0x00, 0x00},       // () -> ()
		[]byte{0x60, 0x00, 0x01, 0x7f}, // () -> i32
	)...)...)
	mod = append(mod, wasmSection(3, wasmVec(
		[]byte{typeVoid}, []byte{typeI32}, []byte{typeI32},
		[]byte{typeVoid}, []byte{typeVoid}, []byte{typeI32}, []byte{typeI32},
	)...)...)
	mod = append(mod, wasmSection(4, wasmVec([]byte{0x70, 0x00, 0x01})...)...) // funcref, min 1
	mod = append(mod, wasmSection(5, wasmVec([]byte{0x00, 0x01})...)...)       // min 1 page
	mod = append(mod, wasmSection(7, wasmVec(exportItems...)...)...)
	// One passive element segment (flags 1): elemkind funcref, [func 5],
	// after an active one (flags 0: table 0 at i32.const 0, [func 5]).
	elems := [][]byte{{0x01, 0x00, 0x01, 0x05}}
	if activeFirst {
		elems = append([][]byte{{0x00, 0x41, 0x00, 0x0b, 0x01, 0x05}}, elems...)
	}
	mod = append(mod, wasmSection(9, wasmVec(elems...)...)...)
	mod = append(mod, wasmSection(12, 2+shift)...) // data count
	mod = append(mod, wasmSection(10, wasmVec(
		wasmBody(0xfc, 0x09, 0x00+shift), // data.drop 0
		wasmBody(memInit(0)...),          // read_data0
		wasmBody(memInit(1)...),          // read_data1
		wasmBody(0xfc, 0x0d, 0x00+shift), // elem.drop 0
		wasmBody(0x41, 0x00, 0x41, 0x00, 0x41, 0x01, 0xfc, 0x0c, 0x00+shift, 0x00), // table.init elem 0 table 0
		wasmBody(0x41, 0x2a),                      // i32.const 42
		wasmBody(0x41, 0x00, 0x11, typeI32, 0x00), // call_indirect type 1 table 0
	)...)...)
	// Two passive data segments (flags 1), after an active one (flags 0: at
	// i32.const 100, well clear of the bytes `memory.init` writes).
	data := [][]byte{
		{0x01, 0x04, 0x2a, 0x00, 0x00, 0x00},
		{0x01, 0x04, 0x07, 0x00, 0x00, 0x00},
	}
	if activeFirst {
		data = append([][]byte{{0x00, 0x41, 0xe4, 0x00, 0x0b, 0x01, 0xee}}, data...)
	}
	mod = append(mod, wasmSection(11, wasmVec(data...)...)...)
	return mod
}

// activeSegmentModule encodes a module whose only data segment and only
// element segment are **active**, and whose exports use them as the passive
// ones are used in segmentDropModule:
//
//	(module
//	  (type $v (func))
//	  (type $i (func (result i32)))
//	  (table 2 funcref)
//	  (memory 1)
//	  (elem $e0 (i32.const 1) func $target)        ;; active: table slot 1
//	  (data $d0 (i32.const 100) "\2a\00\00\00")    ;; active: bytes 100..103
//	  (func (export "drop_data0") (data.drop $d0))
//	  (func (export "read_data0") (result i32)
//	    (memory.init $d0 (i32.const 0) (i32.const 0) (i32.const 4))
//	    (i32.load (i32.const 0)))
//	  (func (export "drop_elem0") (elem.drop $e0))
//	  (func (export "init_elem0") (table.init $e0 (i32.const 0) (i32.const 0) (i32.const 1)))
//	  (func $target (result i32) (i32.const 42))
//	  (func (export "call_slot1") (result i32) (call_indirect (type $i) (i32.const 1)))
//	  (func (export "load100") (result i32) (i32.load (i32.const 100))))
//
// `load100` and `call_slot1` read what instantiation wrote from the two
// segments, so a test can tell "the segment was applied, then dropped" from
// "the segment was never applied".
func activeSegmentModule() []byte {
	const (
		typeVoid = 0
		typeI32  = 1
	)
	exports := []struct {
		name string
		fn   byte
	}{
		{"drop_data0", 0},
		{"read_data0", 1},
		{"drop_elem0", 2},
		{"init_elem0", 3},
		{"call_slot1", 5},
		{"load100", 6},
	}
	var exportItems [][]byte
	for _, e := range exports {
		exportItems = append(exportItems, append(wasmName(e.name), 0x00, e.fn))
	}

	mod := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	mod = append(mod, wasmSection(1, wasmVec(
		[]byte{0x60, 0x00, 0x00},       // () -> ()
		[]byte{0x60, 0x00, 0x01, 0x7f}, // () -> i32
	)...)...)
	mod = append(mod, wasmSection(3, wasmVec(
		[]byte{typeVoid}, []byte{typeI32}, []byte{typeVoid}, []byte{typeVoid},
		[]byte{typeI32}, []byte{typeI32}, []byte{typeI32},
	)...)...)
	mod = append(mod, wasmSection(4, wasmVec([]byte{0x70, 0x00, 0x02})...)...) // funcref, min 2
	mod = append(mod, wasmSection(5, wasmVec([]byte{0x00, 0x01})...)...)       // min 1 page
	mod = append(mod, wasmSection(7, wasmVec(exportItems...)...)...)
	// One active element segment (flags 0): table 0 at i32.const 1, [func 4].
	mod = append(mod, wasmSection(9, wasmVec([]byte{0x00, 0x41, 0x01, 0x0b, 0x01, 0x04})...)...)
	mod = append(mod, wasmSection(12, 1)...) // data count
	mod = append(mod, wasmSection(10, wasmVec(
		wasmBody(0xfc, 0x09, 0x00), // data.drop 0
		wasmBody(0x41, 0x00, 0x41, 0x00, 0x41, 0x04, 0xfc, 0x08, 0x00, 0x00, // memory.init 0 mem 0
			0x41, 0x00, 0x28, 0x02, 0x00), // i32.load offset 0
		wasmBody(0xfc, 0x0d, 0x00), // elem.drop 0
		wasmBody(0x41, 0x00, 0x41, 0x00, 0x41, 0x01, 0xfc, 0x0c, 0x00, 0x00), // table.init elem 0 table 0
		wasmBody(0x41, 0x2a),                         // i32.const 42
		wasmBody(0x41, 0x01, 0x11, typeI32, 0x00),    // call_indirect type 1 table 0, slot 1
		wasmBody(0x41, 0xe4, 0x00, 0x28, 0x02, 0x00), // i32.load (i32.const 100)
	)...)...)
	// One active data segment (flags 0): at i32.const 100, four bytes.
	mod = append(mod, wasmSection(11, wasmVec(
		[]byte{0x00, 0x41, 0xe4, 0x00, 0x0b, 0x04, 0x2a, 0x00, 0x00, 0x00},
	)...)...)
	return mod
}

// externrefSegmentModule encodes a module with one passive element segment
// of type `externref`:
//
//	(module
//	  (table $t 1 externref)
//	  (elem $e externref (ref.null extern))   ;; passive
//	  (func (export "drop_ext0") (elem.drop $e))
//	  (func (export "init_ext0") (table.init $t $e (i32.const 0) (i32.const 0) (i32.const 1))))
func externrefSegmentModule() []byte {
	mod := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	mod = append(mod, wasmSection(1, wasmVec([]byte{0x60, 0x00, 0x00})...)...)   // () -> ()
	mod = append(mod, wasmSection(3, wasmVec([]byte{0x00}, []byte{0x00})...)...) // two of them
	mod = append(mod, wasmSection(4, wasmVec([]byte{0x6f, 0x00, 0x01})...)...)   // externref, min 1
	mod = append(mod, wasmSection(7, wasmVec(
		append(wasmName("drop_ext0"), 0x00, 0x00),
		append(wasmName("init_ext0"), 0x00, 0x01),
	)...)...)
	// Flags 5: passive, an explicit reference type, and expressions —
	// here a single `ref.null extern`.
	mod = append(mod, wasmSection(9, wasmVec([]byte{0x05, 0x6f, 0x01, 0xd0, 0x6f, 0x0b})...)...)
	mod = append(mod, wasmSection(10, wasmVec(
		wasmBody(0xfc, 0x0d, 0x00), // elem.drop 0
		wasmBody(0x41, 0x00, 0x41, 0x00, 0x41, 0x01, 0xfc, 0x0c, 0x00, 0x00), // table.init elem 0 table 0
	)...)...)
	return mod
}

func instantiateSegmentDropModule(t *testing.T, ctx context.Context, rt wazero.Runtime, name string) api.Module {
	t.Helper()
	return instantiateSegmentDropVariant(t, ctx, rt, name, false)
}

func instantiateSegmentDropVariant(t *testing.T, ctx context.Context, rt wazero.Runtime, name string, activeFirst bool) api.Module {
	t.Helper()
	return instantiateBinary(t, ctx, rt, name, segmentDropModule(activeFirst))
}

func instantiateBinary(t *testing.T, ctx context.Context, rt wazero.Runtime, name string, bin []byte) api.Module {
	t.Helper()
	mod, err := rt.InstantiateWithConfig(ctx, bin,
		wazero.NewModuleConfig().WithName(name).WithStartFunctions())
	require.NoError(t, err)
	return mod
}

// callTrap calls an export that must trap, and returns the trap.
func callTrap(t *testing.T, ctx context.Context, mod api.Module, fn string) error {
	t.Helper()
	_, err := mod.ExportedFunction(fn).Call(ctx)
	require.Error(t, err, "%s on module %q returned instead of trapping", fn, mod.Name())
	return err
}

func callVoid(t *testing.T, ctx context.Context, mod api.Module, fn string) {
	t.Helper()
	_, err := mod.ExportedFunction(fn).Call(ctx)
	require.NoError(t, err)
}

// roundTripSnapshot writes a snapshot through the real streams into a real
// container and reads it back, so what is restored is what a seek would read.
func roundTripSnapshot(t *testing.T, snap *wasmsnapshot.Snapshot) *wasmsnapshot.Snapshot {
	t.Helper()
	points := []wasmsnapshot.QuiescentPoint{{Ordinal: snap.Point, CrossingSeq: -1}}
	b, err := wasmsnapshot.NewBuilder(points, wasmsnapshot.NewTiers(false),
		wasmsnapshot.EncodeOptions{})
	require.NoError(t, err)
	require.NoError(t, b.Add(snap))
	path := filepath.Join(t.TempDir(), "segments.ct")
	require.NoError(t, ctfsffi.Create(path, 4096))
	require.NoError(t, ctfsffi.Append(path, map[string][]byte{"meta.dat": []byte("x")}))
	require.NoError(t, b.AttachTo(path))

	set, diag, err := wasmsnapshot.Load(path, false)
	require.NoError(t, err)
	require.Equal(t, "", diag)
	rec, ok := set.Nearest(snap.Point)
	require.True(t, ok)
	back, err := set.Snapshot(rec)
	require.NoError(t, err)
	return back
}

// TestRestoredSnapshotKeepsDroppedSegmentsDropped is the defect's own
// scenario: drop a passive data segment and a passive element segment,
// snapshot, restore into a fresh instance, then use each segment again. Both
// uses trapped in the original execution, so both must trap after the restore
// — with the same trap. The segments that were *not* dropped must still work,
// which is what shows the state is carried per segment rather than as one
// "something was dropped" flag.
func TestRestoredSnapshotKeepsDroppedSegmentsDropped(t *testing.T) {
	ctx := context.Background()
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
	defer func() { _ = rt.Close(ctx) }()

	live := instantiateSegmentDropModule(t, ctx, rt, "live")
	// Use each segment while it is live, so the test also shows the module
	// itself does what its header says.
	require.Equal(t, uint64(42), callOne(t, ctx, live, "read_data0"))
	callVoid(t, ctx, live, "init_elem0")
	require.Equal(t, uint64(42), callOne(t, ctx, live, "call_slot0"))

	callVoid(t, ctx, live, "drop_data0")
	callVoid(t, ctx, live, "drop_elem0")
	liveDataTrap := callTrap(t, ctx, live, "read_data0")
	require.True(t, errors.Is(liveDataTrap, wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess),
		"unexpected trap from the dropped data segment: %v", liveDataTrap)
	liveElemTrap := callTrap(t, ctx, live, "init_elem0")
	require.True(t, errors.Is(liveElemTrap, wasmruntime.ErrRuntimeInvalidTableAccess),
		"unexpected trap from the dropped element segment: %v", liveElemTrap)
	require.Equal(t, uint64(7), callOne(t, ctx, live, "read_data1"))

	snap, err := wasmsnapshot.Capture(live, 1)
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		snap func() *wasmsnapshot.Snapshot
	}{
		{"in memory", func() *wasmsnapshot.Snapshot { return snap }},
		{"through a container", func() *wasmsnapshot.Snapshot { return roundTripSnapshot(t, snap) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := instantiateSegmentDropModule(t, ctx, rt, "fresh-"+filepath.Base(t.Name()))
			require.NoError(t, tc.snap().Restore(fresh))

			dataTrap := callTrap(t, ctx, fresh, "read_data0")
			require.True(t, errors.Is(dataTrap, wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess),
				"the restored data segment 0 trapped differently: %v", dataTrap)
			elemTrap := callTrap(t, ctx, fresh, "init_elem0")
			require.True(t, errors.Is(elemTrap, wasmruntime.ErrRuntimeInvalidTableAccess),
				"the restored element segment 0 trapped differently: %v", elemTrap)

			// Undropped state is unaffected: segment 1 still initialises, and
			// the table slot `init_elem0` filled before the drop is restored.
			require.Equal(t, uint64(7), callOne(t, ctx, fresh, "read_data1"))
			require.Equal(t, uint64(42), callOne(t, ctx, fresh, "call_slot0"))
		})
	}
}

// TestRestoreRefusesToReviveADroppedSegment: a drop cannot be undone, so a
// snapshot in which a segment is live cannot be restored into a module that
// has already dropped it. Accepting it would leave a module that traps where
// the original execution did not; the refusal names the segment instead, and
// leaves the module's other segments as they were.
func TestRestoreRefusesToReviveADroppedSegment(t *testing.T) {
	ctx := context.Background()
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
	defer func() { _ = rt.Close(ctx) }()

	pristine := instantiateSegmentDropModule(t, ctx, rt, "pristine")
	snap, err := wasmsnapshot.Capture(pristine, 0)
	require.NoError(t, err)
	// Nothing was dropped in `pristine`, but the module's one element segment
	// is passive, so it too reads as live.
	require.Equal(t, []bool{false, false}, snap.DroppedData)
	require.Equal(t, []bool{false}, snap.DroppedElements)

	// The snapshot restored below drops data segment 1 and holds every other
	// segment live. A restore that dropped what the snapshot drops before it
	// found the segment it cannot revive would leave segment 1 dropped in the
	// module it refused; the pristine snapshot drops nothing, so it cannot tell
	// the two orders apart. The data case catches a restore that applies every
	// drop before checking any segment, and the element case one that applies
	// the data drops before it checks the element segments.
	dropsData1 := *snap
	dropsData1.DroppedData = []bool{false, true}

	// Control: restored into a fresh instance, the snapshot does drop segment 1,
	// so the module's segment 1 being live after a refusal means something.
	restored := instantiateSegmentDropModule(t, ctx, rt, "restored")
	require.NoError(t, dropsData1.Restore(restored))
	require.True(t, errors.Is(callTrap(t, ctx, restored, "read_data1"),
		wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess))

	for _, tc := range []struct{ drop, want string }{
		{"drop_data0", "data segment 0 is live in the snapshot but already dropped"},
		{"drop_elem0", "element segment 0 is live in the snapshot but already dropped"},
	} {
		t.Run(tc.drop, func(t *testing.T) {
			used := instantiateSegmentDropModule(t, ctx, rt, "used-"+tc.drop)
			callVoid(t, ctx, used, tc.drop)
			err := dropsData1.Restore(used)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
			// The refusal is decided before any segment is touched: segment 1,
			// which the snapshot drops, is still live in the module.
			require.Equal(t, uint64(7), callOne(t, ctx, used, "read_data1"))
		})
	}

	// A snapshot that disagrees with the module about how many segments there
	// are came from a different build.
	short := *snap
	short.DroppedData = short.DroppedData[:1]
	err = short.Restore(instantiateSegmentDropModule(t, ctx, rt, "other-build"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "1 data segment(s) but module \"other-build\" has 2")
}

// TestDropBitsCountOnlyPassiveSegments: the snapshot records one bit per
// passive segment, in module order, and nothing for active ones. In this
// variant each passive segment sits one module index after its position among
// the passive ones, so a restore that confused the two would drop the active
// segment in front of it and leave the dropped one live.
func TestDropBitsCountOnlyPassiveSegments(t *testing.T) {
	ctx := context.Background()
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
	defer func() { _ = rt.Close(ctx) }()

	live := instantiateSegmentDropVariant(t, ctx, rt, "live", true)
	callVoid(t, ctx, live, "drop_data0")
	callVoid(t, ctx, live, "drop_elem0")
	require.True(t, errors.Is(callTrap(t, ctx, live, "read_data0"),
		wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess))
	require.True(t, errors.Is(callTrap(t, ctx, live, "init_elem0"),
		wasmruntime.ErrRuntimeInvalidTableAccess))

	snap, err := wasmsnapshot.Capture(live, 1)
	require.NoError(t, err)
	// Three data and two element segments; two and one of them passive.
	require.Equal(t, []bool{true, false}, snap.DroppedData)
	require.Equal(t, []bool{true}, snap.DroppedElements)

	fresh := instantiateSegmentDropVariant(t, ctx, rt, "fresh", true)
	require.NoError(t, roundTripSnapshot(t, snap).Restore(fresh))
	dataTrap := callTrap(t, ctx, fresh, "read_data0")
	require.True(t, errors.Is(dataTrap, wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess),
		"the restored passive data segment trapped differently: %v", dataTrap)
	elemTrap := callTrap(t, ctx, fresh, "init_elem0")
	require.True(t, errors.Is(elemTrap, wasmruntime.ErrRuntimeInvalidTableAccess),
		"the restored passive element segment trapped differently: %v", elemTrap)
	require.Equal(t, uint64(7), callOne(t, ctx, fresh, "read_data1"))
	require.Equal(t, uint64(42), callOne(t, ctx, fresh, "call_slot0"))
}

// TestActiveSegmentsAreDroppedAtInstantiation: the WebAssembly spec drops an
// active segment as soon as instantiation has copied it — for an active data
// segment instantiation runs `memory.init` and then `data.drop`, and
// `table.init` then `elem.drop` for an active element segment — so from the
// first exported call on, `memory.init` / `table.init` on one traps for any
// non-zero length.
// https://webassembly.github.io/spec/core/exec/modules.html#instantiation
//
// The snapshot records drop bits for passive segments only, and that is
// enough only because of this rule: every instance of a module agrees that
// its active segments are gone. The restore half below is the scenario that
// breaks when a runtime keeps an active data segment live instead: the module
// drops the segment itself (`drop_data0`), a snapshot is taken at the
// quiescent point after that, and the next call (`read_data0`) traps in the
// linear execution. A fresh instance that still held the segment would copy
// its bytes and return from that call, so a replay resumed from the snapshot
// would diverge from the linear replay it stands in for.
func TestActiveSegmentsAreDroppedAtInstantiation(t *testing.T) {
	ctx := context.Background()
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
	defer func() { _ = rt.Close(ctx) }()

	// Instantiation wrote both segments' contents, and neither segment can be
	// initialised from again.
	requireAppliedThenDropped := func(t *testing.T, mod api.Module) {
		t.Helper()
		require.Equal(t, uint64(42), callOne(t, ctx, mod, "load100"),
			"the active data segment was not copied into memory")
		require.Equal(t, uint64(42), callOne(t, ctx, mod, "call_slot1"),
			"the active element segment was not copied into the table")
		dataTrap := callTrap(t, ctx, mod, "read_data0")
		require.True(t, errors.Is(dataTrap, wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess),
			"memory.init on the active data segment trapped differently: %v", dataTrap)
		elemTrap := callTrap(t, ctx, mod, "init_elem0")
		require.True(t, errors.Is(elemTrap, wasmruntime.ErrRuntimeInvalidTableAccess),
			"table.init on the active element segment trapped differently: %v", elemTrap)
	}

	t.Run("natively", func(t *testing.T) {
		requireAppliedThenDropped(t, instantiateBinary(t, ctx, rt, "native", activeSegmentModule()))
	})

	linear := instantiateBinary(t, ctx, rt, "linear", activeSegmentModule())
	callVoid(t, ctx, linear, "drop_data0")
	callVoid(t, ctx, linear, "drop_elem0")
	snap, err := wasmsnapshot.Capture(linear, 1)
	require.NoError(t, err)
	// The module has no passive segment, so the snapshot has no drop bit.
	require.Equal(t, 0, len(snap.DroppedData))
	require.Equal(t, 0, len(snap.DroppedElements))
	// The linear execution, from that quiescent point on.
	requireAppliedThenDropped(t, linear)

	for _, tc := range []struct {
		name string
		snap func() *wasmsnapshot.Snapshot
	}{
		{"after a restore in memory", func() *wasmsnapshot.Snapshot { return snap }},
		{"after a restore through a container", func() *wasmsnapshot.Snapshot { return roundTripSnapshot(t, snap) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := instantiateBinary(t, ctx, rt, "fresh-"+filepath.Base(t.Name()), activeSegmentModule())
			require.NoError(t, tc.snap().Restore(fresh))
			requireAppliedThenDropped(t, fresh)
		})
	}
}

// TestAPassiveExternrefSegmentIsLiveUntilDropped: the WebAssembly spec gives
// every passive element segment an element instance, whatever its reference
// type, so `table.init` copies from a passive `externref` segment until
// `elem.drop` drops it. Its drop bit must say what happened to it — clear in a
// snapshot taken before the module dropped it, set in one taken after — and
// each snapshot must restore into a fresh instance as the module was at its
// point. A runtime that never held such a segment traps on the first
// `table.init`, and its snapshots report the segment dropped although nothing
// dropped it.
// https://webassembly.github.io/spec/core/exec/modules.html#alloc-module
func TestAPassiveExternrefSegmentIsLiveUntilDropped(t *testing.T) {
	ctx := context.Background()
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
	defer func() { _ = rt.Close(ctx) }()

	live := instantiateBinary(t, ctx, rt, "live", externrefSegmentModule())
	before, err := wasmsnapshot.Capture(live, 0)
	require.NoError(t, err)
	require.Equal(t, []bool{false}, before.DroppedElements,
		"a passive externref segment nothing dropped was recorded as dropped")

	callVoid(t, ctx, live, "init_ext0")
	callVoid(t, ctx, live, "drop_ext0")
	require.True(t, errors.Is(callTrap(t, ctx, live, "init_ext0"), wasmruntime.ErrRuntimeInvalidTableAccess))
	after, err := wasmsnapshot.Capture(live, 1)
	require.NoError(t, err)
	require.Equal(t, []bool{true}, after.DroppedElements)

	fromBefore := instantiateBinary(t, ctx, rt, "from-before", externrefSegmentModule())
	require.NoError(t, roundTripSnapshot(t, before).Restore(fromBefore))
	callVoid(t, ctx, fromBefore, "init_ext0")

	fromAfter := instantiateBinary(t, ctx, rt, "from-after", externrefSegmentModule())
	require.NoError(t, roundTripSnapshot(t, after).Restore(fromAfter))
	trap := callTrap(t, ctx, fromAfter, "init_ext0")
	require.True(t, errors.Is(trap, wasmruntime.ErrRuntimeInvalidTableAccess),
		"the restored externref segment trapped differently: %v", trap)
}

// TestARestoreRefusedForItsSegmentsWritesNothing: Restore checks the segment
// drop state before it writes memory, globals or tables, so a snapshot refused
// for its segments leaves the module exactly as it was. That holds for this
// refusal only: a mismatch the memory, global or table checks find is reported
// after the parts before it were written (see Restore).
func TestARestoreRefusedForItsSegmentsWritesNothing(t *testing.T) {
	ctx := context.Background()
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
	defer func() { _ = rt.Close(ctx) }()

	// The snapshot's memory holds 7 at address 0, and its segments are live.
	donor := instantiateSegmentDropModule(t, ctx, rt, "donor")
	require.Equal(t, uint64(7), callOne(t, ctx, donor, "read_data1"))
	snap, err := wasmsnapshot.Capture(donor, 0)
	require.NoError(t, err)

	// The target has dropped a segment the snapshot holds live, so the
	// restore is refused — and its memory, still zero, must stay zero.
	target := instantiateSegmentDropModule(t, ctx, rt, "target")
	callVoid(t, ctx, target, "drop_data0")
	err = snap.Restore(target)
	require.Error(t, err)
	require.Contains(t, err.Error(), "data segment 0 is live in the snapshot")
	v, ok := target.Memory().ReadUint32Le(0)
	require.True(t, ok)
	require.Equal(t, uint32(0), v, "a refused restore wrote the snapshot's memory")
}
