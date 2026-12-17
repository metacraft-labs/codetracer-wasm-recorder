// recorder_frame_attribution_test.go — the recorder frame-attribution
// invariant, checked on a real recording.
//
// The recorder frame-attribution rule every CodeTracer recorder follows: the CTFS
// writer's `register_call` flushes the pending step into the CALLER's frame
// and records the call's entry step as the next step written. So a callee's
// definition-line step must be registered after `register_call`, or it sits
// at the caller's depth and Step Over stops on it; and the callee's
// parameters must not be registered while the caller's step is pending, or
// they land on the caller's call-site step.
//
// Nothing is mocked: the fixture is compiled from source, recorded through
// the `wazero run --out-dir` CLI path and decoded by the sibling
// `ct-print` (`--json-events` for steps, values and call entries; `--full`
// for the call records' `args`, which `--json-events` does not print).
package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"reflect"
	"testing"

	"github.com/tetratelabs/wazero/internal/testing/require"
)

// frameEvent is the subset of a `ct-print --json-events` element the
// invariant reads. `call` elements precede the `step` element at their
// `entry_step`; `value` elements follow the step they belong to.
type frameEvent struct {
	Type      string          `json:"type"`
	StepIndex int64           `json:"step_index"`
	Line      int64           `json:"line"`
	Function  string          `json:"function"`
	Depth     int64           `json:"depth"`
	CallKey   int64           `json:"call_key"`
	EntryStep int64           `json:"entry_step"`
	Varname   string          `json:"varname"`
	Value     json.RawMessage `json:"value"`
}

type frameStep struct {
	line     int64
	function string
	depth    int64
	values   map[string]interface{} // varname -> decoded value
}

type callArg struct {
	name  string
	value interface{}
}

// frameAttributionReport is what one evaluation of the predicate saw.
// `lineViolations[callKey]` and `paramViolations[callKey]` name every call
// that broke the respective half of the invariant.
type frameAttributionReport struct {
	callsChecked     int
	argsChecked      int
	recursiveChecked int
	lineViolations   map[int64]string
	paramViolations  map[int64]string
}

func decodeJSONValue(t *testing.T, raw json.RawMessage) interface{} {
	t.Helper()
	var v interface{}
	require.NoError(t, json.Unmarshal(raw, &v), "decode value %s", string(raw))
	return v
}

// frameAttributionViolations is the ONE predicate both the rule and the
// control evaluate. For every call at depth >= 1 it inspects the step at
// `entry_step + entryOffset` (the rule passes 0, the control 1) and checks:
//
//   - line: the step is the callee's entry line (`entryLine[function]`) in
//     the callee's own frame (same function, same depth);
//   - params, positive: every argument in the call record is a variable of
//     that step with the same value;
//   - params, negative: for a recursive call (caller and callee are the same
//     function, so each frame's parameter has a different value), the step
//     before it — the caller's call site — does not carry the callee's
//     argument value under the argument's name.
func frameAttributionViolations(t *testing.T, events []frameEvent,
	args map[int64][]callArg, entryLine map[string]int64, entryOffset int64,
) frameAttributionReport {
	t.Helper()
	steps := map[int64]*frameStep{}
	var last *frameStep
	for _, ev := range events {
		switch ev.Type {
		case "step":
			last = &frameStep{line: ev.Line, function: ev.Function, depth: ev.Depth,
				values: map[string]interface{}{}}
			steps[ev.StepIndex] = last
		case "value":
			require.True(t, last != nil, "value event before any step")
			last.values[ev.Varname] = decodeJSONValue(t, ev.Value)
		}
	}

	r := frameAttributionReport{
		lineViolations:  map[int64]string{},
		paramViolations: map[int64]string{},
	}
	// The parent of a call is the innermost call still on the stack when it
	// is entered; json-events lists calls in entry order with their depth.
	parentAtDepth := map[int64]string{}
	for _, ev := range events {
		if ev.Type != "call" {
			continue
		}
		parentAtDepth[ev.Depth] = ev.Function
		if ev.Depth < 1 {
			continue
		}
		r.callsChecked++
		at := ev.EntryStep + entryOffset
		step, ok := steps[at]
		want, known := entryLine[ev.Function]
		switch {
		case !known:
			r.lineViolations[ev.CallKey] = fmt.Sprintf("call %d to %s: no expected entry line", ev.CallKey, ev.Function)
		case !ok:
			r.lineViolations[ev.CallKey] = fmt.Sprintf("call %d to %s: no step %d", ev.CallKey, ev.Function, at)
		case step.line != want || step.function != ev.Function || step.depth != ev.Depth:
			r.lineViolations[ev.CallKey] = fmt.Sprintf(
				"call %d to %s (depth %d): step %d is line %d in %s at depth %d, want line %d in %s at depth %d",
				ev.CallKey, ev.Function, ev.Depth, at, step.line, step.function, step.depth,
				want, ev.Function, ev.Depth)
		}

		recursive := parentAtDepth[ev.Depth-1] == ev.Function
		if recursive {
			r.recursiveChecked++
		}
		for _, a := range args[ev.CallKey] {
			r.argsChecked++
			if !ok || !reflect.DeepEqual(step.values[a.name], a.value) {
				got := interface{}(nil)
				if ok {
					got = step.values[a.name]
				}
				r.paramViolations[ev.CallKey] += fmt.Sprintf(
					"call %d to %s: argument %s=%v is not on step %d (has %v); ",
					ev.CallKey, ev.Function, a.name, a.value, at, got)
			}
			if prev, okPrev := steps[at-1]; recursive && okPrev &&
				reflect.DeepEqual(prev.values[a.name], a.value) {
				r.paramViolations[ev.CallKey] += fmt.Sprintf(
					"call %d to %s: the callee's argument %s=%v is on the caller's step %d; ",
					ev.CallKey, ev.Function, a.name, a.value, at-1)
			}
		}
	}
	return r
}

// TestRecorderCalleeEntryStepIsDefinitionLine records nested_calls.rs —
// a level1 → level2 → level3 chain and a five-deep factorial recursion —
// and checks the frame-attribution invariant on every call below the root.
func TestRecorderCalleeEntryStepIsDefinitionLine(t *testing.T) {
	ctPrint, ctFile, _ := recordGoldenFixture(t, "nested_calls")

	out, err := exec.Command(ctPrint, "--json-events", ctFile).Output()
	require.NoError(t, err, "ct-print --json-events")
	var events []frameEvent
	require.NoError(t, json.Unmarshal(out, &events), "ct-print --json-events emits a JSON array")

	full, err := exec.Command(ctPrint, "--full", ctFile).Output()
	require.NoError(t, err, "ct-print --full")
	var doc struct {
		Events []struct {
			Kind    string `json:"kind"`
			CallKey int64  `json:"call_key"`
			Args    []struct {
				Varname string          `json:"varname"`
				Value   json.RawMessage `json:"value"`
			} `json:"args"`
		} `json:"events"`
	}
	require.NoError(t, json.Unmarshal(full, &doc), "ct-print --full emits JSON")
	args := map[int64][]callArg{}
	for _, ev := range doc.Events {
		if ev.Kind != "call_entry" {
			continue
		}
		for _, a := range ev.Args {
			args[ev.CallKey] = append(args[ev.CallKey],
				callArg{name: a.Varname, value: decodeJSONValue(t, a.Value)})
		}
	}

	// Line numbers of testdata/recorder-golden/nested_calls.rs. A callee's
	// entry step is its definition line. `main` is the first recorded call,
	// for which the recorder emits no definition-line step: its entry step
	// is its first body line.
	entryLine := map[string]int64{
		"main":      33,
		"level1":    18,
		"level2":    12,
		"level3":    7,
		"factorial": 24,
	}

	rule := frameAttributionViolations(t, events, args, entryLine, 0)
	// Vacuity guards: main + 3 chain frames + 5 factorial frames; four
	// factorial frames are recursive; every callee but main takes one
	// argument (that guard sits just before the param rule, so a recording
	// whose call records carry no args still reports its line violations).
	require.True(t, rule.callsChecked >= 3,
		"vacuity guard: checked %d callee frames, want >= 3", rule.callsChecked)
	require.True(t, rule.recursiveChecked >= 3,
		"vacuity guard: checked %d recursive frames, want >= 3", rule.recursiveChecked)
	require.Equal(t, map[int64]string{}, rule.lineViolations,
		"each callee's entry step must be its definition line, in its own frame")
	require.True(t, rule.argsChecked >= 3,
		"vacuity guard: checked %d call arguments, want >= 3 (do call records carry args?)",
		rule.argsChecked)
	require.Equal(t, map[int64]string{}, rule.paramViolations,
		"each callee's arguments must be on its entry step, not on the caller's step")

	// Control: the same predicate one step past every entry step must flag
	// every call's line, and the param rule for every recursive call (the
	// step it then treats as the caller's is the callee's entry step, which
	// carries the argument). A predicate that cannot fail here could not
	// have caught the old ordering either.
	control := frameAttributionViolations(t, events, args, entryLine, 1)
	require.Equal(t, rule.callsChecked, len(control.lineViolations),
		"control: every call must fail the line rule one step past its entry; got %v",
		control.lineViolations)
	require.True(t, len(control.paramViolations) >= rule.recursiveChecked,
		"control: every recursive call must fail the param rule one step past its entry; got %v",
		control.paramViolations)
}
