package boundarylog

// Edge cases of the boundary-log contract that the scenario tests straddle
// without landing on: import indices with more than one digit, a `LEAVE`
// marker that names the wrong import, a host-state mutation of a global the
// initial state does not declare mutable, an empty quiescent-point range, and
// a stream that ends on a value run no crossing claims.
//
// NO MOCKS, as in the rest of the package: recordings are produced by the
// same `recordingBuilder` that is pinned against the real browser output,
// encoded as the CTBL boundary log, and decoded by the real decoder.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/internal/testing/require"
)

// importCrossings returns the import crossings of a recording, in call order.
func importCrossings(rec *Recording) []Crossing {
	var out []Crossing
	for _, c := range rec.Crossings {
		if c.Kind == CrossingImport {
			out = append(out, c)
		}
	}
	return out
}

// TestImportIndicesAreDecimal: an import index is spelled in decimal both in
// the value-run label (`import #<n>:arg0`) and in the realm marker (`wasm
// import #<n>`). Every other recording in this package uses single-digit
// indices, which read the same in any base from 10 up; a module with more than
// ten imports does not.
func TestImportIndicesAreDecimal(t *testing.T) {
	b := newRecordingBuilder("many-imports")
	b.export("run", 0, "/src/lib.rs", 3, []jsValue{jsInt(1)}, []jsValue{jsInt(2)}, func() {
		// A value-carrying import: recovered from its value runs, its
		// markers adopting the crossing they bracket.
		b.importCall(10, "/src/lib.rs", 3, []jsValue{jsInt(7)}, []jsValue{jsInt(8)})
		// A `() -> ()` import: its realm markers are its only trace.
		b.importCall(12, "/src/lib.rs", 3, nil, nil)
		b.importCall(19, "/src/lib.rs", 3, nil, []jsValue{jsInt(9)})
	})
	rec, err := DecodeRecording(b.log(), "many-imports")
	require.NoError(t, err)

	imports := importCrossings(rec)
	require.Equal(t, 3, len(imports))
	require.Equal(t, uint32(10), imports[0].Index)
	require.Equal(t, []rawValue{{"Int", "7"}}, imports[0].Args)
	require.Equal(t, []rawValue{{"Int", "8"}}, imports[0].Results)
	require.Equal(t, uint32(12), imports[1].Index)
	require.Equal(t, 0, len(imports[1].Args))
	require.Equal(t, uint32(19), imports[2].Index)
	require.Equal(t, []rawValue{{"Int", "9"}}, imports[2].Results)
	require.True(t, rec.MarkersIdentifyImports)

	idx, ok := parseImportLabel("import #10")
	require.True(t, ok)
	require.Equal(t, uint32(10), idx)
	idx, ok = parseImportLabel(importLabel(4096))
	require.True(t, ok)
	require.Equal(t, uint32(4096), idx)
}

// TestALeaveMarkerNamingAnotherImportIsRefused: the `ENTER` and `LEAVE`
// markers of one import crossing are emitted by the same splice around one
// call instruction, so a `LEAVE` that names a different import than the one
// open is a recording whose crossing structure would have to be guessed at.
// It is refused (spec §8) rather than closing whatever import happens to be
// innermost.
func TestALeaveMarkerNamingAnotherImportIsRefused(t *testing.T) {
	b := newRecordingBuilder("crossed-markers")
	b.export("run", 0, "/src/lib.rs", 3, []jsValue{jsInt(1)}, []jsValue{jsInt(2)}, func() {
		pid := b.pathID("/src/lib.rs")
		b.values(pid, 3, "import #1", "arg", []jsValue{jsInt(5)})
		b.marker("recv", "wasm import #1", "")
		b.values(pid, 3, "import #1", "ret", []jsValue{jsInt(6)})
		b.marker("send", "wasm import #2", "")
	})
	_, err := DecodeRecording(b.log(), "crossed-markers")
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "closes import #2"), "got: %v", err)
}

// TestTopLevelExportsExcludeNestedCrossings: the calls replay drives are the
// exports the host initiated directly (spec §6.4). An export re-entered from a
// host callback, at any depth, is not one of them, and neither is an import.
func TestTopLevelExportsExcludeNestedCrossings(t *testing.T) {
	rec := &Recording{Crossings: []Crossing{
		{Seq: 0, Depth: 0, Kind: CrossingExport, Name: "outer"},
		{Seq: 1, Depth: 1, Kind: CrossingImport, Index: 0},
		{Seq: 2, Depth: 2, Kind: CrossingExport, Name: "callback"},
		{Seq: 3, Depth: 0, Kind: CrossingExport, Name: "next"},
	}}
	var top, nested []string
	for _, c := range rec.TopLevelExports() {
		top = append(top, c.Name)
	}
	for _, c := range rec.NestedExports() {
		nested = append(nested, c.Name)
	}
	require.Equal(t, []string{"outer", "next"}, top)
	require.Equal(t, []string{"callback"}, nested)
}

// TestDivergenceErrorCarriesItsDetail: the optional Detail of a divergence is
// part of the message the user sees, on a line of its own, and an absent one
// leaves no empty line behind.
func TestDivergenceErrorCarriesItsDetail(t *testing.T) {
	base := DivergenceError{
		What: "import argument", Where: "crossing #3",
		Recorded: "i32 5", Actual: "i32 6",
	}
	withDetail := base
	withDetail.Detail = "the import was called with a different pointer"

	msg := withDetail.Error()
	require.True(t, strings.Contains(msg, "import argument mismatch at crossing #3"), msg)
	require.True(t, strings.Contains(msg, "  recorded: i32 5\n  actual:   i32 6\n  "+withDetail.Detail+"\n"), msg)

	msg = base.Error()
	require.True(t, strings.Contains(msg, "  actual:   i32 6\n\nA divergence means"), msg)
}

// stateWithGlobals is a host-state document whose initial state declares
// `globals` and whose one mutation, after crossing 2, sets env.<set> — the
// shape of the validator's input, without a memory to describe.
func stateWithGlobals(set string, globals ...map[string]any) map[string]any {
	gs := make([]any, len(globals))
	for i, g := range globals {
		gs[i] = g
	}
	return map[string]any{
		"version": 1,
		"initial": map[string]any{"globals": gs},
		"mutations": []any{map[string]any{
			"afterCrossing": 2,
			"globalSets": []any{map[string]any{
				"module": "env", "name": set, "type": "i32", "value": "9",
			}},
		}},
	}
}

func i32Global(name string, mutable bool) map[string]any {
	return map[string]any{
		"module": "env", "name": name, "type": "i32", "mutable": mutable, "value": "5",
	}
}

// TestHostStateMutabilityIsLookedUpByModuleAndName: §3.4 lets the host assign
// only a mutable imported global the §3.3 initial state declares. The
// declaration that decides is the one naming the same module AND the same
// global — not merely another global of the same module — and a global the
// initial state does not declare at all cannot be assigned.
func TestHostStateMutabilityIsLookedUpByModuleAndName(t *testing.T) {
	t.Run("a mutable global declared after an immutable sibling", func(t *testing.T) {
		dir := hostStateRecording(t, stateWithGlobals("counter",
			i32Global("fixed", false), i32Global("counter", true)))
		_, err := LoadRecording(dir)
		require.NoError(t, err)
	})
	t.Run("an immutable global declared after a mutable sibling", func(t *testing.T) {
		dir := hostStateRecording(t, stateWithGlobals("fixed",
			i32Global("counter", true), i32Global("fixed", false)))
		_, err := LoadRecording(dir)
		require.Error(t, err)
		require.True(t, strings.Contains(err.Error(), "env.fixed"), "got: %v", err)
		require.True(t, strings.Contains(err.Error(), "mutable imported global"), "got: %v", err)
	})
	t.Run("an undeclared global", func(t *testing.T) {
		dir := hostStateRecording(t, stateWithGlobals("elsewhere", i32Global("counter", true)))
		_, err := LoadRecording(dir)
		require.Error(t, err)
		require.True(t, strings.Contains(err.Error(), "env.elsewhere"), "got: %v", err)
		require.True(t, strings.Contains(err.Error(), "mutable imported global"), "got: %v", err)
	})
}

// TestAnEmptyPointRangeDrivesNoCalls: replay drives the half-open range
// [FromPoint, ToPoint) of top-level calls, so a range whose ends coincide is
// valid and empty. The final quiescent point in particular is a legal seek
// target — the point after the last exported call returned — and seeking to
// it with no ToPoint resolves to exactly that range.
func TestAnEmptyPointRangeDrivesNoCalls(t *testing.T) {
	b := newRecordingBuilder("three-calls")
	for _, a := range [][2]int32{{42, 100}, {7, 3}, {1000, 1}} {
		b.export("compute_balance", 1, "/src/lib.rs", 71,
			[]jsValue{jsInt(a[0]), jsInt(a[1])},
			[]jsValue{jsInt(a[0]*10 + a[1]*2)}, nil)
	}
	rec, err := DecodeRecording(b.log(), "three-calls")
	require.NoError(t, err)
	require.Equal(t, 3, len(rec.TopLevelExports()))

	ctx := context.Background()
	bin, err := os.ReadFile(balanceCalcWasm)
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		from, to int
		want     int
	}{
		{"an interior point", 1, 1, 1},
		{"the final point, ToPoint defaulted", 3, 0, 3},
		{"the final point, ToPoint explicit", 3, 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
			defer func() { _ = rt.Close(ctx) }()
			compiled, err := rt.CompileModule(ctx, bin)
			require.NoError(t, err)

			resumed := 0
			var points []int
			res, err := Replay(ctx, Options{
				Runtime:      rt,
				Compiled:     compiled,
				Recording:    rec,
				ModuleConfig: wazero.NewModuleConfig().WithStartFunctions(),
				FromPoint:    tc.from,
				ToPoint:      tc.to,
				Resume:       func(api.Module) error { resumed++; return nil },
				AtQuiescentPoint: func(point int, _ api.Module) error {
					points = append(points, point)
					return nil
				},
			})
			require.NoError(t, err)
			require.Equal(t, 0, res.ExportCalls)
			require.Equal(t, tc.want, res.FromPoint)
			require.Equal(t, tc.want, res.ToPoint)
			require.Equal(t, 1, resumed)
			require.Equal(t, []int{tc.want}, points)
		})
	}
}

// TestAStrayValueRunAtTheEndOfAStreamIsAnError: a stream that ends — `End`
// frame and all — on a result run no open crossing claims is a recording whose
// Call/Return bracketing and value bindings disagree. That is a malformed
// recording, the same verdict the batch parser reaches, and not a truncation:
// truncations are reported as benign prefixes, and nothing was cut off here.
func TestAStrayValueRunAtTheEndOfAStreamIsAnError(t *testing.T) {
	b := newRecordingBuilder("stray")
	b.export("run", 0, "/src/x.wat", 1, []jsValue{jsInt(1)}, []jsValue{jsInt(2)}, nil)
	b.values(b.pathID("/src/x.wat"), 1, "run", "ret", []jsValue{jsInt(3)})
	raw := b.log()

	_, batchErr := DecodeRecording(raw, "stray")
	require.Error(t, batchErr)
	require.True(t, strings.Contains(batchErr.Error(), "has no matching open export frame"),
		"got: %v", batchErr)

	// Drained with a bound rather than through `collectGroups`: a reader that
	// never reports the end of the stream must fail this test, not hang it.
	r := NewStreamReader(bytes.NewReader(raw))
	groups := 0
	var err error
	for i := 0; i < 8 && err == nil; i++ {
		var g []Crossing
		if g, err = r.NextGroup(); err == nil {
			require.Equal(t, 1, len(g), "group %d", i)
			groups++
		}
	}
	require.Error(t, err)
	require.False(t, errors.Is(err, io.EOF), "the stream was accepted as cleanly ended")
	_, isTrunc := IsTruncation(err)
	require.False(t, isTrunc, "a malformed recording was reported as a truncation: %v", err)
	require.True(t, strings.Contains(err.Error(), "has no matching open export frame"),
		"got: %v", err)
	require.Equal(t, 1, groups, "the complete call before the stray run is still delivered")
}
