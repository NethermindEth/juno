package fastcbor_test

import (
	"sync"
	"testing"

	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/utils/cbor/fastcbor"
	"github.com/stretchr/testify/assert"
)

// The types of these tests are read for the first time here, and by many goroutines at once, so the
// first read of each plans it while others ask for it.
type (
	firstA struct {
		N     uint64
		Names []string
		Felts []*felt.Felt
		M     map[uint32]uint64
	}
	firstB struct {
		X *firstA
		Y *firstA
		Z map[felt.Felt]*felt.Felt
	}
	firstC struct {
		Items []firstB
		Tag   string
	}
)

func TestFirstReadsOfATypeByManyGoroutines(t *testing.T) {
	a := firstA{
		N: 1, Names: []string{"a", "b"},
		Felts: []*felt.Felt{felt.NewFromUint64[felt.Felt](3), felt.NewFromUint64[felt.Felt](4)},
		M:     map[uint32]uint64{1: 10, 2: 20},
	}
	b := firstB{X: &a, Y: &a, Z: map[felt.Felt]*felt.Felt{
		*felt.NewFromUint64[felt.Felt](5): felt.NewFromUint64[felt.Felt](6),
	}}
	c := firstC{Items: []firstB{b, {}, b}, Tag: "tag"}
	inputs := [][]byte{marshal(t, a), marshal(t, b), marshal(t, c)}

	const goroutines, rounds = 32, 50
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			for r := range rounds {
				for k := range 3 {
					switch (g + r + k) % 3 {
					case 0:
						assertDecode(t, inputs[0], a)
					case 1:
						assertDecode(t, inputs[1], b)
					default:
						assertDecode(t, inputs[2], c)
					}
				}
			}
		})
	}
	wg.Wait()
}

func assertDecode[T any](t *testing.T, data []byte, want T) {
	t.Helper()
	var got T
	if assert.NoError(t, fastcbor.Unmarshal(data, &got)) {
		assert.Equal(t, want, got)
	}
}
