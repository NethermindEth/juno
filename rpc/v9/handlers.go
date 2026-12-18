package rpcv9

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"math"
	stdsync "sync"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/broadcaster"
	"github.com/NethermindEth/juno/clients/feeder"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/mempool"
	"github.com/NethermindEth/juno/rpc/rpccore"
	"github.com/NethermindEth/juno/rpc/tracecache"
	"github.com/NethermindEth/juno/starknet/compiler"
	"github.com/NethermindEth/juno/sync"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/juno/vm"
	"github.com/sourcegraph/conc"
)

type Handler struct {
	bcReader      blockchain.Reader
	syncReader    sync.Reader
	gatewayClient rpccore.Gateway
	feederClient  feeder.Reader
	vm            vm.VM
	compiler      compiler.Compiler
	logger        log.Logger
	memPool       mempool.Pool

	// One Subscribable per stream, per handler; each WebSocket client opens its own
	// Subscription off them.
	subscribablesOnce               stdsync.Once
	newHeadsSubscribable            broadcaster.Subscribable[*core.WithBloom[*core.Block]]
	reorgSubscribable               broadcaster.Subscribable[*sync.ReorgBlockRange]
	preConfirmedSubscribable        broadcaster.Subscribable[*core.WithBloom[*pending.PreConfirmed]]
	l1HeadSubscribable              broadcaster.Subscribable[*core.L1Head]
	receivedTransactionSubscribable broadcaster.Subscribable[core.Transaction]
	receivedTransactionPub          broadcaster.Publisher[core.Transaction]

	idgen         func() string
	subscriptions stdsync.Map // map[string]*subscription

	blockTraceCache *tracecache.Cache[felt.Felt, *tracecache.BlockTrace]
	// Sharing the trace cache's LRU policy would allow eviction before the submission TTL expires.
	submittedTransactionsCache *rpccore.TransactionCache

	filterLimit  uint
	callMaxSteps uint64
	callMaxGas   uint64

	l1Client rpccore.L1Client

	subscriptionMemoryLimiter *rpccore.SubscriptionMemoryLimiter
}

type subscription struct {
	cancel func()
	wg     conc.WaitGroup
	conn   jsonrpc.Conn
}

func New(
	bcReader blockchain.Reader,
	syncReader sync.Reader,
	virtualMachine vm.VM,
	logger log.Logger,
) *Handler {
	return &Handler{
		bcReader:   bcReader,
		syncReader: syncReader,
		logger:     logger,
		vm:         virtualMachine,
		idgen: func() string {
			var n uint64
			for err := binary.Read(rand.Reader, binary.LittleEndian, &n); err != nil; {
			}
			return fmt.Sprintf("%d", n)
		},

		blockTraceCache: tracecache.New[felt.Felt, *tracecache.BlockTrace](
			tracecache.DefaultBlockCapacity,
		),
		filterLimit: math.MaxUint,
	}
}

// initSubscribables binds one Subscribable per stream to its lag policy, once; Run() and every
// subscribe call it so New() stays free of side effects on its readers.
func (h *Handler) initSubscribables() {
	h.subscribablesOnce.Do(func() {
		h.newHeadsSubscribable = h.syncReader.NewHeadsSource().NewSubscribable(
			broadcaster.LagPolicyBlockReplay(h.bcReader, h.logger),
		)
		h.reorgSubscribable = h.syncReader.ReorgsSource().NewSubscribable(
			broadcaster.LagPolicyLog[*sync.ReorgBlockRange](h.logger),
		)
		h.preConfirmedSubscribable = h.syncReader.PreConfirmedSource().NewSubscribable(
			broadcaster.LagPolicyLog[*core.WithBloom[*pending.PreConfirmed]](h.logger),
		)
		h.l1HeadSubscribable = h.bcReader.L1HeadsSource().NewSubscribable(
			broadcaster.LagPolicyDrop[*core.L1Head],
		)
	})
}

func (h *Handler) WithCompiler(compiler compiler.Compiler) *Handler {
	h.compiler = compiler
	return h
}

func (h *Handler) WithMempool(memPool mempool.Pool) *Handler {
	h.memPool = memPool
	return h
}

// WithFilterLimit sets the maximum number of blocks to scan in a single call for event filtering.
func (h *Handler) WithFilterLimit(limit uint) *Handler {
	h.filterLimit = limit
	return h
}

func (h *Handler) WithL1Client(l1Client rpccore.L1Client) *Handler {
	h.l1Client = l1Client
	return h
}

func (h *Handler) WithCallMaxSteps(maxSteps uint64) *Handler {
	h.callMaxSteps = maxSteps
	return h
}

func (h *Handler) WithCallMaxGas(maxGas uint64) *Handler {
	h.callMaxGas = maxGas
	return h
}

func (h *Handler) WithIDGen(idgen func() string) *Handler {
	h.idgen = idgen
	return h
}

func (h *Handler) WithFeeder(feederClient feeder.Reader) *Handler {
	h.feederClient = feederClient
	return h
}

func (h *Handler) WithGateway(gatewayClient rpccore.Gateway) *Handler {
	h.gatewayClient = gatewayClient
	return h
}

func (h *Handler) WithSubmittedTransactionsCache(cache *rpccore.TransactionCache) *Handler {
	h.submittedTransactionsCache = cache
	return h
}

// WithSubscriptionMemoryLimiter bounds, in bytes, what subscriptions hold; nil is unbounded
func (h *Handler) WithSubscriptionMemoryLimiter(
	limiter *rpccore.SubscriptionMemoryLimiter,
) *Handler {
	h.subscriptionMemoryLimiter = limiter
	return h
}

func (h *Handler) WithReceivedTransactionHub(
	hub broadcaster.BroadcastHub[core.Transaction],
) *Handler {
	h.receivedTransactionPub = hub.NewPublisher()
	h.receivedTransactionSubscribable = hub.NewSubscribable(
		broadcaster.LagPolicyLog[core.Transaction](h.logger),
	)
	return h
}

func (h *Handler) Run(ctx context.Context) error {
	h.initSubscribables()
	<-ctx.Done()
	h.subscriptions.Range(func(key, value any) bool {
		sub := value.(*subscription)
		sub.wg.Wait()
		return true
	})
	return nil
}

func (h *Handler) SpecVersion() (string, *jsonrpc.Error) {
	return "0.9.0", nil
}

// Currently only used for testing
func (h *Handler) methods() ([]jsonrpc.Method, string) { //nolint: funlen
	// note(rdr): this constants are here to appease the linter god, but they shouldn't be.
	// They exists because this package is exposing some methods for the sole purpose of unit
	// testing :(
	// The right solution is removing those methods but it is very low prio and not worth the hassle
	// since this package will eventually be deleted
	const (
		paramBlockID         = "block_id"
		paramTransactionHash = "transaction_hash"
		paramContractAddress = "contract_address"
	)

	return []jsonrpc.Method{
		{
			Name:    "starknet_getBlockWithTxHashes",
			Params:  []jsonrpc.Parameter{{Name: paramBlockID}},
			Handler: h.BlockWithTxHashes,
		},
		{
			Name:    "starknet_getBlockWithTxs",
			Params:  []jsonrpc.Parameter{{Name: paramBlockID}},
			Handler: h.BlockWithTxs,
		},
		{
			Name:    "starknet_getTransactionByHash",
			Params:  []jsonrpc.Parameter{{Name: paramTransactionHash}},
			Handler: h.TransactionByHash,
		},
		{
			Name:    "starknet_getTransactionReceipt",
			Params:  []jsonrpc.Parameter{{Name: paramTransactionHash}},
			Handler: h.TransactionReceiptByHash,
		},
		{
			Name:    "starknet_getBlockTransactionCount",
			Params:  []jsonrpc.Parameter{{Name: paramBlockID}},
			Handler: h.BlockTransactionCount,
		},
		{
			Name:    "starknet_getTransactionByBlockIdAndIndex",
			Params:  []jsonrpc.Parameter{{Name: paramBlockID}, {Name: "index"}},
			Handler: h.TransactionByBlockIDAndIndex,
		},
		{
			Name:    "starknet_getStateUpdate",
			Params:  []jsonrpc.Parameter{{Name: paramBlockID}},
			Handler: h.StateUpdate,
		},
		{
			Name:    "starknet_getStorageAt",
			Params:  []jsonrpc.Parameter{{Name: paramContractAddress}, {Name: "key"}, {Name: paramBlockID}},
			Handler: h.StorageAt,
		},
		{
			Name:    "starknet_getClassHashAt",
			Params:  []jsonrpc.Parameter{{Name: paramBlockID}, {Name: paramContractAddress}},
			Handler: h.ClassHashAt,
		},
		{
			Name:    "starknet_getClass",
			Params:  []jsonrpc.Parameter{{Name: paramBlockID}, {Name: "class_hash"}},
			Handler: h.Class,
		},
		{
			Name:    "starknet_getClassAt",
			Params:  []jsonrpc.Parameter{{Name: paramBlockID}, {Name: paramContractAddress}},
			Handler: h.ClassAt,
		},
		{
			Name:    "starknet_addInvokeTransaction",
			Params:  []jsonrpc.Parameter{{Name: "invoke_transaction"}},
			Handler: h.AddTransaction,
		},
		{
			Name:    "starknet_addDeployAccountTransaction",
			Params:  []jsonrpc.Parameter{{Name: "deploy_account_transaction"}},
			Handler: h.AddTransaction,
		},
		{
			Name:    "starknet_addDeclareTransaction",
			Params:  []jsonrpc.Parameter{{Name: "declare_transaction"}},
			Handler: h.AddTransaction,
		},
		{
			Name:    "starknet_getEvents",
			Params:  []jsonrpc.Parameter{{Name: "filter"}},
			Handler: h.Events,
		},
		{
			Name:    "starknet_getTransactionStatus",
			Params:  []jsonrpc.Parameter{{Name: paramTransactionHash}},
			Handler: h.TransactionStatus,
		},
		{
			Name:    "starknet_call",
			Params:  []jsonrpc.Parameter{{Name: "request"}, {Name: paramBlockID}},
			Handler: h.Call,
		},
		{
			Name: "starknet_estimateFee",
			Params: []jsonrpc.Parameter{
				{Name: "request"}, {Name: "simulation_flags"}, {Name: paramBlockID},
			},
			Handler: h.EstimateFee,
		},
		{
			Name:    "starknet_estimateMessageFee",
			Params:  []jsonrpc.Parameter{{Name: "message"}, {Name: paramBlockID}},
			Handler: h.EstimateMessageFee,
		},
		{
			Name:    "starknet_getNonce",
			Params:  []jsonrpc.Parameter{{Name: paramBlockID}, {Name: paramContractAddress}},
			Handler: h.Nonce,
		},
		{
			Name:    "starknet_traceTransaction",
			Params:  []jsonrpc.Parameter{{Name: paramTransactionHash}},
			Handler: h.TraceTransaction,
		},
		{
			Name: "starknet_simulateTransactions",
			Params: []jsonrpc.Parameter{
				{Name: paramBlockID}, {Name: "transactions"}, {Name: "simulation_flags"},
			},
			Handler: h.SimulateTransactions,
		},
		{
			Name:    "starknet_traceBlockTransactions",
			Params:  []jsonrpc.Parameter{{Name: paramBlockID}},
			Handler: h.TraceBlockTransactions,
		},
		{
			Name:    "starknet_specVersion",
			Handler: h.SpecVersion,
		},
		{
			Name: "starknet_subscribeEvents",
			Params: []jsonrpc.Parameter{
				{Name: "from_address", Optional: true},
				{Name: "keys", Optional: true},
				{Name: paramBlockID, Optional: true},
				{Name: "finality_status", Optional: true},
			},
			Handler: h.SubscribeEvents,
		},
		{
			Name: "starknet_subscribeNewTransactionReceipts",
			Params: []jsonrpc.Parameter{
				{Name: "finality_status", Optional: true},
				{Name: "sender_address", Optional: true},
			},
			Handler: h.SubscribeNewTransactionReceipts,
		},
		{
			Name:    "starknet_subscribeNewHeads",
			Params:  []jsonrpc.Parameter{{Name: paramBlockID, Optional: true}},
			Handler: h.SubscribeNewHeads,
		},
		{
			Name:    "starknet_subscribeTransactionStatus",
			Params:  []jsonrpc.Parameter{{Name: paramTransactionHash}},
			Handler: h.SubscribeTransactionStatus,
		},
		{
			Name: "starknet_subscribeNewTransactions",
			Params: []jsonrpc.Parameter{
				{Name: "finality_status", Optional: true},
				{Name: "sender_address", Optional: true},
			},
			Handler: h.SubscribeNewTransactions,
		},
		{
			Name:    "starknet_unsubscribe",
			Params:  []jsonrpc.Parameter{{Name: "subscription_id"}},
			Handler: h.Unsubscribe,
		},
		{
			Name:    "starknet_getBlockWithReceipts",
			Params:  []jsonrpc.Parameter{{Name: paramBlockID}},
			Handler: h.BlockWithReceipts,
		},
		{
			Name:    "starknet_getCompiledCasm",
			Params:  []jsonrpc.Parameter{{Name: "class_hash"}},
			Handler: h.CompiledCasm,
		},
		{
			Name:    "starknet_getMessagesStatus",
			Params:  []jsonrpc.Parameter{{Name: paramTransactionHash}},
			Handler: h.GetMessageStatus,
		},
	}, "/v0_9"
}

func (h *Handler) WithTraceCache(
	cache *tracecache.Cache[felt.Felt, *tracecache.BlockTrace],
) *Handler {
	h.blockTraceCache = cache
	return h
}
