package fastcbor

import (
	"cmp"
	"encoding"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"unsafe"

	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/utils/cbor/internal/cursor"
)

// A structPlan reads one struct type. It is planned once, from the type and its cbor and json
// field tags, and finds the function that reads each field then, so a read does no reflection. A
// type with no reader, or one that encodes itself and has no decoder, fails the plan and the read
// returns ErrUnsupported.
//
// A struct with zero-sized fields that implement cborDiscarder is a projection. It reads only the
// fields it names, with NextWanted.

// fieldReader reads one item into the value that dst points to.
type fieldReader func(r *cursor.Cursor, dst unsafe.Pointer) error

// asFieldReader makes read a fieldReader without a closure, as a *T and an unsafe.Pointer are
// passed the same way.
func asFieldReader[T any](read func(*cursor.Cursor, *T) error) fieldReader {
	return *(*fieldReader)(unsafe.Pointer(&read))
}

// structPlan is the plan of one struct type. It has the type and its runtime form (typ, alloc), the
// wire name of each field read and how to read it, by field number (fields, reads), the fields of a
// struct keyed by integers (intKeys), and whether it is a projection (partial). fused is the plan
// that reads the struct behind a pointer together with the small structs it points to, or nil.
// special is whether readPart or readIntKeys reads it, which one check tells.
type structPlan struct {
	typ     reflect.Type
	alloc   *runtimeType
	fields  cursor.Fields
	reads   []fieldRead
	partial bool
	intKeys []intKey
	fused   *fusedPlan
	special bool
}

// fieldRead is how one field is read. offset is where the field is in the struct. read is called
// for opCall, and plan for opStruct and opPtr.
type fieldRead struct {
	offset uintptr
	op     op
	read   fieldReader
	plan   *structPlan
}

// op is how a field is read. Most fields are of a few types, which the loop of a plan reads with a
// direct call to their helper, or to the plan of a struct; the others call their reader.
type op uint8

const (
	// opCall calls the field's reader.
	opCall op = iota
	// opFelt is a pointer to a felt.
	opFelt
	opUint64
	// opFeltSlice is a slice of felts.
	opFeltSlice
	opBool
	opString
	// opStruct is a struct held by value, and opPtr a pointer to one.
	opStruct
	opPtr
)

// readAt reads the field of the struct at base. The loop of read repeats its switch to spare a call
// for every field.
func (f *fieldRead) readAt(r *cursor.Cursor, base unsafe.Pointer) error {
	dst := unsafe.Add(base, f.offset)
	switch f.op {
	case opFelt:
		return readFelt(r, (**limbs)(dst))
	case opUint64:
		return readUint64(r, (*uint64)(dst))
	case opFeltSlice:
		return readFeltSlice(r, (*[]limbs)(dst))
	case opBool:
		return readBool(r, (*bool)(dst))
	case opString:
		return readString(r, (*string)(dst))
	case opStruct:
		return f.plan.read(r, dst)
	case opPtr:
		return f.plan.readPtr(r, dst)
	default:
		return f.read(r, dst)
	}
}

// readPtr reads a struct behind the pointer at dst.
func (p *structPlan) readPtr(r *cursor.Cursor, dst unsafe.Pointer) error {
	if r.Null() {
		*(*unsafe.Pointer)(dst) = nil
		return nil
	}
	if f := p.fused; f != nil {
		value := unsafe_New(f.alloc)
		if err := f.plan.read(r, value); err != nil {
			return err
		}
		*(*unsafe.Pointer)(dst) = value
		return nil
	}
	value := unsafe_New(p.alloc)
	if err := p.read(r, value); err != nil {
		return err
	}
	*(*unsafe.Pointer)(dst) = value
	return nil
}

// read reads one map into the struct at base.
func (p *structPlan) read(r *cursor.Cursor, base unsafe.Pointer) error {
	if p.special {
		if p.partial {
			return p.readPart(r, base)
		}
		return p.readIntKeys(r, base)
	}
	s, err := r.OpenStruct(p.fields)
	for err == nil {
		var field int
		field, err = r.NextField(&s)
		if field < 0 {
			if field == cursor.Done {
				return err
			}
			err = r.Skip() // a key that names no field
			continue
		}
		f := &p.reads[field]
		dst := unsafe.Add(base, f.offset)
		switch f.op {
		case opFelt:
			err = readFelt(r, (**limbs)(dst))
		case opUint64:
			err = readUint64(r, (*uint64)(dst))
		case opFeltSlice:
			err = readFeltSlice(r, (*[]limbs)(dst))
		case opBool:
			err = readBool(r, (*bool)(dst))
		case opString:
			err = readString(r, (*string)(dst))
		case opStruct:
			err = f.plan.read(r, dst)
		case opPtr:
			err = f.plan.readPtr(r, dst)
		default:
			err = f.read(r, dst)
		}
	}
	return err
}

// readPart reads a projection, looking through a tag on the record. Tags 0 to 3 (time and bignum)
// and chains of tags are errors.
func (p *structPlan) readPart(r *cursor.Cursor, base unsafe.Pointer) error {
	if head, err := r.Peek(); err == nil && head&cursor.MajorMask == cursor.MajorTag {
		tag, err := r.Tag()
		if err != nil {
			return err
		}
		next, err := r.Peek()
		if tag <= cursor.TagNegativeBignum || (err == nil && next&cursor.MajorMask == cursor.MajorTag) {
			return cursor.ErrUnsupported
		}
	}
	s, err := r.OpenStruct(p.fields)
	for err == nil {
		var field int
		field, err = r.NextWanted(&s)
		if field == cursor.Done {
			return err
		}
		err = p.reads[field].readAt(r, base)
	}
	return err
}

// plans has the plans of the roots planned so far, which later roots share.
type plans struct {
	structs map[reflect.Type]*structPlan
}

// planner builds the readers of the types one root type needs, so that a type that cannot be
// planned fails only the roots that hold it. structs has the plan of each struct type seen, empty
// until its fields are planned, so a type that holds itself finds its own plan there. errs has what
// could not be planned.
type planner struct {
	structs map[reflect.Type]*structPlan
	errs    []error
}

// planner returns the reader of the type t, and the planner that made it, or an error naming every
// field it could not read.
func (s *plans) planner(t reflect.Type) (fieldReader, *planner, error) {
	p := &planner{structs: maps.Clone(s.structs)}
	read := p.reader(t, t.String())
	if len(p.errs) > 0 {
		return nil, p, errors.Join(p.errs...)
	}
	s.structs = p.structs
	return read, p, nil
}

func (p *planner) fail(format string, args ...any) fieldReader {
	p.errs = append(p.errs, fmt.Errorf(format, args...))
	return nil
}

// cborMarshaler and cborUnmarshaler are the hooks through which a type writes and reads its own
// CBOR.
type (
	cborMarshaler   interface{ MarshalCBOR() ([]byte, error) }
	cborUnmarshaler interface{ UnmarshalCBOR([]byte) error }
)

// cborDiscarder marks a zero-sized type whose UnmarshalCBOR only discards its input. A field of
// such a type is skipped and not decoded, so its method must not validate the input or have side
// effects.
type cborDiscarder interface{ DiscardCBOR() }

var (
	selfDecoder = reflect.TypeFor[cborUnmarshaler]()
	discarder   = reflect.TypeFor[cborDiscarder]()
	// encodings are the interfaces through which a type encodes itself, among those the CBOR
	// encoders honor.
	encodings = []reflect.Type{
		reflect.TypeFor[cborMarshaler](),
		selfDecoder,
		reflect.TypeFor[encoding.BinaryMarshaler](),
		reflect.TypeFor[encoding.BinaryUnmarshaler](),
	}
)

// ownEncoding reports whether t or a pointer to it encodes or decodes itself.
func ownEncoding(t reflect.Type) bool {
	for _, e := range encodings {
		if t.Implements(e) || reflect.PointerTo(t).Implements(e) {
			return true
		}
	}
	return false
}

// generic is a generic type, as its package and its name without type arguments.
type generic struct{ pkg, name string }

// genericOf returns the generic type that t instantiates, or the zero generic if there is none.
func genericOf(t reflect.Type) generic {
	name, _, ok := strings.Cut(t.Name(), "[")
	if !ok {
		return generic{}
	}
	return generic{pkg: t.PkgPath(), name: name}
}

// Every felt kind is a felt.Typed, and every slice of them that writes itself a felt.Slice. Both
// write a felt, or an array of felts, whatever the kind.
var (
	feltKind  = genericOf(reflect.TypeFor[felt.Felt]())
	feltSlice = genericOf(reflect.TypeFor[felt.Slice[felt.Felt]]())
)

// isFelt reports whether t is stored as a felt, which is an array of four uint64. A type that
// decodes itself is one only if it is a felt kind.
func isFelt(t reflect.Type) bool {
	return t.Kind() == reflect.Array && t.Len() == cursor.Limbs && t.Elem().Kind() == reflect.Uint64 &&
		(genericOf(t) == feltKind || !ownEncoding(t))
}

// isFeltSlice reports whether t is stored as an array of felts.
func isFeltSlice(t reflect.Type) bool {
	return t.Kind() == reflect.Slice && isFelt(t.Elem()) &&
		(genericOf(t) == feltSlice || !ownEncoding(t))
}

// selfReadStruct reports whether t is a struct, or a pointer to one, that reads itself.
func selfReadStruct(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Kind() == reflect.Struct && ownEncoding(t)
}

// reader returns the reader of the type t found at path, or records why there is none.
//
//nolint:gocyclo // a list of independent rules, one branch each
func (p *planner) reader(t reflect.Type, path string) fieldReader {
	if read, ok := special[t]; ok {
		return read
	}
	if read := feltReader(t); read != nil {
		return read
	}
	if ownEncoding(t) {
		return p.ownEncodingReader(t, path)
	}

	switch {
	case t == reflect.TypeFor[*big.Int]():
		return asFieldReader(readBigIntPtr)
	case t.Kind() == reflect.Interface:
		return p.interfaceReader(t, path)
	case t.Kind() == reflect.Map:
		return p.mapReader(t, path)
	case t == reflect.TypeFor[big.Int]():
		return asFieldReader(readBigInt)
	case t.Kind() == reflect.Struct && !hasExportedField(t):
		return p.fail("%s: %v has no exported field to read into", path, t)
	}

	switch t.Kind() {
	case reflect.Pointer:
		return p.pointerReader(t, path)
	case reflect.Slice:
		return p.sliceReader(t, path)
	case reflect.Struct:
		return p.structOf(t, path).read
	}
	if read := scalarReader(t); read != nil {
		return read
	}
	return p.fail("%s: no rule reads a %v", path, t)
}

// scalarReader returns the reader of a bool, string, unsigned integer or byte array.
func scalarReader(t reflect.Type) fieldReader {
	switch t.Kind() {
	case reflect.Bool:
		return asFieldReader(readBool)
	case reflect.String:
		return asFieldReader(readString)
	case reflect.Uint64:
		return asFieldReader(readUint64)
	case reflect.Uint:
		return asFieldReader(readUint[uint])
	case reflect.Uint32:
		return asFieldReader(readUint32[uint32])
	case reflect.Uint16:
		return asFieldReader(readUint16)
	case reflect.Uint8:
		return asFieldReader(readByte)
	case reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 && !ownEncoding(t.Elem()) {
			return readByteArray(t.Len())
		}
	}
	return nil
}

// feltReader returns the reader of a felt, or of pointers to, slices of or maps of them.
func feltReader(t reflect.Type) fieldReader {
	switch {
	case isFelt(t):
		return asFieldReader(readFeltInPlace)
	case t.Kind() == reflect.Pointer && isFelt(t.Elem()):
		// Every felt type has the layout and the pointer-free memory of a felt.Felt.
		return asFieldReader(readFelt)
	case isFeltSlice(t):
		return asFieldReader(readFeltSlice)
	case t.Kind() == reflect.Slice && isFeltPtr(t.Elem()) && !ownEncoding(t):
		return asFieldReader(readFeltPtrSlice)
	case t.Kind() == reflect.Map && !ownEncoding(t) && isFelt(t.Key()):
		return feltMapReader(t)
	}
	return nil
}

// feltMapReader returns the reader of the map type t, keyed by felts, whose values are felts,
// felt pointers or maps from felts to felt pointers, or nil for other values.
func feltMapReader(t reflect.Type) fieldReader {
	mapType := runtimeTypeOf(t)
	switch value := t.Elem(); {
	case isFelt(value):
		return func(r *cursor.Cursor, dst unsafe.Pointer) error {
			return readFeltValueMap(r, mapType, dst)
		}
	case isFeltPtr(value):
		return func(r *cursor.Cursor, dst unsafe.Pointer) error {
			var spare []limbs
			return readFeltMap(r, mapType, dst, &spare, 0)
		}
	case value.Kind() == reflect.Map && !ownEncoding(value) &&
		isFelt(value.Key()) && isFeltPtr(value.Elem()):
		innerType := runtimeTypeOf(value)
		return func(r *cursor.Cursor, dst unsafe.Pointer) error {
			return readStorageDiffs(r, mapType, innerType, dst)
		}
	}
	return nil
}

// isFeltPtr reports whether t is a pointer to a felt.
func isFeltPtr(t reflect.Type) bool {
	return t.Kind() == reflect.Pointer && isFelt(t.Elem())
}

// pointerReader returns the reader of the pointer type t, with null as nil.
func (p *planner) pointerReader(t reflect.Type, path string) fieldReader {
	elem := t.Elem()
	read := p.reader(elem, path)
	if read == nil {
		return nil
	}
	if elem.Kind() == reflect.Struct && !isSpecial(elem) {
		return p.structOf(elem, path).readPtr
	}
	alloc := runtimeTypeOf(elem)
	return func(r *cursor.Cursor, dst unsafe.Pointer) error {
		if r.Null() {
			*(*unsafe.Pointer)(dst) = nil
			return nil
		}
		value := unsafe_New(alloc)
		if err := read(r, value); err != nil {
			return err
		}
		*(*unsafe.Pointer)(dst) = value
		return nil
	}
}

// sliceReader returns the reader of the slice type t.
func (p *planner) sliceReader(t reflect.Type, path string) fieldReader {
	elem := t.Elem()
	if elem.Kind() == reflect.Uint8 && !ownEncoding(elem) {
		return asFieldReader(readRaw)
	}
	read := p.reader(elem, path)
	if read == nil {
		return nil
	}
	if elem.Kind() == reflect.Pointer && elem.Elem().Kind() == reflect.Struct &&
		!isSpecial(elem) && !isSpecial(elem.Elem()) && !selfReadStruct(elem) {
		return readPtrSliceOf(p.structOf(elem.Elem(), path), t, reflect.SliceOf(elem.Elem()))
	}
	if elem.Kind() == reflect.Struct && !isSpecial(elem) && !selfReadStruct(elem) {
		read = nil
	}
	return readSliceOf(read, p.structs[elem], t)
}

// structOf returns the plan of the struct type t, which is empty until its fields are planned.
func (p *planner) structOf(t reflect.Type, path string) *structPlan {
	if plan, ok := p.structs[t]; ok {
		return plan
	}
	plan := &structPlan{typ: t, alloc: runtimeTypeOf(t)}
	p.structs[t] = plan
	// A plan that cannot be made stays empty, so that the readers already made of it stay valid, and
	// the error is in errs.
	if p.fillStruct(plan, t, path) {
		plan.special = plan.partial || plan.intKeys != nil
	}
	return plan
}

// fillStruct plans the fields of the struct type t, which are the visible fields by wire name.
//
//nolint:gocyclo // one pass over the fields, each branch a way to read one
func (p *planner) fillStruct(plan *structPlan, t reflect.Type, path string) bool {
	if ownEncoding(t) {
		p.fail("%s: %v has its own CBOR encoding and cannot be read field by field", path, t)
		return false
	}
	if hasIntKeys(t) {
		return p.fillIntKeyed(plan, t, path)
	}
	if f, ok := t.FieldByName("_"); ok && f.Tag.Get("cbor") != "" && f.Tag.Get("cbor") != "-" {
		p.fail("%s: %v has options for the whole struct, such as toarray", path, t)
		return false
	}
	all, err := collectFields(t, 0, 0, map[reflect.Type]bool{t: true}, nil)
	if err != nil {
		p.fail("%s: %w", path, err)
		return false
	}
	all = visibleFields(all)

	var (
		names   []string
		reads   []fieldRead
		skipped []string
		ok      = true
	)
	groups := p.siblingGroups(all)
	readIndex := map[int]int{} // the index in reads of each field read as an ordinary field
	for idx, f := range all {
		fieldPath := path + "." + f.goName
		if group, shared := groups[idx]; shared {
			names = append(names, f.name)
			read := p.siblingReader(group, all, idx, fieldPath)
			reads = append(reads, fieldRead{offset: f.offset, op: opCall, read: read})
			continue
		}
		if f.typ.Size() == 0 && reflect.PointerTo(f.typ).Implements(selfDecoder) &&
			reflect.PointerTo(f.typ).Implements(discarder) {
			skipped = append(skipped, f.name)
			continue
		}
		read := p.reader(f.typ, fieldPath)
		if read == nil {
			ok = false
			continue
		}
		names = append(names, f.name)
		readIndex[idx] = len(reads)
		reads = append(reads, p.fieldRead(&f, read))
	}
	if !ok {
		return false
	}
	fields, err := cursor.NewFields(names...)
	if err != nil {
		p.fail("%s: %v: %w", path, t, err)
		return false
	}
	if collidesIgnoringCase(names, skipped) {
		p.fail("%s: %v has a skipped name that differs from a read name only in case", path, t)
		return false
	}
	plan.fields, plan.reads, plan.partial = fields, reads, len(skipped) > 0
	if !plan.partial {
		p.fuseChildren(plan, t, all, groups, readIndex, path)
	}
	return true
}

// fieldRead returns how to read the field f, whose type read reads, with an op if there is one.
func (p *planner) fieldRead(f *wireField, read fieldReader) fieldRead {
	out := fieldRead{offset: f.offset, op: opCall, read: read}
	t := f.typ
	switch {
	case isSpecial(t) || selfReadStruct(t):
	case opaque(t) || t.Kind() == reflect.Pointer && opaque(t.Elem()):
	case t.Kind() == reflect.Struct:
		out.op, out.plan = opStruct, p.structs[t]
	case t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct && !isSpecial(t.Elem()):
		out.op, out.plan = opPtr, p.structs[t.Elem()]
	default:
		out.op = scalarOp(t)
	}
	return out
}

// scalarOp returns the op of a field of type t that holds no struct.
func scalarOp(t reflect.Type) op {
	switch {
	case t.Kind() == reflect.Pointer && isFelt(t.Elem()):
		return opFelt
	case isFeltSlice(t):
		return opFeltSlice
	case ownEncoding(t):
		return opCall
	}
	switch t.Kind() {
	case reflect.Uint64:
		return opUint64
	case reflect.Bool:
		return opBool
	case reflect.String:
		return opString
	}
	return opCall
}

// wireField is a field of a struct as it is stored, with embedded structs promoted. goName is its
// name in Go. depth is how many embedded structs it is in, and tagged whether it has a tag.
type wireField struct {
	name   string
	offset uintptr
	typ    reflect.Type
	goName string
	depth  int
	tagged bool
}

// collectFields lists the fields of the struct type t at offset base, and of the structs embedded
// in it. It gives up on an embedded pointer, a struct embedded twice and integer keys.
func collectFields(
	t reflect.Type,
	base uintptr,
	depth int,
	embedded map[reflect.Type]bool,
	out []wireField,
) ([]wireField, error) {
	for i := range t.NumField() {
		f := t.Field(i)
		elem := f.Type
		for elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}
		if !f.IsExported() && (!f.Anonymous || elem.Kind() != reflect.Struct) {
			continue
		}
		tag := fieldTag(f.Tag)
		if tag == "-" {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		if slices.Contains(strings.Split(options, ","), "keyasint") {
			return nil, fmt.Errorf("%v.%s has an integer key", t, f.Name)
		}

		if f.Anonymous && elem.Kind() == reflect.Struct && name == "" {
			if f.Type.Kind() == reflect.Pointer || embedded[elem] {
				return nil, fmt.Errorf("%v.%s is an embedded pointer, or a struct embedded twice", t, f.Name)
			}
			embedded[elem] = true
			var err error
			if out, err = collectFields(elem, base+f.Offset, depth+1, embedded, out); err != nil {
				return nil, err
			}
			continue
		}
		if name == "" {
			name = f.Name
		}
		out = append(out, wireField{
			name: name, offset: base + f.Offset, typ: f.Type,
			goName: f.Name,
			depth:  depth, tagged: tag != "",
		})
	}
	return out, nil
}

// fieldTag returns the cbor tag of a field or, failing that, the json one.
func fieldTag(tag reflect.StructTag) string {
	if cborTag := tag.Get("cbor"); cborTag != "" {
		return cborTag
	}
	return tag.Get("json")
}

// visibleFields keeps, of the fields of a name, the one a read fills, if any. That is the least
// nested, and a tagged one before an untagged one.
func visibleFields(fields []wireField) []wireField {
	sorted := slices.Clone(fields)
	slices.SortStableFunc(sorted, func(a, b wireField) int {
		return cmp.Or(
			strings.Compare(a.name, b.name),
			cmp.Compare(a.depth, b.depth),
			-compareBool(a.tagged, b.tagged),
		)
	})
	var out []wireField
	for i := 0; i < len(sorted); {
		f := sorted[i]
		j := i + 1
		for j < len(sorted) && sorted[j].name == f.name {
			j++
		}
		if j == i+1 || f.depth < sorted[i+1].depth || (f.tagged && !sorted[i+1].tagged) {
			out = append(out, f)
		}
		i = j
	}
	return out
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// collidesIgnoringCase reports whether a skipped name matches one of names ignoring case, which
// would make the field that a key names ambiguous.
func collidesIgnoringCase(names, skipped []string) bool {
	read := make(map[string]bool, len(names))
	for _, name := range names {
		read[strings.ToLower(name)] = true
	}
	return slices.ContainsFunc(skipped, func(name string) bool { return read[strings.ToLower(name)] })
}

// sliceHeader is the layout of a slice.
type sliceHeader struct {
	data     unsafe.Pointer
	len, cap int
}

// empty is where an empty slice points, which must not be nil.
var empty [0]uint64

// newArray returns a new zeroed array of n elements, which is not nil for n of 0.
func newArray(elem *runtimeType, n int) unsafe.Pointer {
	if n == 0 {
		return unsafe.Pointer(&empty)
	}
	return unsafe_NewArray(elem, n)
}

// readSliceOf returns the reader of the slice type t, whose elements read reads or, if it is nil,
// plan does.
func readSliceOf(read fieldReader, plan *structPlan, t reflect.Type) fieldReader {
	size, elem := t.Elem().Size(), runtimeTypeOf(t.Elem())
	return func(r *cursor.Cursor, dst unsafe.Pointer) error {
		if r.Null() {
			*(*sliceHeader)(dst) = sliceHeader{}
			return nil
		}
		count, err := r.ArrayLen()
		if err != nil {
			return err
		}
		out := newArray(elem, count)
		for i := range count {
			value := unsafe.Add(out, uintptr(i)*size)
			if read != nil {
				err = read(r, value)
			} else {
				err = plan.read(r, value)
			}
			if err != nil {
				return err
			}
		}
		r.Leave()
		*(*sliceHeader)(dst) = sliceHeader{data: out, len: count, cap: count}
		return nil
	}
}

// readPtrSliceOf returns the reader of the slice type t of pointers to the structs plan reads. The
// elements share one array, if the bytes left could hold them, so an array of nulls or empty maps
// gets no more memory than one allocation per element would, give or take a small factor.
func readPtrSliceOf(plan *structPlan, t, values reflect.Type) fieldReader {
	size, pointer, elem := values.Elem().Size(), runtimeTypeOf(t.Elem()), runtimeTypeOf(values.Elem())
	return func(r *cursor.Cursor, dst unsafe.Pointer) error {
		if r.Null() {
			*(*sliceHeader)(dst) = sliceHeader{}
			return nil
		}
		count, err := r.ArrayLen()
		if err != nil {
			return err
		}
		out := unsafe.Slice((*unsafe.Pointer)(newArray(pointer, count)), count)
		shared := min(count, r.Len()/minPtrSliceElement)
		array := newArray(elem, shared)
		used := 0
		for i := range out {
			if r.Null() {
				continue
			}
			var value unsafe.Pointer
			if used < shared {
				value = unsafe.Add(array, uintptr(used)*size)
				used++
			} else {
				value = unsafe_New(elem)
			}
			if err := plan.read(r, value); err != nil {
				return err
			}
			out[i] = value
		}
		r.Leave()
		data := unsafe.Pointer(unsafe.SliceData(out))
		*(*sliceHeader)(dst) = sliceHeader{data: data, len: count, cap: count}
		return nil
	}
}

// readByteArray returns the reader of a byte array of n bytes, stored as a byte string of n bytes.
func readByteArray(n int) fieldReader {
	return func(r *cursor.Cursor, dst unsafe.Pointer) error {
		if r.Null() {
			return nil
		}
		return r.BytesInto(unsafe.Slice((*byte)(dst), n))
	}
}

// readFeltInPlace reads a felt held by value. Null leaves it as it was.
func readFeltInPlace(r *cursor.Cursor, dst *limbs) error {
	if r.Null() {
		return nil
	}
	return r.Limbs(dst)
}
