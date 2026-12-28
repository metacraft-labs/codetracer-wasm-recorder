package interpreter

import (
	"debug/dwarf"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/tetratelabs/wazero/internal/tracetypes"
	"github.com/tetratelabs/wazero/internal/wasm"
)

func bytesToStringRust(rawBytes []byte, typ *dwarf.StructType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	typeName := typ.String()

	mem := m.Memory()

	data, _, err := bytesToStruct(rawBytes, typ, m)
	if err != nil {
		return nil, INVALID_TYPE_ID, err
	}

	val, ok := data.(tracetypes.StructValueRecord)
	if !ok || len(val.Fields) != 2 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a string slice")
	}

	ptr, ok := val.Fields[0].(tracetypes.ReferenceValueRecord)
	if !ok {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a string slice")
	}

	length, ok := val.Fields[1].(tracetypes.IntValueRecord)
	if !ok || length.I > math.MaxUint32 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a string slice")
	}

	text, ok := mem.Read(uint32(ptr.Address), uint32(length.I))
	if !ok {
		return nil, INVALID_TYPE_ID, fmt.Errorf("its text is outside the memory")
	}
	// A &str is UTF-8 once it is assigned; before, it may be anything.
	str := strings.ToValidUTF8(string(text), "\uFFFD")

	typeId, seen := m.TypesIndex[typeName]

	if !seen {

		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]

		typeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.STRING_TYPE_KIND, typeName)

		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	return tracetypes.StringValue(str, typeId), typeId, nil
}

func bytesToTupleRust(rawBytes []byte, typ *dwarf.StructType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	typeName := typ.String()

	elems := make([]tracetypes.ValueRecord, 0)

	for _, field := range typ.Field {
		tupleElem, _ := partValue(rawBytes, field.ByteOffset, field.Type, m)
		elems = append(elems, tupleElem)
	}

	typeId, seen := m.TypesIndex[typeName]

	if !seen {

		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]

		typeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.SLICE_TYPE_KIND, typeName)

		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	return tracetypes.TupleValue(elems, typeId), typeId, nil
}

func bytesToSliceRust(rawBytes []byte, typ *dwarf.StructType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	typeName := typ.String()

	rawStruct, _, err := bytesToStruct(rawBytes, typ, m)
	if err != nil {
		return nil, INVALID_TYPE_ID, err
	}

	fields := rawStruct.(tracetypes.StructValueRecord).Fields

	if len(fields) != 2 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a slice")
	}

	var addr uint32
	if addrRecord, ok := fields[0].(tracetypes.ReferenceValueRecord); ok {
		addr = uint32(addrRecord.Address)
	} else {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a slice")
	}

	var length uint32
	if lenRecord, ok := fields[1].(tracetypes.IntValueRecord); ok {
		length = uint32(lenRecord.I)
	} else {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a slice")
	}

	var elemType dwarf.Type
	if ptrTyp, ok := typ.Field[0].Type.(*dwarf.PtrType); ok {
		elemType = ptrTyp.Type
	} else {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a slice")
	}

	typeId, seen := m.TypesIndex[typeName]

	if !seen {

		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]

		typeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.SLICE_TYPE_KIND, typeName)

		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	elems, omitted, err := elementsAt(uint32(addr), length, elemType, m)
	if err != nil {
		return nil, INVALID_TYPE_ID, err
	}

	return sequence(elems, omitted, true, typeId), typeId, nil
}

func bytesToVecRust(rawBytes []byte, typ *dwarf.StructType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	// Vec<T> in Rust stdlib is essentially { buf: RawVec<T>, len: usize }.
	// The element type is stored in the TypeParamMap of the PCRecord.

	typeName := typ.String()

	// Resolve the element type via the TypeParamMap. The map is guaranteed
	// to contain the "T" parameter.
	var elemType dwarf.Type
	if m.Source != nil {
		if mp, ok := m.Source.PCRecord.TypeParamMap[typeName]; ok {
			elemType = mp["T"]
		}
	}
	if elemType == nil {
		return nil, INVALID_TYPE_ID, fmt.Errorf("could not resolve vec element type")
	}

	// Decode the Vec struct itself to obtain the data pointer and length.
	rawStruct, _, err := bytesToStruct(rawBytes, typ, m)
	if err != nil {
		return nil, INVALID_TYPE_ID, err
	}

	fields := rawStruct.(tracetypes.StructValueRecord).Fields
	if len(fields) != 2 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a vec")
	}

	// First field is RawVec<T> which holds the pointer in its first subfield
	// (Unique<T>).
	rawVecField, ok := fields[0].(tracetypes.StructValueRecord)
	if !ok {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a vec")
	}

	rawVecFields := rawVecField.Fields
	if len(rawVecFields) < 1 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a vec")
	}

	rawVecInnerField, ok := rawVecFields[0].(tracetypes.StructValueRecord)
	if !ok {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a vec")
	}

	if len(rawVecInnerField.Fields) < 1 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a vec")
	}

	ptrUniqField, ok := rawVecInnerField.Fields[0].(tracetypes.StructValueRecord)
	if !ok {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a vec")
	}

	if len(ptrUniqField.Fields) < 1 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a vec")
	}

	ptrNonNullField, ok := ptrUniqField.Fields[0].(tracetypes.StructValueRecord)
	if !ok || len(ptrNonNullField.Fields) < 1 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a vec")
	}

	ptrField, ok := ptrNonNullField.Fields[0].(tracetypes.ReferenceValueRecord)
	if !ok {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a vec")
	}

	addr := ptrField.Address

	// Second field of Vec is the current length.
	lenRecord, ok := fields[1].(tracetypes.IntValueRecord)
	if !ok {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a vec")
	}
	length := uint32(lenRecord.I)

	// Register Vec type in trace record if needed.
	typeId, seen := m.TypesIndex[typeName]
	if !seen {
		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]
		typeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.SLICE_TYPE_KIND, typeName)
		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	elems, omitted, err := elementsAt(uint32(addr), length, elemType, m)
	if err != nil {
		return nil, INVALID_TYPE_ID, err
	}

	return sequence(elems, omitted, true, typeId), typeId, nil
}

// TODO: maybe this is not Rust specific?
func bytesToVoidptr(rawBytes []byte, typ *dwarf.UintType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	typeName := typ.String()

	typeId, seen := m.TypesIndex[typeName]

	if !seen {

		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]

		typeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.SLICE_TYPE_KIND, typeName)

		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	return tracetypes.NilValue(), typeId, nil
}

// Stylus contracts use https://crates.io/crates/ruint to store variables. So we should handle them.
func bytesToRuintRust(rawBytes []byte, typ *dwarf.StructType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	typeName := typ.String()

	rawStruct, _, err := bytesToStruct(rawBytes, typ, m)
	if err != nil {
		return nil, INVALID_TYPE_ID, err
	}

	fields := rawStruct.(tracetypes.StructValueRecord).Fields

	if len(fields) != 1 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a Uint")
	}

	limbs, ok := fields[0].(tracetypes.SequenceValueRecord)
	if !ok || limbs.Omitted > 0 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not a Uint")
	}

	bytes := make([]byte, 0)
	for _, n := range limbs.Elements {
		limb, ok := tracetypes.Uint64Of(n)
		if !ok {
			return nil, INVALID_TYPE_ID, fmt.Errorf("not a Uint")
		}

		bytes = binary.LittleEndian.AppendUint64(bytes, limb)
	}

	slices.Reverse(bytes)
	for len(bytes) > 1 && bytes[0] == 0 {
		bytes = bytes[1:]
	}

	typeId, seen := m.TypesIndex[typeName]

	if !seen {
		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]

		typeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.SLICE_TYPE_KIND, typeName)

		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	return tracetypes.BigIntValue(bytes, false, typeId), typeId, nil
}

// Stylus contracts use https://crates.io/crates/alloy-primitives to store addresses. So we should handle them.
func bytesToAddressRust(rawBytes []byte, typ *dwarf.StructType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	typeName := typ.String()

	rawStruct, _, err := bytesToStruct(rawBytes, typ, m)
	if err != nil {
		return nil, INVALID_TYPE_ID, err
	}

	fields := rawStruct.(tracetypes.StructValueRecord).Fields
	if len(fields) != 1 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not an address")
	}

	// Handle second nesting
	rawStruct, ok := fields[0].(tracetypes.StructValueRecord)
	if !ok {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not an address")
	}

	fields = rawStruct.(tracetypes.StructValueRecord).Fields
	if len(fields) != 1 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not an address")
	}

	seq, ok := fields[0].(tracetypes.SequenceValueRecord)
	if !ok || seq.Omitted > 0 {
		return nil, INVALID_TYPE_ID, fmt.Errorf("not an address")
	}

	bytes := make([]byte, 0, len(seq.Elements))
	for _, e := range seq.Elements {
		iv, ok := e.(tracetypes.IntValueRecord)
		if !ok {
			return nil, INVALID_TYPE_ID, fmt.Errorf("not an address")
		}
		bytes = append(bytes, byte(iv.I))
	}

	hexStr := fmt.Sprintf("0x%x", bytes)

	typeId, seen := m.TypesIndex[typeName]
	if !seen {
		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]
		typeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.STRING_TYPE_KIND, typeName)
		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	return tracetypes.StringValue(hexStr, typeId), typeId, nil
}
