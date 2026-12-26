// Tests for gotestcensus.
//
// The stream-level tests feed hand-written `go test -json` events to the
// census; the format is cmd/test2json's (https://pkg.go.dev/cmd/test2json),
// and writing the events out keeps each case to the one property it checks.
// TestCensusOverARealGoTest then runs the real `go` from PATH over a scratch
// module, so the census is also held to the stream the toolchain actually
// emits for a "[no test files]" package, a "no tests to run" binary and a
// benchmark-only package. It needs `go` on PATH, which every environment that
// runs this repository's tests provides; it fails rather than skips without it.
package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero/internal/testing/require"
)

func stream(events ...string) string { return strings.Join(events, "\n") + "\n" }

func censusOf(t *testing.T, s string) (*census, string) {
	t.Helper()
	c := newCensus()
	var out bytes.Buffer
	require.NoError(t, c.consume(strings.NewReader(s), &out))
	return c, out.String()
}

const (
	pkgStart  = `{"Action":"start","Package":"p"}`
	runOne    = `{"Action":"run","Package":"p","Test":"TestOne"}`
	outOne    = `{"Action":"output","Package":"p","Test":"TestOne","Output":"=== RUN   TestOne\n"}`
	passOne   = `{"Action":"pass","Package":"p","Test":"TestOne"}`
	passSub   = `{"Action":"pass","Package":"p","Test":"TestOne/sub"}`
	passTwo   = `{"Action":"pass","Package":"p","Test":"TestTwo"}`
	skipTwo   = `{"Action":"skip","Package":"p","Test":"TestTwo"}`
	pkgPass   = `{"Action":"pass","Package":"p"}`
	noTests   = `{"Action":"output","Package":"p","Output":"testing: warning: no tests to run\n"}`
	noFiles   = `{"Action":"output","Package":"q","Output":"?   \tq\t[no test files]\n"}`
	noFilesOK = `{"Action":"skip","Package":"q"}`
)

func TestConsumeEchoesOutputAndPassesOtherLinesThrough(t *testing.T) {
	_, out := censusOf(t, stream(pkgStart, runOne, outOne, "# a plain build error line", passOne, pkgPass))
	require.Equal(t, "=== RUN   TestOne\n# a plain build error line\n", out)
}

func TestTopLevelTestsAreCountedAndSubtestsAreNot(t *testing.T) {
	c, _ := censusOf(t, stream(pkgStart, passSub, passOne, passTwo, pkgPass))
	require.Equal(t, map[string]string{"TestOne": "pass", "TestTwo": "pass"}, c.Packages["p"].Tests)
	require.Equal(t, "pass", c.Packages["p"].Outcome)
	require.Equal(t, 0, len(c.check(expectations{minPassed: 2})))
}

func TestNoTestFilesFailsTheMinimum(t *testing.T) {
	c, _ := censusOf(t, stream(noFiles, noFilesOK))
	require.Equal(t, []string{"0 top-level tests passed, at least 1 must"}, c.check(expectations{minPassed: 1}))
}

func TestABinaryThatRanNoTestFails(t *testing.T) {
	c, _ := censusOf(t, stream(pkgStart, runOne, passOne, `{"Action":"start","Package":"b"}`,
		`{"Action":"output","Package":"b","Output":"testing: warning: no tests to run\n"}`,
		`{"Action":"pass","Package":"b"}`, pkgPass))
	require.Equal(t, []string{"package b passed without running any test"}, c.check(expectations{minPassed: 1}))
	require.Equal(t, 0, len(c.check(expectations{minPassed: 1, allowNoTests: []string{"b"}})))
}

func TestExactExpectations(t *testing.T) {
	tests := []struct {
		name   string
		events []string
		expect []string
		want   []string
	}{
		{
			name:   "the expected set ran and passed",
			events: []string{pkgStart, passOne, passTwo, pkgPass},
			expect: []string{"TestOne", "TestTwo"},
		},
		{
			name:   "an expected test is missing",
			events: []string{pkgStart, passOne, pkgPass},
			expect: []string{"TestOne", "TestTwo"},
			want:   []string{"expected test TestTwo did not run"},
		},
		{
			name:   "an expected test was skipped",
			events: []string{pkgStart, passOne, skipTwo, pkgPass},
			expect: []string{"TestOne", "TestTwo"},
			want:   []string{"expected test TestTwo did not pass (skip)"},
		},
		{
			name:   "a test ran that is not expected",
			events: []string{pkgStart, passOne, passTwo, pkgPass},
			expect: []string{"TestOne"},
			want:   []string{"test TestTwo ran but is not in the expected set"},
		},
		{
			name:   "nothing ran",
			events: []string{pkgStart, noTests, pkgPass},
			expect: []string{"TestOne"},
			want: []string{
				"package p passed without running any test",
				"0 top-level tests passed, at least 1 must",
				"expected test TestOne did not run",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := censusOf(t, stream(tc.events...))
			require.Equal(t, tc.want, c.check(expectations{exactTests: tc.expect, minPassed: 1}))
		})
	}
}

// The events of a second package, r, whose TestTwo passes, so a name can be
// run in two packages with different results.
const (
	rStart   = `{"Action":"start","Package":"r"}`
	rPassTwo = `{"Action":"pass","Package":"r","Test":"TestTwo"}`
	rPass    = `{"Action":"pass","Package":"r"}`
)

func TestRequiredTests(t *testing.T) {
	tests := []struct {
		name    string
		events  []string
		require []string
		want    []string
	}{
		{
			// The control: the required test passed, and another test that is
			// not named ran too, which -require (unlike -expect) allows.
			name:    "the required test passed among others",
			events:  []string{pkgStart, passOne, passTwo, pkgPass},
			require: []string{"TestOne"},
		},
		{
			name:    "a required test did not run",
			events:  []string{pkgStart, passOne, pkgPass},
			require: []string{"TestOne", "TestTwo"},
			want:    []string{"required test TestTwo did not run"},
		},
		{
			name:    "a required test was skipped",
			events:  []string{pkgStart, passOne, skipTwo, pkgPass},
			require: []string{"TestTwo"},
			want:    []string{"required test TestTwo did not pass in package p (skip)"},
		},
		{
			// A pass of the same name in another package does not hide the skip.
			name:    "a required test passed in one package and was skipped in another",
			events:  []string{pkgStart, passOne, skipTwo, pkgPass, rStart, rPassTwo, rPass},
			require: []string{"TestTwo"},
			want:    []string{"required test TestTwo did not pass in package p (skip)"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := censusOf(t, stream(tc.events...))
			require.Equal(t, tc.want, c.check(expectations{requiredTests: tc.require, minPassed: 1}))
		})
	}
}

func TestNoSkipPackages(t *testing.T) {
	tests := []struct {
		name    string
		events  []string
		noSkips []string
		want    []string
	}{
		{
			// The control: the same skip passes the census when the package is
			// not named, which is what `go test` itself does.
			name:   "a skip in a package that is not named",
			events: []string{pkgStart, passOne, skipTwo, pkgPass},
		},
		{
			name:    "every test of the named package passed",
			events:  []string{pkgStart, passOne, passTwo, pkgPass},
			noSkips: []string{"p"},
		},
		{
			name:    "a test of the named package was skipped",
			events:  []string{pkgStart, passOne, skipTwo, pkgPass},
			noSkips: []string{"p"},
			want:    []string{"test TestTwo in package p was skipped; that package must run without skips"},
		},
		{
			name:    "the named package did not run",
			events:  []string{pkgStart, passOne, pkgPass},
			noSkips: []string{"absent"},
			want:    []string{"package absent must run without skips but did not run"},
		},
		{
			name:    "the named package has no test files",
			events:  []string{pkgStart, passOne, pkgPass, noFiles, noFilesOK},
			noSkips: []string{"q"},
			want:    []string{"package q must run without skips but was skipped (no test files?)"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := censusOf(t, stream(tc.events...))
			require.Equal(t, tc.want, c.check(expectations{noSkipPackages: tc.noSkips, minPassed: 1}))
		})
	}
}

func TestRunRefusesACommandWithoutJSON(t *testing.T) {
	var stderr bytes.Buffer
	require.Equal(t, 2, run([]string{"--", "go", "test", "./..."}, &bytes.Buffer{}, &stderr))
	require.Contains(t, stderr.String(), "-json is missing")
}

// TestCensusOverARealGoTest runs gotestcensus over the real toolchain.
func TestCensusOverARealGoTest(t *testing.T) {
	goExe, err := exec.LookPath("go")
	require.NoError(t, err, "gotestcensus's tests run `go test`; put a Go toolchain on PATH")

	module := t.TempDir()
	write := func(rel, content string) {
		path := filepath.Join(module, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	write("go.mod", "module example.com/census\n\ngo 1.22\n")
	write("a/a.go", "package a\n")
	write("a/a_test.go", "package a\n\nimport \"testing\"\n\n"+
		"func TestOne(t *testing.T) {}\n\nfunc TestTwo(t *testing.T) {}\n")
	write("empty/empty.go", "package empty\n")
	write("skips/skips.go", "package skips\n")
	write("skips/skips_test.go", "package skips\n\nimport \"testing\"\n\n"+
		"func TestRuns(t *testing.T) {}\n\nfunc TestSkips(t *testing.T) { t.Skip(\"a tool is missing\") }\n")
	write("bench/bench.go", "package bench\n")
	write("bench/bench_test.go", "package bench\n\nimport \"testing\"\n\n"+
		"func BenchmarkNothing(b *testing.B) {}\n")

	// The scratch module must not inherit a workspace, vendoring or cgo from
	// the environment this test runs in.
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")
	t.Setenv("CGO_ENABLED", "0")

	result := filepath.Join(t.TempDir(), "census.json")
	runCensus := func(args ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		status := run(args, &stdout, &stderr)
		return status, stdout.String() + stderr.String()
	}

	t.Run("the expected tests ran", func(t *testing.T) {
		status, log := runCensus("-result", result, "-expect", "TestOne", "-expect", "TestTwo",
			"--", goExe, "-C", module, "test", "-json", "-count=1", "./a")
		require.Equal(t, 0, status, log)
		require.Contains(t, log, "--- PASS: TestOne")
		data, err := os.ReadFile(result)
		require.NoError(t, err)
		var c census
		require.NoError(t, json.Unmarshal(data, &c))
		require.Equal(t, map[string]string{"TestOne": "pass", "TestTwo": "pass"},
			c.Packages["example.com/census/a"].Tests)
	})

	t.Run("no test matched", func(t *testing.T) {
		status, log := runCensus("-result", result, "--", goExe, "-C", module, "test", "-json", "-count=1", "-run", "TestNone", "./a")
		require.Equal(t, 1, status, log)
		require.Contains(t, log, "package example.com/census/a passed without running any test")
		_, err := os.Stat(result)
		require.True(t, os.IsNotExist(err), "a failed census must remove the earlier result")
	})

	t.Run("no test files", func(t *testing.T) {
		status, log := runCensus("--", goExe, "-C", module, "test", "-json", "-count=1", "./empty")
		require.Equal(t, 1, status, log)
		require.Contains(t, log, "0 top-level tests passed, at least 1 must")
	})

	t.Run("a benchmark-only package", func(t *testing.T) {
		status, log := runCensus("--", goExe, "-C", module, "test", "-json", "-count=1", "./...")
		require.Equal(t, 1, status, log)
		require.Contains(t, log, "package example.com/census/bench passed without running any test")
		status, log = runCensus("-allow-no-tests", "example.com/census/bench",
			"--", goExe, "-C", module, "test", "-json", "-count=1", "./...")
		require.Equal(t, 0, status, log)
	})

	t.Run("a skipped test in a package that must not skip", func(t *testing.T) {
		// The control first: `go test` and a plain census both accept the skip.
		status, log := runCensus("--", goExe, "-C", module, "test", "-json", "-count=1", "./skips")
		require.Equal(t, 0, status, log)
		require.Contains(t, log, "--- SKIP: TestSkips")
		status, log = runCensus("-no-skips", "example.com/census/skips",
			"--", goExe, "-C", module, "test", "-json", "-count=1", "./skips")
		require.Equal(t, 1, status, log)
		require.Contains(t, log, "test TestSkips in package example.com/census/skips was skipped")
	})

	t.Run("a required test", func(t *testing.T) {
		status, log := runCensus("-require", "TestOne", "--", goExe, "-C", module, "test", "-json", "-count=1", "./a", "./skips")
		require.Equal(t, 0, status, log)
		status, log = runCensus("-require", "TestSkips", "--", goExe, "-C", module, "test", "-json", "-count=1", "./a", "./skips")
		require.Equal(t, 1, status, log)
		require.Contains(t, log, "required test TestSkips did not pass in package example.com/census/skips (skip)")
		status, log = runCensus("-require", "TestGone", "--", goExe, "-C", module, "test", "-json", "-count=1", "./a")
		require.Equal(t, 1, status, log)
		require.Contains(t, log, "required test TestGone did not run")
	})

	t.Run("a failing command", func(t *testing.T) {
		write("a/fail_test.go", "package a\n\nimport \"testing\"\n\nfunc TestFails(t *testing.T) { t.Fail() }\n")
		status, log := runCensus("--", goExe, "-C", module, "test", "-json", "-count=1", "./a")
		require.Equal(t, 1, status, log)
		require.Contains(t, log, "exited with status 1")
	})
}
