package wasmsnapshot

import (
	"fmt"

	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/internal/wasm"
)

// GlobalValue is one global's value at a quiescent point.
//
// Snapshot spec §4 captures "all mutable globals"; immutable ones are captured
// too, because they cost 20 bytes each and their presence lets `Restore` check
// that the module it is restoring into is the module the snapshot came from.
type GlobalValue struct {
	// ValueType is the api.ValueType* constant.
	ValueType api.ValueType
	// Mutable mirrors the global's declared mutability.
	Mutable bool
	// Lo is the 64-bit value; Hi is used only by v128 globals.
	Lo, Hi uint64
}

// TableValue is one table's contents at a quiescent point.
//
// Elements are stored as **function indices**, not as the engine's own
// `Reference` values. A wazero reference is a `uintptr` into engine-owned
// memory, meaningful only inside the process that minted it; writing those
// into a snapshot would produce a file that appears portable and is not.
// Snapshots are taken only at quiescent points so that any engine can resume
// from one (see `Snapshot`), and the table encoding has to keep that promise
// too.
type TableValue struct {
	// RefType is wasm.RefTypeFuncref or wasm.RefTypeExternref.
	RefType byte
	// Elements holds one entry per table slot: a function index, or
	// NullElement for a null reference.
	Elements []int32
}

// NullElement marks an empty table slot.
const NullElement int32 = -1

// Snapshot is a module's entire state at a quiescent point: its linear
// memory, its globals, its tables and its segment drop state.
//
// Those four are everything a WebAssembly instance can change about itself.
// Function code never changes, and a data or element segment can change only
// by being dropped. Execution context is the one other kind of state, and a
// quiescent point falls between two exported calls, where no function is
// running and the WASM stack is empty. So a snapshot has no execution-context
// field. Leaving the interpreter's stack out is also what makes the format
// engine-independent, so any engine can resume from it. A snapshot taken
// inside a call would need that stack, which is why Capture may be called
// only at a quiescent point. Capture cannot tell one from the inside of a
// call, so keeping to that is its caller's job (see Capture).
//
// The segment drop state is `DroppedData` and `DroppedElements`. The bulk
// memory instructions `data.drop` and `elem.drop` change what a later
// `memory.init` or `table.init` does: on a dropped segment it traps for any
// non-zero length. Nothing in memory, globals or tables records a drop, so
// without these vectors a restored module would have every dropped segment
// live again, and a replay resumed from the snapshot would complete a
// `memory.init` that the original execution trapped on.
// https://webassembly.github.io/spec/core/exec/instructions.html#xref-syntax-instructions-syntax-instr-memory-mathsf-data-drop-x
type Snapshot struct {
	// Point is the ordinal of the quiescent point this captures.
	Point int
	// MemoryBytes is the linear memory's size. Snapshot spec §4 records it
	// separately so a consumer can pre-size its buffer before decoding.
	MemoryBytes uint64
	// Memory is the linear memory image, always a whole number of PageSize
	// pages. Nil when the module has no memory.
	Memory []byte
	// Globals are the module's globals in index order.
	Globals []GlobalValue
	// Tables are the module's tables in index order.
	Tables []TableValue
	// DroppedData has one entry per **passive** data segment, in module
	// order: true when the module instance no longer holds the segment, so
	// `memory.init` on it traps for any non-zero length.
	DroppedData []bool
	// DroppedElements has one entry per **passive** element segment, in
	// module order: true when the module instance no longer holds the
	// segment, so `table.init` on it traps for any non-zero length.
	//
	// Active and declarative segments are not listed, for either kind: the
	// WebAssembly spec drops them at instantiation, and so does the runtime
	// (`wasm.ModuleInstance.applyData` / `buildElementInstances`), so their
	// state is the same in every instance of the module and a snapshot has
	// nothing to say about it. A passive segment is listed whatever its
	// reference type: an `externref` one is held like a `funcref` one until
	// the module drops it.
	DroppedElements []bool
}

// moduleInstance narrows an api.Module to the wazero-internal type the
// snapshot needs. `api.Module` exposes memories and exported globals but
// neither the module's full global vector nor its tables, and a snapshot of
// only the *exported* state would silently omit the shadow-stack pointer and
// the indirect-call table that every non-trivial module depends on.
func moduleInstance(mod api.Module) (*wasm.ModuleInstance, error) {
	mi, ok := mod.(*wasm.ModuleInstance)
	if !ok {
		return nil, fmt.Errorf(
			"wasmsnapshot: module %q is a %T, not a wazero ModuleInstance; snapshots "+
				"need access to the module's globals and tables, which api.Module does "+
				"not expose", mod.Name(), mod)
	}
	return mi, nil
}

// Capture takes a snapshot of a module at a quiescent point.
//
// The caller is responsible for only calling it at one: nothing observable
// from here distinguishes "between exported calls" from "inside a host
// function called by the module", and a snapshot taken at the latter would
// omit the live WASM stack. `boundarylog.Replay`'s `AtQuiescentPoint` hook is
// the supported call site.
func Capture(mod api.Module, point int) (*Snapshot, error) {
	mi, err := moduleInstance(mod)
	if err != nil {
		return nil, err
	}
	s := &Snapshot{Point: point}

	if mem := mi.MemoryInstance; mem != nil {
		buf := mem.Buffer
		if len(buf)%PageSize != 0 {
			return nil, fmt.Errorf(
				"wasmsnapshot: module %q has a %d-byte linear memory, not a whole "+
					"number of %d-byte WASM pages", mod.Name(), len(buf), PageSize)
		}
		s.MemoryBytes = uint64(len(buf))
		s.Memory = append([]byte(nil), buf...)
	}

	if mi.Engine != nil && mi.Engine.OwnsGlobals() {
		// The interpreter returns false here, and it is the only engine this
		// recorder runs. Refusing rather than reading the (then stale)
		// GlobalInstance.Val fields keeps a wrong snapshot from being written
		// if the recorder is ever pointed at the compiler engine.
		return nil, fmt.Errorf(
			"wasmsnapshot: module %q runs on an engine that owns its globals; their "+
				"values are held inside the engine, not in the GlobalInstance, so this "+
				"snapshot would capture stale values", mod.Name())
	}
	for _, g := range mi.Globals {
		s.Globals = append(s.Globals, GlobalValue{
			ValueType: g.Type.ValType,
			Mutable:   g.Type.Mutable,
			Lo:        g.Val,
			Hi:        g.ValHi,
		})
	}

	for i, tbl := range mi.Tables {
		tv, err := captureTable(mi, i, tbl)
		if err != nil {
			return nil, err
		}
		s.Tables = append(s.Tables, tv)
	}

	if s.DroppedData, s.DroppedElements, err = captureSegmentDrops(mi); err != nil {
		return nil, err
	}
	return s, nil
}

// captureSegmentDrops reads which data and element segments the module has
// dropped.
//
// The engine does not hide this: wazero's `data.drop` / `elem.drop` set the
// segment's entry in `ModuleInstance.DataInstances` / `ElementInstances` to
// nil, in the interpreter (`operationKindDataDrop` / `operationKindElemDrop`)
// and the compiler alike, and instantiation never stores a nil for a segment
// that can still be initialised from — a zero-length passive segment is an
// empty, non-nil slice. So "the instance is nil" is exactly "the segment is
// gone", and no instruction tracking is needed.
func captureSegmentDrops(mi *wasm.ModuleInstance) (data, elems []bool, err error) {
	ps, err := passiveSegmentsOf(mi)
	if err != nil {
		return nil, nil, err
	}
	data = make([]bool, len(ps.data))
	for i, idx := range ps.data {
		data[i] = mi.DataInstances[idx] == nil
	}
	elems = make([]bool, len(ps.elems))
	for i, idx := range ps.elems {
		elems[i] = mi.ElementInstances[idx] == nil
	}
	return data, elems, nil
}

// passiveSegments lists the module indices of a module's passive data and
// element segments, in module order. Entry i of `Snapshot.DroppedData` is the
// data segment at index data[i], and likewise for elements.
type passiveSegments struct {
	data, elems []int
}

// passiveSegmentsOf reads which segments are passive from the module's
// decoded source. The instance alone cannot say: wazero stores a nil instance
// for an active data or element segment, and for a declarative element
// segment, exactly as it does for a dropped one.
func passiveSegmentsOf(mi *wasm.ModuleInstance) (passiveSegments, error) {
	var ps passiveSegments
	if mi.Source == nil {
		if len(mi.DataInstances) != 0 || len(mi.ElementInstances) != 0 {
			return ps, fmt.Errorf(
				"wasmsnapshot: module %q has %d data and %d element segment(s) but no "+
					"decoded source to say which are passive", mi.Name(),
				len(mi.DataInstances), len(mi.ElementInstances))
		}
		return ps, nil
	}
	if len(mi.Source.DataSection) != len(mi.DataInstances) ||
		len(mi.Source.ElementSection) != len(mi.ElementInstances) {
		// Instantiation sizes both instance vectors from these sections, so
		// a disagreement means the instance is not what this package assumes.
		return ps, fmt.Errorf(
			"wasmsnapshot: module %q declares %d data and %d element segment(s) but "+
				"its instance holds %d and %d", mi.Name(),
			len(mi.Source.DataSection), len(mi.Source.ElementSection),
			len(mi.DataInstances), len(mi.ElementInstances))
	}
	for i := range mi.Source.DataSection {
		if mi.Source.DataSection[i].IsPassive() {
			ps.data = append(ps.data, i)
		}
	}
	for i := range mi.Source.ElementSection {
		if mi.Source.ElementSection[i].Mode == wasm.ElementModePassive {
			ps.elems = append(ps.elems, i)
		}
	}
	return ps, nil
}

// captureTable converts a table's engine references back into function
// indices. See TableValue for why the raw references are not stored.
func captureTable(mi *wasm.ModuleInstance, idx int, tbl *wasm.TableInstance) (TableValue, error) {
	tv := TableValue{RefType: tbl.Type, Elements: make([]int32, len(tbl.References))}
	if tbl.Type == wasm.RefTypeExternref {
		// Snapshot spec §11 puts `externref` out of scope: "a reference has no
		// meaning outside the host that minted it, so neither the boundary
		// recording nor a snapshot can carry one faithfully".
		for _, ref := range tbl.References {
			if ref != 0 {
				return tv, fmt.Errorf(
					"wasmsnapshot: table %d holds a non-null externref; external "+
						"references cannot be snapshotted (snapshot spec §11)", idx)
			}
		}
		for i := range tv.Elements {
			tv.Elements[i] = NullElement
		}
		return tv, nil
	}

	// Invert the engine's function-index → Reference map. The module's own
	// function count bounds the search; a reference outside it belongs to
	// another instance and cannot be named portably.
	byRef := map[wasm.Reference]int32{}
	if mi.Source != nil && mi.Engine != nil {
		total := mi.Source.ImportFunctionCount + uint32(len(mi.Source.FunctionSection))
		for fi := uint32(0); fi < total; fi++ {
			byRef[mi.Engine.FunctionInstanceReference(fi)] = int32(fi)
		}
	}
	for i, ref := range tbl.References {
		if ref == 0 {
			tv.Elements[i] = NullElement
			continue
		}
		fi, ok := byRef[ref]
		if !ok {
			return tv, fmt.Errorf(
				"wasmsnapshot: table %d slot %d holds a function reference that does "+
					"not belong to this module; a cross-module reference has no portable "+
					"name and cannot be snapshotted", idx, i)
		}
		tv.Elements[i] = fi
	}
	return tv, nil
}

// Restore writes a snapshot back into a freshly instantiated module, making it
// resume-ready at the captured quiescent point.
//
// The module must be the same module the snapshot came from — the shape checks
// below (memory size, global count and types, table count and length, data
// and element segment counts) exist to
// turn "snapshot from a different build" into an immediate, named failure
// rather than a replay that diverges later for no visible reason.
func (s *Snapshot) Restore(mod api.Module) error {
	mi, err := moduleInstance(mod)
	if err != nil {
		return err
	}
	// The segment checks run before anything is written, so a snapshot whose
	// segment drop state does not fit this module is refused with the module
	// as it was. The memory, global and table checks below run as each part is
	// written, so a mismatch there can leave the module partly restored, and
	// the caller has to discard it (the boundary replay's Resume hook aborts
	// the replay on any error). The drops themselves are applied last.
	drops, err := s.planSegmentDrops(mi)
	if err != nil {
		return err
	}

	if s.Memory != nil {
		mem := mi.MemoryInstance
		if mem == nil {
			return fmt.Errorf(
				"wasmsnapshot: the snapshot carries %d bytes of linear memory but "+
					"module %q has none", len(s.Memory), mod.Name())
		}
		if uint64(len(mem.Buffer)) > s.MemoryBytes {
			return fmt.Errorf(
				"wasmsnapshot: module %q was instantiated with %d bytes of memory but "+
					"the snapshot records %d; restoring would leave the tail of the "+
					"memory holding content from no defined point in the execution",
				mod.Name(), len(mem.Buffer), s.MemoryBytes)
		}
		// A snapshot taken after `memory.grow` is larger than a fresh
		// instantiation. Grow the instance to match before writing.
		if uint64(len(mem.Buffer)) < s.MemoryBytes {
			need := uint32((s.MemoryBytes - uint64(len(mem.Buffer))) / PageSize)
			if _, ok := mem.Grow(need); !ok {
				return fmt.Errorf(
					"wasmsnapshot: module %q's memory cannot grow to the snapshot's %d "+
						"bytes (currently %d, max %d)",
					mod.Name(), s.MemoryBytes, len(mem.Buffer), mem.Max)
			}
		}
		copy(mem.Buffer, s.Memory)
	} else if mi.MemoryInstance != nil && len(mi.MemoryInstance.Buffer) != 0 {
		return fmt.Errorf(
			"wasmsnapshot: module %q has a linear memory but the snapshot carries none",
			mod.Name())
	}

	if mi.Engine != nil && mi.Engine.OwnsGlobals() {
		return fmt.Errorf(
			"wasmsnapshot: module %q runs on an engine that owns its globals; writing "+
				"GlobalInstance.Val would not reach the engine's copy", mod.Name())
	}
	if len(s.Globals) != len(mi.Globals) {
		return fmt.Errorf(
			"wasmsnapshot: the snapshot has %d global(s) but module %q has %d; the "+
				"snapshot was taken from a different build",
			len(s.Globals), mod.Name(), len(mi.Globals))
	}
	for i, g := range s.Globals {
		inst := mi.Globals[i]
		if inst.Type.ValType != g.ValueType {
			return fmt.Errorf(
				"wasmsnapshot: global %d is type %#x in module %q but %#x in the "+
					"snapshot; the snapshot was taken from a different build",
				i, inst.Type.ValType, mod.Name(), g.ValueType)
		}
		inst.Val, inst.ValHi = g.Lo, g.Hi
	}

	if len(s.Tables) != len(mi.Tables) {
		return fmt.Errorf(
			"wasmsnapshot: the snapshot has %d table(s) but module %q has %d",
			len(s.Tables), mod.Name(), len(mi.Tables))
	}
	for i, tv := range s.Tables {
		tbl := mi.Tables[i]
		if len(tv.Elements) != len(tbl.References) {
			return fmt.Errorf(
				"wasmsnapshot: table %d has %d slot(s) in the snapshot but %d in "+
					"module %q", i, len(tv.Elements), len(tbl.References), mod.Name())
		}
		for j, fi := range tv.Elements {
			if fi == NullElement {
				tbl.References[j] = 0
				continue
			}
			tbl.References[j] = mi.Engine.FunctionInstanceReference(uint32(fi))
		}
	}
	drops.apply(mi)
	return nil
}

// planSegmentDrops works out which segments Restore must drop, and refuses a
// snapshot that does not fit the module. It writes nothing.
//
// A drop cannot be undone, so the reverse case — a segment live in the
// snapshot but already gone from the module — is refused rather than ignored:
// it means the module was not freshly instantiated, or came from a different
// build, and either way the restored module would trap where the original did
// not.
func (s *Snapshot) planSegmentDrops(mi *wasm.ModuleInstance) (passiveSegments, error) {
	ps, err := passiveSegmentsOf(mi)
	if err != nil {
		return ps, err
	}
	if len(s.DroppedData) != len(ps.data) {
		return ps, fmt.Errorf(
			"wasmsnapshot: the snapshot has %d data segment(s) but module %q has %d "+
				"(counting passive segments, the only ones a snapshot records); the "+
				"snapshot was taken from a different build",
			len(s.DroppedData), mi.Name(), len(ps.data))
	}
	if len(s.DroppedElements) != len(ps.elems) {
		return ps, fmt.Errorf(
			"wasmsnapshot: the snapshot has %d element segment(s) but module %q has %d "+
				"(counting passive segments, the only ones a snapshot records); the "+
				"snapshot was taken from a different build",
			len(s.DroppedElements), mi.Name(), len(ps.elems))
	}
	var drops passiveSegments
	for i, dropped := range s.DroppedData {
		idx := ps.data[i]
		switch {
		case dropped:
			drops.data = append(drops.data, idx)
		case mi.DataInstances[idx] == nil:
			return ps, fmt.Errorf(
				"wasmsnapshot: data segment %d is live in the snapshot but already "+
					"dropped in module %q; a dropped segment cannot be restored, so the "+
					"module must be freshly instantiated from the same build", idx, mi.Name())
		}
	}
	for i, dropped := range s.DroppedElements {
		idx := ps.elems[i]
		switch {
		case dropped:
			drops.elems = append(drops.elems, idx)
		case mi.ElementInstances[idx] == nil:
			return ps, fmt.Errorf(
				"wasmsnapshot: element segment %d is live in the snapshot but already "+
					"dropped in module %q; a dropped segment cannot be restored, so the "+
					"module must be freshly instantiated from the same build", idx, mi.Name())
		}
	}
	return drops, nil
}

// apply drops the planned segments, exactly as `data.drop` / `elem.drop` do.
func (p passiveSegments) apply(mi *wasm.ModuleInstance) {
	for _, idx := range p.data {
		mi.DataInstances[idx] = nil
	}
	for _, idx := range p.elems {
		mi.ElementInstances[idx] = nil
	}
}
