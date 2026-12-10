// This fuzz test pins the struct reads of fastcbor to fxamacker.

package cbor_test

import (
	"errors"
	"testing"

	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/utils/cbor/fxamacker"
)

// selfInt is a struct that writes and reads itself as one integer.
type selfInt struct{ N uint64 }

func (s selfInt) MarshalCBOR() ([]byte, error)     { return fxamacker.Marshal(s.N) }
func (s *selfInt) UnmarshalCBOR(data []byte) error { return fxamacker.Unmarshal(data, &s.N) }

// skewedFelt has the layout and the encoding of a felt, except that it writes 42 as 43 and reads
// 43 back as 42.
type skewedFelt [4]uint64

func (e skewedFelt) MarshalCBOR() ([]byte, error) {
	f := felt.Felt(e)
	if e[0] == 42 {
		f[0] = 43
	}
	return fxamacker.Marshal(f)
}

func (e *skewedFelt) UnmarshalCBOR(data []byte) error {
	var f felt.Felt
	if err := fxamacker.Unmarshal(data, &f); err != nil {
		return err
	}
	if f[0] == 43 {
		f[0] = 42
	}
	*e = skewedFelt(f)
	return nil
}

// versionOne is a zero-sized type that reads only the integer 1, as a version marker does.
type versionOne struct{}

var errVersion = errors.New("not version 1")

func (*versionOne) UnmarshalCBOR(data []byte) error {
	var version uint64
	if err := fxamacker.Unmarshal(data, &version); err != nil {
		return err
	}
	if version != 1 {
		return errVersion
	}
	return nil
}

type fuzzedInner struct{ A uint64 }

// fuzzed has a field of each kind a record has, which are an integer, a string, a slice, a felt, a
// bool and a pointer to a struct.
type fuzzed struct {
	Fee   uint64
	Name  string
	Items []uint64
	Hash  felt.Felt
	Flag  bool
	Inner *fuzzedInner
}

// fuzzedSelf has the ways a type can read itself, as a value, behind a pointer and as the elements
// of a slice. The structs after it hold a type that has the layout of a felt and does not write
// one, and the pointers to a type that reads itself. Each is planned apart from the others, as a
// struct that fastcbor refuses is refused whole.
type fuzzedSelf struct {
	Self    selfInt
	SelfPtr *selfInt
	Selves  []selfInt
}

type fuzzedSkewed struct {
	Skewed  skewedFelt
	Pointer *skewedFelt
	Many    []skewedFelt
}

type fuzzedSelfPtrs struct{ SelfPtrs []*selfInt }

type fuzzedRecord struct {
	ByID     map[uint32]*fuzzedInner
	Children []*fuzzedInner
	Tx       core.Transaction
}

// fuzzedCase has two fields whose names differ only in case, which fastcbor refuses to plan.
type fuzzedCase struct {
	First  uint64 `cbor:"name"`
	Second uint64 `cbor:"NAME"`
}

// fuzzedZero holds a zero-sized type that reads itself, whose decoder rejects some input.
type fuzzedZero struct {
	Version versionOne
	Value   uint64
}

// FuzzStructsMatchFxamacker reads arbitrary bytes into a struct with fastcbor and with fxamacker.
// Every successful fastcbor read must match fxamacker. Fastcbor may refuse an input, in which
// case it must leave the destination zero so the caller can retry.
func FuzzStructsMatchFxamacker(f *testing.F) {
	full, err := fxamacker.Marshal(fuzzed{
		Fee: 5, Name: "n", Items: []uint64{1, 2}, Hash: *new(felt.Felt).SetUint64(7), Flag: true,
		Inner: &fuzzedInner{A: 9},
	})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(full)
	for _, seed := range []any{
		fuzzedSelf{Self: selfInt{N: 7}, SelfPtr: &selfInt{N: 8}, Selves: []selfInt{{N: 1}, {N: 2}}},
		fuzzedSelf{},
		fuzzedSkewed{Skewed: skewedFelt{42}, Pointer: &skewedFelt{42}, Many: []skewedFelt{{42}, {5}}},
		fuzzedSelfPtrs{SelfPtrs: []*selfInt{{N: 3}, nil}},
		fuzzedRecord{
			ByID:     map[uint32]*fuzzedInner{1: {A: 5}, 2: nil},
			Children: []*fuzzedInner{{A: 7}, nil},
			Tx:       &core.InvokeTransaction{},
		},
		core.BlockTransactionsIndexes{Transactions: []int{0, 5}, Receipts: []int{0, 2}},
	} {
		encoded, err := fxamacker.Marshal(seed)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(encoded)
	}
	for _, seed := range [][]byte{
		{0xa0},                                                         // empty map
		{0xa1, 0x63, 'F', 'e', 'e', 0x05},                              // exact key
		{0xa1, 0x63, 'f', 'e', 'e', 0x05},                              // key in lower case
		{0xa1, 0x63, 'F', 'E', 'E', 0x05},                              // key in upper case
		{0xa2, 0x61, 'z', 0x01, 0x63, 'F', 'e', 'e', 0x05},             // unknown key first
		{0xa2, 0x61, 'z', 0x81, 0x81, 0x01, 0x63, 'F', 'e', 'e', 0x05}, // unknown key, nested value
		{0xa2, 0x63, 'F', 'e', 'e', 0x05, 0x63, 'F', 'e', 'e', 0x06},   // a key twice
		{0xa2, 0x63, 'F', 'e', 'e', 0x05, 0x63, 'f', 'e', 'e', 0x06},   // a key twice, in two cases
		{0xa1, 0x01, 0x05},                                             // integer key
		{0xa1, 0x63, 'F', 'e', 'e', 0x61, 'x'},                         // a string where an integer goes
		{0xa1, 0x65, 'I', 'n', 'n', 'e', 'r', 0xa1, 0x61, 'A', 0x07},   // nested struct
		{0xa1, 0x65, 'I', 'n', 'n', 'e', 'r', 0xf6},                    // null pointer
		{0xbf, 0x63, 'F', 'e', 'e', 0x05, 0xff},                        // indefinite-length map
		{0xa2, 0x64, 'n', 'a', 'm', 'e', 0x01, 0x64, 'N', 'A', 'M', 'E', 0x02},
		{0xa2, 0x67, 'V', 'e', 'r', 's', 'i', 'o', 'n', 0x01, 0x65, 'V', 'a', 'l', 'u', 'e', 0x07},
		{0xa2, 0x67, 'V', 'e', 'r', 's', 'i', 'o', 'n', 0x02, 0x65, 'V', 'a', 'l', 'u', 'e', 0x07},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		compare[fuzzed](t, data)
		compare[fuzzedSelf](t, data)
		compare[fuzzedSkewed](t, data)
		compare[fuzzedSelfPtrs](t, data)
		compare[fuzzedRecord](t, data)
		compare[core.BlockTransactionsIndexes](t, data)
		compare[fuzzedCase](t, data)
		compare[fuzzedZero](t, data)
	})
}
