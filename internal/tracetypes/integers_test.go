package tracetypes

import (
	"math"
	"testing"

	"github.com/tetratelabs/wazero/internal/testing/require"
)

func TestUintValueKeepsEveryUint64(t *testing.T) {
	for _, tc := range []struct {
		u    uint64
		kind string
		text string
	}{
		{0, "Int", "0"},
		{math.MaxInt64, "Int", "9223372036854775807"},
		{math.MaxInt64 + 1, "BigInt", "9223372036854775808"},
		{math.MaxUint64, "BigInt", "18446744073709551615"},
	} {
		value := UintValue(tc.u, 7)
		switch v := value.(type) {
		case IntValueRecord:
			require.Equal(t, "Int", tc.kind)
			require.Equal(t, int64(tc.u), v.I)
		case BigIntValueRecord:
			require.Equal(t, "BigInt", tc.kind)
			require.Equal(t, tc.text, v.String())
			require.Equal(t, TypeId(7), v.TypeId)
		default:
			t.Fatalf("%d is a %T", tc.u, value)
		}
		back, ok := Uint64Of(value)
		require.True(t, ok)
		require.Equal(t, tc.u, back)
	}
}

func TestUint64OfRefusesWhatIsNoUint64(t *testing.T) {
	for _, value := range []ValueRecord{
		IntValue(-1, 0),
		BigIntValue([]byte{1}, true, 0),
		BigIntValue([]byte{1, 0, 0, 0, 0, 0, 0, 0, 0}, false, 0),
		BoolValue(true, 0),
		nil,
	} {
		_, ok := Uint64Of(value)
		require.False(t, ok, "%v", value)
	}
}
