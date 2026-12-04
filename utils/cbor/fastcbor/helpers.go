package fastcbor

import (
	"math"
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

func readSigned[T ~int | ~int8 | ~int16 | ~int32 | ~int64](r *cursor.Cursor, dst *T) error {
	if r.Null() {
		return nil
	}
	value, err := r.Int64()
	if err != nil {
		return err
	}
	n := T(value)
	if int64(n) != value {
		return cursor.ErrType
	}
	*dst = n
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
	if value > math.MaxUint32 {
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
	for i := range out {
		if err := readFelt(r, &out[i]); err != nil {
			return err
		}
	}
	r.Leave()
	*dst = out
	return nil
}

// readFeltMap reads a map from felts to felt pointers, or null as nil.
func readFeltMap(r *cursor.Cursor, mapType *runtimeType, dst unsafe.Pointer) error {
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
	for range count {
		if err := r.Limbs(key); err != nil {
			return err
		}
		slot := mapassign(mapType, out, unsafe.Pointer(key))
		if err := readFelt(r, (**limbs)(slot)); err != nil {
			return err
		}
	}
	r.Leave()
	*(*unsafe.Pointer)(dst) = out
	return nil
}

// readStorageDiffs reads a map from contract address to its map of storage updates.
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
	key := (*limbs)(r.Scratch())
	for ; count > 0; count-- {
		if err := r.Limbs(key); err != nil {
			return err
		}
		// The inner map is read straight into the outer one, which does not grow meanwhile.
		slot := mapassign(mapType, out, unsafe.Pointer(key))
		if err := readFeltMap(r, innerType, slot); err != nil {
			return err
		}
	}
	r.Leave()
	*(*unsafe.Pointer)(dst) = out
	return nil
}

// readFeltValueMap reads a map from felt to felt held by value, or null as nil.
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
