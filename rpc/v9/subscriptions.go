package rpcv9

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"

	"github.com/NethermindEth/juno/broadcaster"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/rpc/rpccore"
	"github.com/NethermindEth/juno/sync"
	"go.uber.org/zap"
)

type SubscriptionParams[T any] struct {
	Result         T      `json:"result"`
	SubscriptionID string `json:"subscription_id"`
}

type SubscriptionResponse[T any] struct {
	Version string                `json:"jsonrpc"`
	Method  string                `json:"method"`
	Params  SubscriptionParams[T] `json:"params"`
}

// As per the spec, this is the same as BlockID, but without `pre_confirmed` and `l1_accepted`
type SubscriptionBlockID BlockID

func (b *SubscriptionBlockID) Type() blockIDType {
	return b.typeID
}

func (b *SubscriptionBlockID) IsLatest() bool {
	return b.typeID == latest
}

func (b *SubscriptionBlockID) IsHash() bool {
	return b.typeID == hash
}

func (b *SubscriptionBlockID) IsNumber() bool {
	return b.typeID == number
}

func (b *SubscriptionBlockID) Hash() *felt.Felt {
	return (*BlockID)(b).Hash()
}

func (b *SubscriptionBlockID) Number() uint64 {
	return (*BlockID)(b).Number()
}

func (b *SubscriptionBlockID) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	blockID := (*BlockID)(b)
	if err := blockID.UnmarshalJSONFrom(dec); err != nil {
		return err
	}

	if blockID.IsPreConfirmed() {
		return errors.New("subscription block id cannot be pre_confirmed")
	}

	if blockID.IsL1Accepted() {
		return errors.New("subscription block id cannot be l1_accepted")
	}

	return nil
}

type SubscriptionID string

func (h *Handler) unsubscribe(sub *subscription, id string) {
	sub.cancel()
	h.subscriptions.Delete(id)
}

type on[T any] func(ctx context.Context, id string, sub *subscription, event T) error

type subscriber struct {
	onStart               on[any]
	onReorg               on[*sync.ReorgBlockRange]
	onNewHead             on[*core.WithBloom[*core.Block]]
	onPreConfirmed        on[*core.WithBloom[*pending.PreConfirmed]]
	onL1Head              on[*core.L1Head]
	onReceivedTransaction on[core.Transaction]
	// filterSize is the memory the filter holds on top of rpccore.SubscriptionBaseSize
	filterSize int64
}

// openSubscription opens a per-client Subscription off a handler-owned Subscribable.
// Returns nil when the caller has no callback for the stream or the stream is unwired.
func openSubscription[T any](
	callback on[T], subscribable broadcaster.Subscribable[T],
) (broadcaster.Subscription[T], <-chan T) {
	if callback == nil || subscribable == nil {
		return nil, nil
	}
	sub := subscribable.Subscribe()
	return sub, sub.Recv()
}

func unsubscribeBroadcastSubscription[T any](sub broadcaster.Subscription[T]) {
	if sub != nil {
		sub.Unsubscribe()
	}
}

//nolint:gocyclo // select statement with multiple subscription cases
func (h *Handler) subscribe(
	wsConn jsonrpc.Conn,
	subscriber subscriber,
) (SubscriptionID, *jsonrpc.Error) {
	if !wsConn.TryAcquireSubscription() {
		return "", rpccore.ErrTooManySubscriptions
	}
	size := rpccore.SubscriptionBaseSize + subscriber.filterSize
	if h.subscriptionMemoryLimiter != nil && !h.subscriptionMemoryLimiter.TryAcquire(size) {
		wsConn.ReleaseSubscription()
		return "", rpccore.ErrSubscriptionMemoryExhausted
	}

	id := h.idgen()
	//nolint:gosec // G118: cancel called in unsubscribe()
	subscriptionCtx, subscriptionCtxCancel := context.WithCancel(wsConn.Context())
	sub := &subscription{
		cancel: subscriptionCtxCancel,
		conn:   wsConn,
	}
	h.subscriptions.Store(id, sub)

	h.initSubscribables()
	reorgSub, reorgRecv := openSubscription(subscriber.onReorg, h.reorgSubscribable)
	newHeadsSub, newHeadsRecv := openSubscription(subscriber.onNewHead, h.newHeadsSubscribable)
	preConfirmedSub, preConfirmedRecv := openSubscription(
		subscriber.onPreConfirmed, h.preConfirmedSubscribable,
	)
	l1HeadSub, l1HeadRecv := openSubscription(subscriber.onL1Head, h.l1HeadSubscribable)
	receivedTransactionSub, receivedTransactionRecv := openSubscription(
		subscriber.onReceivedTransaction, h.receivedTransactionSubscribable,
	)

	sub.wg.Go(func() {
		defer wsConn.ReleaseSubscription()
		if h.subscriptionMemoryLimiter != nil {
			defer h.subscriptionMemoryLimiter.Release(size)
		}
		defer func() {
			h.unsubscribe(sub, id)
			unsubscribeBroadcastSubscription(reorgSub)
			unsubscribeBroadcastSubscription(l1HeadSub)
			unsubscribeBroadcastSubscription(newHeadsSub)
			unsubscribeBroadcastSubscription(preConfirmedSub)
			unsubscribeBroadcastSubscription(receivedTransactionSub)
		}()

		if subscriber.onStart != nil {
			if err := subscriber.onStart(subscriptionCtx, id, sub, nil); err != nil {
				h.logger.Warn("Error starting subscription", zap.Error(err))
				return
			}
		}

		for {
			select {
			case <-subscriptionCtx.Done():
				return
			case reorg := <-reorgRecv:
				if err := subscriber.onReorg(subscriptionCtx, id, sub, reorg); err != nil {
					h.logger.Warn("Error on reorg", zap.String("id", id), zap.Error(err))
					return
				}
			case l1Head := <-l1HeadRecv:
				if err := subscriber.onL1Head(subscriptionCtx, id, sub, l1Head); err != nil {
					h.logger.Warn("Error on l1 head", zap.String("id", id), zap.Error(err))
					return
				}
			case head := <-newHeadsRecv:
				if err := subscriber.onNewHead(subscriptionCtx, id, sub, head); err != nil {
					h.logger.Warn("Error on new head", zap.String("id", id), zap.Error(err))
					return
				}
			case preConfirmed := <-preConfirmedRecv:
				if err := subscriber.onPreConfirmed(subscriptionCtx, id, sub, preConfirmed); err != nil {
					h.logger.Warn("Error on pre-confirmed data", zap.String("id", id), zap.Error(err))
					return
				}
			case transaction := <-receivedTransactionRecv:
				err := subscriber.onReceivedTransaction(subscriptionCtx, id, sub, transaction)
				if err != nil {
					h.logger.Warn("Error on received transaction",
						zap.String("id", id),
						zap.Error(err),
					)
					return
				}
			}
		}
	})

	return SubscriptionID(id), nil
}

// filterTxBySender checks if the transaction is included in the sender address list.
// If the sender address list is empty, it will return true by default.
// If the sender address list is not empty, it will check if the transaction is an Invoke or
// Declare transaction and if the sender address is in the list.
// For other transaction types, it will by default return false.
func filterTxBySender(txn core.Transaction, senderAddr []felt.Address) bool {
	if len(senderAddr) == 0 {
		return true
	}

	switch t := txn.(type) {
	case *core.InvokeTransaction:
		for _, addr := range senderAddr {
			if t.SenderAddress.Equal(&addr) {
				return true
			}
		}
	case *core.DeclareTransaction:
		for _, addr := range senderAddr {
			if t.SenderAddress.Equal(&addr) {
				return true
			}
		}
	}

	return false
}

// resolveBlockRange returns the start and latest block numbers based on the blockID.
func (h *Handler) resolveBlockRange(
	blockID *SubscriptionBlockID,
) (uint64, uint64, *jsonrpc.Error) {
	latestBlock, err := h.bcReader.Height()
	if err != nil {
		return 0, 0, rpccore.ErrInternal.CloneWithData(err.Error())
	}

	if blockID == nil || blockID.IsLatest() {
		return latestBlock, latestBlock, nil
	}

	var startBlock uint64
	if blockID.IsHash() {
		startBlock, err = h.bcReader.BlockNumberByHash(blockID.Hash())
		if err != nil {
			if errors.Is(err, db.ErrKeyNotFound) {
				return 0, 0, rpccore.ErrBlockNotFound
			}
			return 0, 0, rpccore.ErrInternal.CloneWithData(err.Error())
		}
	} else {
		startBlock = blockID.Number()
		if startBlock > latestBlock {
			return 0, 0, rpccore.ErrBlockNotFound
		}
	}

	tooManyBlocks := latestBlock >= rpccore.MaxBlocksBack &&
		startBlock <= latestBlock-rpccore.MaxBlocksBack
	if tooManyBlocks {
		return 0, 0, rpccore.ErrTooManyBlocksBack
	}

	return startBlock, latestBlock, nil
}

type ReorgEvent struct {
	StartBlockHash *felt.Felt `json:"starting_block_hash"`
	StartBlockNum  uint64     `json:"starting_block_number"`
	EndBlockHash   *felt.Felt `json:"ending_block_hash"`
	EndBlockNum    uint64     `json:"ending_block_number"`
}

func (h *Handler) Unsubscribe(ctx context.Context, id string) (bool, *jsonrpc.Error) {
	wsConn, ok := jsonrpc.ConnFromContext(ctx)
	if !ok {
		return false, jsonrpc.Err(jsonrpc.MethodNotFound, nil)
	}
	sub, ok := h.subscriptions.Load(id)
	if !ok {
		return false, rpccore.ErrInvalidSubscriptionID
	}

	subs := sub.(*subscription)
	if !subs.conn.Equal(wsConn) {
		return false, rpccore.ErrInvalidSubscriptionID
	}

	subs.cancel()
	subs.wg.Wait() // Let the subscription finish before responding.
	h.subscriptions.Delete(id)
	return true, nil
}

type TxnFinalityStatusWithoutL1 TxnFinalityStatus

func (s *TxnFinalityStatusWithoutL1) UnmarshalText(text []byte) error {
	var base TxnFinalityStatus
	if err := base.UnmarshalText(text); err != nil {
		return err
	}
	// Validate that only non-L1 statuses are allowed
	if base == TxnAcceptedOnL1 {
		return fmt.Errorf("invalid TxnStatus: %s;", text)
	}
	*s = TxnFinalityStatusWithoutL1(base)
	return nil
}

func (s TxnFinalityStatusWithoutL1) MarshalText() ([]byte, error) {
	switch s {
	case TxnFinalityStatusWithoutL1(TxnPreConfirmed):
		return []byte("PRE_CONFIRMED"), nil
	case TxnFinalityStatusWithoutL1(TxnAcceptedOnL2):
		return []byte("ACCEPTED_ON_L2"), nil
	default:
		return nil, fmt.Errorf("unknown TxnFinalityStatusWithoutL1 %v", s)
	}
}

type TxnStatusWithoutL1 TxnStatus

func (s *TxnStatusWithoutL1) UnmarshalText(text []byte) error {
	switch string(text) {
	case "RECEIVED":
		*s = TxnStatusWithoutL1(TxnStatusReceived)
		return nil
	case "CANDIDATE":
		*s = TxnStatusWithoutL1(TxnStatusCandidate)
		return nil
	case "PRE_CONFIRMED":
		*s = TxnStatusWithoutL1(TxnStatusPreConfirmed)
		return nil
	case "ACCEPTED_ON_L2":
		*s = TxnStatusWithoutL1(TxnStatusAcceptedOnL2)
		return nil
	default:
		return fmt.Errorf("invalid TxnStatus: %s;", text)
	}
}

func (s TxnStatusWithoutL1) MarshalText() ([]byte, error) {
	switch s {
	case TxnStatusWithoutL1(TxnStatusReceived):
		return []byte("RECEIVED"), nil
	case TxnStatusWithoutL1(TxnStatusCandidate):
		return []byte("CANDIDATE"), nil
	case TxnStatusWithoutL1(TxnStatusPreConfirmed):
		return []byte("PRE_CONFIRMED"), nil
	case TxnStatusWithoutL1(TxnStatusAcceptedOnL2):
		return []byte("ACCEPTED_ON_L2"), nil
	default:
		return nil, fmt.Errorf("unknown TxnFinalityStatusWithoutL1 %v", s)
	}
}

func sendReorg(wsConn jsonrpc.Conn, reorg *sync.ReorgBlockRange, id string) error {
	return sendResponse("starknet_subscriptionReorg", wsConn, id, &ReorgEvent{
		StartBlockHash: reorg.StartBlockHash,
		StartBlockNum:  reorg.StartBlockNum,
		EndBlockHash:   reorg.EndBlockHash,
		EndBlockNum:    reorg.EndBlockNum,
	})
}

func sendResponse[T any](method string, wsConn jsonrpc.Conn, id string, result T) error {
	resp, err := json.Marshal(SubscriptionResponse[T]{
		Version: "2.0",
		Method:  method,
		Params: SubscriptionParams[T]{
			Result:         result,
			SubscriptionID: id,
		},
	})
	if err != nil {
		return err
	}
	_, err = wsConn.Write(resp)
	return err
}
