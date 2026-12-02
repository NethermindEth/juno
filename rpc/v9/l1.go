package rpcv9

import (
	"context"
	"fmt"

	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/l1/eth"
	"github.com/NethermindEth/juno/rpc/rpccore"
)

type MsgStatus struct {
	L1HandlerHash   *felt.TransactionHash `json:"transaction_hash"`
	FinalityStatus  TxnStatus             `json:"finality_status"`
	ExecutionStatus TxnExecutionStatus    `json:"execution_status"`
	FailureReason   string                `json:"failure_reason,omitempty"`
}

func (h *Handler) GetMessageStatus(
	ctx context.Context, l1TxnHash *eth.Hash,
) ([]MsgStatus, *jsonrpc.Error) {
	msgs, rpcErr := h.messageToL2Logs(ctx, l1TxnHash)
	if rpcErr != nil {
		return nil, rpcErr
	}
	results := make([]MsgStatus, 0, len(msgs))
	for i := range msgs {
		hash, err := rpccore.L1HandlerTxnHash(h.bcReader, &msgs[i])
		if err != nil {
			return nil, jsonrpc.Err(jsonrpc.InternalError, err.Error())
		}
		status, rpcErr := h.TransactionStatus(ctx, &hash)
		if rpcErr != nil {
			return nil, rpcErr
		}

		// Skip if execution status is not present since it is required by the spec, thus finality status cannot be RECEIVED or CANDIDATE
		// https://github.com/starkware-libs/starknet-specs/blob/0bf403bfafbfbe0eaa52103a9c7df545bec8f73b/api/starknet_api_openrpc.json#L284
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
) ([]rpccore.MessageToL2, *jsonrpc.Error) {
	if h.l1Client == nil {
		return nil, jsonrpc.Err(jsonrpc.InternalError, "L1 client not found")
	}

	receipt, err := h.l1Client.TransactionReceipt(ctx, *txHash)
	if err != nil {
		return nil, rpccore.ErrTxnHashNotFound
	}

	msgs, err := rpccore.MessagesToL2(receipt.Logs, h.bcReader.Network().CoreContractAddress)
	if err != nil {
		return nil, jsonrpc.Err(
			jsonrpc.InternalError,
			fmt.Sprintf("l1 txn hash %s: %v", txHash.Hex(), err),
		)
	}
	return msgs, nil
}
