package rpcv9

import (
	"context"
	"encoding/hex"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"github.com/NethermindEth/juno/adapters/sn2core"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/clients/gateway"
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

type TransactionType uint8

const (
	Invalid TransactionType = iota
	TxnDeclare
	TxnDeploy
	TxnDeployAccount
	TxnInvoke
	TxnL1Handler
)

func (t TransactionType) String() string {
	switch t {
	case TxnDeclare:
		return "DECLARE"
	case TxnDeploy:
		return "DEPLOY"
	case TxnDeployAccount:
		return "DEPLOY_ACCOUNT"
	case TxnInvoke:
		return "INVOKE"
	case TxnL1Handler:
		return "L1_HANDLER"
	default:
		return "<unknown>"
	}
}

func (t TransactionType) MarshalText() ([]byte, error) {
	return []byte(t.String()), nil
}

func (t *TransactionType) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case `"DECLARE"`:
		*t = TxnDeclare
	case `"DEPLOY"`:
		*t = TxnDeploy
	case `"DEPLOY_ACCOUNT"`:
		*t = TxnDeployAccount
	case `"INVOKE"`, `"INVOKE_FUNCTION"`:
		*t = TxnInvoke
	case `"L1_HANDLER"`:
		*t = TxnL1Handler
	default:
		return errors.New("unknown TransactionType")
	}
	return nil
}

type TxnStatus uint8

const (
	TxnStatusReceived TxnStatus = iota + 1
	TxnStatusCandidate
	TxnStatusPreConfirmed
	TxnStatusAcceptedOnL2
	TxnStatusAcceptedOnL1
)

func (s TxnStatus) MarshalText() ([]byte, error) {
	switch s {
	case TxnStatusReceived:
		return []byte("RECEIVED"), nil
	case TxnStatusAcceptedOnL1:
		return []byte("ACCEPTED_ON_L1"), nil
	case TxnStatusAcceptedOnL2:
		return []byte("ACCEPTED_ON_L2"), nil
	case TxnStatusCandidate:
		return []byte("CANDIDATE"), nil
	case TxnStatusPreConfirmed:
		return []byte("PRE_CONFIRMED"), nil
	default:
		return nil, fmt.Errorf("unknown TxnStatus %v", s)
	}
}

type TxnExecutionStatus uint8

const (
	UnknownExecution TxnExecutionStatus = iota
	TxnSuccess
	TxnFailure
)

func (es TxnExecutionStatus) MarshalText() ([]byte, error) {
	switch es {
	case TxnSuccess:
		return []byte("SUCCEEDED"), nil
	case TxnFailure:
		return []byte("REVERTED"), nil
	default:
		return nil, fmt.Errorf("unknown ExecutionStatus %v", es)
	}
}

func (es *TxnExecutionStatus) UnmarshalText(text []byte) error {
	switch string(text) {
	case "SUCCEEDED":
		*es = TxnSuccess
	case "REVERTED":
		*es = TxnFailure
	default:
		return fmt.Errorf("unknown ExecutionStatus %s", string(text))
	}
	return nil
}

// https://github.com/starkware-libs/starknet-specs/blob/9377851884da5c81f757b6ae0ed47e84f9e7c058/api/starknet_api_openrpc.json#L3134
type TxnFinalityStatus uint8

const (
	// Starts from 3 for TxnFinalityStatuses to match same numbers on TxnStatus
	TxnPreConfirmed TxnFinalityStatus = iota + 3
	TxnAcceptedOnL2
	TxnAcceptedOnL1
)

func (fs TxnFinalityStatus) MarshalText() ([]byte, error) {
	switch fs {
	case TxnPreConfirmed:
		return []byte("PRE_CONFIRMED"), nil
	case TxnAcceptedOnL1:
		return []byte("ACCEPTED_ON_L1"), nil
	case TxnAcceptedOnL2:
		return []byte("ACCEPTED_ON_L2"), nil
	default:
		return nil, fmt.Errorf("unknown FinalityStatus %v", fs)
	}
}

func (fs *TxnFinalityStatus) UnmarshalText(text []byte) error {
	switch string(text) {
	case "PRE_CONFIRMED":
		*fs = TxnPreConfirmed
	case "ACCEPTED_ON_L1":
		*fs = TxnAcceptedOnL1
	case "ACCEPTED_ON_L2":
		*fs = TxnAcceptedOnL2
	default:
		return fmt.Errorf("unknown FinalityStatus %s", string(text))
	}
	return nil
}

type DataAvailabilityMode uint32

const (
	DAModeL1 DataAvailabilityMode = iota
	DAModeL2
)

func (m DataAvailabilityMode) MarshalText() ([]byte, error) {
	switch m {
	case DAModeL1:
		return []byte("L1"), nil
	case DAModeL2:
		return []byte("L2"), nil
	default:
		return nil, fmt.Errorf("unknown DataAvailabilityMode %v", m)
	}
}

func (m *DataAvailabilityMode) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case `"L1"`:
		*m = DAModeL1
	case `"L2"`:
		*m = DAModeL2
	default:
		return fmt.Errorf("unknown DataAvailabilityMode: %q", string(data))
	}
	return nil
}

type Resource uint32

const (
	ResourceL1Gas Resource = iota + 1
	ResourceL2Gas
	ResourceL1DataGas
)

func (r Resource) MarshalText() ([]byte, error) {
	switch r {
	case ResourceL1Gas:
		return []byte("l1_gas"), nil
	case ResourceL2Gas:
		return []byte("l2_gas"), nil
	case ResourceL1DataGas:
		return []byte("l1_data_gas"), nil
	default:
		return nil, fmt.Errorf("unknown Resource %v", r)
	}
}

func (r *Resource) UnmarshalJSON(data []byte) error {
	str := string(data)
	switch strings.ToLower(strings.Trim(str, `"`)) {
	case "l1_gas":
		*r = ResourceL1Gas
	case "l2_gas":
		*r = ResourceL2Gas
	case "l1_data_gas":
		*r = ResourceL1DataGas
	default:
		return fmt.Errorf("unknown Resource: %q", str)
	}
	return nil
}

func (r *Resource) UnmarshalText(data []byte) error {
	return r.UnmarshalJSON(data)
}

type ResourceBounds struct {
	MaxAmount       *felt.Felt `json:"max_amount"`
	MaxPricePerUnit *felt.Felt `json:"max_price_per_unit"`
}

// TODO: using Value fields here is a good idea, however
// we are currently keeping the field's type Reference since the current
// validation tags we are using does not work well with Value field.
// We should revisit this when we start implementing custom validations.
type ResourceBoundsMap struct {
	L1Gas     *ResourceBounds `json:"l1_gas" validate:"required"`
	L2Gas     *ResourceBounds `json:"l2_gas" validate:"required"`
	L1DataGas *ResourceBounds `json:"l1_data_gas" validate:"required"`
}

// MarshalJSONTo writes the bounds with zero L1 data gas when a pre-0.13.4 transaction has none.
func (r ResourceBoundsMap) MarshalJSONTo(enc *jsontext.Encoder) error {
	type alias ResourceBoundsMap
	bounds := alias(r)
	if bounds.L1DataGas == nil {
		bounds.L1DataGas = &ResourceBounds{
			MaxAmount:       new(felt.Zero[felt.Felt]()),
			MaxPricePerUnit: new(felt.Zero[felt.Felt]()),
		}
	}
	return json.MarshalEncode(enc, &bounds)
}

// https://github.com/starkware-libs/starknet-specs/blob/a789ccc3432c57777beceaa53a34a7ae2f25fda0/api/starknet_api_openrpc.json#L1252
//
//nolint:lll
type Transaction struct {
	Hash                  *felt.TransactionHash    `json:"transaction_hash,omitempty"`
	Type                  TransactionType          `json:"type" validate:"required"`
	Version               *felt.TransactionVersion `json:"version,omitempty" validate:"required,version_0x3"`
	Nonce                 *felt.Felt               `json:"nonce,omitempty" validate:"required"`
	MaxFee                *felt.Felt               `json:"max_fee,omitempty"`
	ContractAddress       *felt.Address            `json:"contract_address,omitempty"`
	ContractAddressSalt   *felt.Felt               `json:"contract_address_salt,omitempty" validate:"required_if=Type DEPLOY,required_if=Type DEPLOY_ACCOUNT"`
	ClassHash             *felt.ClassHash          `json:"class_hash,omitempty" validate:"required_if=Type DEPLOY,required_if=Type DEPLOY_ACCOUNT"`
	ConstructorCallData   *felt.Slice[felt.Felt]   `json:"constructor_calldata,omitempty" validate:"required_if=Type DEPLOY,required_if=Type DEPLOY_ACCOUNT"`
	SenderAddress         *felt.Address            `json:"sender_address,omitempty" validate:"required_if=Type DECLARE,required_if=Type INVOKE"`
	Signature             *felt.Slice[felt.Felt]   `json:"signature,omitempty" validate:"required"`
	CallData              *felt.Slice[felt.Felt]   `json:"calldata,omitempty" validate:"required_if=Type INVOKE"`
	EntryPointSelector    *felt.Felt               `json:"entry_point_selector,omitempty"`
	CompiledClassHash     *felt.CasmClassHash      `json:"compiled_class_hash,omitempty"`
	ResourceBounds        *ResourceBoundsMap       `json:"resource_bounds,omitempty" validate:"resource_bounds_required"`
	Tip                   *felt.Felt               `json:"tip,omitempty" validate:"required"`
	PaymasterData         *felt.Slice[felt.Felt]   `json:"paymaster_data,omitempty" validate:"required"`
	AccountDeploymentData *felt.Slice[felt.Felt]   `json:"account_deployment_data,omitempty" validate:"required_if=Type INVOKE,required_if=Type DECLARE"`
	NonceDAMode           *DataAvailabilityMode    `json:"nonce_data_availability_mode,omitempty" validate:"required"`
	FeeDAMode             *DataAvailabilityMode    `json:"fee_data_availability_mode,omitempty" validate:"required"`
}

type TransactionStatus struct {
	Finality      TxnStatus          `json:"finality_status"`
	Execution     TxnExecutionStatus `json:"execution_status,omitempty"`
	FailureReason string             `json:"failure_reason,omitempty"`
}

type MsgToL1 struct {
	From    *felt.Address         `json:"from_address,omitempty"`
	To      felt.Felt             `json:"to_address"`
	Payload felt.Slice[felt.Felt] `json:"payload"`
}

type ComputationResources struct {
	Steps        uint64 `json:"steps"`
	MemoryHoles  uint64 `json:"memory_holes,omitempty"`
	Pedersen     uint64 `json:"pedersen_builtin_applications,omitempty"`
	RangeCheck   uint64 `json:"range_check_builtin_applications,omitempty"`
	Bitwise      uint64 `json:"bitwise_builtin_applications,omitempty"`
	Ecdsa        uint64 `json:"ecdsa_builtin_applications,omitempty"`
	EcOp         uint64 `json:"ec_op_builtin_applications,omitempty"`
	Keccak       uint64 `json:"keccak_builtin_applications,omitempty"`
	Poseidon     uint64 `json:"poseidon_builtin_applications,omitempty"`
	SegmentArena uint64 `json:"segment_arena_builtin,omitempty"`
}

type ExecutionResources struct {
	InnerExecutionResources
	L1DataGas uint64 `json:"l1_data_gas"`
}

type InnerExecutionResources struct {
	L1Gas uint64 `json:"l1_gas"`
	L2Gas uint64 `json:"l2_gas"`
}

// https://github.com/starkware-libs/starknet-specs/blob/master/api/starknet_api_openrpc.json#L1871
type TransactionReceipt struct {
	Type               TransactionType       `json:"type"`
	Hash               *felt.TransactionHash `json:"transaction_hash"`
	ActualFee          FeePayment            `json:"actual_fee"`
	ExecutionStatus    TxnExecutionStatus    `json:"execution_status"`
	FinalityStatus     TxnFinalityStatus     `json:"finality_status"`
	MessagesSent       []MsgToL1             `json:"messages_sent"`
	Events             []*Event              `json:"events"`
	ContractAddress    *felt.Address         `json:"contract_address,omitempty"`
	RevertReason       string                `json:"revert_reason,omitempty"`
	ExecutionResources ExecutionResources    `json:"execution_resources"`
	MessageHash        string                `json:"message_hash,omitempty"`
}

// TransactionReceiptWithBlockInfo is TXN_RECEIPT_WITH_BLOCK_INFO.
//
// BlockHash is a pointer because this type is shared with pre_confirmed transaction receipts,
// which have no block hash yet.
type TransactionReceiptWithBlockInfo struct {
	TransactionReceipt
	BlockHash   *felt.Felt `json:"block_hash,omitempty"`
	BlockNumber uint64     `json:"block_number"`
}

type FeePayment struct {
	Amount *felt.Felt `json:"amount"`
	Unit   FeeUnit    `json:"unit"`
}

type AddTxResponse struct {
	TransactionHash *felt.TransactionHash `json:"transaction_hash"`
	ContractAddress *felt.Address         `json:"contract_address,omitempty"`
	ClassHash       *felt.ClassHash       `json:"class_hash,omitempty"`
}

// https://github.com/starkware-libs/starknet-specs/blob/a789ccc3432c57777beceaa53a34a7ae2f25fda0/api/starknet_api_openrpc.json#L1273-L1287
type BroadcastedTransaction struct {
	Transaction
	ContractClass jsonv1.RawMessage `json:"contract_class,omitempty" validate:"required_if=Transaction.Type DECLARE"` //nolint:lll // struct tag cannot wrap
}

func AdaptBroadcastedTransaction(
	ctx context.Context,
	compiler compiler.Compiler,
	broadcastedTxn *BroadcastedTransaction,
	network *networks.Network,
) (core.Transaction, core.ClassDefinition, error) {
	feederTxn := AdaptRPCTxToFeederTx(&broadcastedTxn.Transaction)

	txn, err := sn2core.AdaptTransaction(&feederTxn)
	if err != nil {
		return nil, nil, err
	}

	var declaredClass core.ClassDefinition
	if len(broadcastedTxn.ContractClass) != 0 {
		declaredClass, err = AdaptDeclaredClass(
			ctx, compiler, broadcastedTxn.ContractClass,
		)
		if err != nil {
			return nil, nil, err
		}
	} else if broadcastedTxn.Type == TxnDeclare {
		return nil, nil, errors.New("declare without a class definition")
	}

	if t, ok := txn.(*core.DeclareTransaction); ok {
		classHash, err := declaredClass.Hash()
		if err != nil {
			return nil, nil, err
		}
		t.ClassHash = &classHash
	}

	txnHash, err := core.TransactionHash(txn, network)
	if err != nil {
		return nil, nil, err
	}

	switch t := txn.(type) {
	case *core.DeclareTransaction:
		t.TransactionHash = &txnHash
	case *core.InvokeTransaction:
		t.TransactionHash = &txnHash
	case *core.DeployAccountTransaction:
		t.TransactionHash = &txnHash
	case *core.L1HandlerTransaction:
		t.TransactionHash = &txnHash
	default:
		return nil, nil, errors.New("unsupported transaction")
	}

	if txn.Hash() == nil {
		return nil, nil, errors.New("deprecated transaction type")
	}
	return txn, declaredClass, nil
}

func adaptResourceBounds(rb map[core.Resource]core.ResourceBounds) ResourceBoundsMap {
	// Check if L1DataGas exists in the map
	var l1DataGasResourceBounds *ResourceBounds
	if _, ok := rb[core.ResourceL1DataGas]; ok {
		l1DataGasResourceBounds = &ResourceBounds{
			MaxAmount:       felt.NewFromUint64[felt.Felt](rb[core.ResourceL1DataGas].MaxAmount),
			MaxPricePerUnit: rb[core.ResourceL1DataGas].MaxPricePerUnit,
		}
	} else {
		l1DataGasResourceBounds = &ResourceBounds{
			MaxAmount:       new(felt.Zero[felt.Felt]()),
			MaxPricePerUnit: new(felt.Zero[felt.Felt]()),
		}
	}

	// As L1Gas & L2Gas will always be present, we can directly assign them
	rpcResourceBounds := ResourceBoundsMap{
		L1Gas: &ResourceBounds{
			MaxAmount:       felt.NewFromUint64[felt.Felt](rb[core.ResourceL1Gas].MaxAmount),
			MaxPricePerUnit: rb[core.ResourceL1Gas].MaxPricePerUnit,
		},
		L2Gas: &ResourceBounds{
			MaxAmount:       felt.NewFromUint64[felt.Felt](rb[core.ResourceL2Gas].MaxAmount),
			MaxPricePerUnit: rb[core.ResourceL2Gas].MaxPricePerUnit,
		},
		L1DataGas: l1DataGasResourceBounds,
	}
	return rpcResourceBounds
}

func AdaptToFeederResourceBounds(
	rb *ResourceBoundsMap,
) map[starknet.Resource]starknet.ResourceBounds {
	if rb == nil {
		return nil
	}
	feederResourceBounds := make(map[starknet.Resource]starknet.ResourceBounds)
	feederResourceBounds[starknet.ResourceL1Gas] = starknet.ResourceBounds{
		MaxAmount:       rb.L1Gas.MaxAmount,
		MaxPricePerUnit: rb.L1Gas.MaxPricePerUnit,
	}
	feederResourceBounds[starknet.ResourceL2Gas] = starknet.ResourceBounds{
		MaxAmount:       rb.L2Gas.MaxAmount,
		MaxPricePerUnit: rb.L2Gas.MaxPricePerUnit,
	}
	feederResourceBounds[starknet.ResourceL1DataGas] = starknet.ResourceBounds{
		MaxAmount:       rb.L1DataGas.MaxAmount,
		MaxPricePerUnit: rb.L1DataGas.MaxPricePerUnit,
	}

	return feederResourceBounds
}

func AdaptToFeederDAMode(mode *DataAvailabilityMode) starknet.DataAvailabilityMode {
	if mode == nil {
		return 0
	}
	return starknet.DataAvailabilityMode(*mode)
}

func AdaptRPCTxToFeederTx(rpcTx *Transaction) starknet.Transaction {
	resourceBounds := AdaptToFeederResourceBounds(rpcTx.ResourceBounds)
	var resourceBoundsPtr *map[starknet.Resource]starknet.ResourceBounds
	if resourceBounds != nil {
		resourceBoundsPtr = &resourceBounds
	}

	var nonceDAModePtr *starknet.DataAvailabilityMode
	if rpcTx.NonceDAMode != nil {
		nonceDAMode := AdaptToFeederDAMode(rpcTx.NonceDAMode)
		nonceDAModePtr = &nonceDAMode
	}

	var feeDAModePtr *starknet.DataAvailabilityMode
	if rpcTx.FeeDAMode != nil {
		feeDAMode := AdaptToFeederDAMode(rpcTx.FeeDAMode)
		feeDAModePtr = &feeDAMode
	}

	return starknet.Transaction{
		Hash:                  rpcTx.Hash,
		Version:               rpcTx.Version,
		ContractAddress:       rpcTx.ContractAddress,
		ContractAddressSalt:   rpcTx.ContractAddressSalt,
		ClassHash:             rpcTx.ClassHash,
		ConstructorCallData:   (*[]felt.Felt)(rpcTx.ConstructorCallData),
		Type:                  starknet.TransactionType(rpcTx.Type),
		SenderAddress:         rpcTx.SenderAddress,
		MaxFee:                rpcTx.MaxFee,
		Signature:             (*[]felt.Felt)(rpcTx.Signature),
		CallData:              (*[]felt.Felt)(rpcTx.CallData),
		EntryPointSelector:    rpcTx.EntryPointSelector,
		Nonce:                 rpcTx.Nonce,
		CompiledClassHash:     rpcTx.CompiledClassHash,
		ResourceBounds:        resourceBoundsPtr,
		Tip:                   rpcTx.Tip,
		NonceDAMode:           nonceDAModePtr,
		FeeDAMode:             feeDAModePtr,
		AccountDeploymentData: (*[]felt.Felt)(rpcTx.AccountDeploymentData),
		PaymasterData:         (*[]felt.Felt)(rpcTx.PaymasterData),
	}
}

/****************************************************
		Transaction Handlers
*****************************************************/

// TransactionByHash returns the details of a transaction identified by the given hash.
//
// It follows the specification defined here:
// https://github.com/starkware-libs/starknet-specs/blob/0bf403bfafbfbe0eaa52103a9c7df545bec8f73b/api/starknet_api_openrpc.json#L315
func (h *Handler) TransactionByHash(hash *felt.TransactionHash) (Transaction, *jsonrpc.Error) {
	// The stored pre_confirmed chain answers without waiting for a poll.
	if chain, err := h.syncReader.ReadPreConfirmedChain(); err == nil {
		if preConfirmedTxn, err := chain.TransactionByHash(hash); err == nil {
			return AdaptTransaction(preConfirmedTxn), nil
		}
	}

	txn, rpcErr := h.finalisedTransactionByHash(hash)
	if rpcErr == nil {
		return AdaptTransaction(txn), nil
	}
	if rpcErr != rpccore.ErrTxnHashNotFound {
		return Transaction{}, rpcErr
	}

	// Not in a finalised block either, so request a fresher pre_confirmed chain.
	if chain, err := h.syncReader.RequestPreConfirmedChain(); err == nil {
		if preConfirmedTxn, err := chain.TransactionByHash(hash); err == nil {
			return AdaptTransaction(preConfirmedTxn), nil
		}
	}

	// We need to read the disk again because it could've been updated while we were waiting
	// for the pre-confirmed data.
	txn, rpcErr = h.finalisedTransactionByHash(hash)
	if rpcErr != nil {
		return Transaction{}, rpcErr
	}
	return AdaptTransaction(txn), nil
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
// https://github.com/starkware-libs/starknet-specs/blob/0bf403bfafbfbe0eaa52103a9c7df545bec8f73b/api/starknet_api_openrpc.json#L342
func (h *Handler) TransactionByBlockIDAndIndex(
	blockID *BlockID, txIndex int,
) (Transaction, *jsonrpc.Error) {
	if txIndex < 0 {
		return Transaction{}, rpccore.ErrInvalidTxIndex
	}

	var blockNumber uint64
	var err error
	switch blockID.Type() {
	case preConfirmed:
		chain, err := h.syncReader.RequestPreConfirmedChain()
		if err != nil {
			return Transaction{}, rpccore.ErrBlockNotFound
		}

		tipBlock := chain.Head().Block
		if uint64(txIndex) >= tipBlock.TransactionCount {
			return Transaction{}, rpccore.ErrInvalidTxIndex
		}

		return AdaptTransaction(tipBlock.Transactions[txIndex]), nil
	case latest:
		blockNumber, err = h.bcReader.Height()
	case hash:
		blockNumber, err = h.bcReader.BlockNumberByHash(blockID.Hash())
	case number:
		blockNumber = blockID.Number()
	case l1Accepted:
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
		if blockID.Type() == number && errors.Is(err, db.ErrKeyNotFound) {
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

	return AdaptTransaction(txn), nil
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

// AddTransaction relays a transaction to the gateway, or to the sequencer if enabled
func (h *Handler) AddTransaction(ctx context.Context, tx *BroadcastedTransaction) (AddTxResponse, *jsonrpc.Error) {
	var (
		res AddTxResponse
		err *jsonrpc.Error
	)
	if h.memPool != nil {
		res, err = h.addToMempool(ctx, tx)
	} else {
		res, err = h.pushToFeederGateway(ctx, tx)
	}

	if err != nil {
		return AddTxResponse{}, err
	}

	if h.submittedTransactionsCache != nil {
		h.submittedTransactionsCache.Add(res.TransactionHash)
	}

	if h.receivedTransactionFeed != nil {
		adaptedTxn, _, aErr := AdaptBroadcastedTransaction(ctx, h.compiler, tx, h.bcReader.Network())
		if aErr != nil {
			// Log error but don't fail the transaction submission
			h.logger.Warn("Failed to adapt transaction for received feed", zap.Error(aErr))
		} else {
			h.receivedTransactionFeed.Send(adaptedTxn)
		}
	}

	return res, nil
}

func (h *Handler) addToMempool(ctx context.Context, tx *BroadcastedTransaction) (AddTxResponse, *jsonrpc.Error) {
	userTxn, userClass, err := AdaptBroadcastedTransaction(
		ctx, h.compiler, tx, h.bcReader.Network(),
	)
	if err != nil {
		if errors.Is(err, throttler.ErrResourceBusy) {
			return AddTxResponse{}, rpccore.ErrInternal.CloneWithData(rpccore.ThrottledCompilerErr)
		}
		return AddTxResponse{}, rpccore.ErrInternal.CloneWithData(err.Error())
	}
	if err = h.memPool.Push(ctx, &mempool.BroadcastedTransaction{
		Transaction:   userTxn,
		DeclaredClass: userClass,
	}); err != nil {
		return AddTxResponse{}, rpccore.ErrInternal.CloneWithData(err.Error())
	}
	res := AddTxResponse{TransactionHash: userTxn.Hash()}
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
		classHash, err := userClass.Hash()
		if err != nil {
			return AddTxResponse{}, rpccore.ErrInternal.CloneWithData(err.Error())
		}
		res.ClassHash = &classHash
	}
	return res, nil
}

func (h *Handler) pushToFeederGateway(
	ctx context.Context,
	tx *BroadcastedTransaction,
) (AddTxResponse, *jsonrpc.Error) {
	tx = &BroadcastedTransaction{
		Transaction:   tx.Transaction,
		ContractClass: tx.ContractClass,
	}

	if tx.Type == TxnDeclare && tx.Version.Cmp(felt.NewFromUint64[felt.TransactionVersion](2)) != -1 {
		contractClass := make(map[string]any)
		if err := jsonv1.Unmarshal(tx.ContractClass, &contractClass); err != nil {
			return AddTxResponse{}, rpccore.ErrInternal.CloneWithData(fmt.Sprintf("unmarshal contract class: %v", err))
		}
		sierraProg, ok := contractClass["sierra_program"]
		if !ok {
			return AddTxResponse{}, jsonrpc.Err(jsonrpc.InvalidParams, "{'sierra_program': ['Missing data for required field.']}")
		}

		sierraProgBytes, errIn := jsonv1.Marshal(sierraProg)
		if errIn != nil {
			return AddTxResponse{}, jsonrpc.Err(jsonrpc.InternalError, errIn.Error())
		}

		gwSierraProg, errIn := compression.Gzip64Encode(sierraProgBytes)
		if errIn != nil {
			return AddTxResponse{}, jsonrpc.Err(jsonrpc.InternalError, errIn.Error())
		}

		contractClass["sierra_program"] = gwSierraProg
		newContractClass, err := jsonv1.Marshal(contractClass)
		if err != nil {
			return AddTxResponse{}, rpccore.ErrInternal.CloneWithData(fmt.Sprintf("marshal revised contract class: %v", err))
		}
		tx.ContractClass = newContractClass
	}

	payload := AdaptRPCTxToAddTxGatewayPayload(tx)
	txJSON, err := jsonv1.Marshal(&payload)
	if err != nil {
		return AddTxResponse{}, rpccore.ErrInternal.CloneWithData(fmt.Sprintf("marshal transaction: %v", err))
	}

	if h.gatewayClient == nil {
		return AddTxResponse{}, rpccore.ErrInternal.CloneWithData("no gateway client configured")
	}

	respJSON, err := h.gatewayClient.AddTransaction(ctx, txJSON)
	if err != nil {
		return AddTxResponse{}, MakeJSONErrorFromGatewayError(err)
	}

	var gatewayResponse struct {
		TransactionHash *felt.TransactionHash `json:"transaction_hash"`
		ContractAddress *felt.Address         `json:"address"`
		ClassHash       *felt.ClassHash       `json:"class_hash"`
	}
	if err = jsonv1.Unmarshal(respJSON, &gatewayResponse); err != nil {
		return AddTxResponse{}, jsonrpc.Err(jsonrpc.InternalError, fmt.Sprintf("unmarshal gateway response: %v", err))
	}

	return AddTxResponse{
		TransactionHash: gatewayResponse.TransactionHash,
		ContractAddress: gatewayResponse.ContractAddress,
		ClassHash:       gatewayResponse.ClassHash,
	}, nil
}

type AddTxGatewayPayload struct {
	starknet.Transaction
	ContractClass jsonv1.RawMessage `json:"contract_class,omitempty"`
}

func AdaptRPCTxToAddTxGatewayPayload(rpcTx *BroadcastedTransaction) AddTxGatewayPayload {
	return AddTxGatewayPayload{
		Transaction:   AdaptRPCTxToFeederTx(&rpcTx.Transaction),
		ContractClass: rpcTx.ContractClass,
	}
}

var ErrTransactionNotFound = errors.New("transaction not found")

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
	blockNumber, index, err := h.bcReader.BlockNumberAndIndexByTxHash(hash)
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

//nolint:gocyclo // maps gateway error codes to RPC errors
func MakeJSONErrorFromGatewayError(err error) *jsonrpc.Error {
	gatewayErr, ok := err.(*gateway.Error)
	if !ok {
		return jsonrpc.Err(jsonrpc.InternalError, err.Error())
	}

	switch gatewayErr.Code {
	case gateway.InvalidContractClass:
		return rpccore.ErrInvalidContractClass
	case gateway.UndeclaredClass:
		return rpccore.ErrClassHashNotFound
	case gateway.ClassAlreadyDeclared:
		return rpccore.ErrClassAlreadyDeclared
	case gateway.InsufficientResourcesForValidate:
		return rpccore.ErrInsufficientResourcesForValidate
	case gateway.InsufficientAccountBalance:
		return rpccore.ErrInsufficientAccountBalanceV0_8
	case gateway.ValidateFailure:
		if strings.Contains(gatewayErr.Message, rpccore.ErrInvalidTransactionNonce.Message) {
			return rpccore.ErrInvalidTransactionNonce.CloneWithData(gatewayErr.Message)
		} else {
			return rpccore.ErrValidationFailure.CloneWithData(gatewayErr.Message)
		}
	case gateway.ContractBytecodeSizeTooLarge, gateway.ContractClassObjectSizeTooLarge:
		return rpccore.ErrContractClassSizeTooLarge
	case gateway.DuplicatedTransaction:
		return rpccore.ErrDuplicateTx
	case gateway.InvalidTransactionNonce:
		return rpccore.ErrInvalidTransactionNonce.CloneWithData(gatewayErr.Message)
	case gateway.CompilationFailed:
		return rpccore.ErrCompilationFailed.CloneWithData(gatewayErr.Message)
	case gateway.InvalidCompiledClassHash:
		return rpccore.ErrCompiledClassHashMismatch
	case gateway.InvalidTransactionVersion:
		return rpccore.ErrUnsupportedTxVersion
	case gateway.InvalidContractClassVersion:
		return rpccore.ErrUnsupportedContractClassVersion
	case gateway.ReplacementTransactionUnderPriced:
		return rpccore.ErrReplacementTransactionUnderPriced
	case gateway.FeeBelowMinimum:
		return rpccore.ErrFeeBelowMinimum
	default:
		return rpccore.ErrUnexpectedError.CloneWithData(gatewayErr.Message)
	}
}

// AdaptTransaction adapts a core.Transaction to a local Transaction.
func AdaptTransaction(t core.Transaction) Transaction {
	var txn Transaction
	switch v := t.(type) {
	case *core.DeployTransaction:
		// https://github.com/starkware-libs/starknet-specs/blob/a789ccc3432c57777beceaa53a34a7ae2f25fda0/api/starknet_api_openrpc.json#L1521
		txn = Transaction{
			Type:                TxnDeploy,
			Hash:                v.Hash(),
			ClassHash:           v.ClassHash,
			Version:             v.Version,
			ContractAddressSalt: v.ContractAddressSalt,
			ConstructorCallData: &v.ConstructorCallData,
		}
	case *core.InvokeTransaction:
		txn = adaptInvokeTransaction(v)
	case *core.DeclareTransaction:
		txn = adaptDeclareTransaction(v)
	case *core.DeployAccountTransaction:
		txn = adaptDeployAccountTransaction(v)
	case *core.L1HandlerTransaction:
		nonce := v.Nonce
		if nonce == nil {
			nonce = new(felt.Zero[felt.Felt]())
		}
		txn = Transaction{
			Type:               TxnL1Handler,
			Hash:               v.Hash(),
			Version:            v.Version,
			Nonce:              nonce,
			ContractAddress:    v.ContractAddress,
			EntryPointSelector: v.EntryPointSelector,
			CallData:           &v.CallData,
		}
	default:
		panic("not a transaction")
	}

	if txn.Version.IsZero() && txn.Type != TxnL1Handler {
		txn.Nonce = nil
	}
	return txn
}

// todo(Kirill): try to replace core.Transaction with rpc.Transaction type
//
// AdaptReceiptWithBlockInfo returns JSON-RPC TXN_RECEIPT_WITH_BLOCK_INFO
func AdaptReceiptWithBlockInfo(
	receipt *core.TransactionReceipt,
	txn core.Transaction,
	finalityStatus TxnFinalityStatus,
	blockHash *felt.Felt,
	blockNumber uint64,
) TransactionReceiptWithBlockInfo {
	return TransactionReceiptWithBlockInfo{
		TransactionReceipt: AdaptReceipt(receipt, txn, finalityStatus),
		BlockHash:          blockHash,
		BlockNumber:        blockNumber,
	}
}

// AdaptReceipt adapts a receipt and transaction into JSON-RPC TXN_RECEIPT.
func AdaptReceipt(
	receipt *core.TransactionReceipt,
	txn core.Transaction,
	finalityStatus TxnFinalityStatus,
) TransactionReceipt {
	messages := make([]MsgToL1, len(receipt.L2ToL1Message))
	for idx, msg := range receipt.L2ToL1Message {
		messages[idx] = MsgToL1{
			To:      felt.FromBytes[felt.Felt](msg.To.Bytes()),
			Payload: msg.Payload,
			From:    msg.From,
		}
	}

	// Zero-copy: rpc.Event is field-identical to core.Event (guarded in events.go), so the decoded
	// []*core.Event is reinterpreted as []*Event without a per-element copy.
	events := *(*[]*Event)(unsafe.Pointer(&receipt.Events))
	if events == nil {
		events = []*Event{}
	}

	var messageHash string
	var contractAddress *felt.Address
	switch v := txn.(type) {
	case *core.DeployTransaction:
		contractAddress = v.ContractAddress
	case *core.DeployAccountTransaction:
		contractAddress = v.ContractAddress
	case *core.L1HandlerTransaction:
		messageHash = "0x" + hex.EncodeToString(v.MessageHash())
	}

	var es TxnExecutionStatus
	if receipt.Reverted {
		es = TxnFailure
	} else {
		es = TxnSuccess
	}

	return TransactionReceipt{
		FinalityStatus:  finalityStatus,
		ExecutionStatus: es,
		Type:            transactionTypeFrom(txn),
		Hash:            txn.Hash(),
		ActualFee: FeePayment{
			Amount: receipt.Fee,
			Unit:   feeUnitFromTransactionVersion(txn.TxVersion()),
		},
		MessagesSent:       messages,
		Events:             events,
		ContractAddress:    contractAddress,
		RevertReason:       receipt.RevertReason,
		ExecutionResources: adaptExecutionResources(receipt.ExecutionResources),
		MessageHash:        messageHash,
	}
}

func AdaptTransactionStatus(txStatus *starknet.TransactionStatus) (TransactionStatus, error) {
	var status TransactionStatus

	switch finalityStatus := txStatus.FinalityStatus; finalityStatus {
	case starknet.AcceptedOnL1:
		status.Finality = TxnStatusAcceptedOnL1
	case starknet.AcceptedOnL2:
		status.Finality = TxnStatusAcceptedOnL2
	case starknet.Received:
		status.Finality = TxnStatusReceived
	case starknet.PreConfirmed:
		status.Finality = TxnStatusPreConfirmed
	case starknet.Candidate:
		status.Finality = TxnStatusCandidate
		// Candidate transaction does not have execution_status yet
		return status, nil
	case starknet.NotReceived:
		return TransactionStatus{}, ErrTransactionNotFound
	default:
		return TransactionStatus{}, fmt.Errorf("unknown finality status: %v", finalityStatus)
	}

	switch txStatus.ExecutionStatus {
	case starknet.Succeeded:
		status.Execution = TxnSuccess
	case starknet.Reverted:
		status.Execution = TxnFailure
		status.FailureReason = txStatus.TxRevertReason
	case starknet.Rejected:
		// Upon querying historical transaction, gateway returns `RECEIVED` finality status,
		// along with `REJECTED` execution status. Rejected status is not supported by spec 0.9.0,
		// `REJECTED` status is mapped to `errTransactionNotFound`.
		return TransactionStatus{}, ErrTransactionNotFound
	default: // Omit the field on error. It's optional in the spec.
	}

	return status, nil
}

// https://github.com/starkware-libs/starknet-specs/blob/a789ccc3432c57777beceaa53a34a7ae2f25fda0/api/starknet_api_openrpc.json#L1605
func adaptInvokeTransaction(t *core.InvokeTransaction) Transaction {
	tx := Transaction{
		Type:               TxnInvoke,
		Hash:               t.Hash(),
		MaxFee:             t.MaxFee,
		Version:            t.Version,
		Signature:          &t.TransactionSignature,
		Nonce:              t.Nonce,
		CallData:           &t.CallData,
		ContractAddress:    t.ContractAddress,
		SenderAddress:      t.SenderAddress,
		EntryPointSelector: t.EntryPointSelector,
	}

	if tx.Version.Uint64() == 3 {
		tx.ResourceBounds = new(adaptResourceBounds(t.ResourceBounds))
		tx.Tip = felt.NewFromUint64[felt.Felt](t.Tip)
		tx.PaymasterData = &t.PaymasterData
		tx.AccountDeploymentData = &t.AccountDeploymentData
		tx.NonceDAMode = new(DataAvailabilityMode(t.NonceDAMode))
		tx.FeeDAMode = new(DataAvailabilityMode(t.FeeDAMode))
	}
	return tx
}

// https://github.com/starkware-libs/starknet-specs/blob/a789ccc3432c57777beceaa53a34a7ae2f25fda0/api/starknet_api_openrpc.json#L1340
func adaptDeclareTransaction(t *core.DeclareTransaction) Transaction {
	tx := Transaction{
		Hash:              t.Hash(),
		Type:              TxnDeclare,
		MaxFee:            t.MaxFee,
		Version:           t.Version,
		Signature:         &t.TransactionSignature,
		Nonce:             t.Nonce,
		ClassHash:         t.ClassHash,
		SenderAddress:     t.SenderAddress,
		CompiledClassHash: t.CompiledClassHash,
	}

	if tx.Version.Uint64() == 3 {
		tx.ResourceBounds = new(adaptResourceBounds(t.ResourceBounds))
		tx.Tip = felt.NewFromUint64[felt.Felt](t.Tip)
		tx.PaymasterData = &t.PaymasterData
		tx.AccountDeploymentData = &t.AccountDeploymentData
		tx.NonceDAMode = new(DataAvailabilityMode(t.NonceDAMode))
		tx.FeeDAMode = new(DataAvailabilityMode(t.FeeDAMode))
	}

	return tx
}

func adaptDeployAccountTransaction(t *core.DeployAccountTransaction) Transaction {
	tx := Transaction{
		Hash:                t.Hash(),
		MaxFee:              t.MaxFee,
		Version:             t.Version,
		Signature:           &t.TransactionSignature,
		Nonce:               t.Nonce,
		Type:                TxnDeployAccount,
		ContractAddressSalt: t.ContractAddressSalt,
		ConstructorCallData: &t.ConstructorCallData,
		ClassHash:           t.ClassHash,
	}

	if tx.Version.Uint64() == 3 {
		tx.ResourceBounds = new(adaptResourceBounds(t.ResourceBounds))
		tx.Tip = felt.NewFromUint64[felt.Felt](t.Tip)
		tx.PaymasterData = &t.PaymasterData
		tx.NonceDAMode = new(DataAvailabilityMode(t.NonceDAMode))
		tx.FeeDAMode = new(DataAvailabilityMode(t.FeeDAMode))
	}

	return tx
}
