// Unit tests for the slice bookkeeping that `internal/boundarylog`'s
// end-to-end slice tests cannot reach.
//
// NO MOCKS. `checkTiling` is a pure function over the manifest records
// `SliceWriter` builds, so these tests hand it those records directly. That is
// the only way to exercise it at all: `SliceWriter.AtQuiescentPoint` opens each
// slice at the exact point the previous one was sealed at and refuses a point
// that does not advance, so a gap or an overlap cannot be produced through the
// public API. A defensive check no test can reach is indistinguishable from one
// that does not work, which is why these exist.
package wasmsnapshot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero/internal/boundarylog"
	"github.com/tetratelabs/wazero/internal/testing/require"
)

func TestTilingAcceptsAPartition(t *testing.T) {
	require.NoError(t, checkTiling(nil))
	require.NoError(t, checkTiling([]SliceInfo{
		{Index: 0, BasePoint: 0, EndPoint: 2},
	}))
	require.NoError(t, checkTiling([]SliceInfo{
		{Index: 0, BasePoint: 0, EndPoint: 2},
		{Index: 1, BasePoint: 2, EndPoint: 4},
		{Index: 2, BasePoint: 4, EndPoint: 5},
	}))
}

// TestTilingRejectsAGap: slice 1 starting past slice 0's end would lose the
// exported calls in between, and no consumer of the manifest could tell.
func TestTilingRejectsAGap(t *testing.T) {
	err := checkTiling([]SliceInfo{
		{Index: 0, BasePoint: 0, EndPoint: 2},
		{Index: 1, BasePoint: 3, EndPoint: 5},
	})
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "does not tile"), err.Error())
	require.True(t, strings.Contains(err.Error(), "starts at quiescent point 3"), err.Error())
}

// TestTilingRejectsAnOverlap: slice 1 starting before slice 0's end would
// materialise the same calls twice.
func TestTilingRejectsAnOverlap(t *testing.T) {
	err := checkTiling([]SliceInfo{
		{Index: 0, BasePoint: 0, EndPoint: 3},
		{Index: 1, BasePoint: 2, EndPoint: 5},
	})
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "does not tile"), err.Error())
	require.True(t, strings.Contains(err.Error(), "ended at 3"), err.Error())
}

// TestSliceContainerNaming pins the relationship between the program name a
// slice's trace is produced under and the container filename that results, on
// which the manifest's `File` field and `TestSliceIsAValidStandaloneContainer`
// both depend.
func TestSliceContainerNaming(t *testing.T) {
	require.Equal(t, "balance_calc-0000.wasm", SliceProgramName("balance_calc.wasm", 0))
	require.Equal(t, "balance_calc-0012.wasm", SliceProgramName("balance_calc.wasm", 12))
	require.Equal(t, "balance_calc-0000.ct", sliceContainerName("balance_calc.wasm", 0))
	// A path is reduced to its base, so a slice never inherits a directory.
	require.Equal(t, "m-0003.ct", sliceContainerName("/a/b/m.wasm", 3))
	// A program name with no extension still yields a distinct container.
	require.Equal(t, "recording-0001.ct", sliceContainerName("recording", 1))
}

// TestSlicePolicySealsAfter pins the two triggers independently, including that
// the zero policy never seals early — the "possibly absent entirely" slice unit
// of `WASM-Replay-Snapshots-And-Slices.md` §7.
func TestSlicePolicySealsAfter(t *testing.T) {
	var zero SlicePolicy
	require.False(t, zero.sealsAfter(0, 0))
	require.False(t, zero.sealsAfter(1_000_000, 1<<40))

	count := SlicePolicy{EveryPoints: 3}
	require.False(t, count.sealsAfter(2, 1<<40))
	require.True(t, count.sealsAfter(3, 0))

	size := SlicePolicy{TargetBytes: 1024}
	require.False(t, size.sealsAfter(1_000_000, 1023))
	require.True(t, size.sealsAfter(0, 1024))

	// Either trigger alone is enough when both are set.
	both := SlicePolicy{EveryPoints: 10, TargetBytes: 1024}
	require.True(t, both.sealsAfter(10, 0))
	require.True(t, both.sealsAfter(0, 2048))
	require.False(t, both.sealsAfter(9, 1023))
}

// TestSliceEndingOfEveryTruncationKind pins the one mapping between the
// streaming replay's truncation report and the manifest's `ending`
// (`WASM-Replay-Snapshots-And-Slices.md` §7, "How a slice set ends"). A kind
// this build does not know is refused, never written as a known ending.
func TestSliceEndingOfEveryTruncationKind(t *testing.T) {
	for _, tc := range []struct {
		in   *boundarylog.TruncationError
		want SliceEnding
	}{
		{nil, SliceEndingComplete},
		{&boundarylog.TruncationError{Kind: boundarylog.TruncatedUnterminated}, SliceEndingTruncatedUnterminated},
		{&boundarylog.TruncationError{Kind: boundarylog.TruncatedMidRecord}, SliceEndingTruncatedMidRecord},
		{&boundarylog.TruncationError{Kind: boundarylog.TruncatedMidCrossing}, SliceEndingTruncatedMidCrossing},
	} {
		got, err := SliceEndingOf(tc.in)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
		require.True(t, got.valid())
	}
	_, err := SliceEndingOf(&boundarylog.TruncationError{Kind: boundarylog.TruncationKind(99)})
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "unknown"), err.Error())
}

// TestLoadSliceManifestRefusesAnUnstatedEnding: a manifest that does not say
// how its stream ended — a version-1 manifest, or a version-2 one with the
// field missing or misspelt — cannot be read as a complete set.
func TestLoadSliceManifestRefusesAnUnstatedEnding(t *testing.T) {
	dir := t.TempDir()
	load := func(body string) error {
		path := filepath.Join(dir, SliceManifestName)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
		_, err := LoadSliceManifest(path)
		return err
	}

	err := load(`{"version":1,"program":"m.wasm","total_points":3,"slices":[]}`)
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "manifest version 1"), err.Error())

	for _, body := range []string{
		`{"version":2,"program":"m.wasm","total_points":3,"slices":[]}`,
		`{"version":2,"program":"m.wasm","total_points":3,"ending":"truncated","slices":[]}`,
	} {
		err := load(body)
		require.Error(t, err)
		require.True(t, strings.Contains(err.Error(), "no known stream ending"), err.Error())
	}

	for _, e := range []SliceEnding{
		SliceEndingComplete, SliceEndingTruncatedUnterminated,
		SliceEndingTruncatedMidRecord, SliceEndingTruncatedMidCrossing,
	} {
		require.NoError(t, load(`{"version":2,"program":"m.wasm","total_points":3,"ending":"`+
			string(e)+`","slices":[]}`))
	}
}

// TestWriteFileAtomicallyLeavesOnlyTheFinalFile: the write goes through a
// temporary name in the same directory, replaces an existing file whole, and
// leaves nothing else behind — including when it fails.
func TestWriteFileAtomicallyLeavesOnlyTheFinalFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, SliceManifestName)

	require.NoError(t, writeFileAtomically(path, []byte("first\n"), 0o644))
	require.NoError(t, writeFileAtomically(path, []byte("second\n"), 0o644))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "second\n", string(got))
	st, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), st.Mode().Perm())

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Equal(t, 1, len(entries), "a temporary file was left beside the manifest")

	// The rename cannot replace a directory; the temporary file must not
	// survive the failure.
	blocked := filepath.Join(dir, "blocked")
	require.NoError(t, os.Mkdir(blocked, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(blocked, "x"), nil, 0o644))
	require.Error(t, writeFileAtomically(blocked, []byte("x"), 0o644))
	entries, err = os.ReadDir(dir)
	require.NoError(t, err)
	require.Equal(t, 2, len(entries), "a failed write left its temporary file behind")
}
