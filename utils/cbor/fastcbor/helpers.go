package fastcbor

import (
	"math"
	"slices"
	"unsafe"

	"github.com/NethermindEth/juno/utils/cbor/internal/cursor"
)

// limbs is the layout of a felt.
type limbs = [cursor.Limbs]uint64

// readFelt reads a felt. Null leaves the pointer nil.
func readFelt(r *cursor.Cursor, dst **limbs) error {
	if r.Null() {
		*dst = nil
		return nil
	}
	value := new(limbs)
	if err := r.Limbs(value); err != nil {
		return err
	}
	*dst = value
	return nil
}

// readFeltSlice reads an array of felts, or null as nil.
func readFeltSlice(r *cursor.Cursor, dst *[]limbs) error {
	value, err := cursor.LimbSlice[limbs](r)
	if err != nil {
		return err
	}
	*dst = value
	return nil
}

func readUint64(r *cursor.Cursor, dst *uint64) error {
	if r.Null() {
		return nil // null leaves a plain field as it was
	}
	value, err := r.Uint64()
	if err != nil {
		return err
	}
	*dst = value
	return nil
}

// readUint reads an unsigned integer into any type whose underlying type is uint.
func readUint[T ~uint](r *cursor.Cursor, dst *T) error {
	if r.Null() {
		return nil // null leaves a plain field as it was
	}
	value, err := r.Uint64()
	if err != nil {
		return err
	}
	if uint64(T(value)) != value {
		return cursor.ErrType // wider than uint
	}
	*dst = T(value)
	return nil
}

func readUint32[T ~uint32](r *cursor.Cursor, dst *T) error {
	if r.Null() {
		return nil // null leaves a plain field as it was
	}
	value, err := r.Uint64()
	if err != nil {
		return err
	}
	if value > 1<<32-1 {
		return cursor.ErrType
	}
	*dst = T(value)
	return nil
}

func readUint16(r *cursor.Cursor, dst *uint16) error {
	if r.Null() {
		return nil // null leaves a plain field as it was
	}
	value, err := r.Uint64()
	if err != nil {
		return err
	}
	if value > math.MaxUint16 {
		return cursor.ErrType
	}
	*dst = uint16(value)
	return nil
}

func readByte(r *cursor.Cursor, dst *byte) error {
	if r.Null() {
		return nil // null leaves a plain field as it was
	}
	value, err := r.Uint64()
	if err != nil {
		return err
	}
	if value > math.MaxUint8 {
		return cursor.ErrType
	}
	*dst = byte(value)
	return nil
}

func readBool(r *cursor.Cursor, dst *bool) error {
	if r.Null() {
		return nil // null leaves a plain field as it was
	}
	value, err := r.Bool()
	if err != nil {
		return err
	}
	*dst = value
	return nil
}

func readString(r *cursor.Cursor, dst *string) error {
	if r.Null() {
		return nil // null leaves a plain field as it was
	}
	value, err := r.String()
	if err != nil {
		return err
	}
	*dst = value
	return nil
}

// readRaw reads a byte string into a byte slice, or null as nil.
func readRaw(r *cursor.Cursor, dst *[]byte) error {
	if r.Null() {
		*dst = nil
		return nil
	}
	value, err := r.Bytes()
	if err != nil {
		return err
	}
	*dst = value
	return nil
}

// minPtrSliceElement is fewer bytes than any struct readPtrSliceOf reads takes.
const minPtrSliceElement = 32

// readFeltPtrSlice reads an array of felt pointers, or null as nil. An element may be null.
func readFeltPtrSlice(r *cursor.Cursor, dst *[]*limbs) error {
	if r.Null() {
		*dst = nil
		return nil
	}
	count, err := r.ArrayLen()
	if err != nil {
		return err
	}
	out := make([]*limbs, count)
	// The felts share one array the count sizes, rather than one allocation each.
	values := make([]limbs, count)
	for i := range out {
		if r.Null() {
			continue
		}
		if err := r.Limbs(&values[i]); err != nil {
			return err
		}
		out[i] = &values[i]
	}
	r.Leave()
	*dst = out
	return nil
}

// The felt maps are read with the runtime's map calls, given the map's type, so one reader serves
// every kind of felt. Every kind has the layout of limbs, so a key is read into the Cursor's room for
// one and copied into the map, and a value is read into the map or into a shared array of limbs.

// readFeltMap reads a map from felts to felt pointers, or null as nil, into the map of type mapType
// at dst. The values come from spare, which is refilled with room for one value per entry left and
// extra more, so nothing else is allocated but the map.
func readFeltMap(r *cursor.Cursor, mapType *runtimeType, dst unsafe.Pointer, spare *[]limbs, extra int) error {
	if r.Null() {
		*(*unsafe.Pointer)(dst) = nil
		return nil
	}
	count, err := r.MapLen()
	if err != nil {
		return err
	}
	out := makemap(mapType, count)
	key := (*limbs)(r.Scratch())
	for left := count; left > 0; left-- {
		if err := r.Limbs(key); err != nil {
			return err
		}
		slot := (*unsafe.Pointer)(mapassign(mapType, out, unsafe.Pointer(key)))
		if r.Null() {
			*slot = nil
			continue
		}
		value := nextFelt(spare, left+extra)
		if err := r.Limbs(value); err != nil {
			return err
		}
		*slot = unsafe.Pointer(value)
	}
	r.Leave()
	*(*unsafe.Pointer)(dst) = out
	return nil
}

// nextFelt returns a zero felt from the front of spare, which it refills when it is empty.
func nextFelt(spare *[]limbs, want int) *limbs {
	if len(*spare) == 0 {
		grown := slices.Grow([]limbs(nil), want)
		*spare = grown[:cap(grown)]
	}
	value := &(*spare)[0]
	*spare = (*spare)[1:]
	return value
}

// readStorageDiffs reads a map from felts to the maps readFeltMap reads, such as the storage
// updates of each contract, or null as nil. The inner maps take their values from shared arrays,
// each sized for at least one value per map still to come.
func readStorageDiffs(r *cursor.Cursor, mapType, innerType *runtimeType, dst unsafe.Pointer) error {
	if r.Null() {
		*(*unsafe.Pointer)(dst) = nil
		return nil
	}
	count, err := r.MapLen()
	if err != nil {
		return err
	}
	out := makemap(mapType, count)
	var spare []limbs
	key := (*limbs)(r.Scratch())
	for ; count > 0; count-- {
		if err := r.Limbs(key); err != nil {
			return err
		}
		// The inner map is read straight into the outer one, which does not grow meanwhile.
		slot := mapassign(mapType, out, unsafe.Pointer(key))
		if err := readFeltMap(r, innerType, slot, &spare, count-1); err != nil {
			return err
		}
	}
	r.Leave()
	*(*unsafe.Pointer)(dst) = out
	return nil
}

// readFeltValueMap reads a map from felts to felts held by value, or null as nil.
func readFeltValueMap(r *cursor.Cursor, mapType *runtimeType, dst unsafe.Pointer) error {
	if r.Null() {
		*(*unsafe.Pointer)(dst) = nil
		return nil
	}
	count, err := r.MapLen()
	if err != nil {
		return err
	}
	out := makemap(mapType, count)
	key := (*limbs)(r.Scratch())
	for ; count > 0; count-- {
		if err := r.Limbs(key); err != nil {
			return err
		}
		if err := r.Limbs((*limbs)(mapassign(mapType, out, unsafe.Pointer(key)))); err != nil {
			return err
		}
	}
	r.Leave()
	*(*unsafe.Pointer)(dst) = out
	return nil
}
