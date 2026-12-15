package fastcbor_test

import (
	"errors"
	"math/big"
	"runtime"
	"testing"

	"github.com/NethermindEth/juno/utils/cbor"
	"github.com/NethermindEth/juno/utils/cbor/fastcbor"
	"github.com/stretchr/testify/require"
)

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	data, err := cbor.Marshal(v)
	require.NoError(t, err)
	return data
}

type discardedField struct{}

func (discardedField) DiscardCBOR() {}
func (discardedField) UnmarshalCBOR([]byte) error {
	return errors.New("decoder called UnmarshalCBOR on a discarded field")
}

func TestProjection(t *testing.T) {
	type projection struct {
		Fee  discardedField
		Hash uint64
	}
	const hash = uint64(42)
	record := marshal(t, map[string]any{"Fee": []uint64{1, 2}, "Hash": hash})
	// CBOR tag 65536 wraps stored declare transactions.
	tagged := append([]byte{0xda, 0x00, 0x01, 0x00, 0x00}, record...)
	for name, data := range map[string][]byte{"untagged": record, "tagged": tagged} {
		t.Run(name, func(t *testing.T) {
			var got projection
			require.NoError(t, fastcbor.Unmarshal(data, &got))
			require.Equal(t, hash, got.Hash)
		})
	}
}

func TestSliceOfBigInts(t *testing.T) {
	type record struct{ Values []big.Int }
	large := new(big.Int).Lsh(big.NewInt(1), 80)
	want := record{Values: []big.Int{*big.NewInt(-5), *large}}

	var got record
	require.NoError(t, fastcbor.Unmarshal(marshal(t, want), &got))
	require.Equal(t, want, got)
}

func TestChildOutlivesParent(t *testing.T) {
	type child struct{ A, B uint64 }
	type parent struct{ X *child }
	type holder struct{ P *parent }

	want := child{A: 1, B: 2}
	var got holder
	require.NoError(t, fastcbor.Unmarshal(marshal(t, holder{P: &parent{X: &want}}), &got))
	x := got.P.X
	got = holder{}
	for range 3 {
		runtime.GC()
	}
	require.Equal(t, want, *x)
}

func TestMapsWithLargeKeysAndValues(t *testing.T) {
	type key struct {
		ID [33]byte
		A  uint64 `cbor:",omitempty"`
		B  uint64 `cbor:",omitempty"`
	}
	// A map keeps a pointer to an element above 128 bytes where it keeps the element itself below.
	type big struct {
		M32   map[uint32][200]byte `cbor:"m32"`
		M64   map[uint64][200]byte `cbor:"m64"`
		At    map[uint32][128]byte `cbor:"at"`
		Over  map[uint64][129]byte `cbor:"over"`
		ByKey map[key]uint64
	}
	fill := func(seed byte) (e [200]byte) {
		for i := range e {
			e[i] = seed + byte(i)
		}
		return e
	}
	in := big{
		M32:   map[uint32][200]byte{1: fill(1), 2: fill(2), 70: fill(70)},
		M64:   map[uint64][200]byte{1: fill(11), 1 << 33: fill(12)},
		At:    map[uint32][128]byte{1: {1}, 9: {9}, 100: {100}},
		Over:  map[uint64][129]byte{1: {1}, 1 << 40: {2}},
		ByKey: map[key]uint64{{A: 1}: 10, {B: 2}: 20},
	}
	var got big
	require.NoError(t, fastcbor.Unmarshal(marshal(t, in), &got))
	for range 3 {
		runtime.GC()
	}
	require.Equal(t, in, got)
	// The maps must still be usable.
	got.M32[999] = fill(99)
	require.Equal(t, fill(99), got.M32[999])
	require.Equal(t, fill(1), got.M32[1])
}
