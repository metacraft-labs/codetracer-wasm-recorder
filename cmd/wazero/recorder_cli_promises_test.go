// recorder_cli_promises_test.go pins three CLI recording promises that
// already hold and that no existing test would miss if they broke.
//
// Each test drives `doMain` through `runMain`, the same CLI entry the
// neighbouring recorder tests use, against a small committed WASI
// fixture. None of them needs ct-print, a network, or a chain.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/tetratelabs/wazero/internal/testing/require"
)

// TestOutDirRecordingPreservesGuestStdout: `--out-dir` records the run
// and still delivers the guest's stdout. TestRun checks that stdout
// without recording; the golden tests record and discard stdout. A
// recorder that swallowed the guest's output would pass both.
func TestOutDirRecordingPreservesGuestStdout(t *testing.T) {
	t.Setenv("CODETRACER_WASM_RECORDER_OUT_DIR", "")
	t.Setenv("CODETRACER_WASM_RECORDER_DISABLED", "")

	tmpDir := t.TempDir()
	wasmPath := filepath.Join(tmpDir, "prog.wasm")
	require.NoError(t, os.WriteFile(wasmPath, wasmWasiArg, 0o700))
	outDir := filepath.Join(tmpDir, "traces")

	exitCode, stdout, stderr := runMain(t, "", []string{
		"run", "--out-dir=" + outDir, wasmPath, "hello",
	})
	require.Equal(t, 0, exitCode, "recorded run should succeed; stderr:\n%s", stderr)
	require.Equal(t, "prog.wasm\x00hello\x00", stdout,
		"recording must not change the guest's stdout; got %q", stdout)

	requireNonEmptyTrace(t, filepath.Join(outDir, "prog.ct"),
		"--out-dir must write the recording the guest just produced")
}

// TestOutDirFlagTakesPrecedenceOverEnvOutDir: help text says the env
// var is a fallback when `--out-dir` is omitted. TestEnvOutDirUsedWhenFlagOmitted
// covers the omitted-flag case only. If the env var always won, a
// harness that sets it would silently ignore the flag.
func TestOutDirFlagTakesPrecedenceOverEnvOutDir(t *testing.T) {
	t.Setenv("CODETRACER_WASM_RECORDER_DISABLED", "")

	tmpDir := t.TempDir()
	wasmPath := filepath.Join(tmpDir, "prog.wasm")
	require.NoError(t, os.WriteFile(wasmPath, wasmWasiArg, 0o700))

	flagDir := filepath.Join(tmpDir, "via-flag")
	envDir := filepath.Join(tmpDir, "via-env")
	require.NoError(t, os.Mkdir(envDir, 0o700))
	t.Setenv("CODETRACER_WASM_RECORDER_OUT_DIR", envDir)

	exitCode, _, stderr := runMain(t, "", []string{
		"run", "--out-dir=" + flagDir, wasmPath,
	})
	require.Equal(t, 0, exitCode,
		"run with both --out-dir and the env fallback should succeed; stderr:\n%s",
		stderr)

	requireNonEmptyTrace(t, filepath.Join(flagDir, "prog.ct"),
		"--out-dir must receive the recording when it is set")
	entries, err := os.ReadDir(envDir)
	require.NoError(t, err)
	require.Equal(t, 0, len(entries),
		"the env fallback must stay unused when --out-dir is set; found %v",
		entries)
}

// TestWasiNonZeroExitStillWritesTrace: a WASI `proc_exit` is a
// `*sys.ExitError`, a different path from the Rust panic that
// TestRecorderGoldenPanicPath covers. The guest's non-zero status
// must still reach the caller, and `--out-dir` must still write the
// recording of the run that failed.
func TestWasiNonZeroExitStillWritesTrace(t *testing.T) {
	t.Setenv("CODETRACER_WASM_RECORDER_OUT_DIR", "")
	t.Setenv("CODETRACER_WASM_RECORDER_DISABLED", "")

	bearDir, err := filepath.Abs(filepath.Join("testdata", "fs"))
	require.NoError(t, err)

	tmpDir := t.TempDir()
	wasmPath := filepath.Join(tmpDir, "cat-tinygo.wasm")
	require.NoError(t, os.WriteFile(wasmPath, wasmCatTinygo, 0o700))
	outDir := filepath.Join(tmpDir, "traces")

	exitCode, _, stderr := runMain(t, "", []string{
		"run",
		"--out-dir=" + outDir,
		fmt.Sprintf("--mount=%s:/animals:ro", bearDir),
		wasmPath,
		"/animals/not-bear.txt",
	})
	require.Equal(t, 1, exitCode,
		"a missing guest file must keep the WASI non-zero exit; stderr:\n%s",
		stderr)
	requireNonEmptyTrace(t, filepath.Join(outDir, "cat-tinygo.ct"),
		"a WASI non-zero exit must still write the recording")
}

// requireNonEmptyTrace fails when the recording is missing or empty.
// `exist` alone would accept a zero-byte placeholder, which is not a
// CTFS container a later reader can open.
func requireNonEmptyTrace(t *testing.T, path, msg string) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err, "%s: %s", msg, path)
	require.True(t, info.Size() > 0, "%s: %s is empty", msg, path)
}
