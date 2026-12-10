package cbor_test

import (
	"testing"

	"github.com/NethermindEth/juno/utils/cbor/fastcbor"
	"github.com/NethermindEth/juno/utils/cbor/fxamacker"
	"github.com/stretchr/testify/require"
)

// The CBOR heads the tests build inputs with, written out here rather than shared with the reader.
const (
	headUint64     byte = 0x1b // a uint in the 8 bytes that follow
	headShortBytes byte = 0x40 // a byte string, its length below 24 in the head
	headBytes      byte = 0x58 // a byte string, its length in the byte that follows
	headShortText  byte = 0x60 // a text string, its length below 24 in the head
	headArrayOf2   byte = 0x82 // an array of 2
	headLimbs      byte = 0x84 // an array of the 4 limbs of a felt
	headMapOf1     byte = 0xa1 // a map of 1 pair
)

// compare reads data into a T with fastcbor and with fxamacker. Where fastcbor reads, fxamacker
// must read the same value. Where fastcbor returns an error, which leaves T zero, it is free to
// refuse and the caller reads with fxamacker. It reports whether fastcbor refused what fxamacker
// reads.
func compare[T any](t *testing.T, data []byte) (refused bool) {
	t.Helper()
	var want, got T
	wantErr := fxamacker.Unmarshal(data, &want)
	gotErr := fastcbor.Unmarshal(data, &got)
	if gotErr != nil {
		require.Zero(t, got, "a failed read left a value behind")
		return wantErr == nil
	}
	require.NoError(t, wantErr, "fastcbor reads what fxamacker rejects")
	require.Equal(t, want, got)
	return false
}

// readByFastcbor is compare that also requires that fastcbor read the value.
func readByFastcbor[T any](t *testing.T, data []byte) {
	t.Helper()
	require.False(t, compare[T](t, data), "fastcbor refused what fxamacker reads")
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	data, err := fxamacker.Marshal(v)
	require.NoError(t, err)
	return data
}
