package stylus

// Unit tests for host-trace conformance: the
// comparison in `StylusTrace.consume` and the verdict in `Finish`.
//
// No mocks. These drive the real `StylusTrace` over recorded events decoded
// by the real `evmEvent.UnmarshalJSON`, with the argument byte strings the
// hooks reconstruct (stylus_funcs.go) passed in directly. The end-to-end
// path through real wasm modules compiled from Rust is covered by
// cmd/wazero/stylus_conformance_test.go.
//
// Every test pairs the arm under test with a control on the same recording
// that the same code accepts, and asserts how far the replay got (events
// consumed, host calls matched), so a verdict cannot come from a replay
// that stopped somewhere else than the test intends. Each names the
// mutation of the production code it kills.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero/internal/testing/require"
)

const (
	slot5  = "0x0000000000000000000000000000000000000000000000000000000000000005"
	slot4  = "0x0000000000000000000000000000000000000000000000000000000000000004"
	value9 = "0x0000000000000000000000000000000000000000000000000000000000000009"
)

// traceOf decodes a recorded host trace the way `Instantiate` does.
func traceOf(t *testing.T, recording string) *StylusTrace {
	t.Helper()
	st := &StylusTrace{}
	require.NoError(t, json.Unmarshal([]byte(recording), &st.events))
	return st
}

// hexArg decodes a 0x-prefixed hex literal into the bytes a hook would
// reconstruct from the guest's operands.
func hexArg(t *testing.T, s string) []byte {
	t.Helper()
	var e evmEvent
	require.NoError(t, e.UnmarshalJSON([]byte(
		`{"name":"x","startInk":0,"endInk":0,"args":"`+s+`","outs":"0x"}`)))
	return e.args
}

// storageLoadRecording: the entrypoint, one storage load of slot 5, and the
// return. One host call between the two framing events.
const storageLoadRecording = `[
  {"name":"user_entrypoint","startInk":0,"endInk":0,"args":"0x00000020","outs":"0x"},
  {"name":"storage_load_bytes32","startInk":0,"endInk":0,"args":"` + slot5 + `","outs":"` + value9 + `"},
  {"name":"user_returned","startInk":0,"endInk":0,"args":"0x","outs":"0x00000000"}
]`

// TestAHostCallWithTheSameNameAndDifferentArgumentsFailsConformance: the
// replayed program loads slot 4 where the recorded one loaded slot 5. Same
// hook name, so the name-only comparison this replaced ("TODO: maybe
// validate arguments?") would have served it slot 5's value and called the
// replay a success.
//
// Kills: removing the argument comparison from `consume` (the
// `compareArgs && !argsMatch(...)` branch), or reconstructing
// storage_load_bytes32's arguments as empty.
// Control: the same recording, requested with slot 5, matches and conforms.
func TestAHostCallWithTheSameNameAndDifferentArgumentsFailsConformance(t *testing.T) {
	// Control: the recorded program's own request.
	control := traceOf(t, storageLoadRecording)
	_, err := control.GetEntrypointArg()
	require.NoError(t, err)
	event, err := control.nextHostCall("storage_load_bytes32", hexArg(t, slot5))
	require.NoError(t, err, "the recorded request must match its own recording")
	require.Equal(t, hexArg(t, value9), event.outs, "the matched event is the recorded one")
	_, err = control.GetReturnedValue()
	require.NoError(t, err)
	report := control.Finish()
	require.Equal(t, VerdictConforming, report.Verdict)
	require.Equal(t, 1, report.HostCallsMatched)
	require.Equal(t, 3, report.EventsConsumed)
	require.Nil(t, report.Failure)

	// Arm: same name, different argument.
	st := traceOf(t, storageLoadRecording)
	_, err = st.GetEntrypointArg()
	require.NoError(t, err)
	_, err = st.nextHostCall("storage_load_bytes32", hexArg(t, slot4))
	require.Error(t, err, "a request for slot 4 must not be served slot 5's recorded value")

	var failure *ConformanceFailure
	require.True(t, errors.As(err, &failure), "expected a *ConformanceFailure, got %T: %v", err, err)
	require.Equal(t, 1, failure.CallIndex, "the failure names the recorded event it could not match")
	require.Equal(t, "storage_load_bytes32(args="+slot5+")", failure.Expected)
	require.Equal(t, "storage_load_bytes32(args="+slot4+")", failure.Actual)
	require.Contains(t, failure.Reason, "arguments differ")
	require.Contains(t, err.Error(), "call index 1")

	// Vacuity guard: the replay reached the host call and stopped there,
	// so the failure is about that call and not an earlier one.
	require.Equal(t, 1, st.current, "the cursor must not advance past an unmatched call")
	require.Equal(t, 0, st.hostCalls)

	// A diverged replay refuses to keep consuming, and the first failure
	// stays the reported one (not the unconsumed tail it leaves behind).
	_, err = st.GetReturnedValue()
	require.Error(t, err)
	report = st.Finish()
	require.Equal(t, VerdictNonconforming, report.Verdict)
	require.Equal(t, "divergent", report.ValidationStatus)
	require.Equal(t, 1, report.Failure.CallIndex)
	require.Contains(t, report.Failure.Reason, "arguments differ")
}

// TestPayForMemoryGrowMatchesBothRecordedWidthsByValue: Nitro's tracer
// records pay_for_memory_grow's page count as a u16 ("0x0000" in the
// recorded traces in reach), narrowed from the hostio's u32 operand. The
// hook reconstructs the u32; a u16 recording matches it only for the same
// value, and a u32 recording matches by plain equality.
//
// Kills: dropping the width case from `argsMatch` (the u16 arm fails), and
// comparing only the low bytes regardless of the high ones (the 0x10000
// arm passes when it must not).
// Control: a u32 recording matches by plain byte equality.
func TestPayForMemoryGrowMatchesBothRecordedWidthsByValue(t *testing.T) {
	cases := []struct {
		recorded, requested string
		match               bool
	}{
		{"0x00000000", "0x00000000", true}, // control: the operand's own width
		{"0x0000", "0x00000000", true},     // the recorded traces' width
		{"0x0003", "0x00000003", true},
		{"0x0003", "0x00000004", false}, // same width rule, different value
		{"0x0000", "0x00010000", false}, // only the low half agrees
		{"0x00000003", "0x00000004", false},
	}
	for _, c := range cases {
		got := argsMatch("pay_for_memory_grow", hexArg(t, c.recorded), hexArg(t, c.requested))
		require.Equal(t, c.match, got, "recorded %s, requested %s", c.recorded, c.requested)
	}
	// The width rule is pay_for_memory_grow's alone.
	require.False(t, argsMatch("storage_flush_cache", hexArg(t, "0x0000"), hexArg(t, "0x00000000")))
}

// TestStorageFlushCacheRecordsItsFlagAsABoolean: Nitro converts the flag
// operand with `clear != 0` and records `clear as u8`, so every non-zero
// operand is recorded as 0x01. A reconstruction that took the operand's low
// byte would call a program that passes 2 (or 256) nonconforming against a
// recording of the same call.
//
// Kills: reconstructing the flag as `byte(operand)` (the 2 and 256 rows
// fail), and recording a non-zero flag as anything but 0x01.
// Control: the 0 and 1 operands, the values the Stylus SDK passes, record
// as themselves and match recordings of them.
func TestStorageFlushCacheRecordsItsFlagAsABoolean(t *testing.T) {
	cases := []struct {
		operand  uint64
		recorded string
	}{
		{0, "0x00"}, // control
		{1, "0x01"}, // control
		{2, "0x01"},
		{256, "0x01"}, // low byte 0, still true
		{0xffffffff, "0x01"},
	}
	for _, c := range cases {
		got := storageFlushCacheArgs(nil, []uint64{c.operand})
		require.Equal(t, hexArg(t, c.recorded), got, "operand %d", c.operand)
		require.True(t, argsMatch("storage_flush_cache", hexArg(t, c.recorded), got),
			"operand %d must match a recording of %s", c.operand, c.recorded)
	}
	// Negative control: a clear-and-flush is not a plain flush.
	require.False(t, argsMatch("storage_flush_cache", hexArg(t, "0x00"),
		storageFlushCacheArgs(nil, []uint64{1})))
}

// TestUnconsumedEventsAtExitFailConformance: the replay stops after the
// first of two recorded host calls. Everything it requested matched, so the
// only evidence of divergence is what it never asked for.
//
// Kills: removing the unconsumed-events check from `Finish` (the arm then
// reports conforming, since one host call matched).
// Control: the same recording, consumed to the end, conforms.
func TestUnconsumedEventsAtExitFailConformance(t *testing.T) {
	const recording = `[
	  {"name":"read_args","startInk":0,"endInk":0,"args":"0x","outs":"0xca1d209d"},
	  {"name":"storage_load_bytes32","startInk":0,"endInk":0,"args":"` + slot5 + `","outs":"` + value9 + `"}
	]`

	control := traceOf(t, recording)
	_, err := control.nextHostCall("read_args", []byte{})
	require.NoError(t, err)
	_, err = control.nextHostCall("storage_load_bytes32", hexArg(t, slot5))
	require.NoError(t, err)
	report := control.Finish()
	require.Equal(t, VerdictConforming, report.Verdict)
	require.Equal(t, 2, report.EventsConsumed)

	st := traceOf(t, recording)
	_, err = st.nextHostCall("read_args", []byte{})
	require.NoError(t, err)
	// Vacuity guard: the arm is not a zero-call replay, so its verdict
	// cannot come from the "nothing compared" rule.
	require.Equal(t, 1, st.hostCalls)

	report = st.Finish()
	require.Equal(t, VerdictNonconforming, report.Verdict)
	require.Equal(t, 1, report.EventsConsumed)
	require.Equal(t, 2, report.EventsRecorded)
	require.NotNil(t, report.Failure)
	require.Equal(t, 1, report.Failure.CallIndex, "names the first event never requested")
	require.Equal(t, "storage_load_bytes32(args="+slot5+")", report.Failure.Expected)
	require.Equal(t, nothingRequested, report.Failure.Actual)
	require.Contains(t, report.Failure.Reason, "1 of 2 recorded events")

	// A call past the end of the recording is the mirror image, and fails
	// at the request rather than at exit.
	past := traceOf(t, recording)
	_, _ = past.nextHostCall("read_args", []byte{})
	_, _ = past.nextHostCall("storage_load_bytes32", hexArg(t, slot5))
	_, err = past.nextHostCall("write_result", []byte{0x2a})
	require.Error(t, err)
	require.Contains(t, err.Error(), "call index 2")
	require.Contains(t, err.Error(), nothingRecorded)
	require.Equal(t, VerdictNonconforming, past.Finish().Verdict)
}

// TestAReplayThatComparesNothingIsUnverified: a replay that consumed no
// host call has compared nothing, and must say so rather than conform.
// That holds for an empty recording, and for one holding only the two
// framing events, which the runner consumes and the program never
// requests.
//
// Kills: deleting the `hostCalls == 0` case in `Finish` (both arms report
// conforming), and counting framing events as host calls (the framing arm
// reports conforming).
// Controls: the same framing plus one matched host call conforms; and a
// recording WITH a host call replayed by a program that makes none is
// nonconforming, not unverified — "nothing compared" is a property of the
// recording and the replay together, never a way for a program that
// skipped every call to escape a divergence.
func TestAReplayThatComparesNothingIsUnverified(t *testing.T) {
	empty := traceOf(t, `[]`)
	report := empty.Finish()
	require.Equal(t, VerdictUnverified, report.Verdict)
	require.Equal(t, "unchecked", report.ValidationStatus)
	require.Equal(t, 0, report.EventsRecorded)
	require.Nil(t, report.Failure)

	framing := traceOf(t, `[
	  {"name":"user_entrypoint","startInk":0,"endInk":0,"args":"0x00000000","outs":"0x"},
	  {"name":"user_returned","startInk":0,"endInk":0,"args":"0x","outs":"0x00000000"}
	]`)
	_, err := framing.GetEntrypointArg()
	require.NoError(t, err)
	_, err = framing.GetReturnedValue()
	require.NoError(t, err)
	report = framing.Finish()
	require.Equal(t, VerdictUnverified, report.Verdict)
	// Vacuity guard: the replay ran to the end of the recording, so the
	// verdict is about a complete replay and not one that stopped early.
	require.Equal(t, 2, report.EventsConsumed)
	require.Equal(t, 2, report.EventsRecorded)
	require.Equal(t, 0, report.HostCallsMatched)
	require.Nil(t, report.Failure)
	require.True(t, strings.Contains(report.Summary(), "unverified"), report.Summary())

	// Control: one compared host call is a verdict from the comparison.
	control := traceOf(t, storageLoadRecording)
	_, _ = control.GetEntrypointArg()
	_, err = control.nextHostCall("storage_load_bytes32", hexArg(t, slot5))
	require.NoError(t, err)
	_, _ = control.GetReturnedValue()
	require.Equal(t, VerdictConforming, control.Finish().Verdict)

	// Negative control: the recording has a host call, the replay makes
	// none and goes straight to returning.
	skipped := traceOf(t, storageLoadRecording)
	_, _ = skipped.GetEntrypointArg()
	_, err = skipped.GetReturnedValue()
	require.Error(t, err, "requesting the return while a host call is outstanding must fail")
	report = skipped.Finish()
	require.Equal(t, VerdictNonconforming, report.Verdict)
	require.Equal(t, 0, report.HostCallsMatched)
	require.Equal(t, 1, report.Failure.CallIndex)
	require.Contains(t, report.Failure.Reason, "names differ")
}
