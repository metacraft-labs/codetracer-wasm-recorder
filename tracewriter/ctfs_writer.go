//go:build cgo

// CtfsTraceWriter is the CTFS-only on-disk writer for the wazero CodeTracer
// fork.  It buffers every recording call in-memory during execution and on
// ProduceTrace replays the buffered events through the C FFI exposed by
// `codetracer-trace-format-nim`'s `codetracer_trace_writer_ffi.nim`.
//
// The Nim FFI maps `format = FFI_TRACE_FORMAT_BINARY` (numeric 2) onto its
// multi-stream CTFS writer (CtfsWriter / MultiStreamTraceWriter), which
// produces a single `<program>.ct` container in the output directory.  This
// is the only on-disk layout produced by the wazero recorder — there is no
// JSON/legacy fallback.
//
// The buffer-then-replay design (vs. streaming directly into the FFI) keeps
// the writer construction independent of `--out-dir`: cmd/wazero builds a
// CtfsTraceWriter at runtime startup but the trace directory is only known
// when ProduceTrace is invoked.  The buffer also keeps the registration
// surface synchronous and free of FFI-side state during recording — only
// ProduceTrace touches cgo.

package tracewriter

/*
#cgo LDFLAGS: -lcodetracer_trace_writer -lzstd -lm -lpthread
// Add the package source directory to the include search path so the
// wasm-recorder-local `codetracer_trace_writer_columns.h` (which carries
// the column-aware step prototypes — FU-Column-Aware-Nav-Wasm) resolves
// without depending on `codetracer-trace-format-nim` having a
// regenerated upstream header.  See `codetracer_trace_writer_columns.h`
// for the rationale.
#cgo CFLAGS: -I${SRCDIR}
#include "codetracer_trace_writer.h"
#include "codetracer_trace_writer_columns.h"
#include <stdlib.h>

*/
import "C"

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"github.com/tetratelabs/wazero/internal/tracetypes"
)

// initOnce guards the one-shot Nim runtime initialisation
// (`codetracer_trace_writer_init`).  The Nim runtime is initialised in arc
// mode and is safe to call exactly once per process.
var initOnce sync.Once

func initFFI() {
	initOnce.Do(func() {
		C.codetracer_trace_writer_init()
	})
}

// --- Internal event buffer types ---

type ctfsEventKind int

const (
	ctfsEventStep ctfsEventKind = iota
	ctfsEventCall
	ctfsEventReturn
	ctfsEventVariable
	ctfsEventFullValue
	ctfsEventRecordEvent
	ctfsEventFunction
	ctfsEventPath
	ctfsEventVariableName
	ctfsEventType
	// ctfsEventEnableColumnAwareSteps switches the writer into
	// column-aware mode at replay time.  Recorded once, ahead of any
	// column-bearing step events, by `EnableColumnAwareSteps`.
	ctfsEventEnableColumnAwareSteps
	// ctfsEventPathWithLineLengths registers a source path together with
	// its per-line byte counts so the column-aware reader can decode
	// `DeltaColumn` events back into (line, column) pairs.  See
	// `trace_writer_register_path_with_line_lengths` in
	// `codetracer_trace_writer.h` for the wire contract.
	ctfsEventPathWithLineLengths
	// ctfsEventEnableColumnBreakpointsSupport opts the writer into
	// advertising support for per-column breakpoints (meta.dat bit 6,
	// FLAG_SUPPORTS_COLUMN_BREAKPOINTS).  See M-capability-flags in
	// `codetracer-trace-format-spec/internal-files.md` §"Column-Aware
	// Capability Flags".  The opt-in implicitly enables column-aware
	// step encoding because capability bits without wire-format column
	// data is undefined behaviour per spec.
	ctfsEventEnableColumnBreakpointsSupport
	// ctfsEventEnableColumnMotionsSupport opts the writer into
	// advertising support for per-column step motions (meta.dat bit 7,
	// FLAG_SUPPORTS_COLUMN_MOTIONS).  Like the breakpoint capability
	// opt-in, this implicitly enables column-aware step encoding.
	ctfsEventEnableColumnMotionsSupport
)

type ctfsBufferedEvent struct {
	kind ctfsEventKind

	// Step fields
	pathId tracetypes.PathId
	line   tracetypes.Line
	// column is the 1-based source column for column-aware steps.  A
	// negative value (`-1`) marks "no column"; the replay code skips the
	// follow-up DeltaColumn nudge in that case.  Mirrors the
	// `Option<Line>` argument of NimTraceWriter::register_step_with_column.
	column tracetypes.Line

	// Call fields
	functionId tracetypes.FunctionId
	args       []tracetypes.FullValueRecord

	// Return fields
	returnValue tracetypes.ValueRecord

	// Variable fields
	variableId tracetypes.VariableId
	value      tracetypes.ValueRecord
	varName    string

	// RecordEvent fields
	recordEventKind tracetypes.RecordEventKind
	metadata        string
	content         string

	// Function fields
	funcName string
	funcPath tracetypes.PathId
	funcLine tracetypes.Line

	// Path fields
	path string

	// lineLengths carries the per-line byte counts attached to a
	// ctfsEventPathWithLineLengths registration.  Indexed by 0-based
	// line number; an empty slice degrades to "no per-line data"
	// (column resolution falls back to surfacing `None` at read time).
	lineLengths []uint32

	// Type fields
	typeName   string
	typeRecord tracetypes.TypeRecord
}

// CtfsTraceWriter implements TraceRecorder by buffering events during
// recording and replaying them through the codetracer-trace-format-nim FFI
// on ProduceTrace, which writes a `.ct` (CTFS) container.
type CtfsTraceWriter struct {
	events            []ctfsBufferedEvent
	functions         map[string]tracetypes.FunctionId
	paths             map[string]tracetypes.PathId
	pathsByIndex      []string // ordered list of paths for serialization
	variables         map[string]tracetypes.VariableId
	variableNames     map[tracetypes.VariableId]string // reverse lookup
	types             map[string]tracetypes.TypeId
	typeNames         map[tracetypes.TypeId]string // reverse lookup
	currentCallsCount int
	// columnAware tracks whether `EnableColumnAwareSteps` has been
	// called.  Mirrors the local flag NimTraceWriter keeps so the
	// recorder can skip the `register_delta_column` nudge on writers
	// that are still in legacy line-only mode — the Nim side sets a
	// thread-local error string when `register_delta_column` is called
	// on a non-column-aware writer, which would leak into unrelated
	// `last_error()` queries.
	columnAware bool
	// internedFuncIds maps this writer's own FunctionId — assigned by
	// `RegisterFunctionWithNewId` as a bare counter while events are being
	// buffered — to the id the Nim writer interned the function under during
	// replay.  The two are NOT the same space: `trace_writer_start` interns
	// `<toplevel>` as the call tree's root before any of these are replayed,
	// so every id here is one higher on the Nim side.  Passing the local id to
	// `register_call` attributed each call to the function next door.
	//
	// Indexed by local id, which is the order the `ctfsEventFunction` events
	// were buffered in and therefore the order they are replayed in.
	internedFuncIds []uint64

	// pathsWithLineLengths tracks which paths the recorder has already
	// registered through `RegisterPathWithLineLengths` so duplicate
	// calls do not produce duplicate paths.dat entries.  The actual
	// per-line buffer is held on the buffered event itself.
	pathsWithLineLengths map[string]struct{}

	// refusedEvent is the first special event whose kind the trace format
	// does not assign.  ProduceTrace reports it instead of writing a
	// container, since the event cannot be stored under any other kind.
	refusedEvent error
}

// NewCtfsTraceWriter creates a fresh CtfsTraceWriter.  The returned writer
// must be paired with a call to ProduceTrace at end-of-run to actually flush
// the buffered events into a `.ct` container.
func NewCtfsTraceWriter() *CtfsTraceWriter {
	initFFI()
	return &CtfsTraceWriter{
		events:               make([]ctfsBufferedEvent, 0),
		functions:            make(map[string]tracetypes.FunctionId),
		paths:                make(map[string]tracetypes.PathId),
		pathsByIndex:         make([]string, 0),
		variables:            make(map[string]tracetypes.VariableId),
		variableNames:        make(map[tracetypes.VariableId]string),
		types:                make(map[string]tracetypes.TypeId),
		typeNames:            make(map[tracetypes.TypeId]string),
		pathsWithLineLengths: make(map[string]struct{}),
	}
}

// --- TraceRecorder interface ---

func (w *CtfsTraceWriter) RegisterStep(path string, line tracetypes.Line) {
	pathId := w.EnsurePathId(path)
	w.RegisterStepWithPathId(pathId, line)
}

func (w *CtfsTraceWriter) RegisterStepWithPathId(pathId tracetypes.PathId, line tracetypes.Line) {
	w.events = append(w.events, ctfsBufferedEvent{
		kind:   ctfsEventStep,
		pathId: pathId,
		line:   line,
		// -1 is the in-buffer sentinel for "no column"; matches the
		// Option<Line>::None branch of NimTraceWriter::register_step_with_column.
		column: -1,
	})
}

// RegisterStepWithColumn records a column-aware step event.  The column
// is taken as 1-based; pass `nil` for column-less back-compat steps.
//
// The actual `DeltaColumn` nudge is layered onto the wire by `replayEvent`
// at trace-flush time so the buffered event sequence stays serialisable
// and order-independent of `EnableColumnAwareSteps`.  See
// `codetracer-trace-format-spec/trace-events.md` §"Column Encoding" for
// the wire contract.
func (w *CtfsTraceWriter) RegisterStepWithColumn(path string, line tracetypes.Line, column *tracetypes.Line) {
	pathId := w.EnsurePathId(path)
	colVal := tracetypes.Line(-1)
	if column != nil {
		colVal = *column
	}
	w.events = append(w.events, ctfsBufferedEvent{
		kind:   ctfsEventStep,
		pathId: pathId,
		line:   line,
		column: colVal,
	})
}

// EnableColumnAwareSteps records a column-aware-mode opt-in event that
// the replay path translates into a `trace_writer_enable_column_aware_steps`
// FFI call before any step is replayed.  Calling it more than once is
// harmless — only the first event flips the latched flag on the Nim side.
func (w *CtfsTraceWriter) EnableColumnAwareSteps() {
	if w.columnAware {
		return
	}
	w.columnAware = true
	w.events = append(w.events, ctfsBufferedEvent{
		kind: ctfsEventEnableColumnAwareSteps,
	})
}

// EnableColumnBreakpointsSupport records a capability opt-in event
// (M-capability-flags) that the replay path translates into a
// `trace_writer_enable_column_breakpoints_support` FFI call.  Flips
// `meta.dat` bit 6 (`FLAG_SUPPORTS_COLUMN_BREAKPOINTS`) so the GUI
// knows it may expose its per-column breakpoint affordance for this
// trace.  The Nim FFI implicitly enables column-aware step encoding,
// so we also flip our local `columnAware` latch to match.
//
// Spec: `codetracer-trace-format-spec/internal-files.md` §"Column-Aware
// Capability Flags".
func (w *CtfsTraceWriter) EnableColumnBreakpointsSupport() {
	// The capability bit presupposes wire-format column data; keep
	// our local latch consistent with what the Nim writer does
	// internally so RegisterStepWithColumn's `columnAware` guard
	// fires correctly even when the recorder forgot to call
	// EnableColumnAwareSteps explicitly.
	w.columnAware = true
	w.events = append(w.events, ctfsBufferedEvent{
		kind: ctfsEventEnableColumnBreakpointsSupport,
	})
}

// EnableColumnMotionsSupport records a capability opt-in event
// (M-capability-flags) that the replay path translates into a
// `trace_writer_enable_column_motions_support` FFI call.  Flips
// `meta.dat` bit 7 (`FLAG_SUPPORTS_COLUMN_MOTIONS`) so the GUI may
// expose per-column step-over / step-in / step-out.  Implicitly
// enables column-aware step encoding via the same mechanism as
// `EnableColumnBreakpointsSupport`.
func (w *CtfsTraceWriter) EnableColumnMotionsSupport() {
	w.columnAware = true
	w.events = append(w.events, ctfsBufferedEvent{
		kind: ctfsEventEnableColumnMotionsSupport,
	})
}

// isWriterModeEvent reports whether a buffered event sets a writer-wide MODE
// rather than recording something that happened.  These must be replayed before
// any path or step, because they change how the records that follow are
// written.
func isWriterModeEvent(kind ctfsEventKind) bool {
	switch kind {
	case ctfsEventEnableColumnAwareSteps,
		ctfsEventEnableColumnBreakpointsSupport,
		ctfsEventEnableColumnMotionsSupport:
		return true
	default:
		return false
	}
}

// RegisterPathWithLineLengths records a paths.dat Layout A registration
// (path + per-line byte counts) that the replay path forwards through
// `trace_writer_register_path_with_line_lengths`.  Duplicate calls for the
// same path are dropped to keep the paths.dat layer single-source-of-truth.
// Non-column-aware writers silently fall back to the legacy paths.dat
// record format — the per-line buffer is ignored on the Nim side.
func (w *CtfsTraceWriter) RegisterPathWithLineLengths(path string, lineLengths []uint32) {
	if _, seen := w.pathsWithLineLengths[path]; seen {
		return
	}
	w.pathsWithLineLengths[path] = struct{}{}
	// Also intern the path through the regular pathId machinery so
	// follow-up step events resolve to the same paths.dat entry.
	_ = w.EnsurePathId(path)
	// Take a defensive copy — the caller may reuse the slice.
	copyLens := make([]uint32, len(lineLengths))
	copy(copyLens, lineLengths)
	w.events = append(w.events, ctfsBufferedEvent{
		kind:        ctfsEventPathWithLineLengths,
		path:        path,
		lineLengths: copyLens,
	})
}

func (w *CtfsTraceWriter) RegisterCall(name string, definitionPath string, definitionLine tracetypes.Line, args []tracetypes.FullValueRecord) {
	definitionPathId := w.EnsurePathId(definitionPath)
	w.RegisterCallWithPathId(name, definitionPathId, definitionLine, args)
}

func (w *CtfsTraceWriter) RegisterCallWithPathId(name string, pathId tracetypes.PathId, line tracetypes.Line, args []tracetypes.FullValueRecord) {
	functionId := w.EnsureFunctionId(name, pathId, line)
	w.events = append(w.events, ctfsBufferedEvent{
		kind:       ctfsEventCall,
		functionId: functionId,
		args:       args,
	})
	w.currentCallsCount++
}

func (w *CtfsTraceWriter) RegisterReturn(value tracetypes.ValueRecord) {
	w.events = append(w.events, ctfsBufferedEvent{
		kind:        ctfsEventReturn,
		returnValue: value,
	})
}

func (w *CtfsTraceWriter) RegisterVariable(name string, value tracetypes.ValueRecord) {
	variableId := w.EnsureVariableId(name)
	w.RegisterFullValue(variableId, value)
}

func (w *CtfsTraceWriter) RegisterRecordEvent(kind tracetypes.RecordEventKind, metadata string, content string) {
	if !kind.Valid() {
		if w.refusedEvent == nil {
			w.refusedEvent = fmt.Errorf(
				"special event kind %d is not an assigned EventLogKind "+
					"(the trace format assigns 0-%d); the event is refused",
				int(kind), len(tracetypes.AllRecordEventKinds)-1)
		}
		return
	}
	w.events = append(w.events, ctfsBufferedEvent{
		kind:            ctfsEventRecordEvent,
		recordEventKind: kind,
		metadata:        metadata,
		content:         content,
	})
}

func (w *CtfsTraceWriter) EnsureFunctionId(name string, pathId tracetypes.PathId, line tracetypes.Line) tracetypes.FunctionId {
	if id, ok := w.functions[name]; ok {
		return id
	}
	return w.RegisterFunctionWithNewId(name, pathId, line)
}

func (w *CtfsTraceWriter) RegisterFunctionWithNewId(name string, pathId tracetypes.PathId, line tracetypes.Line) tracetypes.FunctionId {
	id := tracetypes.FunctionId(len(w.functions))
	w.functions[name] = id
	w.events = append(w.events, ctfsBufferedEvent{
		kind:     ctfsEventFunction,
		funcName: name,
		funcPath: pathId,
		funcLine: line,
	})
	return id
}

func (w *CtfsTraceWriter) EnsureVariableId(name string) tracetypes.VariableId {
	if id, ok := w.variables[name]; ok {
		return id
	}
	return w.RegisterVariableNameWithNewId(name)
}

func (w *CtfsTraceWriter) RegisterVariableNameWithNewId(name string) tracetypes.VariableId {
	id := tracetypes.VariableId(len(w.variables))
	w.variables[name] = id
	w.variableNames[id] = name
	w.events = append(w.events, ctfsBufferedEvent{
		kind:    ctfsEventVariableName,
		varName: name,
	})
	return id
}

func (w *CtfsTraceWriter) EnsurePathId(path string) tracetypes.PathId {
	if id, ok := w.paths[path]; ok {
		return id
	}
	return w.RegisterPathWithNewId(path)
}

func (w *CtfsTraceWriter) RegisterPathWithNewId(path string) tracetypes.PathId {
	id := tracetypes.PathId(len(w.paths))
	w.paths[path] = id
	w.pathsByIndex = append(w.pathsByIndex, path)
	w.events = append(w.events, ctfsBufferedEvent{
		kind: ctfsEventPath,
		path: path,
	})
	return id
}

func (w *CtfsTraceWriter) EnsureTypeId(name string, typeRecord tracetypes.TypeRecord) tracetypes.TypeId {
	if id, ok := w.types[name]; ok {
		return id
	}
	return w.RegisterTypeWithNewId(name, typeRecord)
}

// typeNameOrDefault resolves the registered language-level name for the given
// typeId.  TypeId(0) is reserved as "unspecified" by the value-record
// constructors (e.g. NilValue() always carries TypeId(0)), so callers should
// pass an appropriate fallback for that case — typically the wasm-stack
// synonym such as "i64" / "f64" / "string" that the upstream FFI used as a
// hard-coded default before the reverse lookup landed.
func (w *CtfsTraceWriter) typeNameOrDefault(typeId tracetypes.TypeId, fallback string) string {
	if name, ok := w.typeNames[typeId]; ok && name != "" {
		return name
	}
	return fallback
}

func (w *CtfsTraceWriter) RegisterTypeWithNewId(name string, typeRecord tracetypes.TypeRecord) tracetypes.TypeId {
	id := tracetypes.TypeId(len(w.types))
	w.types[name] = id
	w.typeNames[id] = name
	w.events = append(w.events, ctfsBufferedEvent{
		kind:       ctfsEventType,
		typeName:   name,
		typeRecord: typeRecord,
	})
	return id
}

func (w *CtfsTraceWriter) RegisterFullValue(variableId tracetypes.VariableId, value tracetypes.ValueRecord) {
	w.events = append(w.events, ctfsBufferedEvent{
		kind:       ctfsEventFullValue,
		variableId: variableId,
		value:      value,
	})
}

func (w *CtfsTraceWriter) CurrentCallsCount() int {
	return w.currentCallsCount
}

func (w *CtfsTraceWriter) Arg(name string, value tracetypes.ValueRecord) tracetypes.FullValueRecord {
	variableId := w.EnsureVariableId(name)
	return tracetypes.FullValueRecord{VariableId: variableId, Value: value}
}

// ProduceTrace replays the buffered events through the Nim FFI.  Output is a
// single `.ct` (CTFS) container under traceDir.  The on-disk filename
// derives from the program path's basename (Nim FFI behaviour: see
// trace_writer_begin_events in codetracer_trace_writer_ffi.nim).
func (w *CtfsTraceWriter) ProduceTrace(traceDir string, programName string, workdir string) error {
	if w.refusedEvent != nil {
		return w.refusedEvent
	}

	// The Nim FFI's trace_writer_close opens the `.ct` file with fmWrite,
	// which fails if the parent directory does not exist.  Match the
	// behaviour callers expect from `--out-dir=<new path>` by creating the
	// trace directory up front.
	if err := os.MkdirAll(traceDir, 0o755); err != nil {
		return fmt.Errorf("creating trace dir %q: %w", traceDir, err)
	}

	cProgram := C.CString(programName)
	defer C.free(unsafe.Pointer(cProgram))

	// FFI_TRACE_FORMAT_BINARY (= 2) selects the multi-stream CTFS writer in
	// the Nim FFI.  See codetracer_trace_writer_ffi.nim — `useMultiStream`
	// branch.  The Nim FFI emits `<program-basename>.ct` under the same
	// directory as the events path passed to `trace_writer_begin_events`.
	handle := C.trace_writer_new(cProgram, C.int(C.FFI_TRACE_FORMAT_BINARY))
	if handle == nil {
		return fmt.Errorf("trace_writer_new failed: %s",
			C.GoString(C.trace_writer_last_error()))
	}
	defer C.trace_writer_free(handle)

	// Set workdir before opening the events stream so the value lands in
	// the CTFS metadata block written on close.
	cWorkdir := C.CString(workdir)
	C.trace_writer_set_workdir(handle, cWorkdir)
	C.free(unsafe.Pointer(cWorkdir))

	// Events.  In the Nim FFI, begin_events is the point where the
	// .ct file is opened — the path's *directory* is used; the Nim writer
	// derives the filename from the program basename.  We pass a synthetic
	// "events.bin" path so the directory routing works without imposing a
	// trace.json/trace_metadata.json convention on the caller.  The legacy
	// metadata/paths begin/finish stubs were no-ops on the Nim side and
	// were retired with the v3 CTFS rollout.
	eventsPath := filepath.Join(traceDir, "events.bin")
	cEventsPath := C.CString(eventsPath)
	if rc := C.trace_writer_begin_events(handle, cEventsPath); rc != 0 {
		C.free(unsafe.Pointer(cEventsPath))
		return fmt.Errorf("trace_writer_begin_events failed: %s",
			C.GoString(C.trace_writer_last_error()))
	}

	// Register every source path BEFORE `start`, then `start`, then
	// everything else.
	//
	// The ordering is the spec's: "`start(path, line)` is the first writer
	// call a recorder makes AFTER ITS PATHS ARE REGISTERED"
	// (`trace-events.md` §"Recorder Integration — Starting a Recording").
	// `start` interns the path it is given, and in a column-aware trace a
	// path interned without its per-line lengths gets the bare `paths.dat`
	// record rather than Layout A. The later registration then finds the path
	// already interned and does nothing, leaving a bare record in a table the
	// reader decodes as Layout A — which reads the path's own bytes as line
	// lengths and fails on the first negative one.
	//
	// And AFTER begin_events, which is what makes the writer ready:
	// `trace_writer_start` returns immediately on a writer that is not, and
	// returns void, so calling it before did nothing and said nothing. The
	// trace then had no entry step and no `<toplevel>` frame at all.
	// The mode opt-ins come before the paths, because they decide how a path
	// record is written: a column-aware trace uses the self-describing Layout A
	// form, and a path interned before the flag is latched gets the bare record
	// instead — leaving a bare record in a table the reader decodes as Layout A.
	for _, event := range w.events {
		if isWriterModeEvent(event.kind) {
			w.replayEvent(handle, event)
		}
	}
	for _, event := range w.events {
		if event.kind == ctfsEventPath || event.kind == ctfsEventPathWithLineLengths {
			w.replayEvent(handle, event)
		}
	}

	// Seed the start record with the first observed step (path + line).
	if firstPath, firstLine := w.findFirstStep(); firstPath != "" {
		cPath := C.CString(firstPath)
		C.trace_writer_start(handle, cPath, C.int64_t(firstLine))
		C.free(unsafe.Pointer(cPath))
	}

	// Replay the remaining buffered events through the FFI.
	for _, event := range w.events {
		if isWriterModeEvent(event.kind) ||
			event.kind == ctfsEventPath ||
			event.kind == ctfsEventPathWithLineLengths {
			continue
		}
		w.replayEvent(handle, event)
	}

	if rc := C.trace_writer_finish_events(handle); rc != 0 {
		C.free(unsafe.Pointer(cEventsPath))
		return fmt.Errorf("trace_writer_finish_events failed: %s",
			C.GoString(C.trace_writer_last_error()))
	}
	C.free(unsafe.Pointer(cEventsPath))

	// Write the branded recorder-id field into `meta.dat` (CTFS spec §7)
	// before closing the writer.
	recorderId := "codetracer-wasm-recorder"
	cRecorderId := (*C.uint8_t)(unsafe.Pointer(C.CString(recorderId)))
	if rc := C.ct_write_meta_dat(handle, cRecorderId, C.size_t(len(recorderId))); rc != 0 {
		C.free(unsafe.Pointer(cRecorderId))
		return fmt.Errorf("ct_write_meta_dat failed: %s",
			C.GoString(C.trace_writer_last_error()))
	}
	C.free(unsafe.Pointer(cRecorderId))

	// Close — flushes the CTFS container to disk.
	if rc := C.trace_writer_close(handle); rc != 0 {
		return fmt.Errorf("trace_writer_close failed: %s",
			C.GoString(C.trace_writer_last_error()))
	}

	return nil
}

// findFirstStep returns the path and line of the first buffered step event,
// used to seed the writer's "start" record (the entry point line).
func (w *CtfsTraceWriter) findFirstStep() (string, tracetypes.Line) {
	for _, event := range w.events {
		if event.kind == ctfsEventStep {
			if int(event.pathId) < len(w.pathsByIndex) {
				return w.pathsByIndex[int(event.pathId)], event.line
			}
		}
	}
	return "", 0
}

// replayEvent dispatches a single buffered event through the Nim FFI.
// internedFuncId translates a locally-assigned FunctionId into the id the Nim
// writer interned that function under.  An id with no mapping is passed
// through: that can only happen for a call replayed before its function event,
// which the buffering order does not produce, and inventing a different id
// would be worse than letting the writer refuse the one it was given.
func (w *CtfsTraceWriter) internedFuncId(local tracetypes.FunctionId) uint64 {
	if int(local) < len(w.internedFuncIds) {
		return w.internedFuncIds[int(local)]
	}
	return uint64(local)
}

func (w *CtfsTraceWriter) replayEvent(handle C.trace_writer_t, event ctfsBufferedEvent) {
	switch event.kind {
	case ctfsEventStep:
		pathStr := ""
		if int(event.pathId) < len(w.pathsByIndex) {
			pathStr = w.pathsByIndex[int(event.pathId)]
		}
		cPath := C.CString(pathStr)
		C.trace_writer_register_step(handle, cPath, C.int64_t(event.line))
		C.free(unsafe.Pointer(cPath))

		// Column-aware mode layers a `DeltaColumn(col - 1)` on top of
		// the just-emitted line transition (the Nim writer's column
		// cursor resets to column 1 on every register_step, so a
		// 1-based target column of `col` needs a `col - 1` nudge).
		// Mirrors NimTraceWriter::register_step_with_column in the Rust
		// shim — we skip the FFI call entirely when the writer is not
		// in column-aware mode or the recorder did not capture a
		// column for this step.  Column 1 (delta 0) is also a no-op.
		if w.columnAware && event.column >= 1 {
			delta := int64(event.column) - 1
			if delta != 0 {
				C.trace_writer_register_delta_column(handle, C.int64_t(delta))
			}
		}

	case ctfsEventEnableColumnAwareSteps:
		C.trace_writer_enable_column_aware_steps(handle)

	case ctfsEventEnableColumnBreakpointsSupport:
		C.trace_writer_enable_column_breakpoints_support(handle)

	case ctfsEventEnableColumnMotionsSupport:
		C.trace_writer_enable_column_motions_support(handle)

	case ctfsEventPathWithLineLengths:
		cPath := C.CString(event.path)
		var lensPtr *C.uint32_t
		if len(event.lineLengths) > 0 {
			lensPtr = (*C.uint32_t)(unsafe.Pointer(&event.lineLengths[0]))
		}
		C.trace_writer_register_path_with_line_lengths(handle,
			cPath, C.int(len(event.lineLengths)), lensPtr)
		C.free(unsafe.Pointer(cPath))

	case ctfsEventCall:
		// Each argument is replayed twice, on either side of the call:
		//
		// 1. Before it, staged with `trace_writer_register_call_arg`, which
		//    the writer attaches to the call record's `args` and clears at
		//    the next `trace_writer_register_call`.
		// 2. After it, as a step variable. `trace_writer_register_call`
		//    first flushes the pending step (the caller's call site) into
		//    the caller's frame, and leaves no step open, so a variable
		//    registered afterwards attaches to the next step written — the
		//    callee's entry step, where the parameters are in scope.
		//
		// Registering the variables BEFORE the call (as this replay used to)
		// put the callee's parameters on the caller's call-site step while
		// the call record carried no arguments at all. See
		// trace_writer_register_call and trace_writer_register_call_arg in
		// codetracer-trace-format-nim's codetracer_trace_writer_ffi.nim.
		for _, arg := range event.args {
			w.stageCallArg(handle, arg)
		}
		C.trace_writer_register_call(handle, C.size_t(w.internedFuncId(event.functionId)))
		for _, arg := range event.args {
			w.replayVariableValue(handle, arg)
		}

	case ctfsEventReturn:
		w.replayReturnValue(handle, event.returnValue)

	case ctfsEventVariable, ctfsEventFullValue:
		name := event.varName
		if event.kind == ctfsEventFullValue {
			name = w.variableNameById(event.variableId)
		}
		w.replayValueRecord(handle, name, event.value)

	case ctfsEventRecordEvent:
		cMetadata := C.CString(event.metadata)
		cContent := C.CString(event.content)
		C.trace_writer_register_special_event(handle,
			C.int(event.recordEventKind), cMetadata, cContent)
		C.free(unsafe.Pointer(cMetadata))
		C.free(unsafe.Pointer(cContent))

	case ctfsEventFunction:
		pathStr := ""
		if int(event.funcPath) < len(w.pathsByIndex) {
			pathStr = w.pathsByIndex[int(event.funcPath)]
		}
		cName := C.CString(event.funcName)
		cPath := C.CString(pathStr)
		interned := C.trace_writer_ensure_function_id(handle,
			cName, cPath, C.int64_t(event.funcLine))
		C.free(unsafe.Pointer(cName))
		C.free(unsafe.Pointer(cPath))
		// Keep the id the writer chose; see `internedFuncIds`.
		w.internedFuncIds = append(w.internedFuncIds, uint64(interned))

	case ctfsEventType:
		cLangType := C.CString(event.typeRecord.LangType)
		C.trace_writer_ensure_type_id(handle,
			C.int(event.typeRecord.Kind), cLangType)
		C.free(unsafe.Pointer(cLangType))

	case ctfsEventPath:
		// Paths are registered implicitly when steps and functions are
		// replayed, so the standalone path event is a no-op here.

	case ctfsEventVariableName:
		// Variable names are registered implicitly when their values land,
		// so the standalone name event is a no-op here.
	}
}

// stageCallArg stages one argument of the next call through
// `trace_writer_register_call_arg`. The value is rendered by encodeValueCbor,
// the same encoder replayValueRecord uses for the step variable the
// argument becomes inside the callee, so both carry one rendering. An
// argument that cannot be encoded is reported on stderr and left out of the
// call record; the caller still registers it as a step variable, where the
// same failure is reported again.
func (w *CtfsTraceWriter) stageCallArg(handle C.trace_writer_t, fvr tracetypes.FullValueRecord) {
	name := w.variableNameById(fvr.VariableId)
	if fvr.Value == nil {
		return
	}
	data, err := w.encodeValueCbor(handle, fvr.Value)
	if err != nil {
		fmt.Fprintf(os.Stderr, "codetracer: cannot encode call argument %q: %v\n", name, err)
		return
	}
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	C.trace_writer_register_call_arg(handle, cName, cBytes(data), C.size_t(len(data)))
}

// replayVariableValue replays a FullValueRecord (variable name + value).
func (w *CtfsTraceWriter) replayVariableValue(handle C.trace_writer_t, fvr tracetypes.FullValueRecord) {
	name := w.variableNameById(fvr.VariableId)
	w.replayValueRecord(handle, name, fvr.Value)
}

// replayValueRecord registers one ValueRecord as a variable of the pending
// step, through `trace_writer_register_variable_cbor` with the bytes
// encodeValueCbor produces. A value that cannot be encoded is reported on
// stderr and not registered.
func (w *CtfsTraceWriter) replayValueRecord(handle C.trace_writer_t, name string, value tracetypes.ValueRecord) {
	if value == nil {
		return
	}
	data, err := w.encodeValueCbor(handle, value)
	if err != nil {
		fmt.Fprintf(os.Stderr, "codetracer: cannot encode variable %q: %v\n", name, err)
		return
	}
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	C.trace_writer_register_variable_cbor(handle, cName, cBytes(data), C.size_t(len(data)))
}

// cBytes returns a C pointer to the first byte of data, or nil for an empty
// slice. The pointer is valid for the duration of a cgo call that receives
// it, which is all the FFI's register entry points need: each copies the
// bytes before returning.
func cBytes(data []byte) *C.uint8_t {
	if len(data) == 0 {
		return nil
	}
	return (*C.uint8_t)(unsafe.Pointer(&data[0]))
}

// encodeValueCbor is the ONE place a ValueRecord is turned into the CBOR
// value bytes the trace stores. Every place a compound value lands in a
// trace goes through it: the arguments a call record carries
// (stageCallArg), the variables a step carries (replayValueRecord), and
// the compound values a call returns (replayReturnValue; scalar return
// values keep their own FFI entry points). A parameter is recorded both on
// the call and on the callee's entry step, and a returned value is often
// assigned to a variable next, so separate encoders would show one value
// one way in the call trace and another way in the variables pane; this
// function exists so that cannot happen.
//
// It summarises rather than expands. Per kind, the kind, type name and FFI
// type kind it records are:
//
//   - Int: `Int`, the DWARF-resolved type name (e.g. `i32`, `u8`) that
//     RegisterTypeWithNewId recorded for the value's type id, else `i64`;
//     FFI_TYPE_INT.
//   - Float: `Raw` with its `%g` text, the resolved type name else `f64`;
//     FFI_TYPE_FLOAT.
//   - Bool: `Raw` `true` / `false`, `bool`; FFI_TYPE_BOOL.
//   - String: `String`, `string`; FFI_TYPE_STRING.
//   - Nil: `Raw` `None`, `None`; FFI_TYPE_NONE.
//   - Struct: `Struct` with no fields, `struct`; FFI_TYPE_STRUCT. The
//     interpreter's struct records carry field values but no field names,
//     and the trace format's named-field form needs both, so only the kind
//     is recorded.
//   - Sequence: `Raw` `[...N elements]`, `[]`; FFI_TYPE_SLICE.
//   - Tuple: `Raw` `(...N elements)`, `()`; FFI_TYPE_TUPLE.
//   - Reference: `Raw` `&0x<address>`, `*`; FFI_TYPE_POINTER.
//   - BigInt: `Raw` `0x<hex bytes>` (prefixed `-` when negative), `BigInt`;
//     FFI_TYPE_INT.
//   - anything else: `Raw` naming only its Go type (`<pkg.Type>`),
//     `unknown`; FFI_TYPE_RAW. Never its contents.
//
// These are exactly the renderings step variables had before call records
// carried arguments; call records adopted them, not the reverse, so no step
// variable in an existing trace decodes differently.
//
// Every type name is interned with `trace_writer_ensure_type_id` and the
// value carries the id that call returns, so the id always resolves in the
// trace's type table. The returned slice is a Go copy, independent of the
// encoder, which is freed before returning.
func (w *CtfsTraceWriter) encodeValueCbor(handle C.trace_writer_t, value tracetypes.ValueRecord) ([]byte, error) {
	enc := C.ct_value_encoder_new()
	if enc == nil {
		return nil, fmt.Errorf("cannot allocate a value encoder")
	}
	defer C.ct_value_encoder_free(enc)

	// typeId interns a type name and returns its id, refusing the
	// failure sentinel so no value carries an id the type table lacks.
	typeId := func(kind C.int, typeName string) (C.uint64_t, error) {
		cTypeName := C.CString(typeName)
		defer C.free(unsafe.Pointer(cTypeName))
		id := C.trace_writer_ensure_type_id(handle, kind, cTypeName)
		if uint64(id) == uint64(^C.size_t(0)) {
			return 0, fmt.Errorf("cannot register type %q: %s",
				typeName, C.GoString(C.trace_writer_last_error()))
		}
		return C.uint64_t(id), nil
	}
	raw := func(kind C.int, typeName, repr string) (C.int, error) {
		tid, err := typeId(kind, typeName)
		if err != nil {
			return 0, err
		}
		buf := []byte(repr)
		return C.ct_value_write_raw(enc, cBytes(buf), C.size_t(len(buf)), tid), nil
	}

	var rc C.int
	var err error
	switch v := value.(type) {
	case tracetypes.IntValueRecord:
		var tid C.uint64_t
		if tid, err = typeId(C.int(C.FFI_TYPE_INT), w.typeNameOrDefault(v.TypeId, "i64")); err == nil {
			rc = C.ct_value_write_int(enc, C.int64_t(v.I), tid)
		}
	case tracetypes.FloatValueRecord:
		rc, err = raw(C.int(C.FFI_TYPE_FLOAT), w.typeNameOrDefault(v.TypeId, "f64"),
			fmt.Sprintf("%g", v.F))
	case tracetypes.BoolValueRecord:
		repr := "false"
		if v.B {
			repr = "true"
		}
		rc, err = raw(C.int(C.FFI_TYPE_BOOL), "bool", repr)
	case tracetypes.StringValueRecord:
		var tid C.uint64_t
		if tid, err = typeId(C.int(C.FFI_TYPE_STRING), "string"); err == nil {
			buf := []byte(v.Text)
			rc = C.ct_value_write_string(enc, cBytes(buf), C.size_t(len(buf)), tid)
		}
	case tracetypes.NilValueRecord:
		rc, err = raw(C.int(C.FFI_TYPE_NONE), "None", "None")
	case tracetypes.StructValueRecord:
		var tid C.uint64_t
		if tid, err = typeId(C.int(C.FFI_TYPE_STRUCT), "struct"); err == nil {
			// An empty struct: the encoder needs as many fields closed
			// as were opened, and none are written (see above).
			if rc = C.ct_value_begin_struct(enc, tid, 0); rc == 0 {
				rc = C.ct_value_end_compound(enc)
			}
		}
	case tracetypes.SequenceValueRecord:
		rc, err = raw(C.int(C.FFI_TYPE_SLICE), "[]",
			fmt.Sprintf("[...%d elements]", len(v.Elements)))
	case tracetypes.TupleValueRecord:
		rc, err = raw(C.int(C.FFI_TYPE_TUPLE), "()",
			fmt.Sprintf("(...%d elements)", len(v.Elements)))
	case tracetypes.ReferenceValueRecord:
		rc, err = raw(C.int(C.FFI_TYPE_POINTER), "*", fmt.Sprintf("&0x%x", v.Address))
	case tracetypes.BigIntValueRecord:
		repr := fmt.Sprintf("0x%x", v.Bytes)
		if v.Negative {
			repr = "-" + repr
		}
		rc, err = raw(C.int(C.FFI_TYPE_INT), "BigInt", repr)
	default:
		// A kind this encoder does not know yet: record which Go type it is,
		// never its contents (`%v` would print every field and element).
		rc, err = raw(C.int(C.FFI_TYPE_RAW), "unknown", fmt.Sprintf("<%T>", value))
	}
	if err != nil {
		return nil, err
	}
	if rc != 0 {
		return nil, fmt.Errorf("%s", C.GoString(C.trace_writer_last_error()))
	}

	var outLen C.size_t
	bytesPtr := C.ct_value_get_bytes(enc, &outLen)
	if bytesPtr == nil || outLen == 0 {
		return nil, fmt.Errorf("the value encoder produced no bytes")
	}
	return C.GoBytes(unsafe.Pointer(bytesPtr), C.int(outLen)), nil
}

// replayReturnValue replays a function return value through the FFI.  The
// Nim FFI carries the typed Int variant explicitly so `ct-print --full`
// surfaces `kind: Int, i: ...` for the canonical add-3-and-4 fixture; other
// kinds fall back to the string-repr `_raw` path.
func (w *CtfsTraceWriter) replayReturnValue(handle C.trace_writer_t, value tracetypes.ValueRecord) {
	if value == nil {
		C.trace_writer_register_return(handle)
		return
	}

	switch v := value.(type) {
	case tracetypes.IntValueRecord:
		// As encodeValueCbor does for an Int variable,
		// surface the DWARF-resolved language type name so `add() -> i32`
		// shows as i32 instead of being collapsed to the i64 wasm stack
		// slot width.
		cTypeName := C.CString(w.typeNameOrDefault(v.TypeId, "i64"))
		C.trace_writer_register_return_int(handle,
			C.int64_t(v.I),
			C.int(C.FFI_TYPE_INT), cTypeName)
		C.free(unsafe.Pointer(cTypeName))

	case tracetypes.NilValueRecord:
		C.trace_writer_register_return(handle)

	case tracetypes.FloatValueRecord:
		cTypeName := C.CString("f64")
		cRepr := C.CString(fmt.Sprintf("%g", v.F))
		C.trace_writer_register_return_raw(handle,
			cRepr, C.int(C.FFI_TYPE_FLOAT), cTypeName)
		C.free(unsafe.Pointer(cTypeName))
		C.free(unsafe.Pointer(cRepr))

	case tracetypes.BoolValueRecord:
		cTypeName := C.CString("bool")
		repr := "false"
		if v.B {
			repr = "true"
		}
		cRepr := C.CString(repr)
		C.trace_writer_register_return_raw(handle,
			cRepr, C.int(C.FFI_TYPE_BOOL), cTypeName)
		C.free(unsafe.Pointer(cTypeName))
		C.free(unsafe.Pointer(cRepr))

	case tracetypes.StringValueRecord:
		cTypeName := C.CString("string")
		cRepr := C.CString(v.Text)
		C.trace_writer_register_return_raw(handle,
			cRepr, C.int(C.FFI_TYPE_STRING), cTypeName)
		C.free(unsafe.Pointer(cTypeName))
		C.free(unsafe.Pointer(cRepr))

	default:
		// Struct, Sequence, Tuple, Reference and BigInt return values are
		// recorded through the shared encoder, so a returned value is
		// summarised exactly as the same value is when it is an argument or
		// a variable (an empty Struct, `[...N elements]`, ...), and its
		// contents never reach the trace. The scalar cases above keep their
		// own entry points: their bytes predate the shared encoder and are
		// left as they were.
		data, err := w.encodeValueCbor(handle, value)
		if err != nil {
			// The call is still closed, without a value, rather than left
			// open or given a rendering of the value's contents.
			fmt.Fprintf(os.Stderr, "codetracer: cannot encode a return value: %v\n", err)
			C.trace_writer_register_return(handle)
			return
		}
		C.trace_writer_register_return_cbor(handle, cBytes(data), C.size_t(len(data)))
	}
}

// variableNameById looks up the variable name for the given ID.  Falls back
// to a synthetic "var_<id>" form if the ID was never registered (defensive —
// shouldn't happen in practice).
func (w *CtfsTraceWriter) variableNameById(id tracetypes.VariableId) string {
	if name, ok := w.variableNames[id]; ok {
		return name
	}
	return fmt.Sprintf("var_%d", id)
}

// Compile-time check that CtfsTraceWriter implements TraceRecorder.
var _ TraceRecorder = (*CtfsTraceWriter)(nil)
