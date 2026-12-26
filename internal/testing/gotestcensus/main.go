// Command gotestcensus runs a `go test -json` command and fails unless the
// tests it was meant to run actually ran.
//
// `go test` succeeds when nothing was tested: a package whose test files are
// gone is reported "[no test files]", a binary whose tests were all renamed
// prints "testing: warning: no tests to run", and both exit 0. A build or CI
// edge that runs `go test` therefore passes on exactly the change it exists to
// catch. gotestcensus reads the event stream (https://pkg.go.dev/cmd/test2json)
// and checks it against stated expectations. Usage:
//
//	gotestcensus [-result FILE] [-expect TEST]... [-require TEST]... \
//	    [-no-skips PKG]... [-min-passed N] [-allow-no-tests PKG]... \
//	    -- go test -json [flags] [packages]
//
// The checks:
//
//   - the command must exit 0;
//   - at least -min-passed top-level tests (default 1) must pass;
//   - a package whose test binary ran must have run a test, unless it is
//     named by -allow-no-tests;
//   - when -expect is given, the top-level tests that ran must be exactly the
//     expected ones, and every one must pass;
//   - every -require test must run, and pass in each package that runs it;
//     other tests may run too, so it suits a census over ./...;
//   - a -no-skips package must run tests, and none of its top-level tests
//     may skip. `go test` reports a package whose tests all skipped as "ok".
//
// The test output is written to stdout as `go test -v` would print it, so
// the log names every test and its outcome. -result names a file that is
// written, with the census as JSON, only when every check holds; it is
// removed first, so a file left by an earlier run never stands for this one.
// A build system can declare it as a required output.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// listFlag is a repeatable string flag.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }

func (l *listFlag) Set(v string) error {
	if v == "" {
		return errors.New("must not be empty")
	}
	*l = append(*l, v)
	return nil
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is the command, with its arguments, output streams and exit status
// explicit so it can be driven from tests.
func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("gotestcensus", flag.ContinueOnError)
	flags.SetOutput(stderr)
	result := flags.String("result", "", "file to write the census to when every check holds")
	minPassed := flags.Int("min-passed", 1, "least number of top-level tests that must pass")
	var expect, required, noSkips, allowNoTests listFlag
	flags.Var(&expect, "expect", "a top-level test that must run and pass; when given, the complete set (repeatable)")
	flags.Var(&required, "require", "a top-level test that must run and pass; others may run too (repeatable)")
	flags.Var(&noSkips, "no-skips", "a package that must run tests and in which no top-level test may skip (repeatable)")
	flags.Var(&allowNoTests, "allow-no-tests", "a package that may pass without running a test (repeatable)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	command := flags.Args()
	if len(command) == 0 {
		fmt.Fprintln(stderr, "gotestcensus: no command given; usage: gotestcensus [flags] -- go test -json ...")
		return 2
	}
	if !contains(command, "-json") {
		fmt.Fprintln(stderr, "gotestcensus: the command must produce `go test -json` output; -json is missing")
		return 2
	}
	if *minPassed < 0 {
		fmt.Fprintln(stderr, "gotestcensus: -min-passed must not be negative")
		return 2
	}

	if *result != "" {
		if err := os.Remove(*result); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(stderr, "gotestcensus: removing the previous result %s: %v\n", *result, err)
			return 1
		}
	}

	c := newCensus()
	status, err := runCommand(command, c, stdout, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gotestcensus: %v\n", err)
		return 1
	}
	if status != 0 {
		fmt.Fprintf(stderr, "gotestcensus: %s exited with status %d\n", strings.Join(command, " "), status)
		return status
	}

	problems := c.check(expectations{exactTests: expect, minPassed: *minPassed, allowNoTests: allowNoTests,
		requiredTests: required, noSkipPackages: noSkips})
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintf(stderr, "gotestcensus: %s\n", p)
		}
		return 1
	}
	if *result != "" {
		if err := writeResult(*result, c); err != nil {
			fmt.Fprintf(stderr, "gotestcensus: writing %s: %v\n", *result, err)
			return 1
		}
	}
	return 0
}

// runCommand runs command with its stdout read into c and echoed to stdout,
// and returns its exit status. A command killed by a signal has no exit
// status; it is reported as 1, after the signal is printed.
func runCommand(command []string, c *census, stdout, stderr io.Writer) (int, error) {
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdin = nil
	cmd.Stderr = stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	consumeErr := c.consume(pipe, stdout)
	if consumeErr != nil {
		// Keep draining so the command is not blocked on a full pipe.
		_, _ = io.Copy(io.Discard, pipe)
	}
	waitErr := cmd.Wait()
	if consumeErr != nil {
		return 0, fmt.Errorf("reading the command's output: %w", consumeErr)
	}
	var exitErr *exec.ExitError
	switch {
	case waitErr == nil:
		return 0, nil
	case errors.As(waitErr, &exitErr):
		if code := exitErr.ExitCode(); code > 0 {
			return code, nil
		}
		fmt.Fprintf(stderr, "gotestcensus: %s: %v\n", command[0], waitErr)
		return 1, nil
	default:
		return 0, waitErr
	}
}

// writeResult writes the census to path through a temporary file in the same
// directory, so the path never holds a partial result.
func writeResult(path string, c *census) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	// CreateTemp makes the file private; the result is an ordinary build
	// product.
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
