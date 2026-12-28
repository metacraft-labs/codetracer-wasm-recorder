// recorder_aggregates_test.go — a value the recorder shows is the program's
// value, and one it cannot read says so.
package main

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero/internal/testing/require"
)

// shown is a value as a user reads it.
func (v wideValue) shown(t *testing.T, msg string) string {
	t.Helper()
	switch v.Kind {
	case "Int", "BigInt":
		return v.decimal(t)
	case "Raw":
		return v.R
	case "String":
		return v.Text
	case "Error":
		return msg
	}
	return "kind " + v.Kind
}

// shownValues records a fixture and returns the last value of each local
// variable, its type name, each argument and each result, as a user reads them.
func shownValues(t *testing.T, fixture string) (locals, types, args, returns map[string]string) {
	t.Helper()
	ctPrint, ctFile, _ := recordGoldenFixture(t, fixture)
	out, err := exec.Command(ctPrint, "--full", ctFile).Output()
	require.NoError(t, err, "ct-print --full")
	type value struct {
		wideValue
		Msg string `json:"msg"`
	}
	var doc struct {
		Types  []string `json:"types"`
		Events []struct {
			Kind     string `json:"kind"`
			Function string `json:"function"`
			Args     []struct {
				Varname string `json:"varname"`
				Value   value  `json:"value"`
			} `json:"args"`
			Vars []struct {
				Varname string `json:"varname"`
				Value   value  `json:"value"`
			} `json:"vars"`
			ReturnValue value `json:"return_value"`
		} `json:"events"`
	}
	require.NoError(t, json.Unmarshal(out, &doc), "ct-print --full emits JSON")
	locals, types, args, returns = map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}
	for _, ev := range doc.Events {
		for _, v := range ev.Vars {
			// The last recording of a variable: by then it is assigned.
			locals[v.Varname] = v.Value.shown(t, v.Value.Msg)
			if id := v.Value.TypeID; id >= 0 && int(id) < len(doc.Types) {
				types[v.Varname] = doc.Types[id]
			}
		}
		for _, a := range ev.Args {
			args[a.Varname] = a.Value.shown(t, a.Value.Msg)
		}
		if ev.Kind == "call_exit" {
			returns[ev.Function] = ev.ReturnValue.shown(t, ev.ReturnValue.Msg)
		}
	}
	return locals, types, args, returns
}

func TestRecorderShowsAggregatesAsTheyAre(t *testing.T) {
	locals, types, args, returns := shownValues(t, "aggregates")

	for _, tc := range []struct {
		where map[string]string
		name  string
		want  string
	}{
		{locals, "point", "Point { x: 3, y: 4 }"},
		{locals, "turned", "Point { x: 4, y: 3 }"},
		{locals, "line", `Line { from: Point { x: 3, y: 4 }, to: Point { x: -1, y: 0 }, name: "edge" }`},
		{locals, "nothing", "Nothing"},
		{locals, "list", "[7, 8, 9]"},
		{locals, "long", "[" + strings.Repeat("1, ", 100) + "... 400 more]"},
		{locals, "pair", "(5, 18446744073709551615)"},
		{locals, "wide", "1267650600228229401496703205376"},
		{locals, "small", "6"},
		{locals, "minus", "-5"},
		{locals, "negated", "-1267650600228229401496703205376"},
		{args, "point_arg", "Point { x: 3, y: 4 }"},
		{args, "wide_arg", "1267650600228229401496703205376"},
		{returns, "mirror", "Point { x: 4, y: 3 }"},
		{returns, "stretch", `Line { from: Point { x: 4, y: 3 }, to: Point { x: 3, y: 4 }, name: "long" }`},
		{returns, "negate", "-1267650600228229401496703205376"},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Equal(t, tc.want, tc.where[tc.name]) })
	}
	require.Equal(t, "Point", types["point"])

	// What cannot be read is there, and says that it is not available.
	for _, tc := range []struct {
		where map[string]string
		name  string
	}{
		{locals, "letter"}, {locals, "after"}, {locals, "marked"}, {locals, "shape"},
		{args, "char_arg"}, {returns, "next"},
	} {
		t.Run(tc.name+" is not available", func(t *testing.T) {
			require.True(t, strings.HasPrefix(tc.where[tc.name], "not available: "), "%s is shown as %q", tc.name, tc.where[tc.name])
		})
	}
}

func TestRecorderShowsOddValuesAsTheyAre(t *testing.T) {
	locals, _, _, _ := shownValues(t, "odd_values")
	const enum = "<not available: the recorder cannot read the contents of an enum>"
	for name, want := range map[string]string{
		"first":  "Spot { x: 1, y: 2 }",
		"second": "Spot { lat: 3, lon: 4 }",
		"half":   "(1, " + enum + ")",
		"shapes": "[" + enum + ", " + enum + "]",
		"floats": "(1.0, 0.5)",
		"text":   "né ✓",
		"none":   "Node { value: 2, next: &0x0 }",
		"branch": "Branch { size: 3, children: [Branch { size: 1, children: [] }, Branch { size: 2, children: [] }] }",
		"rows":   "[[1, 2, 3, 4], [5, 6, 7, 8]]",
		"cells":  "[[1, 2], [3, 4]]",
	} {
		t.Run(name, func(t *testing.T) { require.Equal(t, want, locals[name]) })
	}
	t.Run("end", func(t *testing.T) {
		require.True(t, strings.HasPrefix(locals["end"], "Node { value: 1, next: &0x"), "end is shown as %q", locals["end"])
	})
	for _, name := range []string{"tree", "trees", "ops"} {
		t.Run(name, func(t *testing.T) {
			require.True(t, strings.Contains(locals[name], "not available: "), "%s is shown as %q", name, locals[name])
		})
	}
	t.Run("run", func(t *testing.T) {
		shown := locals["run"]
		require.True(t, strings.HasPrefix(shown, "&0x") || strings.HasPrefix(shown, "not available: "), "run is shown as %q", shown)
	})
}
