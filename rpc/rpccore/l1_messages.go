package rpccore

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/l1/eth"
	"github.com/NethermindEth/juno/l1/eth/abi"
	"golang.org/x/crypto/sha3"
)

var logMessageToL2SigHash = eth.HashFromString(
	"0xdb80dd488acf86d17c747445b0eabb5d57c541d3bd7b6b87af987858e5066b2b",
)

// MessageToL2 is a LogMessageToL2 event emitted by the Starknet core contract on L1.
type MessageToL2 struct {
	FromAddress eth.Address
	ToAddress   abi.Word
	Nonce       abi.Word
	Selector    abi.Word
	Payload     []abi.Word
	Fee         abi.Word
}

// Hash returns the L1 -> L2 message hash.
// https://docs.starknet.io/learn/protocol/messaging#l1-→-l2-message-hashing
func (m *MessageToL2) Hash() *eth.Hash {
	hash := sha3.NewLegacyKeccak256()

	// Ethereum address is 20 bytes long.
	// We need to pad it to 32 bytes to match the expected input size for the hash function.
	hash.Write(make([]byte, 12)) //nolint:mnd // 32 - 20 = 12
	hash.Write(m.FromAddress.Bytes())

	hash.Write(m.ToAddress[:])
	hash.Write(m.Nonce[:])
	hash.Write(m.Selector[:])

	var lenWord abi.Word
	binary.BigEndian.PutUint64(lenWord[24:], uint64(len(m.Payload))) //nolint:mnd // 32 - 8 = 24
	hash.Write(lenWord[:])

	for i := range m.Payload {
		hash.Write(m.Payload[i][:])
	}

	tmp := eth.HashFromBytes(hash.Sum(nil))
	return &tmp
}

// l1HandlerTransaction is the transaction the sequencer creates for this message.
func (m *MessageToL2) l1HandlerTransaction() *core.L1HandlerTransaction {
	callData := make(felt.Slice[felt.Felt], 0, len(m.Payload)+1)
	callData = append(callData, felt.FromBytes[felt.Felt](m.FromAddress.Bytes()))
	for i := range m.Payload {
		callData = append(callData, felt.FromBytes[felt.Felt](m.Payload[i][:]))
	}
	contractAddress := felt.FromBytes[felt.Address](m.ToAddress[:])
	selector := felt.FromBytes[felt.Felt](m.Selector[:])
	nonce := felt.FromBytes[felt.Felt](m.Nonce[:])
	return &core.L1HandlerTransaction{
		ContractAddress:    &contractAddress,
		EntryPointSelector: &selector,
		Nonce:              &nonce,
		CallData:           callData,
		Version:            new(felt.Zero[core.TransactionVersion]()),
	}
}

// MessagesToL2 decodes the LogMessageToL2 events in logs. Logs not emitted by
// coreContract, and logs that aren't this event, are skipped.
func MessagesToL2(logs []eth.Log, coreContract eth.Address) ([]MessageToL2, error) {
	msgs := make([]MessageToL2, 0, len(logs))
	for i := range logs {
		vLog := &logs[i]
		// LogMessageToL2 has the signature in Topics[0] and three indexed
		// fields in Topics[1..3]. Only the core contract emits real messages.
		if vLog.Address != coreContract ||
			len(vLog.Topics) < 4 || vLog.Topics[0] != logMessageToL2SigHash {
			continue
		}
		payload, nonce, fee, err := abi.UnpackLogMessageToL2(vLog.Data)
		if err != nil {
			return nil, fmt.Errorf("failed to unpack log at position %d in receipt: %w", i, err)
		}
		msgs = append(msgs, MessageToL2{
			FromAddress: eth.AddressFromBytes(vLog.Topics[1].Bytes()),
			ToAddress:   abi.Word(vLog.Topics[2]),
			Selector:    abi.Word(vLog.Topics[3]),
			Payload:     payload,
			Nonce:       nonce,
			Fee:         fee,
		})
	}
	return msgs, nil
}

// L1HandlerHashReader is the part of blockchain.Reader that L1HandlerTxnHash needs.
type L1HandlerHashReader interface {
	L1HandlerTxnHash(msgHash *eth.Hash) (felt.TransactionHash, error)
	Network() *networks.Network
}

// L1HandlerTxnHash returns the hash of the L1 handler transaction for msg. It reads the
// index of committed handlers and, on a miss (handler pre_confirmed or not yet on L2),
// computes the hash from msg.
func L1HandlerTxnHash(reader L1HandlerHashReader, msg *MessageToL2) (felt.TransactionHash, error) {
	msgHash := msg.Hash()
	hash, err := reader.L1HandlerTxnHash(msgHash)
	if err == nil {
		return hash, nil
	}
	if !errors.Is(err, db.ErrKeyNotFound) {
		return felt.TransactionHash{}, fmt.Errorf(
			"failed to retrieve L1 handler txn hash. msgHash %s: %w", msgHash.Hex(), err,
		)
	}

	hash, err = core.TransactionHash(msg.l1HandlerTransaction(), reader.Network())
	if err != nil {
		return felt.TransactionHash{}, fmt.Errorf(
			"failed to compute L1 handler txn hash. msgHash %s: %w", msgHash.Hex(), err,
		)
	}
	return hash, nil
}
