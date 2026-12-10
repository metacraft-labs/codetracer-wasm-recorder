//go:build ctsnapshots

package main

// The `--slice-dir` CLI surface — `WASM-Replay-Snapshots-And-Slices.md` §7.
//
// No mocks: real slice containers on disk, loaded back through the shipped
// reader and materialised by a second run of the shipped binary.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tetratelabs/wazero/internal/boundarylog/ctbltest"
	"github.com/tetratelabs/wazero/internal/ctfs"
	"github.com/tetratelabs/wazero/internal/testing/require"
	"github.com/tetratelabs/wazero/internal/wasmsnapshot"
)

// TestSliceDirEmitsIndependentlyMaterialisableContainers covers the whole flag
// path: the recording is split, the manifest describes the set, and one slice
// on its own materialises its range.
func TestSliceDirEmitsIndependentlyMaterialisableContainers(t *testing.T) {
	require.True(t, snapshotsAvailable)
	src, _ := repeatRecording(t, 4)
	dir := filepath.Join(t.TempDir(), "slices")

	code, stdout, stderr := runMain(t, "", []string{
		"run",
		"--boundary-log=" + src,
		"--slice-dir=" + dir,
		"--slice-every=2",
		"testdata/boundary-log/balance_calc.wasm",
	})
	require.Equal(t, 0, code, "stderr:\n%s", stderr)
	require.True(t, bytes.Contains([]byte(stdout), []byte("wrote 2 slice(s)")),
		"the run did not report the slice set: %s", stdout)

	m, err := wasmsnapshot.LoadSliceManifest(filepath.Join(dir, wasmsnapshot.SliceManifestName))
	require.NoError(t, err)
	require.Equal(t, 2, len(m.Slices))
	require.Equal(t, 5, m.TotalPoints)
	require.Equal(t, 0, m.Slices[0].BasePoint)
	require.Equal(t, 2, m.Slices[0].EndPoint)
	require.Equal(t, 2, m.Slices[1].BasePoint)
	require.Equal(t, 4, m.Slices[1].EndPoint)

	// Nothing else in the directory, and every slice is a plain container.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Equal(t, 3, len(entries)) // two slices plus the manifest

	for _, s := range m.Slices {
		path := filepath.Join(dir, s.File)
		c, err := ctfs.Open(path)
		require.NoError(t, err)
		require.True(t, c.Has("meta.dat"))
		for _, ns := range wasmsnapshot.NamespaceNames() {
			require.True(t, c.Has(ns), "slice %d is missing %s", s.Index, ns)
		}
	}

	// Slice 1, alone, materialises quiescent points [2,4] — via the CLI, with
	// only that one file present.
	alone := filepath.Join(t.TempDir(), "alone")
	require.NoError(t, os.MkdirAll(alone, 0o755))
	raw, err := os.ReadFile(filepath.Join(dir, m.Slices[1].File))
	require.NoError(t, err)
	slicePath := filepath.Join(alone, m.Slices[1].File)
	require.NoError(t, os.WriteFile(slicePath, raw, 0o644))

	out := t.TempDir()
	code, stdout, stderr = runMain(t, "", []string{
		"run",
		"--boundary-log=" + src,
		"--snapshot-source=" + slicePath,
		"--seek-from=2",
		"--seek-to=4",
		"--out-dir=" + out,
		"testdata/boundary-log/balance_calc.wasm",
	})
	require.Equal(t, 0, code, "stderr:\n%s", stderr)
	require.True(t, bytes.Contains([]byte(stdout), []byte("materialised quiescent-point range [2,4]")),
		"the seek did not report the range: %s", stdout)
	require.True(t, ctfsHas(t, filepath.Join(out, "balance_calc.ct"), "steps.dat"))
}

// TestSliceDirWithBoundaryStreamSealsSlicesDuringTheRecording is §2 and §7
// together, through the CLI: the recording arrives while the run is under way
// and slice containers appear as it goes.
func TestSliceDirWithBoundaryStreamSealsSlicesDuringTheRecording(t *testing.T) {
	_, raw := repeatRecording(t, 6)

	dir := filepath.Join(t.TempDir(), "slices")
	code, stdout, stderr := runMainStreaming(t, raw, []string{
		"run",
		"--boundary-stream=-",
		"--slice-dir=" + dir,
		"--slice-every=2",
		"testdata/boundary-log/balance_calc.wasm",
	})
	require.Equal(t, 0, code, "stderr:\n%s", stderr)
	require.True(t, bytes.Contains([]byte(stdout), []byte("wrote 3 slice(s)")), stdout)

	m, err := wasmsnapshot.LoadSliceManifest(filepath.Join(dir, wasmsnapshot.SliceManifestName))
	require.NoError(t, err)
	require.Equal(t, 3, len(m.Slices))
	for i, s := range m.Slices {
		require.Equal(t, 2*i, s.BasePoint)
		require.Equal(t, 2*i+2, s.EndPoint)
		set, diag, err := wasmsnapshot.Load(filepath.Join(dir, s.File), false)
		require.NoError(t, err)
		require.Equal(t, "", diag)
		base, end, hasBase := set.Range()
		require.True(t, hasBase)
		require.Equal(t, s.BasePoint, base)
		require.Equal(t, s.EndPoint, end)
	}
}

// TestSliceFlagsRefuseIncoherentCombinations: each refusal explains what the
// two flags would mean together, rather than silently preferring one.
func TestSliceFlagsRefuseIncoherentCombinations(t *testing.T) {
	src, _ := repeatRecording(t, 2)
	for _, tc := range []struct {
		name  string
		args  []string
		wants string
	}{
		{"slice-every without slice-dir", []string{"--slice-every=2"}, "need --slice-dir"},
		{"slice-dir with seek", []string{
			"--slice-dir=" + filepath.Join(t.TempDir(), "s"),
			"--snapshot-source=" + src, "--seek-from=1",
		}, "opposite directions"},
		{"slice-dir with snapshots", []string{
			"--slice-dir=" + filepath.Join(t.TempDir(), "s2"), "--snapshots",
		}, "already derives snapshots"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"run", "--boundary-log=" + src}, tc.args...)
			args = append(args, "testdata/boundary-log/balance_calc.wasm")
			code, _, stderr := runMain(t, "", args)
			require.Equal(t, 1, code)
			require.True(t, bytes.Contains([]byte(stderr), []byte(tc.wants)),
				"expected %q in:\n%s", tc.wants, stderr)
		})
	}
}

// TestSliceManifestStatesHowTheStreamEnded: `WASM-Replay-Snapshots-And-Slices.md`
// §7, "How a slice set ends". A streamed recording that stops without its End
// frame still yields a valid slice set for the prefix that arrived — but the
// manifest must say it is a prefix. A manifest that looks the same whether the
// page unloaded or was killed lets a consumer take a truncated set for the
// whole recording, and `total_points` cannot tell them apart: it counts the
// points the replay reached, which is all a consumer of either set ever sees.
//
// The manifest is read as raw JSON on purpose, so the assertion is about the
// bytes on disk rather than about whatever this build's decoder accepts.
func TestSliceManifestStatesHowTheStreamEnded(t *testing.T) {
	_, raw := repeatRecording(t, 4)
	frames, err := ctbltest.Frames(raw)
	require.NoError(t, err)

	// cutAfterReturn is the length of the log up to and including the n-th
	// `Return` frame: a whole-frame prefix with no End frame, which is what a
	// page killed between two exported calls leaves behind.
	cutAfterReturn := func(n int) int {
		cut, returns := 5, 0 // the five-byte CTBL preamble precedes frame 0
		for _, f := range frames {
			cut += len(f)
			if f[4] == ctbltest.TagReturn {
				returns++
				if returns == n {
					return cut
				}
			}
		}
		t.Fatalf("the recording has only %d Return frame(s)", returns)
		return 0
	}
	cut := cutAfterReturn(2)
	// The first bytes of the next frame, and only those: the producer was cut
	// off mid-write.
	midRecord := cut + 3
	require.True(t, midRecord < len(raw))
	// Every frame of the third call except its `Return`: the call was entered
	// and never returned.
	third := cutAfterReturn(3)
	var returnLen int
	for _, f := range frames {
		if f[4] == ctbltest.TagReturn {
			returnLen = len(f)
			break
		}
	}
	midCrossing := third - returnLen
	require.True(t, midCrossing > cut)

	for _, tc := range []struct {
		name       string
		stream     []byte
		wantEnding string
		wantPoints float64
		wantCalls  string
		wantWarned bool
	}{
		{"complete", raw, "complete", 5, "replayed 4 exported call(s)", false},
		{"unterminated", raw[:cut], "TruncatedUnterminated", 3, "replayed 2 exported call(s)", true},
		{"mid-record", raw[:midRecord], "TruncatedMidRecord", 3, "replayed 2 exported call(s)", true},
		{"mid-crossing", raw[:midCrossing], "TruncatedMidCrossing", 3, "replayed 2 exported call(s)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "slices")
			code, stdout, stderr := runMainStreaming(t, tc.stream, []string{
				"run",
				"--boundary-stream=-",
				"--slice-dir=" + dir,
				"--slice-every=1",
				"testdata/boundary-log/balance_calc.wasm",
			})
			require.Equal(t, 0, code,
				"a truncated stream still yields the slice set of its prefix; stderr:\n%s", stderr)
			require.True(t, bytes.Contains([]byte(stdout), []byte(tc.wantCalls)), stdout)
			require.Equal(t, tc.wantWarned, bytes.Contains([]byte(stderr), []byte("warning:")),
				"stderr:\n%s", stderr)

			manifestRaw, err := os.ReadFile(filepath.Join(dir, wasmsnapshot.SliceManifestName))
			require.NoError(t, err)
			var manifest map[string]any
			require.NoError(t, json.Unmarshal(manifestRaw, &manifest))
			require.Equal(t, tc.wantEnding, manifest["ending"],
				"the manifest does not state how the stream ended:\n%s", manifestRaw)
			require.Equal(t, tc.wantPoints, manifest["total_points"])

			// Everything is renamed into place: no temporary slice container,
			// staging directory or manifest is left beside the set.
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			slices, ok := manifest["slices"].([]any)
			require.True(t, ok, "the manifest lists no slices:\n%s", manifestRaw)
			require.Equal(t, len(slices)+1, len(entries),
				"the slice directory holds more than the slices and the manifest: %v", names)
		})
	}
}
