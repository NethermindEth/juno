package fastcbor

import (
	"encoding"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"github.com/NethermindEth/juno/utils/cbor/internal/cursor"
	"github.com/NethermindEth/juno/utils/cbor/internal/typetags"
)

func hasExportedField(t reflect.Type) bool {
	for i := range t.NumField() {
		if t.Field(i).IsExported() {
			return true
		}
	}
	return false
}

// itemBytes skips the item at the Cursor and returns its bytes.
func itemBytes(r *cursor.Cursor) ([]byte, error) {
	before := r.Remaining()
	if err := r.Skip(); err != nil {
		return nil, err
	}
	return before[:len(before)-r.Len()], nil
}

// ownEncodingReader reads a type that decodes itself, with UnmarshalCBOR or UnmarshalBinary.
func (p *planner) ownEncodingReader(t reflect.Type, path string) fieldReader {
	if t.Kind() == reflect.Pointer {
		elem := t.Elem()
		inner := p.ownEncodingReader(elem, path)
		if inner == nil {
			return nil
		}
		return func(r *cursor.Cursor, dst unsafe.Pointer) error {
			if r.Null() {
				*(*unsafe.Pointer)(dst) = nil
				return nil
			}
			v := reflect.New(elem)
			if err := inner(r, v.UnsafePointer()); err != nil {
				return err
			}
			*(*unsafe.Pointer)(dst) = v.UnsafePointer()
			return nil
		}
	}
	ptr := reflect.PointerTo(t)
	switch {
	case ptr.Implements(selfDecoder):
		return func(r *cursor.Cursor, dst unsafe.Pointer) error {
			item, err := itemBytes(r)
			if err != nil {
				return err
			}
			return reflect.NewAt(t, dst).Interface().(cborUnmarshaler).UnmarshalCBOR(item)
		}
	case ptr.Implements(reflect.TypeFor[encoding.BinaryUnmarshaler]()):
		return func(r *cursor.Cursor, dst unsafe.Pointer) error {
			data, err := r.BytesBorrowed()
			if err != nil {
				return err
			}
			return reflect.NewAt(t, dst).Interface().(encoding.BinaryUnmarshaler).UnmarshalBinary(data)
		}
	}
	return p.fail("%s: %v encodes itself but does not decode itself", path, t)
}

// iface is the layout of an interface.
type iface struct{ tab, data unsafe.Pointer }

// itabOf returns the itab of the interface t for the pointer type ptr.
func itabOf(t, ptr reflect.Type) unsafe.Pointer {
	v := reflect.New(t).Elem()
	v.Set(reflect.Zero(ptr))
	return (*iface)(v.Addr().UnsafePointer()).tab
}

// interfaceReader reads an interface stored as the tag of its concrete type and then that type. It
// knows the types cbor.RegisterType gave a tag that implement it.
func (p *planner) interfaceReader(t reflect.Type, path string) fieldReader {
	type variant struct {
		tag  uint64
		typ  *runtimeType
		tab  unsafe.Pointer
		plan *structPlan
	}
	var variants []variant
	for concrete, tag := range typetags.Registered() {
		ptr := reflect.PointerTo(concrete)
		if concrete.Kind() == reflect.Struct && ptr.Implements(t) {
			variants = append(variants, variant{
				tag:  tag,
				typ:  runtimeTypeOf(concrete),
				tab:  itabOf(t, ptr),
				plan: p.structOf(concrete, concrete.String()),
			})
		}
	}
	if len(variants) == 0 {
		return p.fail("%s: no registered type implements %v", path, t)
	}
	return func(r *cursor.Cursor, dst unsafe.Pointer) error {
		if r.Null() {
			*(*iface)(dst) = iface{}
			return nil
		}
		pos := r.Pos()
		tag, err := r.Tag()
		if err != nil {
			return err
		}
		for i := range variants {
			v := &variants[i]
			if v.tag != tag {
				continue
			}
			object := unsafe_New(v.typ)
			if err := v.plan.read(r, object); err != nil {
				return err
			}
			*(*iface)(dst) = iface{tab: v.tab, data: object}
			return nil
		}
		return cursor.ErrorAt(cursor.ErrUnsupported, pos, "no tag %d registered for %v", tag, t)
	}
}

// mapMaxElemBytes is the size above which a map keeps a pointer to each element, as the compiler
// does.
const mapMaxElemBytes = 128

// pointerFree reports whether a value of type t holds no pointer.
func pointerFree(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return true
	case reflect.Array:
		return pointerFree(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			if !pointerFree(t.Field(i).Type) {
				return false
			}
		}
		return true
	}
	return false
}

// selfContained reports whether the reader of t calls no code outside the planner, so a pointer to
// the stack can be given to it. These are a scalar, a felt, or an array or struct of them.
func selfContained(t reflect.Type) bool {
	if isFelt(t) {
		return true
	}
	if ownEncoding(t) || opaque(t) {
		return false
	}
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	case reflect.Array:
		return selfContained(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			if f := t.Field(i); f.IsExported() && !selfContained(f.Type) {
				return false
			}
		}
		return true
	}
	return false
}

// mapReader reads a map from the readers of its keys and values. An unsigned integer key of 4 or 8
// bytes uses the runtime's faster map calls, and another key is read into one place and copied.
//
//nolint:gocyclo // the plan and the closure that reads, which share their inputs
func (p *planner) mapReader(t reflect.Type, path string) fieldReader {
	keyType, valueType := t.Key(), t.Elem()
	readKey := p.reader(keyType, path+"[key]")
	readValue := p.reader(valueType, path+"[value]")
	if readKey == nil || readValue == nil {
		return nil
	}
	mapType := runtimeTypeOf(t)
	keyRuntime, valueRuntime := runtimeTypeOf(keyType), runtimeTypeOf(valueType)
	// The runtime's integer-key calls are those the compiler uses for elements kept in the slots of
	// the map, which they are up to mapMaxElemBytes.
	plain := !ownEncoding(keyType) && valueType.Size() <= mapMaxElemBytes
	use32BitKeys := keyType.Kind() == reflect.Uint32
	use64BitKeys := keyType.Kind() == reflect.Uint64 ||
		keyType.Kind() == reflect.Uint && keyType.Size() == 8
	if plain && (use32BitKeys || use64BitKeys) {
		return integerKeyedMap(mapType, valueRuntime, readValue, use32BitKeys)
	}
	// The GC does not scan scratch for pointers, and an external decoder could retain its address.
	// The key must also fit the buffer and be aligned for access through its Go type.
	fitsScratch := pointerFree(keyType) && selfContained(keyType) &&
		keyType.Size() <= unsafe.Sizeof(limbs{}) && keyType.Align() <= int(unsafe.Alignof(limbs{}))
	return func(r *cursor.Cursor, dst unsafe.Pointer) error {
		if r.Null() {
			*(*unsafe.Pointer)(dst) = nil
			return nil
		}
		count, err := r.MapLen()
		if err != nil {
			return err
		}
		out := makemap(mapType, count)
		key := r.Scratch()
		if !fitsScratch {
			key = unsafe_New(keyRuntime)
		}
		for ; count > 0; count-- {
			pos := r.Pos()
			if r.Null() {
				return cursor.ErrorAt(cursor.ErrUnsupported, pos, "null map key")
			}
			if fitsScratch {
				*(*limbs)(key) = limbs{}
			} else {
				typedmemclr(keyRuntime, key)
			}
			if err := readKey(r, key); err != nil {
				return err
			}
			slot := mapassign(mapType, out, key)
			// The key may have been there already.
			typedmemclr(valueRuntime, slot)
			if err := readValue(r, slot); err != nil {
				return err
			}
		}
		r.Leave()
		*(*unsafe.Pointer)(dst) = out
		return nil
	}
}

// bitmapWidth is the number of keys a uint64 can track for duplicate detection.
const bitmapWidth = 64

// integerKeyedMap reads a map with 32-bit or 64-bit unsigned integer keys. The slot of a new key
// is already zero. A bitmap tracks small keys, and the slot of a large key is always cleared.
func integerKeyedMap(
	mapType, valueRuntime *runtimeType, readValue fieldReader, use32BitKeys bool,
) fieldReader {
	return func(r *cursor.Cursor, dst unsafe.Pointer) error {
		if r.Null() {
			*(*unsafe.Pointer)(dst) = nil
			return nil
		}
		count, err := r.MapLen()
		if err != nil {
			return err
		}
		out := makemap(mapType, count)
		var seen uint64
		for ; count > 0; count-- {
			pos := r.Pos()
			if r.Null() {
				return cursor.ErrorAt(cursor.ErrUnsupported, pos, "null map key")
			}
			key, err := r.Uint64()
			if err != nil {
				return err
			}
			var slot unsafe.Pointer
			if use32BitKeys {
				if key > math.MaxUint32 {
					return cursor.ErrorAt(cursor.ErrType, pos, "map key %d overflows uint32", key)
				}
				slot = mapassign_fast32(mapType, out, uint32(key))
			} else {
				slot = mapassign_fast64(mapType, out, key)
			}
			if key >= bitmapWidth || seen&(1<<key) != 0 {
				typedmemclr(valueRuntime, slot)
			}
			if key < bitmapWidth {
				seen |= 1 << key
			}
			if err := readValue(r, slot); err != nil {
				return err
			}
		}
		r.Leave()
		*(*unsafe.Pointer)(dst) = out
		return nil
	}
}

// opaque reports whether t has no field to plan, which is big.Int or a struct with no exported
// field.
func opaque(t reflect.Type) bool {
	return t == reflect.TypeFor[big.Int]() || t.Kind() == reflect.Struct && !hasExportedField(t)
}

// intKey is a field of a struct keyed by integers.
type intKey struct {
	key    uint64
	offset uintptr
	read   fieldReader
}

// hasIntKeys reports whether a field of the struct type t is keyed by an integer.
func hasIntKeys(t reflect.Type) bool {
	for i := range t.NumField() {
		f := t.Field(i)
		if _, options, _ := strings.Cut(fieldTag(f.Tag), ","); f.IsExported() &&
			slices.Contains(strings.Split(options, ","), "keyasint") {
			return true
		}
	}
	return false
}

// fillIntKeyed plans a struct all of whose fields are keyed by integers. Embedded structs and
// fields keyed by names are not supported.
func (p *planner) fillIntKeyed(plan *structPlan, t reflect.Type, path string) bool {
	var (
		keys []intKey
		ok   = true
	)
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := fieldTag(f.Tag)
		if tag == "-" {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		key, err := strconv.ParseUint(name, 10, 63)
		if f.Anonymous || !slices.Contains(strings.Split(options, ","), "keyasint") || err != nil {
			p.fail("%s: %v mixes integer keys with other fields", path, t)
			return false
		}
		read := p.reader(f.Type, path+"."+f.Name)
		if read == nil {
			ok = false
			continue
		}
		keys = append(keys, intKey{key: key, offset: f.Offset, read: read})
	}
	if !ok {
		return false
	}
	if len(keys) == 0 || len(keys) > bitmapWidth {
		p.fail("%s: %v has no field keyed by an integer, or more than %d", path, t, bitmapWidth)
		return false
	}
	plan.intKeys = keys
	return true
}

// readIntKeys reads one map into the struct at base. A key that is another integer, a text key or a
// repeated key names no field.
func (p *structPlan) readIntKeys(r *cursor.Cursor, base unsafe.Pointer) error {
	if r.Null() {
		return nil
	}
	count, err := r.MapLen()
	if err != nil {
		return err
	}
	var seen uint64
	for ; count > 0; count-- {
		field, err := p.intKeyField(r)
		if err != nil {
			return err
		}
		if field < 0 || seen&(1<<field) != 0 {
			if err := r.Skip(); err != nil {
				return err
			}
			continue
		}
		seen |= 1 << field
		key := &p.intKeys[field]
		if err := key.read(r, unsafe.Add(base, key.offset)); err != nil {
			return err
		}
	}
	r.Leave()
	return nil
}

// intKeyField reads a key and returns the field it names, or -1. Integer keys are read as int64,
// and text keys must be UTF-8.
func (p *structPlan) intKeyField(r *cursor.Cursor) (int, error) {
	if head, err := r.Peek(); err != nil || head&cursor.MajorMask != cursor.MajorUint {
		_, _, err := r.Key()
		return -1, err
	}
	pos := r.Pos()
	key, err := r.Uint64()
	if err != nil {
		return -1, err
	}
	if key > math.MaxInt64 {
		return -1, cursor.ErrorAt(cursor.ErrType, pos, "struct key %d overflows int64", key)
	}
	for i := range p.intKeys {
		if p.intKeys[i].key == key {
			return i, nil
		}
	}
	return -1, nil
}
