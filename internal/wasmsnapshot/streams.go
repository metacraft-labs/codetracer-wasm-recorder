package wasmsnapshot

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/internal/wasm"
	"github.com/tetratelabs/wazero/internal/xxh3"
)

// SnapshotFormatVersion is the revision of the `snap*` stream encodings.
//
// Version gating follows CAS spec §10 with the deliberate narrowing snapshot
// spec §6 spells out: an unrecognised version **disables seeking and nothing
// else**. `Load` therefore reports an `*UnsupportedVersionError` as a
// diagnostic and the caller falls back to linear replay, instead of rejecting
// a recording it is perfectly able to materialise.
//
// Revisions:
//
//   - 1: memory, globals and tables.
//   - 2: drop state for every data and element segment, appended to each
//     `snaptab.dat` slice. Superseded by 3 and no longer read.
//   - 3: drop state for passive segments only, in its own `snapseg.dat`
//     stream located by its own `snapshot.idx` offset; `snaptab.dat` holds
//     tables only again.
//
// Every revision before this one is refused by this gate rather than read as
// the current layout. A version-2 `snaptab.dat` slice has trailing bitmaps a
// version-3 reader would reject as corrupt, and a version-1 snapshot cannot
// say what was dropped at all; for both, the linear replay the gate falls
// back to is right for every module. The same constant versions the
// `snappages.ns` sidecar (`pagecas.go`), so a page store written alongside a
// superseded index is refused with it.
const SnapshotFormatVersion uint16 = 3

// CASFormat is the CAS spec §4 algorithm identifier, carried in `snapshot.idx` so a
// future hash-family transition is detectable rather than silent.
const CASFormat = "page-xxh3-128"

// Namespace names, per snapshot spec §6. Each follows the CTFS house style —
// a stem naming what the stream holds, plus a kind suffix — the way
// `cp.entry.lay`, `cppages.ns`, `calls.idx` and `coverage.tc` do. The MCR
// counterpart of each is recorded per-constant rather than encoded in the
// name.
//
// # Twelve characters, and what that ceiling already cost once
//
// Base40 packs exactly twelve characters into the u64 `FileEntry.Name`
// (`CTFS-Binary-Format.md` §3), so no namespace name may exceed twelve. That
// is not an academic limit: an earlier revision of snapshot spec §6 mirrored
// MCR's names one-for-one with a `w` prefix, and since MCR's `cp.entry.lay` is
// twelve exactly, `wcp.entry.lay` came to thirteen and could not be encoded at
// all. M38 shortened those to `wcpentry.lay` / `wcpentry.mem` to fit.
//
// M56 replaced that whole opaque `wcp` ("wasm checkpoint") family with the
// descriptive names below. The ceiling still binds and there is no room to
// spell any of them out further: `snapshot.idx`, `snapshot.lay`,
// `snapshot.mem`, `snappages.ns` and `snapglob.dat` are twelve exactly, and
// `snaptab.dat` and `snapseg.dat` are eleven.
//
// The rename needed no migration path. No container carrying the old names had
// ever been written outside a test's temp dir — the fixtures that exercise
// these streams are produced at test time, not committed — so there is
// deliberately no compatibility shim for the `wcp` spelling.
const (
	// NamespaceIndex is the snapshot / quiescent-point index.
	NamespaceIndex = "snapshot.idx"
	// NamespaceLayout carries per-snapshot region descriptors
	// (MCR: `cp.entry.lay`).
	NamespaceLayout = "snapshot.lay"
	// NamespaceInlineMem carries inline page bytes for `kind=0` regions
	// (MCR: `cp.entry.mem`).
	NamespaceInlineMem = "snapshot.mem"
	// NamespacePages is the per-trace CAS tier (MCR: `cppages.ns`).
	NamespacePages = "snappages.ns"
	// NamespaceGlobals carries global values per snapshot.
	NamespaceGlobals = "snapglob.dat"
	// NamespaceTables carries table contents per snapshot.
	NamespaceTables = "snaptab.dat"
	// NamespaceSegments carries, per snapshot, which passive data and element
	// segments have been dropped (see encodeSegments).
	NamespaceSegments = "snapseg.dat"
)

// NamespaceNames lists every stream this package writes, in a stable order.
// A `.ct` carrying none of them is a complete, valid recording (snapshot spec
// §6); a reader that does not understand them replays linearly.
func NamespaceNames() []string {
	return []string{
		NamespaceIndex, NamespaceLayout, NamespaceInlineMem,
		NamespacePages, NamespaceGlobals, NamespaceTables, NamespaceSegments,
	}
}

// UnsupportedVersionError is the narrowed version gate of snapshot spec §6: it
// means "seeking is unavailable", never "this recording is unreadable".
type UnsupportedVersionError struct {
	Stream  string
	Version uint16
}

func (e *UnsupportedVersionError) Error() string {
	return fmt.Sprintf(
		"snapshot stream %s is version %d; this build understands version %d. "+
			"Seeking is unavailable for this recording — it will be materialised by "+
			"linear replay instead. (The snapshot streams are additive and disjoint "+
			"from the boundary streams, so an unrecognised version disables seeking "+
			"and nothing else; see WASM-Replay-Snapshots-And-Slices.md §6.)",
		e.Stream, e.Version, SnapshotFormatVersion)
}

// ---------------------------------------------------------------------------
// `snapshot.idx`
// ---------------------------------------------------------------------------

// indexMagic identifies `snapshot.idx`, at offset 0.
//
// The in-stream magics in this format are a short stem plus one discriminator
// character: `NSB1` (namespace B-tree, revision 1), `CTMD` (CodeTracer
// metadata), and the pair here — `SNPI` (snapshot index) and `SNPV` (snapshot
// version, in `pagecas.go`). The stem tracks the namespace stem, so the two
// snapshot records read as a family alongside `snapshot.*` / `snap*`. The
// discriminator is a *kind* letter rather than a revision digit as in `NSB1`
// and the historical `WPG1`, because these records carry
// `SnapshotFormatVersion` in a field of their own; a digit here would be a
// second, redundant place for a revision to disagree with itself.
//
// **It must not be `NSB1`.** `snapshot.idx` is a flat record array, not a
// namespace, and a CTFS namespace reader pointed at it has to refuse at the
// magic check rather than mis-walk it as a B-tree. That is the same property
// the historical `WPG1` was chosen for when the page store was a flat sorted
// table, and it is why a snapshot stream never borrows the namespace magic.
var indexMagic = [4]byte{'S', 'N', 'P', 'I'}

const (
	indexHeaderSize = 32
	indexRecordSize = 88
)

// Record flags.
const (
	// flagHasSnapshot marks a quiescent point that carries snapshot data.
	// Points without it are legal snapshot locations that this derivation
	// run chose not to snapshot — they are still listed, because snapshot
	// spec §8 wants a consumer to be able to enumerate legal points.
	flagHasSnapshot uint32 = 1 << 0
	// flagBaseSnapshot marks a slice boundary (snapshot spec §7). Written but
	// not yet acted upon; see the M38 completion note on slices.
	flagBaseSnapshot uint32 = 1 << 1
)

// IndexRecord is one `snapshot.idx` entry: one quiescent point, with the offsets
// of its data in the other streams.
type IndexRecord struct {
	Ordinal       uint32
	ExportsBefore uint32
	CrossingSeq   int32
	Flags         uint32
	MemoryBytes   uint64
	LayOffset     uint64
	LayLength     uint64
	GlobOffset    uint64
	GlobLength    uint64
	TabOffset     uint64
	TabLength     uint64
	SegOffset     uint64
	SegLength     uint64
}

// HasSnapshot reports whether this point carries snapshot data.
func (r IndexRecord) HasSnapshot() bool { return r.Flags&flagHasSnapshot != 0 }

// IsBase reports whether this point is a slice base (snapshot spec §7).
func (r IndexRecord) IsBase() bool { return r.Flags&flagBaseSnapshot != 0 }

func encodeIndex(records []IndexRecord) []byte {
	out := make([]byte, indexHeaderSize+len(records)*indexRecordSize)
	copy(out, indexMagic[:])
	binary.LittleEndian.PutUint16(out[4:], SnapshotFormatVersion)
	binary.LittleEndian.PutUint16(out[6:], 0) // flags, reserved
	binary.LittleEndian.PutUint32(out[8:], PageSize)
	binary.LittleEndian.PutUint32(out[12:], uint32(len(records)))
	copy(out[16:32], CASFormat)
	for i, r := range records {
		b := out[indexHeaderSize+i*indexRecordSize:]
		binary.LittleEndian.PutUint32(b[0:], r.Ordinal)
		binary.LittleEndian.PutUint32(b[4:], r.ExportsBefore)
		binary.LittleEndian.PutUint32(b[8:], uint32(r.CrossingSeq))
		binary.LittleEndian.PutUint32(b[12:], r.Flags)
		binary.LittleEndian.PutUint64(b[16:], r.MemoryBytes)
		binary.LittleEndian.PutUint64(b[24:], r.LayOffset)
		binary.LittleEndian.PutUint64(b[32:], r.LayLength)
		binary.LittleEndian.PutUint64(b[40:], r.GlobOffset)
		binary.LittleEndian.PutUint64(b[48:], r.GlobLength)
		binary.LittleEndian.PutUint64(b[56:], r.TabOffset)
		binary.LittleEndian.PutUint64(b[64:], r.TabLength)
		binary.LittleEndian.PutUint64(b[72:], r.SegOffset)
		binary.LittleEndian.PutUint64(b[80:], r.SegLength)
	}
	return out
}

func decodeIndex(raw []byte) ([]IndexRecord, error) {
	if len(raw) < indexHeaderSize {
		return nil, fmt.Errorf("wasmsnapshot: %s is %d bytes, too short for its header",
			NamespaceIndex, len(raw))
	}
	if [4]byte(raw[0:4]) != indexMagic {
		return nil, fmt.Errorf("wasmsnapshot: %s does not carry the %q magic",
			NamespaceIndex, string(indexMagic[:]))
	}
	if v := binary.LittleEndian.Uint16(raw[4:]); v != SnapshotFormatVersion {
		return nil, &UnsupportedVersionError{Stream: NamespaceIndex, Version: v}
	}
	if ps := binary.LittleEndian.Uint32(raw[8:]); ps != PageSize {
		return nil, fmt.Errorf(
			"wasmsnapshot: %s addresses %d-byte pages; this build uses %d",
			NamespaceIndex, ps, PageSize)
	}
	if got := string(trimNul(raw[16:32])); got != CASFormat {
		return nil, fmt.Errorf(
			"wasmsnapshot: %s declares CAS format %q; this build implements %q",
			NamespaceIndex, got, CASFormat)
	}
	// The count comes from the file, so it is checked against the length
	// before it sizes anything, and in uint64: in a 32-bit int, a count such as
	// 0x80000000 is negative and its product with the record size wraps to a
	// value that can match the length, which then sizes a negative allocation.
	n := uint64(binary.LittleEndian.Uint32(raw[12:]))
	if indexHeaderSize+n*indexRecordSize != uint64(len(raw)) {
		return nil, fmt.Errorf(
			"wasmsnapshot: %s declares %d record(s) but is %d bytes",
			NamespaceIndex, n, len(raw))
	}
	out := make([]IndexRecord, n)
	for i := range out {
		b := raw[indexHeaderSize+i*indexRecordSize:]
		out[i] = IndexRecord{
			Ordinal:       binary.LittleEndian.Uint32(b[0:]),
			ExportsBefore: binary.LittleEndian.Uint32(b[4:]),
			CrossingSeq:   int32(binary.LittleEndian.Uint32(b[8:])),
			Flags:         binary.LittleEndian.Uint32(b[12:]),
			MemoryBytes:   binary.LittleEndian.Uint64(b[16:]),
			LayOffset:     binary.LittleEndian.Uint64(b[24:]),
			LayLength:     binary.LittleEndian.Uint64(b[32:]),
			GlobOffset:    binary.LittleEndian.Uint64(b[40:]),
			GlobLength:    binary.LittleEndian.Uint64(b[48:]),
			TabOffset:     binary.LittleEndian.Uint64(b[56:]),
			TabLength:     binary.LittleEndian.Uint64(b[64:]),
			SegOffset:     binary.LittleEndian.Uint64(b[72:]),
			SegLength:     binary.LittleEndian.Uint64(b[80:]),
		}
	}
	return out, nil
}

func trimNul(b []byte) []byte {
	for i, c := range b {
		if c == 0 {
			return b[:i]
		}
	}
	return b
}

// ---------------------------------------------------------------------------
// `snapshot.lay` — region descriptors (CAS spec §3)
// ---------------------------------------------------------------------------

func encodeRegions(regions []Region) []byte {
	out := make([]byte, 4)
	binary.LittleEndian.PutUint32(out, uint32(len(regions)))
	var scratch [8]byte
	put64 := func(v uint64) {
		binary.LittleEndian.PutUint64(scratch[:], v)
		out = append(out, scratch[:]...)
	}
	put32 := func(v uint32) {
		binary.LittleEndian.PutUint32(scratch[:4], v)
		out = append(out, scratch[:4]...)
	}
	putHashes := func(hs []xxh3.Uint128) {
		for _, h := range hs {
			b := h.Bytes()
			out = append(out, b[:]...)
		}
	}
	for _, r := range regions {
		put64(r.Base)
		put64(r.Size)
		put32(r.Protect)
		put32(r.Flags)
		out = append(out, r.Kind, 0, 0, 0) // kind + reserved[3], MUST be zero
		switch r.Kind {
		case KindFull:
			put64(r.FileOffset)
		case KindHashRef:
			put32(uint32(len(r.Hashes)))
			putHashes(r.Hashes)
		case KindRunHashRef:
			put32(uint32(len(r.Runs)))
			for _, run := range r.Runs {
				put64(run.CacheID)
				put32(uint32(len(run.Hashes)))
				putHashes(run.Hashes)
			}
		}
	}
	return out
}

// regionReader is a bounds-checked cursor. Every field read goes through it so
// a truncated stream produces a named error instead of a panic.
type regionReader struct {
	b   []byte
	at  int
	err error
}

func (r *regionReader) need(n int) []byte {
	if r.err != nil {
		return make([]byte, n)
	}
	if r.at+n > len(r.b) {
		r.err = fmt.Errorf(
			"wasmsnapshot: %s is truncated: %d more byte(s) needed at offset %d of %d",
			NamespaceLayout, n, r.at, len(r.b))
		return make([]byte, n)
	}
	s := r.b[r.at : r.at+n]
	r.at += n
	return s
}

func (r *regionReader) u32() uint32 { return binary.LittleEndian.Uint32(r.need(4)) }
func (r *regionReader) u64() uint64 { return binary.LittleEndian.Uint64(r.need(8)) }

func (r *regionReader) hashes(n uint32) ([]xxh3.Uint128, error) {
	// Guard before allocating: a corrupt count must not turn into a
	// multi-gigabyte allocation.
	if uint64(n)*16 > uint64(len(r.b)-r.at) {
		return nil, fmt.Errorf(
			"wasmsnapshot: %s declares %d page hash(es) but only %d byte(s) remain",
			NamespaceLayout, n, len(r.b)-r.at)
	}
	out := make([]xxh3.Uint128, n)
	for i := range out {
		var hb [16]byte
		copy(hb[:], r.need(16))
		out[i] = xxh3.Uint128FromBytes(hb)
	}
	return out, r.err
}

func decodeRegions(raw []byte) ([]Region, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	r := &regionReader{b: raw}
	n := r.u32()
	if r.err != nil {
		return nil, r.err
	}
	if uint64(n)*32 > uint64(len(raw)) {
		return nil, fmt.Errorf(
			"wasmsnapshot: %s declares %d region(s), more than %d bytes can hold",
			NamespaceLayout, n, len(raw))
	}
	regions := make([]Region, 0, n)
	for i := uint32(0); i < n; i++ {
		var reg Region
		reg.Base = r.u64()
		reg.Size = r.u64()
		reg.Protect = r.u32()
		reg.Flags = r.u32()
		kb := r.need(4)
		reg.Kind = kb[0]
		if kb[1] != 0 || kb[2] != 0 || kb[3] != 0 {
			return nil, fmt.Errorf(
				"wasmsnapshot: %s region %d has non-zero reserved bytes; CAS spec §3 "+
					"requires them to be zero", NamespaceLayout, i)
		}
		if r.err != nil {
			return nil, r.err
		}
		switch reg.Kind {
		case KindFull:
			reg.FileOffset = r.u64()
		case KindHashRef:
			c := r.u32()
			if r.err != nil {
				return nil, r.err
			}
			hs, err := r.hashes(c)
			if err != nil {
				return nil, err
			}
			reg.Hashes = hs
		case KindRunHashRef:
			runs := r.u32()
			if r.err != nil {
				return nil, r.err
			}
			if uint64(runs)*12 > uint64(len(raw)-r.at) {
				return nil, fmt.Errorf(
					"wasmsnapshot: %s region %d declares %d run(s), more than the "+
						"remaining bytes can hold", NamespaceLayout, i, runs)
			}
			for j := uint32(0); j < runs; j++ {
				var run HashRun
				run.CacheID = r.u64()
				c := r.u32()
				if r.err != nil {
					return nil, r.err
				}
				hs, err := r.hashes(c)
				if err != nil {
					return nil, err
				}
				run.Hashes = hs
				reg.Runs = append(reg.Runs, run)
			}
		default:
			return nil, fmt.Errorf(
				"wasmsnapshot: %s region %d has unknown kind %d", NamespaceLayout, i, reg.Kind)
		}
		if r.err != nil {
			return nil, r.err
		}
		regions = append(regions, reg)
	}
	return regions, nil
}

// ---------------------------------------------------------------------------
// `snapglob.dat` and `snaptab.dat`
// ---------------------------------------------------------------------------

const (
	globalRecordSize = 20
	// tableHeaderSize opens each table in a `snaptab.dat` slice: its
	// reference type, three reserved bytes and its element count (u32).
	tableHeaderSize = 8
)

func encodeGlobals(gs []GlobalValue) []byte {
	out := make([]byte, 4+len(gs)*globalRecordSize)
	binary.LittleEndian.PutUint32(out, uint32(len(gs)))
	for i, g := range gs {
		b := out[4+i*globalRecordSize:]
		b[0] = g.ValueType
		if g.Mutable {
			b[1] = 1
		}
		binary.LittleEndian.PutUint64(b[4:], g.Lo)
		binary.LittleEndian.PutUint64(b[12:], g.Hi)
	}
	return out
}

func decodeGlobals(raw []byte) ([]GlobalValue, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) < 4 {
		return nil, fmt.Errorf("wasmsnapshot: %s slice is %d bytes", NamespaceGlobals, len(raw))
	}
	// In uint64, for the same reason as in decodeIndex.
	n := uint64(binary.LittleEndian.Uint32(raw))
	if 4+n*globalRecordSize != uint64(len(raw)) {
		return nil, fmt.Errorf(
			"wasmsnapshot: %s slice declares %d global(s) but is %d bytes",
			NamespaceGlobals, n, len(raw))
	}
	out := make([]GlobalValue, n)
	for i := range out {
		b := raw[4+i*globalRecordSize:]
		out[i] = GlobalValue{
			ValueType: api.ValueType(b[0]),
			Mutable:   b[1] != 0,
			Lo:        binary.LittleEndian.Uint64(b[4:]),
			Hi:        binary.LittleEndian.Uint64(b[12:]),
		}
	}
	return out, nil
}

func encodeTables(ts []TableValue) []byte {
	out := make([]byte, 4)
	binary.LittleEndian.PutUint32(out, uint32(len(ts)))
	var scratch [4]byte
	for _, t := range ts {
		out = append(out, t.RefType, 0, 0, 0)
		binary.LittleEndian.PutUint32(scratch[:], uint32(len(t.Elements)))
		out = append(out, scratch[:]...)
		for _, e := range t.Elements {
			binary.LittleEndian.PutUint32(scratch[:], uint32(e))
			out = append(out, scratch[:]...)
		}
	}
	return out
}

func decodeTables(raw []byte) ([]TableValue, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) < 4 {
		return nil, fmt.Errorf("wasmsnapshot: %s slice is %d bytes", NamespaceTables, len(raw))
	}
	// Both counts come from the file, so each is checked against the bytes
	// left before it sizes anything, in uint64 for the reason given in
	// decodeIndex. A table takes at least its header, so the table count is
	// bounded by the slice before the table vector is reserved: reserving
	// first let a slice opening with FF FF FF FF ask for about 137 GB.
	n := uint64(binary.LittleEndian.Uint32(raw))
	if n*tableHeaderSize > uint64(len(raw)-4) {
		return nil, fmt.Errorf(
			"wasmsnapshot: %s slice declares %d table(s), more than its %d bytes can hold",
			NamespaceTables, n, len(raw))
	}
	at := 4
	out := make([]TableValue, 0, n)
	for i := uint64(0); i < n; i++ {
		if at+tableHeaderSize > len(raw) {
			return nil, fmt.Errorf("wasmsnapshot: %s slice is truncated at table %d", NamespaceTables, i)
		}
		t := TableValue{RefType: raw[at]}
		count := uint64(binary.LittleEndian.Uint32(raw[at+4:]))
		at += tableHeaderSize
		if count*4 > uint64(len(raw)-at) {
			return nil, fmt.Errorf(
				"wasmsnapshot: %s table %d declares %d element(s) but the slice is %d bytes",
				NamespaceTables, i, count, len(raw))
		}
		t.Elements = make([]int32, count)
		for j := range t.Elements {
			t.Elements[j] = int32(binary.LittleEndian.Uint32(raw[at:]))
			at += 4
		}
		out = append(out, t)
	}
	if at != len(raw) {
		return nil, fmt.Errorf(
			"wasmsnapshot: %s slice has %d trailing byte(s)", NamespaceTables, len(raw)-at)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// `snapseg.dat`
// ---------------------------------------------------------------------------

// segmentHeaderSize is the two passive-segment counts that open a
// `snapseg.dat` slice.
const segmentHeaderSize = 8

// encodeSegments renders one snapshot's `snapseg.dat` slice: which passive
// data and element segments the module had dropped.
//
//	[passive_data_count u32][passive_elem_count u32]
//	[bitmap: ceil((passive_data_count + passive_elem_count) / 8) bytes]
//
// The bitmap is one bit sequence, least significant bit of each byte first:
// bit i for i < passive_data_count is the i-th passive data segment in module
// order, and the bits after it are the passive element segments in module
// order. A bit is set when that segment is dropped. The padding bits that
// complete the last byte are zero, and the decoder holds them to that.
//
// Only passive segments are listed because they are the only ones whose drop
// state a module can observe changing: the WebAssembly spec drops active and
// declarative segments at instantiation, so every instance of a module agrees
// on them. The counts are carried so a slice can be decoded, and checked
// against a module, without the module in hand.
func encodeSegments(droppedData, droppedElems []bool) []byte {
	out := make([]byte, segmentHeaderSize, segmentHeaderSize+bitmapBytes(len(droppedData)+len(droppedElems)))
	binary.LittleEndian.PutUint32(out[0:], uint32(len(droppedData)))
	binary.LittleEndian.PutUint32(out[4:], uint32(len(droppedElems)))
	bits := make([]bool, 0, len(droppedData)+len(droppedElems))
	bits = append(append(bits, droppedData...), droppedElems...)
	return appendBitmap(out, bits)
}

// decodeSegments reads back one `snapseg.dat` slice written by encodeSegments.
func decodeSegments(raw []byte) (droppedData, droppedElems []bool, err error) {
	if len(raw) < segmentHeaderSize {
		return nil, nil, fmt.Errorf(
			"wasmsnapshot: %s slice is %d bytes, too short for its segment counts",
			NamespaceSegments, len(raw))
	}
	// Widen before adding: two u32 counts near the top of the range must not
	// wrap into a small, plausible-looking total.
	nd := uint64(binary.LittleEndian.Uint32(raw[0:]))
	ne := uint64(binary.LittleEndian.Uint32(raw[4:]))
	if want := uint64(segmentHeaderSize) + (nd+ne+7)/8; want != uint64(len(raw)) {
		// Checked before anything is allocated, so a hostile count cannot
		// size an allocation: the slice must already hold every bit.
		return nil, nil, fmt.Errorf(
			"wasmsnapshot: %s slice declares %d passive data and %d passive element "+
				"segment(s), which take %d bytes, but is %d bytes",
			NamespaceSegments, nd, ne, want, len(raw))
	}
	if nd+ne > math.MaxInt {
		// Unreachable on a 64-bit build, where two u32 counts always fit an
		// int. On a 32-bit one the length check above admits up to eight bits
		// per byte of the slice, more than an int can count once the slice
		// passes 256 MB, and the conversion below would wrap.
		return nil, nil, fmt.Errorf(
			"wasmsnapshot: %s slice declares %d segment(s), more than this build can index",
			NamespaceSegments, nd+ne)
	}
	bits, err := readBitmap(raw[segmentHeaderSize:], int(nd+ne))
	if err != nil {
		return nil, nil, err
	}
	return bits[:nd:nd], bits[nd:], nil
}

// bitmapBytes is the size of a bitmap of n bits. It is written so that it
// cannot overflow for any n, unlike (n + 7) / 8 near math.MaxInt.
func bitmapBytes(n int) int { return n/8 + (n%8+7)/8 }

// appendBitmap appends bits as a least-significant-bit-first bitmap.
func appendBitmap(out []byte, bits []bool) []byte {
	bm := make([]byte, bitmapBytes(len(bits)))
	for i, set := range bits {
		if set {
			bm[i/8] |= 1 << (i % 8)
		}
	}
	return append(out, bm...)
}

// readBitmap reads n bits written by appendBitmap; bm must be exactly
// bitmapBytes(n) long.
func readBitmap(bm []byte, n int) ([]bool, error) {
	if n%8 != 0 && bm[len(bm)-1]>>(n%8) != 0 {
		// A set bit past the last segment is not a drop of anything; it is a
		// stream that does not say what it claims to.
		return nil, fmt.Errorf(
			"wasmsnapshot: %s slice's segment bitmap has bits set past segment %d",
			NamespaceSegments, n-1)
	}
	bits := make([]bool, n)
	for i := range bits {
		bits[i] = bm[i/8]&(1<<(i%8)) != 0
	}
	return bits, nil
}

// refTypeName renders a table's reference type for a diagnostic.
func refTypeName(t byte) string {
	switch t {
	case wasm.RefTypeFuncref:
		return "funcref"
	case wasm.RefTypeExternref:
		return "externref"
	default:
		return fmt.Sprintf("reftype %#x", t)
	}
}
