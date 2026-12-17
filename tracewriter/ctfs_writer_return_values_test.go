//go:build cgo

// Tests that a call's compound return value is recorded in the same summary
// form as the same value recorded as a variable: an empty Struct,
// `[...N elements]`, `(...N elements)`, `&0x<address>`, a BigInt's hex —
// never the value's contents.
//
// No mocks: the test drives the real Nim FFI writer into a `.ct` container on
// disk and reads it back with `ct-print` from the sibling
// codetracer-trace-format-nim checkout, like ctfs_writer_call_args_test.go,
// whose helpers it shares. The values are built directly as tracetypes
// records so every compound kind is covered deterministically.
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

// returnSentinel is planted inside every compound value's fields and
// elements. A recording that renders a value's contents contains it; a
// summarised one never does.
const returnSentinel = 987654321

// returnedValues are the values the recorded functions return, one function
// per value. Each function also takes the same value as its argument `v`,
// so its entry step carries the value as a variable to compare against.
func returnedValues() []struct {
	fn    string
	value tracetypes.ValueRecord
	want  decodedValue // the exact summary form, types named
} {
	sentinel := tracetypes.IntValue(returnSentinel, 0)
	large := make([]tracetypes.ValueRecord, 1000)
	for i := range large {
		large[i] = sentinel
	}
	return []struct {
		fn    string
		value tracetypes.ValueRecord
		want  decodedValue
	}{
		{"ret_nested_struct", tracetypes.StructValue([]tracetypes.ValueRecord{
			tracetypes.StructValue([]tracetypes.ValueRecord{sentinel}, 0), sentinel,
		}, 0), decodedValue{"kind": "Struct", "type_name": "struct", "field_values": []interface{}{}}},
		{"ret_slice", tracetypes.SequenceValue([]tracetypes.ValueRecord{sentinel, sentinel, sentinel}, true, 0),
			decodedValue{"kind": "Raw", "r": "[...3 elements]", "type_name": "[]"}},
		{"ret_large_slice", tracetypes.SequenceValue(large, true, 0),
			decodedValue{"kind": "Raw", "r": "[...1000 elements]", "type_name": "[]"}},
		{"ret_tuple", tracetypes.TupleValue([]tracetypes.ValueRecord{sentinel, tracetypes.BoolValue(true, 0)}, 0),
			decodedValue{"kind": "Raw", "r": "(...2 elements)", "type_name": "()"}},
		{"ret_reference", tracetypes.ReferenceValue(sentinel, 0x1234, false, 0),
			decodedValue{"kind": "Raw", "r": "&0x1234", "type_name": "*"}},
		{"ret_bigint", tracetypes.BigIntValue([]byte{0x01, 0xff}, true, 0),
			decodedValue{"kind": "Raw", "r": "-0x01ff", "type_name": "BigInt"}},
	}
}

// recordCallsReturningEveryCompoundKind records, under `main`, one call per
// returnedValues entry: the callee takes the value as `v`, steps once, and
// returns the value. It returns the `.ct` container written.
func recordCallsReturningEveryCompoundKind(t *testing.T) string {
	t.Helper()
	w := NewCtfsTraceWriter()
	w.RegisterCall("main", "/src/main.rs", 1, nil)
	w.RegisterStep("/src/main.rs", 2)
	for i, r := range returnedValues() {
		line := tracetypes.Line(10 + 10*i)
		w.RegisterCall(r.fn, "/src/main.rs", line, []tracetypes.FullValueRecord{w.Arg("v", r.value)})
		w.RegisterStep("/src/main.rs", line)
		w.RegisterReturn(r.value)
		w.RegisterStep("/src/main.rs", 3)
	}
	w.RegisterReturn(tracetypes.NilValue())

	dir := t.TempDir()
	if err := w.ProduceTrace(dir, "returns", "/src"); err != nil {
		t.Fatalf("ProduceTrace: %v", err)
	}
	cts, _ := filepath.Glob(filepath.Join(dir, "*.ct"))
	if len(cts) != 1 {
		t.Fatalf("expected one .ct under %s, found %v", dir, cts)
	}
	return cts[0]
}

// returnsAndEntryVariables reads the container back and returns, per
// function, its call-exit return value (`ct-print --full`) as decoded and
// as raw JSON text, and the `v` variable on its entry step
// (`ct-print --json-events`).
func returnsAndEntryVariables(t *testing.T, ctPrint, ctFile string) (returns, vars map[string]decodedValue, rawReturns map[string]string) {
	t.Helper()
	full, err := exec.Command(ctPrint, "--full", ctFile).Output()
	if err != nil {
		t.Fatalf("ct-print --full: %v", err)
	}
	var doc struct {
		Types  []string `json:"types"`
		Events []struct {
			Kind        string          `json:"kind"`
			Function    string          `json:"function"`
			EntryStep   int64           `json:"entry_step"`
			ReturnValue json.RawMessage `json:"return_value"`
		} `json:"events"`
	}
	// ct-print may emit non-UTF-8 bytes inside strings; decode leniently.
	if err := json.Unmarshal([]byte(strings.ToValidUTF8(string(full), "�")), &doc); err != nil {
		t.Fatalf("ct-print --full emitted invalid JSON: %v\n%s", err, full)
	}
	returns = map[string]decodedValue{}
	rawReturns = map[string]string{}
	entryStepOf := map[int64]string{}
	for _, ev := range doc.Events {
		switch ev.Kind {
		case "call_entry":
			entryStepOf[ev.EntryStep] = ev.Function
		case "call_exit":
			if len(ev.ReturnValue) > 0 && string(ev.ReturnValue) != "null" {
				returns[ev.Function] = decodeValue(t, ev.ReturnValue, doc.Types)
				rawReturns[ev.Function] = string(ev.ReturnValue)
			}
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
	if err := json.Unmarshal([]byte(strings.ToValidUTF8(string(out), "�")), &events); err != nil {
		t.Fatalf("ct-print --json-events emitted invalid JSON: %v\n%s", err, out)
	}
	vars = map[string]decodedValue{}
	current := int64(-1)
	for _, ev := range events {
		switch ev.Type {
		case "step":
			current = ev.StepIndex
		case "value":
			if fn, ok := entryStepOf[current]; ok && ev.Varname == "v" {
				vars[fn] = decodeValue(t, ev.Value, doc.Types)
			}
		}
	}
	return returns, vars, rawReturns
}

// returnMismatches is the predicate the rule and the control share: for every
// function it reports how its return value differs from the exact summary
// form `want` and from its entry step's `v`, and whether the recorded text
// carries the sentinel planted in the value's contents.
func returnMismatches(returns, vars map[string]decodedValue, rawReturns map[string]string,
	want map[string]decodedValue) []string {
	var out []string
	for fn, w := range want {
		got, ok := returns[fn]
		if !ok {
			out = append(out, fmt.Sprintf("%s: no return value recorded", fn))
			continue
		}
		if !reflect.DeepEqual(got, w) {
			out = append(out, fmt.Sprintf("%s: return value %v, want the summary %v", fn, got, w))
		}
		if v, ok := vars[fn]; !ok || !reflect.DeepEqual(got, v) {
			out = append(out, fmt.Sprintf("%s: return value %v, entry-step variable v %v", fn, got, vars[fn]))
		}
		if strings.Contains(rawReturns[fn], fmt.Sprint(returnSentinel)) {
			out = append(out, fmt.Sprintf("%s: the return value carries the value's contents: %s", fn, rawReturns[fn]))
		}
	}
	sort.Strings(out)
	return out
}

// TestCtfsWriterSummarisesACompoundReturnValueAsItsVariable records calls
// returning a nested struct, a small and a 1000-element slice, a tuple, a
// reference and a BigInt, and checks each return value decodes to exactly
// its summary form, equal to the same value as the callee's variable, with
// none of the value's contents in the trace.
func TestCtfsWriterSummarisesACompoundReturnValueAsItsVariable(t *testing.T) {
	ctPrint := ctPrintPath(t)
	if _, err := os.Stat(ctPrint); err != nil {
		t.Skipf("SKIP: ct-print not found at %s — only available within the "+
			"metacraft workspace where codetracer-trace-format-nim is a sibling.",
			ctPrint)
	}

	returns, vars, raw := returnsAndEntryVariables(t, ctPrint, recordCallsReturningEveryCompoundKind(t))

	want := map[string]decodedValue{}
	for _, r := range returnedValues() {
		want[r.fn] = r.want
	}
	// Vacuity guards: every function's return value and entry variable were
	// read back, so the comparisons below are over real records.
	if len(returns) < len(want) {
		t.Fatalf("vacuity guard: %d return values read back %v; want %d", len(returns), returns, len(want))
	}
	for fn := range want {
		if _, ok := vars[fn]; !ok {
			t.Fatalf("vacuity guard: %s's entry step has no variable v (have %v)", fn, vars)
		}
	}

	if bad := returnMismatches(returns, vars, raw, want); len(bad) != 0 {
		t.Errorf("each compound return value must be recorded in its summary form:\n  %s",
			strings.Join(bad, "\n  "))
	}

	// Control: the predicate must reject the `%v` dump of a returned value,
	// the rendering this test exists to rule out, on all three counts.
	for _, r := range returnedValues() {
		dump := fmt.Sprintf("%v", r.value)
		dumped := map[string]decodedValue{r.fn: {"kind": "Raw", "r": dump, "type_name": "unknown"}}
		rawDump := map[string]string{r.fn: fmt.Sprintf(`{"kind":"Raw","r":%q}`, dump)}
		bad := returnMismatches(dumped, vars, rawDump, map[string]decodedValue{r.fn: r.want})
		if len(bad) < 2 {
			t.Errorf("control: the predicate accepted a %%v dump of %s's return value: %v", r.fn, bad)
		}
	}
}
