// This test pins the fastcbor package to the stored bytes of the records the node reads with it.
// Each record is read with fastcbor and must give the value the other codecs read from the same
// bytes.

package cbor_test

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/NethermindEth/juno/consensus/starknet"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/trie2/triedb/pathdb"
	"github.com/NethermindEth/juno/core/trie2/trienode"
	"github.com/NethermindEth/juno/migration"
	"github.com/NethermindEth/juno/utils/cbor/fastcbor"
	"github.com/stretchr/testify/require"
)

// decodeFastcbor reads into a T. A type cannot be named from a reflect.Type, so each type the node
// reads with fastcbor has a decoder below.
func decodeFastcbor[T any](data []byte, dst any) error {
	return fastcbor.Unmarshal(data, dst.(*T))
}

// decodeTransactionFastcbor reads as the node does, into a core.Transaction whose concrete type
// the tag in the stored bytes names, and hands that value on.
func decodeTransactionFastcbor(data []byte, dst any) error {
	var transaction core.Transaction
	if err := fastcbor.Unmarshal(data, &transaction); err != nil {
		return err
	}
	// The interface holds a pointer to the concrete type.
	value := reflect.ValueOf(transaction)
	want := reflect.TypeOf(dst).Elem()
	if value.Kind() != reflect.Pointer || value.Elem().Type() != want {
		return fmt.Errorf("read a %v, want a pointer to a %v", value.Type(), want)
	}
	reflect.ValueOf(dst).Elem().Set(value.Elem())
	return nil
}

// Each golden type has a decoder or an explicit nil to skip it.
var fastcborDecoders = map[reflect.Type]func([]byte, any) error{
	reflect.TypeFor[core.DeclareTransaction]():       decodeTransactionFastcbor,
	reflect.TypeFor[core.DeployTransaction]():        decodeTransactionFastcbor,
	reflect.TypeFor[core.InvokeTransaction]():        decodeTransactionFastcbor,
	reflect.TypeFor[core.L1HandlerTransaction]():     decodeTransactionFastcbor,
	reflect.TypeFor[core.DeployAccountTransaction](): decodeTransactionFastcbor,
	reflect.TypeFor[core.Header]():                   decodeFastcbor[core.Header],
	reflect.TypeFor[core.StateUpdate]():              decodeFastcbor[core.StateUpdate],
	reflect.TypeFor[core.TransactionReceipt]():       decodeFastcbor[core.TransactionReceipt],
	reflect.TypeFor[core.DeclaredClassDefinition]():  decodeFastcbor[core.DeclaredClassDefinition],
	reflect.TypeFor[core.BlockTransactionsIndexes](): decodeFastcbor[core.BlockTransactionsIndexes],

	// Classes and state diffs are read through their enclosing records.
	reflect.TypeFor[core.DeprecatedCairoClass](): nil,
	reflect.TypeFor[core.SierraClass]():          nil,
	reflect.TypeFor[core.StateDiff]():            nil,

	// These database, journal, and WAL records use other read paths.
	reflect.TypeFor[core.L1Head]():              nil,
	reflect.TypeFor[core.BlockCommitments]():    nil,
	reflect.TypeFor[migration.SchemaMetadata](): nil,
	reflect.TypeFor[trienode.DeletedNode]():     nil,
	reflect.TypeFor[trienode.LeafNode]():        nil,
	reflect.TypeFor[trienode.NonLeafNode]():     nil,
	reflect.TypeFor[pathdb.JournalNodeSet]():    nil,
	reflect.TypeFor[pathdb.DiffJournal]():       nil,
	reflect.TypeFor[pathdb.DiskJournal]():       nil,
	reflect.TypeFor[pathdb.DBJournal]():         nil,
	reflect.TypeFor[starknet.WALProposal]():     nil,
	reflect.TypeFor[starknet.WALPrevote]():      nil,
	reflect.TypeFor[starknet.WALPrecommit]():    nil,
	reflect.TypeFor[starknet.WALTimeout]():      nil,

	// Standalone byte and felt fixtures exercise wire encodings.
	reflect.TypeFor[[]byte]():                nil,
	reflect.TypeFor[[][]byte]():              nil,
	reflect.TypeFor[*felt.Felt]():            nil,
	reflect.TypeFor[felt.Hash]():             nil,
	reflect.TypeFor[felt.Address]():          nil,
	reflect.TypeFor[felt.ClassHash]():        nil,
	reflect.TypeFor[felt.SierraClassHash]():  nil,
	reflect.TypeFor[felt.CasmClassHash]():    nil,
	reflect.TypeFor[felt.TransactionHash]():  nil,
	reflect.TypeFor[felt.StateRootHash]():    nil,
	reflect.TypeFor[felt.Slice[felt.Felt]](): nil,
}

// TestFastcborGoldenBytes reads the stored bytes of the records the node reads with the fastcbor
// package, and requires the values the other codecs read from them. fastcbor must read every one
// itself.
func TestFastcborGoldenBytes(t *testing.T) {
	var cases []goldenCase
	for _, c := range goldenCases() {
		typ := reflect.TypeOf(c.value)
		decode, listed := fastcborDecoders[typ]
		if !listed {
			t.Fatalf("golden case %q (%v) needs a fastcbor decoder or an explicit skip", c.name, typ)
		}
		if decode != nil {
			cases = append(cases, c)
		}
	}
	require.NotEmpty(t, cases)

	for _, file := range []string{legacyGoldenFile, compactGoldenFile} {
		t.Run(file, func(t *testing.T) {
			assertDecodesFromGolden(t, func(data []byte, dst any) error {
				return fastcborDecoders[reflect.TypeOf(dst).Elem()](data, dst)
			}, goldenBytes(t, file), cases)
		})
	}
}
