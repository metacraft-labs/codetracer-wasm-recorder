package stylus

// Host-trace conformance: the verdict a Stylus replay reaches about whether
// the replayed (debug) program made the host calls the recorded execution
// made.
//
// A Stylus replay re-executes a debug build of the contract while serving
// its host calls from a host trace recorded by Nitro's tracer. The replay is
// about the deployed program only if the two programs took the same path,
// and the recorded host-call sequence is the evidence available for every
// transaction: a substituted binary that diverges requests a different
// call, in a different order, or with different arguments. This file holds
// the verdict vocabulary and its machine-readable form; the comparison
// itself is in stylus_trace.go (`consume`, `Finish`).
//
// The verdict maps onto the `match | divergent | unchecked` validation
// status a trace consumer reads (ValidationStatus). AGENTS.md,
// "Host-trace conformance", describes the verdict, its sidecar and the
// CLI's exit statuses.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Verdict is the outcome of comparing a replay against its host trace.
type Verdict string

const (
	// VerdictConforming: at least one host call was compared, every call
	// matched the recording by name and arguments, and every recorded event
	// was consumed, in order. Evidence, not proof, that the replayed program
	// took the recorded path.
	VerdictConforming Verdict = "conforming"

	// VerdictNonconforming: the replay and the recording parted somewhere —
	// an unmatched name or arguments, a call past the end of the recording,
	// recorded events left unconsumed, a trap, or a return value that
	// differs. The failure names the call index, the expected (recorded)
	// call and the actual (requested) one.
	VerdictNonconforming Verdict = "nonconforming"

	// VerdictUnverified: the replay completed without a failure but compared
	// no host call at all, so it says nothing about whether the replayed
	// program is the recorded one. Never reported as conforming.
	VerdictUnverified Verdict = "unverified"
)

// ValidationStatus maps the verdict onto the trace manifest's
// `validation.status` vocabulary (`match | divergent | unchecked`).
func (v Verdict) ValidationStatus() string {
	switch v {
	case VerdictConforming:
		return "match"
	case VerdictNonconforming:
		return "divergent"
	default:
		return "unchecked"
	}
}

const (
	// ConformanceFormat is the sidecar's own version token.
	ConformanceFormat = "codetracer-wasm-recorder/stylus-host-trace-conformance@1"

	// ConformanceOracle names this check in the manifest's `validation.oracle`.
	ConformanceOracle = "stylus-host-trace-conformance"

	// ConformanceSidecarName is the file the verdict is written to, beside
	// the `.ct` container, in the run's output directory.
	ConformanceSidecarName = "stylus-host-trace-conformance.json"

	nothingRecorded  = "nothing (the recorded host trace has no further event)"
	nothingRequested = "nothing (the replay ended)"
)

// ConformanceFailure is the first point where the replay and its recording
// parted.
type ConformanceFailure struct {
	// CallIndex is the 0-based position, in the recorded host trace, of the
	// event the replay failed to match. The framing events count: index 0 is
	// the recorded `user_entrypoint`.
	CallIndex int `json:"callIndex"`
	// Expected is the recorded event at CallIndex, as `name(args=0x…)`.
	Expected string `json:"expected"`
	// Actual is what the replayed program requested instead.
	Actual string `json:"actual"`
	// Reason says which comparison failed.
	Reason string `json:"reason"`
}

func (f *ConformanceFailure) Error() string {
	return fmt.Sprintf("stylus host-trace conformance failed at call index %d: %s: "+
		"expected (recorded) %s, actual (requested by the replayed program) %s",
		f.CallIndex, f.Reason, f.Expected, f.Actual)
}

// ConformanceReport is the verdict of one replay, in the form the CLI
// prints and writes to the sidecar. It holds nothing observational (no
// time, no host), so a replay of the same inputs writes the same bytes.
type ConformanceReport struct {
	Format           string              `json:"format"`
	Verdict          Verdict             `json:"verdict"`
	ValidationStatus string              `json:"validationStatus"`
	Oracle           string              `json:"oracle"`
	HostCallsMatched int                 `json:"hostCallsMatched"`
	EventsConsumed   int                 `json:"eventsConsumed"`
	EventsRecorded   int                 `json:"eventsRecorded"`
	Failure          *ConformanceFailure `json:"failure"`
}

// Summary is the one line the CLI prints for every Stylus replay.
func (r ConformanceReport) Summary() string {
	return fmt.Sprintf("stylus host-trace conformance: %s "+
		"(host calls matched: %d, recorded events consumed: %d of %d)",
		r.Verdict, r.HostCallsMatched, r.EventsConsumed, r.EventsRecorded)
}

// WriteSidecar writes the report as JSON to dir/ConformanceSidecarName.
func (r ConformanceReport) WriteSidecar(dir string) error {
	body, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding the conformance verdict: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	path := filepath.Join(dir, ConformanceSidecarName)
	if err := os.WriteFile(path, append(body, '\n'), 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

func describeCall(name string, args []byte) string {
	return fmt.Sprintf("%s(args=%s)", name, hexBytes(args))
}

func describeEvent(e evmEvent) string {
	return describeCall(e.name, e.args)
}
