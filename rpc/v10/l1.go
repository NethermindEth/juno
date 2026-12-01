package rpcv10

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/l1/eth"
	"github.com/NethermindEth/juno/l1/eth/abi"
	"github.com/NethermindEth/juno/rpc/rpccore"
	"golang.org/x/crypto/sha3"
)

var logMsgToL2SigHash = eth.HashFromString(
	"0xdb80dd488acf86d17c747445b0eabb5d57c541d3bd7b6b87af987858e5066b2b",
)

type logMessageToL2 struct {
	FromAddress eth.Address
	ToAddress   abi.Word
	Nonce       abi.Word
	Selector    abi.Word
	Payload     []abi.Word
	Fee         abi.Word
}

// https://docs.starknet.io/learn/protocol/messaging#l1-→-l2-message-hashing
func (l *logMessageToL2) hashMessage() *eth.Hash {
	hash := sha3.NewLegacyKeccak256()

	// Ethereum address is 20 bytes long.
	// We need to pad it to 32 bytes to match the expected input size for the hash function.
	hash.Write(make([]byte, 12)) //nolint:mnd // 32 - 20 = 12
	hash.Write(l.FromAddress.Bytes())

	hash.Write(l.ToAddress[:])
	hash.Write(l.Nonce[:])
	hash.Write(l.Selector[:])

	var lenWord abi.Word
	binary.BigEndian.PutUint64(lenWord[24:], uint64(len(l.Payload))) //nolint:mnd // 32 - 8 = 24
	hash.Write(lenWord[:])

	for i := range l.Payload {
		hash.Write(l.Payload[i][:])
	}

	tmp := eth.HashFromBytes(hash.Sum(nil))
	return &tmp
}

// l1HandlerTransaction is the transaction the sequencer creates for this message.
func (l *logMessageToL2) l1HandlerTransaction() *core.L1HandlerTransaction {
	callData := make(felt.Slice[felt.Felt], 0, len(l.Payload)+1)
	callData = append(callData, felt.FromBytes[felt.Felt](l.FromAddress.Bytes()))
	for i := range l.Payload {
		callData = append(callData, felt.FromBytes[felt.Felt](l.Payload[i][:]))
	}
	contractAddress := felt.FromBytes[felt.Address](l.ToAddress[:])
	selector := felt.FromBytes[felt.Felt](l.Selector[:])
	nonce := felt.FromBytes[felt.Felt](l.Nonce[:])
	return &core.L1HandlerTransaction{
		ContractAddress:    &contractAddress,
		EntryPointSelector: &selector,
		Nonce:              &nonce,
		CallData:           callData,
		Version:            new(felt.Zero[core.TransactionVersion]()),
	}
}

type MsgStatus struct {
	L1HandlerHash   *felt.TransactionHash `json:"transaction_hash"`
	FinalityStatus  TxnStatus             `json:"finality_status"`
	ExecutionStatus TxnExecutionStatus    `json:"execution_status"`
	FailureReason   string                `json:"failure_reason,omitempty"`
}

func (h *Handler) GetMessageStatus(
	ctx context.Context,
	l1TxnHash *eth.Hash,
) ([]MsgStatus, *jsonrpc.Error) {
	msgs, rpcErr := h.messageToL2Logs(ctx, l1TxnHash)
	if rpcErr != nil {
		return nil, rpcErr
	}
	results := make([]MsgStatus, 0, len(msgs))
	for i := range msgs {
		hash, rpcErr := h.l1HandlerTxnHash(&msgs[i])
		if rpcErr != nil {
			return nil, rpcErr
		}
		status, rpcErr := h.TransactionStatus(ctx, &hash)
		if rpcErr != nil {
			return nil, rpcErr
		}

		// Skip if execution status is not present since it is required by the spec, thus
		// finality status cannot be RECEIVED or CANDIDATE
		// https://github.com/starkware-libs/starknet-specs/blob/v0.10.3/api/starknet_api_openrpc.json#L3327
		if status.Execution == UnknownExecution {
			continue
		}

		results = append(results, MsgStatus{
			L1HandlerHash:   &hash,
			FinalityStatus:  status.Finality,
			FailureReason:   status.FailureReason,
			ExecutionStatus: status.Execution,
		})
	}
	return results, nil
}

func (h *Handler) messageToL2Logs(
	ctx context.Context,
	txHash *eth.Hash,
) ([]logMessageToL2, *jsonrpc.Error) {
	if h.l1Client == nil {
		return nil, jsonrpc.Err(jsonrpc.InternalError, "L1 client not found")
	}

	receipt, err := h.l1Client.TransactionReceipt(ctx, *txHash)
	if err != nil {
		return nil, rpccore.ErrTxnHashNotFound
	}

	coreContract := h.bcReader.Network().CoreContractAddress
	msgs := make([]logMessageToL2, 0, len(receipt.Logs))
	for i, vLog := range receipt.Logs {
		// LogMessageToL2 has the signature in Topics[0] and three indexed
		// fields in Topics[1..3]. Only the core contract emits real messages.
		if vLog.Address != coreContract ||
			len(vLog.Topics) < 4 || vLog.Topics[0] != logMsgToL2SigHash {
			continue
		}
		payload, nonce, fee, err := abi.UnpackLogMessageToL2(vLog.Data)
		if err != nil {
			return nil, jsonrpc.Err(
				jsonrpc.InternalError,
				fmt.Sprintf(
					"failed to unpack log, l1 txn hash %s, position %d in receipt err: %v",
					txHash.Hex(),
					i,
					err,
				),
			)
		}
		msgs = append(msgs, logMessageToL2{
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

// l1HandlerTxnHash reads the index of committed handlers and, on a miss (handler
// pre_confirmed or not yet on L2), computes the hash from msg.
func (h *Handler) l1HandlerTxnHash(msg *logMessageToL2) (felt.TransactionHash, *jsonrpc.Error) {
	msgHash := msg.hashMessage()
	hash, err := h.bcReader.L1HandlerTxnHash(msgHash)
	if err == nil {
		return hash, nil
	}
	if !errors.Is(err, db.ErrKeyNotFound) {
		return felt.TransactionHash{}, jsonrpc.Err(jsonrpc.InternalError,
			fmt.Sprintf("failed to retrieve L1 handler txn hash. msgHash %s, err: %v", msgHash.Hex(), err))
	}

	hash, err = core.TransactionHash(msg.l1HandlerTransaction(), h.bcReader.Network())
	if err != nil {
		return felt.TransactionHash{}, jsonrpc.Err(jsonrpc.InternalError,
			fmt.Sprintf("failed to compute L1 handler txn hash. msgHash %s, err: %v", msgHash.Hex(), err))
	}
	return hash, nil
}
