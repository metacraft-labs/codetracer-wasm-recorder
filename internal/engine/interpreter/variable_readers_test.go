package interpreter

import (
	"debug/dwarf"
	"encoding/binary"
	"math/big"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero/internal/testing/require"
	"github.com/tetratelabs/wazero/internal/tracetypes"
	"github.com/tetratelabs/wazero/internal/wasm"
	"github.com/tetratelabs/wazero/tracewriter"
)

// typeSink is a recorder of which only the registration of types is used.
type typeSink struct{ tracewriter.TraceRecorder }

func (typeSink) RegisterTypeWithNewId(string, tracetypes.TypeRecord) tracetypes.TypeId { return 0 }

func instanceWithMemory(memory []byte) *wasm.ModuleInstance {
	return &wasm.ModuleInstance{
		Record:         typeSink{},
		TypesIndex:     map[string]tracetypes.TypeId{},
		MemoryInstance: &wasm.MemoryInstance{Buffer: memory},
	}
}

func intType(name string, size int64) *dwarf.IntType {
	return &dwarf.IntType{BasicType: dwarf.BasicType{CommonType: dwarf.CommonType{ByteSize: size, Name: name}}}
}

func TestReadReturnValue(t *testing.T) {
	i32, i128 := intType("i32", 4), intType("i128", 16)
	pair := &dwarf.StructType{
		CommonType: dwarf.CommonType{ByteSize: 8, Name: "Pair"}, StructName: "Pair", Kind: "struct",
		Field: []*dwarf.StructField{{Name: "a", Type: i32}, {Name: "b", Type: i32, ByteOffset: 4}},
	}
	memory := make([]byte, 64)
	binary.LittleEndian.PutUint32(memory[16:], 4)
	binary.LittleEndian.PutUint32(memory[20:], 3)
	m := instanceWithMemory(memory)
	read := func(typ dwarf.Type, stack, params []uint64, results int) (tracetypes.ValueRecord, string) {
		value, err := readReturnValue(typ, m, &callEngine{stack: stack}, params, results)
		if err != nil {
			return nil, err.Error()
		}
		return value, ""
	}

	value, _ := read(i32, []uint64{7}, []uint64{16}, 1)
	require.Equal(t, int64(7), value.(tracetypes.IntValueRecord).I)

	value, _ = read(pair, []uint64{99}, []uint64{16}, 0)
	fields := value.(tracetypes.StructValueRecord).Fields
	require.Equal(t, int64(4), fields[0].(tracetypes.IntValueRecord).I)
	require.Equal(t, int64(3), fields[1].(tracetypes.IntValueRecord).I)

	for _, tc := range []struct {
		name    string
		typ     dwarf.Type
		params  []uint64
		results int
		want    string
	}{
		{"a result taken out", i32, []uint64{16}, 0, "gives no result"},
		{"a newtype taken out", &dwarf.StructType{
			CommonType: dwarf.CommonType{ByteSize: 4, Name: "Meters"}, StructName: "Meters", Kind: "struct",
			Field: []*dwarf.StructField{
				{Name: "marker", Type: &dwarf.StructType{Kind: "struct"}}, {Name: "__0", Type: i32},
			},
		}, []uint64{16}, 0, "gives no result"},
		{"two results", i128, []uint64{16}, 2, "not all of it"},
		{"no address", pair, nil, 0, "address of the result is not known"},
		{"an address outside", pair, []uint64{1 << 20}, 0, "outside the memory"},
		{"a type that is not known", nil, nil, 1, "cannot read its type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, problem := read(tc.typ, []uint64{7}, tc.params, tc.results)
			require.Nil(t, value)
			require.True(t, strings.Contains(problem, tc.want), problem)
		})
	}
}

// debug/dwarf leaves the target of a pointer nil when it does not know the type,
// and the pointer's String then panics.
func TestATypeWithAPartMissingIsNotAvailable(t *testing.T) {
	m := instanceWithMemory(make([]byte, 64))
	run := &dwarf.PtrType{Type: &dwarf.FuncType{ParamType: []dwarf.Type{&dwarf.PtrType{}, nil}}}
	run.ByteSize = 4
	for _, typ := range []dwarf.Type{
		run,
		&dwarf.PtrType{CommonType: dwarf.CommonType{ByteSize: 4}},
		&dwarf.ArrayType{CommonType: dwarf.CommonType{ByteSize: 4}, Count: 1},
	} {
		value, _, err := bytesToValueRecord(make([]byte, 4), typ, m)
		if err == nil {
			// A pointer without a target is still an address.
			_, ok := value.(tracetypes.ReferenceValueRecord)
			require.True(t, ok, "%T", value)
		}
		require.Equal(t, 0, m.ReadDepth)
	}
	_, _, err := bytesToValueRecord(make([]byte, 4), run, m)
	require.EqualError(t, err, errUnknownType.Error())
}

func TestAnIntegerOfTooManyLimbsIsNotAvailable(t *testing.T) {
	u64 := &dwarf.UintType{BasicType: dwarf.BasicType{CommonType: dwarf.CommonType{ByteSize: 8, Name: "u64"}}}
	read := func(limbs int64) (tracetypes.ValueRecord, error) {
		size := limbs * 8
		array := &dwarf.ArrayType{CommonType: dwarf.CommonType{ByteSize: size}, Type: u64, Count: limbs}
		typ := &dwarf.StructType{
			CommonType: dwarf.CommonType{ByteSize: size}, StructName: "Uint<1, 1>", Kind: "struct",
			Field: []*dwarf.StructField{{Name: "limbs", Type: array}},
		}
		raw := make([]byte, size)
		raw[size-8] = 1
		value, _, err := bytesToValueRecord(raw, typ, instanceWithMemory(nil))
		return value, err
	}
	value, err := read(maxReadElements)
	require.NoError(t, err)
	require.Equal(t, new(big.Int).Lsh(big.NewInt(1), 64*(maxReadElements-1)).String(), value.(tracetypes.BigIntValueRecord).String())
	_, err = read(maxReadElements + 1)
	require.Error(t, err)
}

// Memory that leads a slice back to itself, as memory that is not assigned yet
// can, must end the reading, not the process.
func TestReadingEndsWhenASliceHoldsItself(t *testing.T) {
	tree := &dwarf.StructType{CommonType: dwarf.CommonType{ByteSize: 8, Name: "Tree"}, StructName: "Tree", Kind: "struct"}
	slice := &dwarf.StructType{CommonType: dwarf.CommonType{ByteSize: 8, Name: "&[Tree]"}, StructName: "&[Tree]", Kind: "struct"}
	usize := &dwarf.UintType{BasicType: dwarf.BasicType{CommonType: dwarf.CommonType{ByteSize: 4, Name: "usize"}}}
	slice.Field = []*dwarf.StructField{
		{Name: "data_ptr", Type: &dwarf.PtrType{CommonType: dwarf.CommonType{ByteSize: 4}, Type: tree}},
		{Name: "length", Type: usize, ByteOffset: 4},
	}
	tree.Field = []*dwarf.StructField{{Name: "children", Type: slice}}

	// 100 trees, each of which has all 100 as its children.
	memory := make([]byte, 800)
	for i := 0; i < 800; i += 8 {
		binary.LittleEndian.PutUint32(memory[i+4:], 100)
	}
	m := instanceWithMemory(memory)
	value, _, err := bytesToValueRecord(memory[:8], tree, m)
	require.NoError(t, err)
	require.Equal(t, 0, m.ReadDepth)
	require.True(t, m.ReadParts > maxReadParts, "the limit was not reached: %d", m.ReadParts)
	children := value.(tracetypes.StructValueRecord).Fields[0].(tracetypes.SequenceValueRecord)
	require.Equal(t, 100, len(children.Elements))

	// The next variable is read with a fresh allowance.
	value, _, err = bytesToValueRecord([]byte{5, 0, 0, 0}, intType("i32", 4), m)
	require.NoError(t, err)
	require.Equal(t, int64(5), value.(tracetypes.IntValueRecord).I)
}
