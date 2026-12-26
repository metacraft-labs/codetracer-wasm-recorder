package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// event is one record of the `go test -json` stream. The format is the one
// cmd/test2json documents: https://pkg.go.dev/cmd/test2json. Only the fields
// the census reads are decoded.
type event struct {
	Action  string
	Package string
	Test    string
	Output  string
	// ImportPath is set instead of Package on the build-output and
	// build-fail events Go 1.24 added (https://go.dev/doc/go1.24#go-command).
	ImportPath string
}

// packageResult is what the stream reported for one package.
type packageResult struct {
	// Outcome is the package-level action: "pass", "fail" or "skip" (a
	// "[no test files]" package is reported as skipped). Empty when the
	// stream ended without one.
	Outcome string `json:"outcome"`
	// Tests maps each top-level test the package's binary ran to its final
	// action ("pass", "fail" or "skip"). Subtests (names containing "/") are
	// left out: they cannot run unless their parent did.
	Tests map[string]string `json:"tests"`
}

// census accumulates a `go test -json` stream.
type census struct {
	Packages map[string]*packageResult `json:"packages"`
}

func newCensus() *census {
	return &census{Packages: map[string]*packageResult{}}
}

func (c *census) pkg(name string) *packageResult {
	p, ok := c.Packages[name]
	if !ok {
		p = &packageResult{Tests: map[string]string{}}
		c.Packages[name] = p
	}
	return p
}

// record folds one event into the census.
func (c *census) record(e *event) {
	switch e.Action {
	case "pass", "fail", "skip":
	default:
		return
	}
	if e.Package == "" {
		return
	}
	p := c.pkg(e.Package)
	switch {
	case e.Test == "":
		p.Outcome = e.Action
	case !strings.Contains(e.Test, "/"):
		p.Tests[e.Test] = e.Action
	}
}

// consume reads a `go test -json` stream from r. Each event's output is
// written to out, so the log reads as `go test -v` would; a line that is not
// a JSON event (a toolchain older than Go 1.24 prints build errors that way)
// is written through unchanged.
func (c *census) consume(r io.Reader, out io.Writer) error {
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var e event
			if json.Unmarshal(line, &e) == nil && e.Action != "" {
				c.record(&e)
				if _, werr := io.WriteString(out, e.Output); werr != nil {
					return werr
				}
			} else if _, werr := out.Write(line); werr != nil {
				return werr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// expectations are what a run must show beyond the command succeeding.
type expectations struct {
	// exactTests, when non-empty, is the complete set of top-level tests the
	// run must consist of, each of which must pass. A test that is missing,
	// renamed, skipped or unexpected fails the census.
	exactTests []string
	// minPassed is the least number of top-level tests that must pass.
	minPassed int
	// allowNoTests names the packages whose test binary may run and pass
	// with no test at all (benchmark-only packages). Any other such package
	// fails the census: `go test` reports it as "ok" after printing
	// "testing: warning: no tests to run".
	allowNoTests []string
	// requiredTests are top-level tests that must run and pass, alongside
	// any others. Unlike exactTests it does not fix the whole set, which is
	// what a census over a wide pattern such as ./... needs: the tests that
	// carry a claim are named, and the rest may come and go. A name is
	// matched in every package; it must run in at least one, and pass in
	// every package that runs it.
	requiredTests []string
	// noSkipPackages names packages in which no top-level test may skip, and
	// which must run tests. It is for a package whose skips are an
	// environment fact the caller has made sure of (a sibling tool built
	// before the run): there a skip means the run did not test what it
	// exists to test, while `go test` still reports the package "ok".
	noSkipPackages []string
}

// check returns every way the census falls short of want, or nil.
func (c *census) check(want expectations) []string {
	var problems []string
	passed := 0
	ran := map[string]string{}
	for _, name := range c.sortedPackages() {
		p := c.Packages[name]
		for test, action := range p.Tests {
			ran[test] = action
			if action == "pass" {
				passed++
			}
		}
		if p.Outcome == "pass" && len(p.Tests) == 0 && !contains(want.allowNoTests, name) {
			problems = append(problems, fmt.Sprintf("package %s passed without running any test", name))
		}
	}
	if passed < want.minPassed {
		problems = append(problems, fmt.Sprintf("%d top-level tests passed, at least %d must", passed, want.minPassed))
	}
	for _, name := range want.noSkipPackages {
		p, ok := c.Packages[name]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("package %s must run without skips but did not run", name))
		case p.Outcome == "skip":
			problems = append(problems, fmt.Sprintf("package %s must run without skips but was skipped (no test files?)", name))
		}
		if !ok {
			continue
		}
		for _, test := range sortedKeys(p.Tests) {
			if p.Tests[test] == "skip" {
				problems = append(problems, fmt.Sprintf("test %s in package %s was skipped; that package must run without skips", test, name))
			}
		}
	}
	for _, test := range want.requiredTests {
		found := false
		for _, name := range c.sortedPackages() {
			action, ok := c.Packages[name].Tests[test]
			if !ok {
				continue
			}
			found = true
			if action != "pass" {
				problems = append(problems, fmt.Sprintf("required test %s did not pass in package %s (%s)", test, name, action))
			}
		}
		if !found {
			problems = append(problems, fmt.Sprintf("required test %s did not run", test))
		}
	}
	if len(want.exactTests) > 0 {
		for _, test := range want.exactTests {
			switch action, ok := ran[test]; {
			case !ok:
				problems = append(problems, fmt.Sprintf("expected test %s did not run", test))
			case action != "pass":
				problems = append(problems, fmt.Sprintf("expected test %s did not pass (%s)", test, action))
			}
		}
		for _, test := range sortedKeys(ran) {
			if !contains(want.exactTests, test) {
				problems = append(problems, fmt.Sprintf("test %s ran but is not in the expected set", test))
			}
		}
	}
	return problems
}

func (c *census) sortedPackages() []string {
	names := make([]string, 0, len(c.Packages))
	for name := range c.Packages {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func contains(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}
