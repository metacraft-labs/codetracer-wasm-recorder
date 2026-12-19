// stylus_conformance_test.go — the verification tests for Stylus
// host-trace conformance, driven through the real CLI.
//
// A Stylus replay re-executes a debug build of a contract against a host
// trace recorded from the deployed one. It is about the deployed program
// only if both programs made the same host calls, so the replay compares
// every call it serves, name and arguments, consumes the recording to its
// end, and reports a verdict: `conforming`, `nonconforming` (exit 1) or
// `unverified` (exit 3), on stderr and in the `stylus-host-trace-
// conformance.json` sidecar beside the `.ct`.
//
// NO MOCKS. The programs are compiled from Rust during the run
// (stylus_fixtures_test.go), the recordings are host traces in the layout
// Nitro's tracer writes, and every run goes through `doMain` with a real
// output directory, so the verdict asserted is the one a caller reads.
// The recordings are hand-written rather than captured from a chain: the
// property under test is the comparison, and a hand-written recording is
// the only way to know, independently of the code under test, exactly
// which program it is the recording of.
//
// The snake-case names these tests are tracked under:
//
//	test_a_substituted_binary_fails_host_trace_conformance
//	    -> TestASubstitutedBinaryFailsHostTraceConformance
//	test_a_replay_with_nothing_to_compare_is_not_reported_as_conforming
//	    -> TestAReplayWithNothingToCompareIsNotReportedAsConforming
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/internal/stylus"
	"github.com/tetratelabs/wazero/internal/testing/require"
)

const (
	counterTracePath     = "testdata/stylus/counter_trace.json"
	noHostcallsTracePath = "testdata/stylus/no_hostcalls_trace.json"

	slotWord5 = "0x0000000000000000000000000000000000000000000000000000000000000005"
	slotWord4 = "0x0000000000000000000000000000000000000000000000000000000000000004"
)

// stylusReplay is what one `wazero run --stylus` produced.
type stylusReplay struct {
	exitCode int
	stderr   string
	// sidecar is the verdict file decoded as a generic document, so the
	// assertions read the field names a consumer reads rather than this
	// package's own struct tags.
	sidecar map[string]any
}

// runStylusReplay replays wasmPath against tracePath with an output
// directory, and decodes the verdict sidecar it wrote.
func runStylusReplay(t *testing.T, wasmPath, tracePath string) stylusReplay {
	t.Helper()
	outDir := filepath.Join(t.TempDir(), "trace")
	exitCode, stdout, stderr := runMain(t, "", []string{
		"run", "--stylus=" + tracePath, "--out-dir=" + outDir, wasmPath,
	})

	raw, err := os.ReadFile(filepath.Join(outDir, stylus.ConformanceSidecarName))
	require.NoError(t, err, "every Stylus replay with an output directory writes its verdict; "+
		"exit %d\nstdout:\n%s\nstderr:\n%s", exitCode, stdout, stderr)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc), "the verdict sidecar is JSON:\n%s", raw)
	require.Equal(t, stylus.ConformanceFormat, doc["format"])
	require.Equal(t, stylus.ConformanceOracle, doc["oracle"])

	return stylusReplay{exitCode: exitCode, stderr: stderr, sidecar: doc}
}

// num reads a JSON number field as an int.
func (r stylusReplay) num(t *testing.T, field string) int {
	t.Helper()
	v, ok := r.sidecar[field].(float64)
	require.True(t, ok, "sidecar field %q is not a number: %#v", field, r.sidecar[field])
	return int(v)
}

// failure returns the sidecar's failure object, or nil.
func (r stylusReplay) failure(t *testing.T) map[string]any {
	t.Helper()
	if r.sidecar["failure"] == nil {
		return nil
	}
	f, ok := r.sidecar["failure"].(map[string]any)
	require.True(t, ok, "sidecar failure is not an object: %#v", r.sidecar["failure"])
	return f
}

// recordedEvents counts a recording's events and, of those, the host calls
// (everything but the two framing events).
func recordedEvents(t *testing.T, tracePath string) (events, hostCalls int) {
	t.Helper()
	raw, err := os.ReadFile(tracePath)
	require.NoError(t, err)
	var evs []struct {
		Name string `json:"name"`
	}
	require.NoError(t, json.Unmarshal(raw, &evs))
	for _, e := range evs {
		if e.Name != "user_entrypoint" && e.Name != "user_returned" {
			hostCalls++
		}
	}
	return len(evs), hostCalls
}

// vmHookImports lists the `vm_hooks` functions a compiled module imports.
func vmHookImports(t *testing.T, wasmPath string) []string {
	t.Helper()
	bin, err := os.ReadFile(wasmPath)
	require.NoError(t, err)
	ctx := context.Background()
	r := wazero.NewRuntime(ctx)
	defer func() { _ = r.Close(ctx) }()
	compiled, err := r.CompileModule(ctx, bin)
	require.NoError(t, err)
	var names []string
	for _, f := range compiled.ImportedFunctions() {
		if module, name, ok := f.Import(); ok && module == "vm_hooks" {
			names = append(names, name)
		}
	}
	return names
}

// TestASubstitutedBinaryFailsHostTraceConformance replays a deliberately
// different program against the host trace recorded from `counter.rs`. The
// substitute (`counter_substituted.rs`) makes the same five host calls in
// the same order and returns the same result; it differs only in loading
// and caching the neighbouring storage slot. The replay must fail at the
// first such call, naming its index and both calls, and exit non-zero.
//
// Control, in the same run: the correct program consumes the same recording
// exactly — all five host calls matched, all seven events consumed — so the
// failure is attributable to the substitution and not to the recording or
// the harness.
//
// Vacuity guards: the two compiled modules differ; the recording holds the
// five host calls the control is asserted to match; and the substitute got
// exactly as far as the first divergent call (two events consumed, one host
// call matched), so it failed at the substitution and not earlier.
//
// Kills: reverting the argument comparison (`consume` comparing names
// only) — the substitute then conforms and exits 0; reconstructing
// storage_load_bytes32's arguments as empty — the control then fails;
// demoting the failure to a warning (exit 0 on `nonconforming`).
func TestASubstitutedBinaryFailsHostTraceConformance(t *testing.T) {
	t.Setenv("CODETRACER_WASM_RECORDER_OUT_DIR", "")

	original := stylusConformanceFixture(t, "counter")
	substituted := stylusConformanceFixture(t, "counter_substituted")

	originalBin, err := os.ReadFile(original)
	require.NoError(t, err)
	substitutedBin, err := os.ReadFile(substituted)
	require.NoError(t, err)
	require.False(t, bytes.Equal(originalBin, substitutedBin),
		"the substituted binary must be a different program")
	require.Equal(t, 5, len(vmHookImports(t, substituted)),
		"the substitute imports the same five host calls as the original")

	events, hostCalls := recordedEvents(t, counterTracePath)
	require.Equal(t, 7, events)
	require.Equal(t, 5, hostCalls)

	// Control: the recorded program.
	control := runStylusReplay(t, original, counterTracePath)
	require.Equal(t, 0, control.exitCode,
		"the recorded program must conform to its own recording; stderr:\n%s", control.stderr)
	require.Equal(t, "conforming", control.sidecar["verdict"])
	require.Equal(t, "match", control.sidecar["validationStatus"])
	require.Equal(t, hostCalls, control.num(t, "hostCallsMatched"))
	require.Equal(t, events, control.num(t, "eventsConsumed"))
	require.Equal(t, events, control.num(t, "eventsRecorded"))
	require.Nil(t, control.failure(t))
	require.Contains(t, control.stderr,
		"stylus host-trace conformance: conforming (host calls matched: 5, recorded events consumed: 7 of 7)")

	// Arm: the substituted program, same recording.
	sub := runStylusReplay(t, substituted, counterTracePath)
	require.Equal(t, 1, sub.exitCode,
		"a substituted binary is a hard failure, not a warning; stderr:\n%s", sub.stderr)
	require.Equal(t, "nonconforming", sub.sidecar["verdict"])
	require.Equal(t, "divergent", sub.sidecar["validationStatus"])
	require.Equal(t, 1, sub.num(t, "hostCallsMatched"), "read_args matched, then the load diverged")
	require.Equal(t, 2, sub.num(t, "eventsConsumed"))

	failure := sub.failure(t)
	require.NotNil(t, failure, "a nonconforming verdict carries its failure")
	require.Equal(t, float64(2), failure["callIndex"])
	require.Equal(t, "storage_load_bytes32(args="+slotWord5+")", failure["expected"])
	require.Equal(t, "storage_load_bytes32(args="+slotWord4+")", failure["actual"])

	// The error a person reads names the same three things.
	require.Contains(t, sub.stderr, "stylus host-trace conformance failed at call index 2")
	require.Contains(t, sub.stderr, "expected (recorded) storage_load_bytes32(args="+slotWord5+")")
	require.Contains(t, sub.stderr,
		"actual (requested by the replayed program) storage_load_bytes32(args="+slotWord4+")")
	require.Contains(t, sub.stderr, "stylus host-trace conformance: nonconforming")
}

// TestAReplayWithNothingToCompareIsNotReportedAsConforming replays a
// program that makes no host calls against a recording with none. The
// replay completes and nothing disagrees, and the verdict is still
// `unverified`, with its own exit status, never `conforming`: a check that
// compared nothing has shown nothing.
//
// Control: a program that makes several host calls, against its recording,
// gets a verdict from the comparison (`conforming`, exit 0), so the
// `unverified` verdict is attributable to the absence of calls.
//
// Negative control: the call-free program against the recording that HAS
// host calls is `nonconforming`, not `unverified`, so the verdict depends
// on the recording and the replay together and a program cannot escape a
// divergence by making no calls.
//
// Vacuity guards: the call-free module imports nothing from `vm_hooks`, so
// "makes no host calls" holds by construction; and its replay consumed the
// whole recording (2 of 2 events), so it is a completed replay and not one
// that stopped early.
//
// Kills: removing the `hostCalls == 0` case from `StylusTrace.Finish` (the
// verdict becomes `conforming`, exit 0); returning 0 for an `unverified`
// verdict; mapping `unverified` to the manifest status `match`.
func TestAReplayWithNothingToCompareIsNotReportedAsConforming(t *testing.T) {
	t.Setenv("CODETRACER_WASM_RECORDER_OUT_DIR", "")

	noCalls := stylusConformanceFixture(t, "no_hostcalls")
	counter := stylusConformanceFixture(t, "counter")

	require.Equal(t, 0, len(vmHookImports(t, noCalls)),
		"no_hostcalls must import no host call at all")
	require.Equal(t, 5, len(vmHookImports(t, counter)))

	events, hostCalls := recordedEvents(t, noHostcallsTracePath)
	require.Equal(t, 2, events)
	require.Equal(t, 0, hostCalls)

	// Arm: nothing to compare.
	unverified := runStylusReplay(t, noCalls, noHostcallsTracePath)
	require.Equal(t, 3, unverified.exitCode,
		"nothing to compare has its own exit status; stderr:\n%s", unverified.stderr)
	require.Equal(t, "unverified", unverified.sidecar["verdict"])
	require.Equal(t, "unchecked", unverified.sidecar["validationStatus"])
	require.Equal(t, 0, unverified.num(t, "hostCallsMatched"))
	require.Equal(t, 2, unverified.num(t, "eventsConsumed"))
	require.Equal(t, 2, unverified.num(t, "eventsRecorded"))
	require.Nil(t, unverified.failure(t), "nothing disagreed; the verdict is about absence")
	require.Contains(t, unverified.stderr,
		"stylus host-trace conformance: unverified (host calls matched: 0, recorded events consumed: 2 of 2)")
	require.False(t, strings.Contains(unverified.stderr, "conformance: conforming"),
		"an unverified replay must never be reported as conforming; stderr:\n%s", unverified.stderr)

	// Control: several host calls, a verdict from the comparison.
	control := runStylusReplay(t, counter, counterTracePath)
	require.Equal(t, 0, control.exitCode, "stderr:\n%s", control.stderr)
	require.Equal(t, "conforming", control.sidecar["verdict"])
	require.Equal(t, 5, control.num(t, "hostCallsMatched"))

	// Negative control: no calls against a recording that has them.
	skipped := runStylusReplay(t, noCalls, counterTracePath)
	require.Equal(t, 1, skipped.exitCode, "stderr:\n%s", skipped.stderr)
	require.Equal(t, "nonconforming", skipped.sidecar["verdict"])
	require.Equal(t, 0, skipped.num(t, "hostCallsMatched"))
	failure := skipped.failure(t)
	require.NotNil(t, failure)
	require.Equal(t, float64(1), failure["callIndex"],
		"the first recorded host call is the one the program never made")
}
