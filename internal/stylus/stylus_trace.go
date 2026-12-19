package stylus

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

type evmEvent struct {
	name     string
	startInk uint64
	endInk   uint64
	args     []byte
	outs     []byte
}

func (e *evmEvent) UnmarshalJSON(data []byte) error {
	// An event that is not a JSON object leaves `obj` nil, and every field
	// check below would then misreport it as a missing "name"; the decoder's
	// own error says what was found instead.
	var obj map[string]interface{}
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}

	var ok bool
	e.name, ok = obj["name"].(string)
	if !ok {
		return fmt.Errorf("name is not string")
	}

	num, ok := obj["startInk"].(float64)
	if !ok {
		return fmt.Errorf("startInk is not a number")
	}

	e.startInk = uint64(num)

	num, ok = obj["endInk"].(float64)
	if !ok {
		return fmt.Errorf("endInk is not float64")
	}
	e.endInk = uint64(num)

	argString, ok := obj["args"].(string)
	if !ok || !strings.HasPrefix(argString, "0x") {
		return fmt.Errorf("args is not string, starting with 0x")
	}

	var err error
	e.args, err = hex.DecodeString(argString[2:])
	if err != nil {
		return fmt.Errorf("args is invalid hex string: %v", err)
	}

	outString, ok := obj["outs"].(string)
	if !ok || !strings.HasPrefix(outString, "0x") {
		return fmt.Errorf("outs is not string, starting with 0x")
	}

	e.outs, err = hex.DecodeString(outString[2:])
	if err != nil {
		return fmt.Errorf("outs is invalid hex string: %v", err)
	}

	return nil
}

type StylusTrace struct {
	events  []evmEvent
	current int

	// hostCalls counts the host calls the replayed program made that were
	// compared against the recording and matched it, name and arguments.
	// The two framing events, `user_entrypoint` and `user_returned`, are
	// not host calls: the runner consumes them, not the program, and they
	// are never counted here. A replay whose count stays at zero compared
	// nothing, and Finish reports it `unverified`.
	hostCalls int

	// returnedIndex is the position of the `user_returned` event that
	// GetReturnedValue consumed, so a return-value mismatch can name it.
	returnedIndex int

	// failure is the FIRST conformance failure of the replay. Later
	// failures are consequences of it (a trap unwinding the entrypoint,
	// an unconsumed tail) and never overwrite it, so the report names the
	// call where the replay and the recording first parted.
	failure *ConformanceFailure

	// errorRecord receives EventKindError special events when an EVM-trace /
	// wasm-execution mismatch panics out of a Stylus host hook.  Populated by
	// exportSylusFunctions.  It is an `eventSink`, not a bare
	// `tracewriter.TraceRecorder`, so the zero value (recorder disabled, or
	// trace export off) is *usable* and silently discards rather than
	// dereferencing nil.  See CTFS audit section 1.60.
	errorRecord eventSink
}

// nextHostCall matches one host call the replayed program made against the
// next recorded event, by name AND by arguments, and returns that event so
// the hook can replay its outputs.
//
// `args` is the byte string the hook reconstructed from the call's own
// operands in the layout Nitro's tracer records (see the layout notes above
// `noArgs` in stylus_funcs.go). A mismatch in either the name or the arguments is
// a conformance failure: the program asked the host for something the
// recorded execution did not, so the outputs about to be replayed do not
// answer the question it asked.
func (st *StylusTrace) nextHostCall(name string, args []byte) (evmEvent, error) {
	event, err := st.consume(name, args, true)
	if err != nil {
		return evmEvent{}, err
	}
	st.hostCalls++
	return event, nil
}

// consume advances the replay cursor over one recorded event, after
// checking it against what the replay requested. compareArgs is false only
// for the framing events, whose `args` are inputs to the replay rather than
// requests the program made.
func (st *StylusTrace) consume(name string, args []byte, compareArgs bool) (evmEvent, error) {
	fmt.Printf("Current event requested: %v (%v/%v)\n", name, st.current+1, len(st.events))

	// Once the replay has diverged, every later event is unattributable:
	// refuse rather than keep consuming a sequence that no longer lines up.
	if st.failure != nil {
		return evmEvent{}, st.failure
	}

	index := st.current
	requested := describeCall(name, args)
	if !compareArgs {
		requested = name
	}

	if index >= len(st.events) {
		return evmEvent{}, st.fail(index, nothingRecorded, requested,
			"the replayed program requested a host call the recording does not have")
	}

	recorded := st.events[index]
	if recorded.name != name {
		return evmEvent{}, st.fail(index, describeEvent(recorded), requested,
			"the host call names differ")
	}
	if compareArgs && !argsMatch(name, recorded.args, args) {
		return evmEvent{}, st.fail(index, describeEvent(recorded), requested,
			"the host call arguments differ")
	}

	st.current++
	return recorded, nil
}

// argsMatch compares recorded and requested arguments byte for byte, with
// one exception: Nitro's tracer records `pay_for_memory_grow`'s page count
// as a u16 while the hook reconstructs the hostio's u32 operand (see
// payForMemoryGrowArgs), so a 2-byte recording matches a request whose
// 4-byte value fits in 16 bits and has the same value. The VALUE is still
// compared exactly; only the recorded width differs.
func argsMatch(name string, recorded, requested []byte) bool {
	if name == "pay_for_memory_grow" && len(recorded) == 2 && len(requested) == 4 {
		return requested[0] == 0 && requested[1] == 0 && bytes.Equal(recorded, requested[2:])
	}
	return bytes.Equal(recorded, requested)
}

// fail records the first conformance failure and returns it. A failure
// already recorded wins: see the `failure` field.
func (st *StylusTrace) fail(index int, expected, actual, reason string) *ConformanceFailure {
	if st.failure == nil {
		st.failure = &ConformanceFailure{
			CallIndex: index,
			Expected:  expected,
			Actual:    actual,
			Reason:    reason,
		}
	}
	return st.failure
}

// Fail records a conformance failure the caller detected outside a host
// call — the entrypoint trapped, or the module has no entrypoint — at the
// current position of the replay. `actual` says what the replay did
// instead of the recorded event. It does nothing when a failure is already
// recorded, because that earlier failure is the cause of this one.
func (st *StylusTrace) Fail(actual, reason string) {
	expected := nothingRecorded
	if st.current < len(st.events) {
		expected = describeEvent(st.events[st.current])
	}
	st.fail(st.current, expected, actual, reason)
}

// FailReturnedValue records that the entrypoint returned something other
// than the recorded `user_returned` status. It names the `user_returned`
// event GetReturnedValue consumed.
func (st *StylusTrace) FailReturnedValue(recorded uint64, results []uint64) {
	st.fail(st.returnedIndex,
		fmt.Sprintf("user_returned(status=%d)", recorded),
		fmt.Sprintf("the entrypoint returned %v", results),
		"the entrypoint's return value differs from the recorded one")
}

// Finish closes the replay and computes its host-trace conformance verdict.
//
// Events left unconsumed are a failure: the recording shows the program
// asking the host for things the replayed program never asked for, which a
// substituted binary that stopped early, or skipped a branch, would do.
//
// The verdict is `nonconforming` on any failure, `unverified` when the
// replay completed but compared no host call at all, and `conforming` only
// when at least one host call was compared and every recorded event was
// consumed in order with nothing unmatched. A replay with nothing to compare
// is never conforming: a program that makes no host calls would otherwise
// "conform" to any recording that has none, which is no evidence about the
// program at all: a check over an empty set passes by construction.
func (st *StylusTrace) Finish() ConformanceReport {
	if st.failure == nil && st.current < len(st.events) {
		left := len(st.events) - st.current
		st.fail(st.current, describeEvent(st.events[st.current]), nothingRequested,
			fmt.Sprintf("%d of %d recorded events were never requested by the replay",
				left, len(st.events)))
	}

	verdict := VerdictConforming
	switch {
	case st.failure != nil:
		verdict = VerdictNonconforming
	case st.hostCalls == 0:
		verdict = VerdictUnverified
	}

	return ConformanceReport{
		Format:           ConformanceFormat,
		Verdict:          verdict,
		ValidationStatus: verdict.ValidationStatus(),
		Oracle:           ConformanceOracle,
		HostCallsMatched: st.hostCalls,
		EventsConsumed:   st.current,
		EventsRecorded:   len(st.events),
		Failure:          st.failure,
	}
}

func (st *StylusTrace) GetEntrypointArg() (uint64, error) {
	event, err := st.consume("user_entrypoint", nil, false)
	if err != nil {
		return 0, err
	}

	arg, err := byteArrToU32(event.args)
	if err != nil {
		st.fail(st.current-1, describeEvent(event), "user_entrypoint",
			fmt.Sprintf("the recorded entrypoint argument is not a u32: %v", err))
		return 0, err
	}
	return uint64(arg), nil
}

func (st *StylusTrace) GetReturnedValue() (uint64, error) {
	event, err := st.consume("user_returned", nil, false)
	if err != nil {
		return 0, err
	}
	st.returnedIndex = st.current - 1

	res, err := byteArrToU32(event.outs)
	if err != nil {
		st.fail(st.returnedIndex, describeEvent(event), "user_returned",
			fmt.Sprintf("the recorded return status is not a u32: %v", err))
		return 0, err
	}
	return uint64(res), nil
}

func byteArrToU32(arr []byte) (uint32, error) {
	if len(arr) != 4 {
		return 0, fmt.Errorf("not bytes of u32")
	}

	result := uint32(0)
	for _, byte := range arr {
		result <<= 8
		result += uint32(byte)
	}

	return result, nil
}
