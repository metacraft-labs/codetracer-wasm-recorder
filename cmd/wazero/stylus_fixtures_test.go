// stylus_fixtures_test.go — compiles the Stylus host-trace conformance
// fixtures from their committed Rust sources, during the test run that
// consumes them.
//
// The same mechanism as the recorder-golden fixtures
// (recorder_golden_fixtures_test.go) and rust_test (rust_fixture_test.go),
// for the same reason: a checked-in `.wasm` beside its source is a claim
// that the two correspond which nothing verifies. Here that claim would be
// load-bearing in a sharper way than usual: the substituted-binary test is
// evidence only if the substituted program is the one its source says it
// is, a program that differs from `counter.rs` by one argument.
//
// # Compiler flags
//
// The recorder-golden flags (`-g -C debuginfo=2 -C opt-level=0 --edition
// 2021`) plus `--crate-type cdylib`: a Stylus contract is a library whose
// `user_entrypoint` export the host calls, not a command with `_start`. The
// sources are `#![no_std]`, so the modules import nothing but `vm_hooks`.
// The target is `wasm32-wasip1` because that is the one wasm standard
// library the repo's dev shell provides; a no_std cdylib links no WASI.
//
// # Failure policy
//
// A missing rustc, or a rustc without the wasm target, FAILS — never skips.
// The toolchain resolution is `goldenRustc`, shared with the other two
// builders.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	// stylusFixtureSrcDir holds the `.rs` sources, relative to this
	// package's directory.
	stylusFixtureSrcDir = "testdata/stylus/src"

	// stylusFixtureOutDir receives the compiled `.wasm`. Gitignored
	// (`build`): build output is not committed.
	stylusFixtureOutDir = "testdata/stylus/build"
)

// stylusFixtureNames lists every fixture the builder compiles.
var stylusFixtureNames = []string{
	"counter",
	"counter_substituted",
	"no_hostcalls",
}

// stylusFixtureFlags are passed to rustc ahead of `--target`, `-o` and the
// source path.
var stylusFixtureFlags = []string{
	"-g",
	"-C", "debuginfo=2",
	"-C", "opt-level=0",
	"--edition", "2021",
	"--crate-type", "cdylib",
}

var (
	// stylusFixturesOnce compiles the fixtures once per test binary.
	stylusFixturesOnce sync.Once

	// stylusFixturesErr is the (single, shared) build outcome.
	stylusFixturesErr error
)

// stylusConformanceFixture returns the path of the compiled wasm for the
// named fixture, compiling every fixture on first use. It fails the test,
// naming the missing component, when the toolchain cannot produce them.
func stylusConformanceFixture(t *testing.T, name string) string {
	t.Helper()

	stylusFixturesOnce.Do(func() {
		stylusFixturesErr = buildStylusFixtures()
	})
	if stylusFixturesErr != nil {
		t.Fatalf("the Stylus conformance fixtures could not be built: %v", stylusFixturesErr)
	}

	path := filepath.Join(stylusFixtureOutDir, name+".wasm")
	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("Stylus fixture %s.wasm was reported built but could not be read at %s: %v",
			name, path, err)
	}
	if len(blob) < 4 || blob[0] != 0x00 || blob[1] != 'a' || blob[2] != 's' || blob[3] != 'm' {
		t.Fatalf("Stylus fixture %s lacks the WASM magic header; rustc produced %d bytes "+
			"of something else at %s", name, len(blob), path)
	}
	return path
}

// buildStylusFixtures compiles every fixture, reusing an existing build
// whose stamp matches the current sources and compiler.
func buildStylusFixtures() error {
	rustc, err := goldenRustc()
	if err != nil {
		return err
	}

	stamp, err := stylusFixtureStamp(rustc)
	if err != nil {
		return err
	}

	stampPath := filepath.Join(stylusFixtureOutDir, "stamp.txt")
	if fresh, _ := os.ReadFile(stampPath); string(fresh) == stamp && stylusOutputsPresent() {
		return nil
	}

	if err := os.MkdirAll(stylusFixtureOutDir, 0o755); err != nil {
		return fmt.Errorf("creating fixture build dir %s: %w", stylusFixtureOutDir, err)
	}

	// A stale stamp must not survive a failed rebuild.
	_ = os.Remove(stampPath)

	for _, name := range stylusFixtureNames {
		src := filepath.Join(stylusFixtureSrcDir, name+".rs")
		out := filepath.Join(stylusFixtureOutDir, name+".wasm")

		// Compile to a process-private path and rename into place, so two
		// concurrently running test binaries cannot observe a partially
		// written fixture (see buildGoldenFixtures).
		tmp := fmt.Sprintf("%s.tmp%d", out, os.Getpid())

		args := append([]string{}, stylusFixtureFlags...)
		args = append(args, "--target", goldenFixtureTarget, "-o", tmp, src)

		cmd := exec.Command(rustc, args...)
		if combined, err := cmd.CombinedOutput(); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("compiling %s to %s failed: %w\n    %s %s\nrustc output:\n%s",
				src, goldenFixtureTarget, err, rustc, strings.Join(args, " "), combined)
		}
		if err := os.Rename(tmp, out); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("installing built fixture %s: %w", out, err)
		}
	}

	if err := os.WriteFile(stampPath, []byte(stamp), 0o644); err != nil {
		return fmt.Errorf("writing fixture build stamp %s: %w", stampPath, err)
	}
	return nil
}

// stylusFixtureStamp fingerprints the compiler identity, the flags and the
// source bytes.
func stylusFixtureStamp(rustc string) (string, error) {
	h := sha256.New()
	// goldenFixturesRustc is set by goldenRustc, called before this.
	fmt.Fprintf(h, "rustc\x00%s\x00%s\x00", goldenFixturesRustc, rustc)
	fmt.Fprintf(h, "target\x00%s\x00", goldenFixtureTarget)
	fmt.Fprintf(h, "flags\x00%s\x00", strings.Join(stylusFixtureFlags, " "))

	for _, name := range stylusFixtureNames {
		src := filepath.Join(stylusFixtureSrcDir, name+".rs")
		body, err := os.ReadFile(src)
		if err != nil {
			return "", fmt.Errorf("reading fixture source %s: %w", src, err)
		}
		fmt.Fprintf(h, "src\x00%s\x00%d\x00", name, len(body))
		h.Write(body)
	}
	return hex.EncodeToString(h.Sum(nil)) + "\n", nil
}

// stylusOutputsPresent reports whether every fixture is on disk, so a
// matching stamp beside a deleted `.wasm` still triggers a rebuild.
func stylusOutputsPresent() bool {
	for _, name := range stylusFixtureNames {
		st, err := os.Stat(filepath.Join(stylusFixtureOutDir, name+".wasm"))
		if err != nil || st.Size() == 0 {
			return false
		}
	}
	return true
}
