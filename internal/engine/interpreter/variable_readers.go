package interpreter

import (
	"debug/dwarf"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/tetratelabs/wazero/internal/tracetypes"
	"github.com/tetratelabs/wazero/internal/wasm"
	"github.com/tetratelabs/wazero/internal/wasmdebug"
)

func readVariable(m *wasm.ModuleInstance, v wasmdebug.VariableRecord, functionRecord wasmdebug.FunctionRecord, locals []uint64) (tracetypes.ValueRecord, error) {
	if v.Type == nil {
		return nil, errUnknownType
	}

	fb := functionRecord.FrameBase

	var memAddr uint32

	// Of the variable has a `Direct` location type, it takes precedence over all
	// all other types of location identification
	if v.Location.Typ == wasmdebug.LocationTypeDirectLocal {
		memAddr = uint32(locals[v.Location.Index])
	} else if fb.Typ == wasmdebug.LocationTypeLocal {
		memAddr = uint32(locals[fb.Index] + uint64(v.Location.Index))
	} else if fb.Typ == wasmdebug.LocationTypeGlobal {
		memAddr = uint32(m.Global(int(fb.Index)).Get())
	} else if fb.Typ == wasmdebug.OperandStack {
		// TODO: support
		return nil, fmt.Errorf("unsupported location type")
	} else {
		return nil, fmt.Errorf("invalid location type")
	}
	memSize := uint32(v.Type.Size())

	mem := m.Memory()

	rawBytes, ok := mem.Read(memAddr, memSize)
	if !ok {
		return nil, fmt.Errorf("out of range memory access")
	}

	valueRecord, _, err := bytesToValueRecord(rawBytes, v.Type, m)

	return valueRecord, err
}

// Limits of the reading of one variable, argument or result. Its memory may hold
// anything, above all before the program has assigned it, so what is found
// there must not decide how long the recorder reads or how deep it recurses.
const (
	maxReadDepth    = 16
	maxReadParts    = 20_000
	maxReadElements = 100
)

var (
	errTooDeep = errors.New("it is nested too deeply")
	errTooMany = errors.New("it has too many parts")
)

// part is the bytes of a field or an element of typ at offset in rawBytes.
func part(rawBytes []byte, offset int64, typ dwarf.Type) ([]byte, error) {
	if typ == nil {
		return nil, errUnknownType
	}
	size := typ.Size()
	if offset < 0 || size < 0 || offset > int64(len(rawBytes)) || size > int64(len(rawBytes))-offset {
		return nil, errors.New("the debug information about its size is not consistent")
	}
	return rawBytes[offset : offset+size], nil
}

// partValue reads the value of a field or an element; when it cannot be read,
// the value says so, and the rest is still worth showing.
func partValue(rawBytes []byte, offset int64, typ dwarf.Type, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId) {
	bytes, err := part(rawBytes, offset, typ)
	if err == nil {
		var val tracetypes.ValueRecord
		var typeId tracetypes.TypeId
		if val, typeId, err = bytesToValueRecord(bytes, typ, m); err == nil {
			return val, typeId
		}
	}
	return tracetypes.NotAvailable(err), INVALID_TYPE_ID
}

// elementsAt reads a sequence of `length` elements from the memory at addr: the
// first maxReadElements, after a check that all of them are inside it.
func elementsAt(addr, length uint32, typ dwarf.Type, m *wasm.ModuleInstance) (elems []tracetypes.ValueRecord, omitted int, err error) {
	if typ == nil {
		return nil, 0, errUnknownType
	}
	size := typ.Size()
	mem := m.Memory()
	if size < 0 || uint64(addr)+uint64(length)*uint64(size) > uint64(mem.Size()) {
		return nil, 0, errors.New("its elements are outside the memory")
	}
	read := min(length, maxReadElements)
	bytes, ok := mem.Read(addr, read*uint32(size))
	if !ok {
		return nil, 0, errors.New("its elements are outside the memory")
	}
	elems = make([]tracetypes.ValueRecord, 0, read)
	for i := int64(0); i < int64(read); i++ {
		elem, _ := partValue(bytes, i*size, typ, m)
		elems = append(elems, elem)
	}
	return elems, int(length - read), nil
}

func sequence(elems []tracetypes.ValueRecord, omitted int, isSlice bool, typeId tracetypes.TypeId) tracetypes.ValueRecord {
	value := tracetypes.SequenceValue(elems, isSlice, typeId)
	value.Omitted = omitted
	return value
}

func bytesToValueRecord(rawBytes []byte, typ dwarf.Type, m *wasm.ModuleInstance) (val tracetypes.ValueRecord, typeId tracetypes.TypeId, err error) {
	if m.ReadDepth == 0 {
		m.ReadParts = 0
	}
	if m.ReadDepth >= maxReadDepth {
		return nil, INVALID_TYPE_ID, errTooDeep
	}
	if m.ReadParts++; m.ReadParts > maxReadParts {
		return nil, INVALID_TYPE_ID, errTooMany
	}
	m.ReadDepth++
	defer func() {
		m.ReadDepth--
		// debug/dwarf hands out types with a part missing when it does not know
		// that part, and its own String and Size then panic on them.
		if r := recover(); r != nil {
			val, typeId, err = nil, INVALID_TYPE_ID, errUnknownType
		}
	}()

	switch t := typ.(type) {
	case nil:
		return nil, INVALID_TYPE_ID, errUnknownType

	case *dwarf.IntType:
		val, typeId, err = bytesToInt(rawBytes, t, m)

	case *dwarf.UintType:
		// TODO: make these language specific
		typeStr := typ.String()
		if typeStr == "()" {
			val, typeId, err = bytesToVoidptr(rawBytes, t, m)
		} else {
			val, typeId, err = bytesToUint(rawBytes, t, m)
		}

	case *dwarf.BoolType:
		val, typeId, err = bytesToBool(rawBytes, t, m)

	case *dwarf.FloatType:
		val, typeId, err = bytesToFloat(rawBytes, t, m)

	case *dwarf.StructType:
		// TODO: make these language specific
		typeStr := typ.String()
		if typeStr == "struct &str" {
			val, typeId, err = bytesToStringRust(rawBytes, t, m)
		} else if strings.HasPrefix(typeStr, "struct (") && strings.HasSuffix(typeStr, ")") {
			val, typeId, err = bytesToTupleRust(rawBytes, t, m)
		} else if strings.HasPrefix(typeStr, "struct &[") && strings.HasSuffix(typeStr, "]") {
			val, typeId, err = bytesToSliceRust(rawBytes, t, m)
		} else if strings.HasPrefix(typeStr, "struct Vec<") && strings.HasSuffix(typeStr, ">") {
			val, typeId, err = bytesToVecRust(rawBytes, t, m)
		} else if typeStr == "struct Address" {
			val, typeId, err = bytesToAddressRust(rawBytes, t, m)
		} else if strings.HasPrefix(typeStr, "struct Uint<") && strings.HasSuffix(typeStr, ">") {
			val, typeId, err = bytesToRuintRust(rawBytes, t, m)
		} else {
			val, typeId, err = bytesToStruct(rawBytes, t, m)
		}

	case *dwarf.PtrType:
		val, typeId, err = bytesToPointer(rawBytes, t, m)

	case *dwarf.ArrayType:
		val, typeId, err = bytesToArray(rawBytes, t, m)

	default:
		return nil, INVALID_TYPE_ID, fmt.Errorf("the recorder cannot read a %s", typ)
	}

	return
}

// errUnknownType is why a value of a type that debug/dwarf does not know is not
// available: Rust's `char` (DW_ATE_UTF) and every type that contains one.
var errUnknownType = errors.New("the recorder cannot read its type")

// errUnknownContents is why a struct type with a size but no fields is not
// available: debug/dwarf passes over the variants of a Rust enum.
var errUnknownContents = errors.New("the recorder cannot read the contents of an enum")

const INVALID_TYPE_ID = tracetypes.TypeId(0xffffffffffffffff)

func bytesToInt(rawBytes []byte, typ *dwarf.IntType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	size := typ.ByteSize
	var intVal int64
	wide := size == 16 && len(rawBytes) == 16

	switch size {
	case 1:
		intVal = int64(int8(rawBytes[0]))

	case 2:
		intVal = int64(int16(binary.LittleEndian.Uint16(rawBytes)))

	case 4:
		intVal = int64(int32(binary.LittleEndian.Uint32(rawBytes)))

	case 8:
		intVal = int64(binary.LittleEndian.Uint64(rawBytes))

	case 16:
		if !wide {
			return nil, INVALID_TYPE_ID, errors.New("not all of its 16 bytes are at hand")
		}

	default:
		return nil, INVALID_TYPE_ID, fmt.Errorf("unsupported int variable byte size %v", size)
	}

	// TODO: what should the string parameter be?
	// intTypeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.INT_TYPE_KIND, "Int")
	// typeId := record.RegisterTypeWithNewId(typ.Name, intTypeRecord)

	typeName := typ.String()

	typeId, seen := m.TypesIndex[typeName]

	if !seen {

		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]

		typeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.INT_TYPE_KIND, typeName)

		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	if wide {
		return tracetypes.Int128Value(rawBytes, true, typeId), typeId, nil
	}
	return tracetypes.IntValue(intVal, typeId), typeId, nil
}

func bytesToUint(rawBytes []byte, typ *dwarf.UintType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	size := typ.ByteSize
	var intVal uint64
	wide := size == 16 && len(rawBytes) == 16

	switch size {
	case 1:
		intVal = uint64(rawBytes[0])

	case 2:
		intVal = uint64(binary.LittleEndian.Uint16(rawBytes))

	case 4:
		intVal = uint64(binary.LittleEndian.Uint32(rawBytes))

	case 8:
		intVal = binary.LittleEndian.Uint64(rawBytes)

	case 16:
		if !wide {
			return nil, INVALID_TYPE_ID, errors.New("not all of its 16 bytes are at hand")
		}

	default:
		return nil, INVALID_TYPE_ID, fmt.Errorf("unsupported uint variable byte size %v", size)
	}

	typeName := typ.String()

	typeId, seen := m.TypesIndex[typeName]

	if !seen {

		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]

		typeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.INT_TYPE_KIND, typeName)

		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	if wide {
		return tracetypes.Int128Value(rawBytes, false, typeId), typeId, nil
	}
	return tracetypes.UintValue(intVal, typeId), typeId, nil
}

func bytesToBool(rawBytes []byte, typ *dwarf.BoolType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	size := typ.ByteSize
	var boolVal bool

	switch size {
	case 1:
		boolVal = rawBytes[0] != 0

	default:
		return nil, INVALID_TYPE_ID, fmt.Errorf("unsupported bool variable byte size %v", size)
	}

	typeName := typ.String()

	typeId, seen := m.TypesIndex[typeName]

	if !seen {

		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]

		typeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.BOOL_TYPE_KIND, typeName)

		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	return tracetypes.BoolValue(boolVal, typeId), typeId, nil
}

func bytesToFloat(rawBytes []byte, typ *dwarf.FloatType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	size := typ.ByteSize
	var floatVal float64

	switch size {
	case 4:
		floatVal = float64(math.Float32frombits(binary.LittleEndian.Uint32(rawBytes)))

	case 8:
		floatVal = math.Float64frombits(binary.LittleEndian.Uint64(rawBytes))

	default:
		return nil, INVALID_TYPE_ID, fmt.Errorf("unsupported float variable byte size %v", size)
	}

	typeName := typ.String()

	typeId, seen := m.TypesIndex[typeName]

	if !seen {

		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]

		typeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.FLOAT_TYPE_KIND, typeName)

		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	return tracetypes.FloatValue(floatVal, typeId), typeId, nil
}

// TODO: Finish
func bytesToStruct(rawBytes []byte, typ *dwarf.StructType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	if len(typ.Field) == 0 && typ.ByteSize > 0 {
		return nil, INVALID_TYPE_ID, errUnknownContents
	}

	values := make([]tracetypes.ValueRecord, 0)

	types := make([]tracetypes.FieldTypeRecord, 0)

	names := make([]string, 0, len(typ.Field))

	for _, field := range typ.Field {
		res, fieldTypeId := partValue(rawBytes, field.ByteOffset, field.Type, m)
		types = append(types, tracetypes.NewFieldTypeRecord(field.Name, fieldTypeId))
		values = append(values, res)
		names = append(names, field.Name)
	}

	typeName := typ.String()

	typeId, seen := m.TypesIndex[typeName]

	if !seen {

		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]

		typeSpecificInfo := tracetypes.NewStructTypeInfo(types)

		typeRecord := tracetypes.NewTypeRecord(tracetypes.STRUCT_TYPE_KIND, typeName, typeSpecificInfo)

		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	value := tracetypes.StructValue(values, typeId)
	value.Names = names
	return value, typeId, nil
}

func bytesToPointer(rawBytes []byte, typ *dwarf.PtrType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	if len(rawBytes) < 4 {
		return nil, INVALID_TYPE_ID, errors.New("not all of the address is at hand")
	}
	addr := binary.LittleEndian.Uint32(rawBytes)

	typeName := typ.String()

	typeId, seen := m.TypesIndex[typeName]

	if !seen {

		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]

		typeSpecificInfo := tracetypes.NewPointerTypeInfo(INVALID_TYPE_ID)

		typeRecord := tracetypes.NewTypeRecord(tracetypes.POINTER_TYPE_KIND, typeName, typeSpecificInfo)

		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	// What it points to is not read: only the address is recorded, and a
	// pointer may lead back to itself, to nothing, or to freed memory.
	return tracetypes.ReferenceValue(tracetypes.NilValue(), uint64(addr), false, typeId), typeId, nil
}

func bytesToArray(rawBytes []byte, typ *dwarf.ArrayType, m *wasm.ModuleInstance) (tracetypes.ValueRecord, tracetypes.TypeId, error) {
	if typ.Count < 0 {
		return nil, INVALID_TYPE_ID, errors.New("its length is not known")
	}
	if _, err := part(rawBytes, 0, typ); err != nil {
		return nil, INVALID_TYPE_ID, err
	}

	elems := make([]tracetypes.ValueRecord, 0)
	for i := int64(0); i < min(typ.Count, maxReadElements); i++ {
		elem, _ := partValue(rawBytes, i*typ.Type.Size(), typ.Type, m)
		elems = append(elems, elem)
	}

	typeName := typ.String()

	// TODO: Record array Type info
	typeId, seen := m.TypesIndex[typeName]

	if !seen {

		m.TypesIndex[typeName] = tracetypes.TypeId(len(m.TypesIndex))
		typeId = m.TypesIndex[typeName]

		typeRecord := tracetypes.NewSimpleTypeRecord(tracetypes.ARRAY_TYPE_KIND, typeName)

		m.Record.RegisterTypeWithNewId(typeName, typeRecord)
	}

	return sequence(elems, int(typ.Count)-len(elems), false, typeId), typeId, nil
}
