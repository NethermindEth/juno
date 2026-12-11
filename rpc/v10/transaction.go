package rpcv10

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/NethermindEth/juno/adapters/sn2core"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/mempool"
	"github.com/NethermindEth/juno/rpc/rpccore"
	"github.com/NethermindEth/juno/starknet"
	"github.com/NethermindEth/juno/starknet/compiler"
	"github.com/NethermindEth/juno/sync/preconfirmed"
	"github.com/NethermindEth/juno/utils/compression"
	"github.com/NethermindEth/juno/utils/throttler"
	"go.uber.org/zap"
)

var bufPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

// AdaptTransaction adapts a core.Transaction to a local Transaction.
// It's a wrapper around AdaptCoreTransaction that allows to exclude proof facts
// from the transaction. If includeProofFacts is false, the proof facts are set to nil,
// otherwise they're returned as is.
func AdaptTransaction(coreTx core.Transaction, includeProofFacts bool) Transaction {
	tx := AdaptCoreTransaction(coreTx)

	if _, ok := coreTx.(*core.InvokeTransaction); ok {
		if !includeProofFacts {
			tx.ProofFacts = nil
		} else if tx.ProofFacts == nil {
			// When proof facts are requested for INVOKE V3 transactions,
			// but they are not available, return an empty array
			emptyProofFacts := []felt.Felt{}
			tx.ProofFacts = &emptyProofFacts
		}
	}

	return tx
}

type AddTxResponse struct {
	TransactionHash felt.TransactionHash `json:"transaction_hash"`
	ContractAddress *felt.Address        `json:"contract_address,omitempty"`
	ClassHash       *felt.ClassHash      `json:"class_hash,omitempty"`
}

// AddTransaction adds a transaction to the mempool or forwards it to the feeder gateway.
func (h *Handler) AddTransaction(
	ctx context.Context,
	tx *BroadcastedTransaction,
) (AddTxResponse, *jsonrpc.Error) {
	var (
		res AddTxResponse
		err *jsonrpc.Error
	)

	if h.memPool != nil {
		var userTxn core.Transaction
		res, userTxn, err = h.addToMempool(ctx, tx)
		if err != nil {
			return AddTxResponse{}, err
		}

		if h.receivedTransactionFeed != nil {
			h.receivedTransactionFeed.Send(userTxn)
		}
	} else {
		res, err = h.pushToFeederGateway(ctx, tx)
		if err != nil {
			return AddTxResponse{}, err
		}

		if h.receivedTransactionFeed != nil {
			adaptedTxn, _, aErr := adaptAndCompileBroadcastedTxToCore(
				ctx, h.compiler, tx, h.bcReader.Network(),
			)
			if aErr != nil {
				// Log error but don't fail the transaction submission
				h.logger.Warn("Failed to adapt transaction for received feed", zap.Error(aErr))
			} else {
				h.receivedTransactionFeed.Send(adaptedTxn)
			}
		}
	}

	if h.submittedTransactionsCache != nil {
		h.submittedTransactionsCache.Add(&res.TransactionHash)
	}

	return res, nil
}

func adaptAndCompileBroadcastedTxToCore(
	ctx context.Context,
	compiler compiler.Compiler,
	tx *BroadcastedTransaction,
	network *networks.Network,
) (core.Transaction, core.ClassDefinition, error) {
	var classHash *felt.ClassHash
	var sierraClass core.ClassDefinition

	if tx.Type == TxnDeclare {
		class := adaptContractClassToStarknet(tx.ContractClass)
		compiledClass, err := compiler.Compile(ctx, &class)
		if err != nil {
			return nil, nil, err
		}
		sierraClass, err = sn2core.AdaptSierraClass(&class, compiledClass)
		if err != nil {
			return nil, nil, err
		}

		tempClassHash, err := sierraClass.Hash()
		if err != nil {
			return nil, nil, err
		}
		classHash = &tempClassHash
	}
	coreTx, err := AdaptBroadcastedTransactionToCore(ctx, tx, classHash, network)
	return coreTx, sierraClass, err
}

func (h *Handler) addToMempool(
	ctx context.Context,
	tx *BroadcastedTransaction,
) (AddTxResponse, core.Transaction, *jsonrpc.Error) {
	userTxn, userClass, err := adaptAndCompileBroadcastedTxToCore(
		ctx, h.compiler, tx, h.bcReader.Network(),
	)
	if err != nil {
		if errors.Is(err, throttler.ErrResourceBusy) {
			return AddTxResponse{}, nil, rpccore.ErrInternal.CloneWithData(rpccore.ThrottledCompilerErr)
		}
		return AddTxResponse{}, nil, rpccore.ErrInternal.CloneWithData(err.Error())
	}

	if err = h.memPool.Push(ctx, &mempool.BroadcastedTransaction{
		Transaction:   userTxn,
		DeclaredClass: userClass,
		Proof:         tx.Proof,
	}); err != nil {
		return AddTxResponse{}, nil, rpccore.ErrInternal.CloneWithData(err.Error())
	}
	userTxnHash := *userTxn.Hash()
	res := AddTxResponse{TransactionHash: userTxnHash}
	switch tx.Type {
	case TxnDeployAccount:
		contractAddress := core.ContractAddress(
			new(felt.Zero[felt.Address]()),
			tx.ClassHash,
			tx.ContractAddressSalt,
			*tx.ConstructorCallData,
		)
		res.ContractAddress = &contractAddress
	case TxnDeclare:
		// Class hash was already computed in adaptAndCompileBroadcastedTxToCore.
		res.ClassHash = userTxn.(*core.DeclareTransaction).ClassHash
	}
	return res, userTxn, nil
}

func (h *Handler) pushToFeederGateway(
	ctx context.Context,
	tx *BroadcastedTransaction,
) (AddTxResponse, *jsonrpc.Error) {
	classPayload, err := ContractClassToGatewayPayload(tx.ContractClass)
	if err != nil {
		return AddTxResponse{}, rpccore.ErrInternal.CloneWithData(
			fmt.Sprintf("failed to get contract class payload: %s", err),
		)
	}

	payload := AddTxGatewayPayload{
		Transaction:   AdaptBroadcastedTransactionToFeeder(tx),
		ContractClass: classPayload,
		Proof:         tx.Proof,
	}

	txJSON, err := json.Marshal(&payload)
	if err != nil {
		return AddTxResponse{}, rpccore.ErrInternal.CloneWithData(
			fmt.Sprintf("marshal transaction: %v", err),
		)
	}

	if h.gatewayClient == nil {
		return AddTxResponse{}, rpccore.ErrInternal.CloneWithData("no gateway client configured")
	}

	respJSON, err := h.gatewayClient.AddTransaction(ctx, txJSON)
	if err != nil {
		jsonErr := MakeJSONErrorFromGatewayError(err)
		return AddTxResponse{}, jsonErr
	}

	var gatewayResponse struct {
		TransactionHash felt.TransactionHash `json:"transaction_hash"`
		ContractAddress *felt.Address        `json:"address"`
		ClassHash       *felt.ClassHash      `json:"class_hash"`
	}
	if err = json.Unmarshal(respJSON, &gatewayResponse); err != nil {
		return AddTxResponse{}, jsonrpc.Err(
			jsonrpc.InternalError,
			fmt.Sprintf("unmarshal gateway response: %v", err),
		)
	}

	return AddTxResponse{
		TransactionHash: gatewayResponse.TransactionHash,
		ContractAddress: gatewayResponse.ContractAddress,
		ClassHash:       gatewayResponse.ClassHash,
	}, nil
}

// ContractClassToGatewayPayload returns the contract class payload in the format
// expected by the gateway.
func ContractClassToGatewayPayload(class *ContractClass) ([]byte, error) {
	if class == nil {
		return []byte{}, nil
	}

	sierraBuf := bufPool.Get().(*bytes.Buffer)
	sierraBuf.Reset()
	defer bufPool.Put(sierraBuf)

	b64 := base64.NewEncoder(base64.StdEncoding, sierraBuf)
	gz := compression.GzipWriterLevel(b64, compression.BestSpeed)
	defer gz.Release()

	enc := json.NewEncoder(gz)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(class.SierraProgram); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	if err := b64.Close(); err != nil {
		return nil, err
	}

	temp := struct {
		SierraProgram        string                   `json:"sierra_program"`
		ContractClassVersion string                   `json:"contract_class_version"`
		EntryPoints          ContractClassEntryPoints `json:"entry_points_by_type"`
		ABI                  string                   `json:"abi,omitempty"`
	}{
		SierraProgram:        sierraBuf.String(),
		ContractClassVersion: class.ContractClassVersion,
		EntryPoints:          class.EntryPoints,
		ABI:                  class.ABI,
	}
	return json.Marshal(temp)
}

func (h *Handler) TransactionStatus(
	ctx context.Context,
	hash *felt.TransactionHash,
) (TransactionStatus, *jsonrpc.Error) {
	status, txErr := h.transactionStatusFromStore(hash)
	switch txErr {
	case nil:
		return status, nil
	case rpccore.ErrTxnHashNotFound:
		if h.feederClient == nil {
			break
		}

		txStatus, err := h.feederClient.TransactionStatus(ctx, hash)
		if err != nil {
			return TransactionStatus{}, jsonrpc.Err(jsonrpc.InternalError, err.Error())
		}

		if txStatus.FinalityStatus == starknet.NotReceived && h.submittedTransactionsCache != nil {
			if h.submittedTransactionsCache.Contains(hash) {
				txStatus.FinalityStatus = starknet.Received
			}
		}

		status, err := AdaptTransactionStatus(&txStatus)
		if err != nil {
			if !errors.Is(err, ErrTransactionNotFound) {
				h.logger.Error("Failed to adapt transaction status", zap.Error(err))
			}
			return TransactionStatus{}, rpccore.ErrTxnHashNotFound
		}
		return status, nil
	}
	return TransactionStatus{}, txErr
}

// transactionStatusFromStore resolves a transaction's status from the
// committed store or the pre_confirmed chain, decoding only the receipt fields
// the status needs instead of adapting the whole receipt. Returns
// rpccore.ErrTxnHashNotFound if the transaction is not found locally.
func (h *Handler) transactionStatusFromStore(
	hash *felt.TransactionHash,
) (TransactionStatus, *jsonrpc.Error) {
	// The stored pre_confirmed chain answers without waiting for a poll.
	if chain, err := h.syncReader.ReadPreConfirmedChain(); err == nil {
		if receipt, _, err := chain.ReceiptByHash(hash); err == nil {
			return newTransactionStatus(
				TxnStatusPreConfirmed, receipt.Reverted, receipt.RevertReason,
			), nil
		}
	}

	status, rpcErr := h.finalisedTransactionStatus(hash)
	if rpcErr != rpccore.ErrTxnHashNotFound {
		return status, rpcErr
	}

	// Not in a finalised block either, so request a fresher pre_confirmed chain.
	if chain, err := h.syncReader.RequestPreConfirmedChain(); err == nil {
		if receipt, _, err := chain.ReceiptByHash(hash); err == nil {
			return newTransactionStatus(
				TxnStatusPreConfirmed, receipt.Reverted, receipt.RevertReason,
			), nil
		}
	}

	// We need to read the disk again because it could've been updated while we were waiting
	// for the pre-confirmed data.
	return h.finalisedTransactionStatus(hash)
}

// finalisedTransactionStatus resolves a transaction's status from the committed
// store. Returns rpccore.ErrTxnHashNotFound if the transaction is not in a
// finalised block.
func (h *Handler) finalisedTransactionStatus(
	hash *felt.TransactionHash,
) (TransactionStatus, *jsonrpc.Error) {
	blockNumber, index, err := h.bcReader.BlockNumberAndIndexByTxHash(
		hash,
	)
	if err != nil {
		if !errors.Is(err, db.ErrKeyNotFound) {
			return TransactionStatus{}, rpccore.ErrInternal.CloneWithData(err)
		}
		return TransactionStatus{}, rpccore.ErrTxnHashNotFound
	}

	executionStatus, err := h.bcReader.TransactionExecutionStatusByBlockNumberAndIndex(
		blockNumber,
		index,
	)
	if err != nil {
		if !errors.Is(err, db.ErrKeyNotFound) {
			return TransactionStatus{}, rpccore.ErrInternal.CloneWithData(err)
		}
		return TransactionStatus{}, rpccore.ErrTxnHashNotFound
	}

	l1H, jsonErr := h.l1Head()
	if jsonErr != nil {
		return TransactionStatus{}, jsonErr
	}

	finality := TxnStatusAcceptedOnL2
	if isL1Verified(blockNumber, l1H) {
		finality = TxnStatusAcceptedOnL1
	}

	return newTransactionStatus(
		finality, executionStatus.Reverted, executionStatus.RevertReason,
	), nil
}

// newTransactionStatus builds a TransactionStatus from a finality status and the
// receipt's execution outcome.
func newTransactionStatus(
	finality TxnStatus,
	reverted bool,
	revertReason string,
) TransactionStatus {
	execution := TxnSuccess
	if reverted {
		execution = TxnFailure
	}
	return TransactionStatus{
		Finality:      finality,
		Execution:     execution,
		FailureReason: revertReason,
	}
}

/****************************************************
		Transaction Handlers
*****************************************************/

// TransactionByHash returns the details of a transaction identified by the given hash.
//
// It follows the specification defined here:
// https://github.com/starkware-libs/starknet-specs/blob/0bf403bfafbfbe0eaa52103a9c7df545bec8f73b/api/starknet_api_openrpc.json#L315
func (h *Handler) TransactionByHash(
	hash *felt.TransactionHash,
	responseFlags ResponseFlags,
) (Transaction, *jsonrpc.Error) {
	// The stored pre_confirmed chain answers without waiting for a poll.
	if chain, err := h.syncReader.ReadPreConfirmedChain(); err == nil {
		if preConfirmedTxn, err := chain.TransactionByHash(hash); err == nil {
			return AdaptTransaction(preConfirmedTxn, responseFlags.IncludeProofFacts), nil
		}
	}

	txn, rpcErr := h.finalisedTransactionByHash(hash)
	if rpcErr == nil {
		return AdaptTransaction(txn, responseFlags.IncludeProofFacts), nil
	}
	if rpcErr != rpccore.ErrTxnHashNotFound {
		return Transaction{}, rpcErr
	}

	// Not in a finalised block either, so request a fresher pre_confirmed chain.
	if chain, err := h.syncReader.RequestPreConfirmedChain(); err == nil {
		if preConfirmedTxn, err := chain.TransactionByHash(hash); err == nil {
			return AdaptTransaction(preConfirmedTxn, responseFlags.IncludeProofFacts), nil
		}
	}

	// We need to read the disk again because it could've been updated while we were waiting
	// for the pre-confirmed data.
	txn, rpcErr = h.finalisedTransactionByHash(hash)
	if rpcErr != nil {
		return Transaction{}, rpcErr
	}
	return AdaptTransaction(txn, responseFlags.IncludeProofFacts), nil
}

// finalisedTransactionByHash looks a transaction up in the finalised blocks.
// Returns rpccore.ErrTxnHashNotFound if it is not there.
func (h *Handler) finalisedTransactionByHash(
	hash *felt.TransactionHash,
) (core.Transaction, *jsonrpc.Error) {
	txn, err := h.bcReader.TransactionByHash(hash)
	if err != nil {
		if !errors.Is(err, db.ErrKeyNotFound) {
			return nil, rpccore.ErrInternal.CloneWithData(err)
		}
		return nil, rpccore.ErrTxnHashNotFound
	}
	return txn, nil
}

// TransactionByBlockIDAndIndex returns the details of a transaction identified by the given
// BlockID and index.
//
// It follows the specification defined here:
// https://github.com/starkware-libs/starknet-specs/blob/0bf403bfafbfbe0eaa52103a9c7df545bec8f73b/api/starknet_api_openrpc.json#L342 //nolint:lll
//

func (h *Handler) TransactionByBlockIDAndIndex(
	blockID *BlockID, txIndex int, responseFlags ResponseFlags,
) (Transaction, *jsonrpc.Error) {
	includeProofFacts := responseFlags.IncludeProofFacts

	if txIndex < 0 {
		return Transaction{}, rpccore.ErrInvalidTxIndex
	}

	var blockNumber uint64
	var err error
	switch {
	case blockID.IsPreConfirmed():
		chain, err := h.syncReader.RequestPreConfirmedChain()
		if err != nil {
			return Transaction{}, rpccore.ErrBlockNotFound
		}

		tipBlock := chain.Head().Block
		if uint64(txIndex) >= tipBlock.TransactionCount {
			return Transaction{}, rpccore.ErrInvalidTxIndex
		}

		return AdaptTransaction(tipBlock.Transactions[txIndex], includeProofFacts), nil
	case blockID.IsLatest():
		blockNumber, err = h.bcReader.Height()
	case blockID.IsHash():
		blockNumber, err = h.bcReader.BlockNumberByHash(blockID.Hash())
	case blockID.IsNumber():
		blockNumber = blockID.Number()
	case blockID.IsL1Accepted():
		blockNumber, err = h.l1AcceptedBlockNumber()
		if err != nil {
			break
		}
	default:
		panic("unknown block type id")
	}

	if err != nil {
		return Transaction{}, rpccore.ErrBlockNotFound
	}

	txn, err := h.bcReader.TransactionByBlockNumberAndIndex(blockNumber, uint64(txIndex))
	if err != nil {
		// Pruning removes block commitments even when it retains the header.
		// Check commitments only on a numbered transaction lookup miss.
		if blockID.IsNumber() && errors.Is(err, db.ErrKeyNotFound) {
			_, blockErr := h.bcReader.BlockCommitmentsByNumber(blockNumber)
			if errors.Is(blockErr, db.ErrKeyNotFound) {
				return Transaction{}, rpccore.ErrBlockNotFound
			}
			if blockErr != nil {
				return Transaction{}, rpccore.ErrInternal.CloneWithData(blockErr.Error())
			}
		}
		return Transaction{}, rpccore.ErrInvalidTxIndex
	}

	return AdaptTransaction(txn, includeProofFacts), nil
}

// TransactionReceiptByHash returns the receipt of a transaction identified by the given hash.
//
// It follows the specification defined here:
// https://github.com/starkware-libs/starknet-specs/blob/master/api/starknet_api_openrpc.json#L222
func (h *Handler) TransactionReceiptByHash(
	hash *felt.TransactionHash,
) (TransactionReceiptWithBlockInfo, *jsonrpc.Error) {
	// The stored pre_confirmed chain answers without waiting for a poll.
	if chain, err := h.syncReader.ReadPreConfirmedChain(); err == nil {
		if adaptedReceipt, found := preConfirmedTransactionReceipt(&chain, hash); found {
			return adaptedReceipt, nil
		}
	}

	adaptedReceipt, rpcErr := h.getFinalisedTransactionReceipt(hash)
	if rpcErr != rpccore.ErrTxnHashNotFound {
		return adaptedReceipt, rpcErr
	}

	// Not in a finalised block either, so request a fresher pre_confirmed chain.
	if chain, err := h.syncReader.RequestPreConfirmedChain(); err == nil {
		if adaptedReceipt, found := preConfirmedTransactionReceipt(&chain, hash); found {
			return adaptedReceipt, nil
		}
	}

	// We need to read the disk again because it could've been updated while we were waiting
	// for the pre-confirmed data.
	return h.getFinalisedTransactionReceipt(hash)
}

// getFinalisedTransactionReceipt searches for a transaction receipt in the finalised blocks.
// Returns rpccore.ErrTxnHashNotFound if the transaction is not in a finalised block.
func (h *Handler) getFinalisedTransactionReceipt(
	hash *felt.TransactionHash,
) (TransactionReceiptWithBlockInfo, *jsonrpc.Error) {
	blockNumber, idx, err := h.bcReader.BlockNumberAndIndexByTxHash(hash)
	if err != nil {
		if !errors.Is(err, db.ErrKeyNotFound) {
			return TransactionReceiptWithBlockInfo{}, rpccore.ErrInternal.CloneWithData(err)
		}
		return TransactionReceiptWithBlockInfo{}, rpccore.ErrTxnHashNotFound
	}

	txn, receipt, blockHash, err := h.bcReader.TransactionAndReceiptByBlockNumberAndIndex(
		blockNumber, idx,
	)
	if err != nil {
		if !errors.Is(err, db.ErrKeyNotFound) {
			return TransactionReceiptWithBlockInfo{}, rpccore.ErrInternal.CloneWithData(err)
		}
		return TransactionReceiptWithBlockInfo{}, rpccore.ErrTxnHashNotFound
	}

	l1H, jsonErr := h.l1Head()
	if jsonErr != nil {
		return TransactionReceiptWithBlockInfo{}, jsonErr
	}

	status := TxnAcceptedOnL2
	if isL1Verified(blockNumber, l1H) {
		status = TxnAcceptedOnL1
	}

	return AdaptReceiptWithBlockInfo(
		&receipt,
		txn,
		status,
		blockHash,
		blockNumber,
	), nil
}

// preConfirmedTransactionReceipt searches for a transaction receipt in the pre_confirmed chain.
// Reports whether the chain holds the transaction.
func preConfirmedTransactionReceipt(
	chain *preconfirmed.ChainReader,
	hash *felt.TransactionHash,
) (TransactionReceiptWithBlockInfo, bool) {
	receipt, blockNumber, err := chain.ReceiptByHash(hash)
	if err != nil {
		return TransactionReceiptWithBlockInfo{}, false
	}

	txn, err := chain.TransactionByHash(hash)
	if err != nil {
		return TransactionReceiptWithBlockInfo{}, false
	}

	return AdaptReceiptWithBlockInfo(
		receipt,
		txn,
		TxnPreConfirmed,
		nil,
		blockNumber,
	), true
}
