// recorder_wide_integers_test.go — a u64 above the largest i64 is recorded
// as the number it is.
//
// The trace format's Int value is an i64. The recorder used to cast every
// u64 to it, so u64::MAX was recorded as -1; such a value is a BigInt value
// of the format, with the variable's own type.
package main

import (
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os/exec"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero/internal/testing/require"
)

// wideValue is a value as `ct-print --full` shows it.
type wideValue struct {
	Kind     string `json:"kind"`
	I        *int64 `json:"i"`
	BHex     string `json:"b_hex"`
	Negative bool   `json:"negative"`
	R        string `json:"r"`
	Text     string `json:"text"`
	TypeID   int64  `json:"type_id"`
}

// decimal is the number the value stands for; other kinds are named.
func (v wideValue) decimal(t *testing.T) string {
	t.Helper()
	switch v.Kind {
	case "Int":
		require.NotNil(t, v.I)
		return big.NewInt(*v.I).String()
	case "BigInt":
		b, err := hex.DecodeString(v.BHex)
		require.NoError(t, err)
		n := new(big.Int).SetBytes(b)
		if v.Negative {
			n.Neg(n)
		}
		return n.String()
	}
	return v.Kind + " " + v.R
}

func TestRecorderKeepsUnsignedIntegersAboveInt64(t *testing.T) {
	const (
		max   = "18446744073709551615"
		above = "9223372036854775808"
		below = "9223372036854775807"
	)
	ctPrint, ctFile, _ := recordGoldenFixture(t, "wide_integers")
	out, err := exec.Command(ctPrint, "--full", ctFile).Output()
	require.NoError(t, err, "ct-print --full")
	var doc struct {
		Types  []string `json:"types"`
		Events []struct {
			Kind     string `json:"kind"`
			Function string `json:"function"`
			Args     []struct {
				Varname string    `json:"varname"`
				Value   wideValue `json:"value"`
			} `json:"args"`
			Vars []struct {
				Varname string    `json:"varname"`
				Value   wideValue `json:"value"`
			} `json:"vars"`
			ReturnValue wideValue `json:"return_value"`
		} `json:"events"`
	}
	require.NoError(t, json.Unmarshal(out, &doc), "ct-print --full emits JSON")

	locals, args, returns, typeOf := map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}
	argTypes, returnTypes := map[string]string{}, map[string]string{}
	typeName := func(v wideValue) string {
		require.True(t, v.TypeID >= 0 && int(v.TypeID) < len(doc.Types), "type id %d", v.TypeID)
		return doc.Types[v.TypeID]
	}
	for _, ev := range doc.Events {
		for _, v := range ev.Vars {
			// The last recording of a variable: by then it is assigned.
			locals[v.Varname] = v.Value.decimal(t)
			typeOf[v.Varname] = typeName(v.Value)
		}
		for _, a := range ev.Args {
			args[a.Varname] = a.Value.decimal(t)
			argTypes[a.Varname] = typeName(a.Value)
		}
		if ev.Kind == "call_exit" {
			returns[ev.Function] = ev.ReturnValue.decimal(t)
			returnTypes[ev.Function] = typeName(ev.ReturnValue)
		}
	}
	pick := func(from map[string]string, names ...string) map[string]string {
		got := map[string]string{}
		for _, n := range names {
			got[n] = from[n]
		}
		return got
	}

	t.Run("locals", func(t *testing.T) {
		require.Equal(t, map[string]string{"max": max, "above": above, "below": below, "minus": "-1"},
			pick(locals, "max", "above", "below", "minus"))
		require.Equal(t, map[string]string{"max": "u64", "above": "u64", "below": "u64"},
			pick(typeOf, "max", "above", "below"))
	})
	t.Run("arguments", func(t *testing.T) {
		require.Equal(t, map[string]string{"max_arg": max, "above_arg": above, "below_arg": below},
			pick(args, "max_arg", "above_arg", "below_arg"))
		require.Equal(t, map[string]string{"max_arg": "u64", "above_arg": "u64", "below_arg": "u64"},
			pick(argTypes, "max_arg", "above_arg", "below_arg"))
	})
	t.Run("return values", func(t *testing.T) {
		require.Equal(t, map[string]string{"pass_max": max, "pass_above": above, "pass_below": below},
			pick(returns, "pass_max", "pass_above", "pass_below"))
		require.Equal(t, map[string]string{"pass_max": "u64", "pass_above": "u64", "pass_below": "u64"},
			pick(returnTypes, "pass_max", "pass_above", "pass_below"))
	})
	// 2^255 + 2^64 + (2^64 - 1): limbs above 2^63 must not stop the
	// recorder from reading the whole as one number.
	t.Run("a multi-word integer", func(t *testing.T) {
		wide := new(big.Int).Lsh(big.NewInt(1), 255)
		wide.Add(wide, new(big.Int).Lsh(big.NewInt(1), 65))
		wide.Sub(wide, big.NewInt(1))
		require.Equal(t, wide.String(), locals["wide"])
		require.Equal(t, wide.String(), args["wide_arg"])
	})
	// The recording keeps a compound argument as text only.
	t.Run("inside a struct and a Vec", func(t *testing.T) {
		for name, want := range map[string][]string{"pair_arg": {above, max}, "vec_arg": {max, above, below}} {
			for _, n := range want {
				require.True(t, strings.Contains(args[name], n), "%s: %s lacks %s", name, args[name], n)
			}
			require.False(t, strings.Contains(args[name], "-"), "%s: %s holds a negative number", name, args[name])
		}
	})
}
