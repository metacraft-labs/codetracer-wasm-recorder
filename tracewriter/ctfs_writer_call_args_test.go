//go:build cgo

// Tests that a call argument and the callee's step variable of the same name
// decode to the same value: one rendering per value, wherever it is recorded.
//
// No mocks: the test drives the real Nim FFI writer into a `.ct` container on
// disk and reads it back with `ct-print` from the sibling
// codetracer-trace-format-nim checkout. The values are built directly as
// tracetypes records rather than recorded from a compiled program, so every
// ValueRecord kind the writer handles is covered deterministically — the
// interpreter produces compound kinds only for some Rust types, and none of
// the golden fixtures passes every kind as an argument.
package tracewriter

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero/internal/tracetypes"
)

// argValuesOf is one argument of the recorded call: every kind of value the
// writer renders, compound ones first.
func argValuesOf() []struct {
	name  string
	value tracetypes.ValueRecord
} {
	return []struct {
		name  string
		value tracetypes.ValueRecord
	}{
		{"point", tracetypes.StructValue([]tracetypes.ValueRecord{
			tracetypes.IntValue(3, 0), tracetypes.IntValue(4, 0),
		}, 0)},
		{"items", tracetypes.SequenceValue([]tracetypes.ValueRecord{
			tracetypes.IntValue(1, 0), tracetypes.IntValue(2, 0), tracetypes.IntValue(3, 0),
		}, true, 0)},
		{"pair", tracetypes.TupleValue([]tracetypes.ValueRecord{
			tracetypes.IntValue(7, 0), tracetypes.BoolValue(true, 0),
		}, 0)},
		{"ptr", tracetypes.ReferenceValue(tracetypes.IntValue(9, 0), 0x1234, false, 0)},
		{"big", tracetypes.BigIntValue([]byte{0x01, 0xff}, true, 0)},
		{"count", tracetypes.IntValue(42, 0)},
		{"ratio", tracetypes.FloatValue(1.5, 0)},
		{"flag", tracetypes.BoolValue(true, 0)},
		{"label", tracetypes.StringValue("hello", 0)},
		{"nothing", tracetypes.NilValue()},
	}
}

// compoundArgCount is how many of argValuesOf's values are compound.
const compoundArgCount = 4

// recordCallWithEveryValueKind records a caller step, a call to `callee`
// carrying argValuesOf as arguments, and the callee's entry step, and
// returns the `.ct` container written.
func recordCallWithEveryValueKind(t *testing.T) string {
	t.Helper()
	w := NewCtfsTraceWriter()
	w.RegisterCall("main", "/src/main.rs", 1, nil)
	w.RegisterStep("/src/main.rs", 2)
	var args []tracetypes.FullValueRecord
	for _, a := range argValuesOf() {
		args = append(args, w.Arg(a.name, a.value))
	}
	w.RegisterCall("callee", "/src/main.rs", 10, args)
	w.RegisterStep("/src/main.rs", 10)
	w.RegisterStep("/src/main.rs", 11)
	w.RegisterReturn(tracetypes.NilValue())
	w.RegisterStep("/src/main.rs", 3)
	w.RegisterReturn(tracetypes.NilValue())

	dir := t.TempDir()
	if err := w.ProduceTrace(dir, "callargs", "/src"); err != nil {
		t.Fatalf("ProduceTrace: %v", err)
	}
	cts, _ := filepath.Glob(filepath.Join(dir, "*.ct"))
	if len(cts) != 1 {
		t.Fatalf("expected one .ct under %s, found %v", dir, cts)
	}
	return cts[0]
}

// decodedValue is a value as `ct-print` decodes it — kind, rendering and any
// kind-specific fields — with every writer-assigned `type_id`, at any depth,
// replaced by the `type_name` it denotes. The ids only name types, and the
// call record and the step variable compare by what they name.
type decodedValue map[string]interface{}

// decodeValue decodes one `value` object and names its types through
// `types`, the `types` table of `ct-print --full` (indexed by type id).
func decodeValue(t *testing.T, raw json.RawMessage, types []string) decodedValue {
	t.Helper()
	var v decodedValue
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode value %s: %v", raw, err)
	}
	nameTypes(v, types)
	return v
}

func nameTypes(node interface{}, types []string) {
	switch n := node.(type) {
	case decodedValue:
		nameTypes(map[string]interface{}(n), types)
	case map[string]interface{}:
		if id, ok := n["type_id"].(float64); ok {
			delete(n, "type_id")
			if int(id) >= 0 && int(id) < len(types) {
				n["type_name"] = types[int(id)]
			} else {
				n["type_name"] = fmt.Sprintf("<no type %v>", id)
			}
		}
		for _, child := range n {
			nameTypes(child, types)
		}
	case []interface{}:
		for _, child := range n {
			nameTypes(child, types)
		}
	}
}

// callArgsAndEntryVariables reads the container back and returns the
// callee's call-record arguments (`ct-print --full`, the only mode that
// prints a call's `args`) and the variables on its entry step
// (`ct-print --json-events`), both keyed by name.
func callArgsAndEntryVariables(t *testing.T, ctPrint, ctFile string) (args, vars map[string]decodedValue) {
	t.Helper()
	full, err := exec.Command(ctPrint, "--full", ctFile).Output()
	if err != nil {
		t.Fatalf("ct-print --full: %v", err)
	}
	var doc struct {
		Types  []string `json:"types"`
		Events []struct {
			Kind      string `json:"kind"`
			EntryStep int64  `json:"entry_step"`
			Args      []struct {
				Varname string          `json:"varname"`
				Value   json.RawMessage `json:"value"`
			} `json:"args"`
		} `json:"events"`
	}
	// ct-print may emit non-UTF-8 bytes inside strings; decode leniently.
	if err := json.Unmarshal([]byte(strings.ToValidUTF8(string(full), "\uFFFD")), &doc); err != nil {
		t.Fatalf("ct-print --full emitted invalid JSON: %v\n%s", err, full)
	}
	args = map[string]decodedValue{}
	entryStep := int64(-1)
	for _, ev := range doc.Events {
		if ev.Kind != "call_entry" || len(ev.Args) == 0 {
			continue
		}
		entryStep = ev.EntryStep
		for _, a := range ev.Args {
			args[a.Varname] = decodeValue(t, a.Value, doc.Types)
		}
	}

	out, err := exec.Command(ctPrint, "--json-events", ctFile).Output()
	if err != nil {
		t.Fatalf("ct-print --json-events: %v", err)
	}
	var events []struct {
		Type      string          `json:"type"`
		StepIndex int64           `json:"step_index"`
		Varname   string          `json:"varname"`
		Value     json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal([]byte(strings.ToValidUTF8(string(out), "\uFFFD")), &events); err != nil {
		t.Fatalf("ct-print --json-events emitted invalid JSON: %v\n%s", err, out)
	}
	vars = map[string]decodedValue{}
	current := int64(-1)
	for _, ev := range events {
		switch ev.Type {
		case "step":
			current = ev.StepIndex
		case "value":
			if current == entryStep && entryStep >= 0 {
				vars[ev.Varname] = decodeValue(t, ev.Value, doc.Types)
			}
		}
	}
	return args, vars
}

// renderingMismatches is the predicate the rule and the control share: for
// every call argument it reports how it differs from the step variable of
// the same name, or that no such variable exists.
func renderingMismatches(args, vars map[string]decodedValue) []string {
	var out []string
	for name, a := range args {
		v, ok := vars[name]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("argument %s=%v has no step variable", name, a))
		case !reflect.DeepEqual(a, v):
			out = append(out, fmt.Sprintf("argument %s: call record %v, step variable %v", name, a, v))
		}
	}
	sort.Strings(out)
	return out
}

// TestCtfsWriterRendersACallArgumentAsItsStepVariable records a call whose
// arguments are of every value kind and checks that each argument decodes
// to exactly what the callee's entry step carries under the same name.
func TestCtfsWriterRendersACallArgumentAsItsStepVariable(t *testing.T) {
	ctPrint := ctPrintPath(t)
	if _, err := os.Stat(ctPrint); err != nil {
		t.Skipf("SKIP: ct-print not found at %s — only available within the "+
			"metacraft workspace where codetracer-trace-format-nim is a sibling.",
			ctPrint)
	}

	args, vars := callArgsAndEntryVariables(t, ctPrint, recordCallWithEveryValueKind(t))

	// Vacuity guards: the call record really carries every argument, the
	// compound ones among them, and the entry step really carries a
	// variable for each.
	want := argValuesOf()
	if len(args) != len(want) {
		t.Fatalf("vacuity guard: the call record carries %d arguments %v; want %d", len(args), args, len(want))
	}
	compound := 0
	for _, a := range want[:compoundArgCount] {
		if _, ok := args[a.name]; ok {
			compound++
		}
	}
	if compound < 2 {
		t.Fatalf("vacuity guard: the call record carries %d compound arguments; want >= 2", compound)
	}
	for _, a := range want {
		if _, ok := vars[a.name]; !ok {
			t.Fatalf("vacuity guard: the callee's entry step has no variable %q (has %v)", a.name, vars)
		}
	}

	if bad := renderingMismatches(args, vars); len(bad) != 0 {
		t.Errorf("each call argument must decode as its step variable does:\n  %s",
			strings.Join(bad, "\n  "))
	}

	// Control: the predicate must reject a pair where the call-record side
	// is the `%v` dump of the record, the rendering this test exists to
	// rule out.
	for _, a := range want[:compoundArgCount] {
		dumped := map[string]decodedValue{a.name: {
			"kind": "Raw", "r": fmt.Sprintf("%v", a.value), "type_name": "unknown",
		}}
		if bad := renderingMismatches(dumped, vars); len(bad) != 1 {
			t.Errorf("control: the predicate accepted a %%v dump of %s against %v", a.name, vars[a.name])
		}
	}
}
