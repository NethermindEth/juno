package rpcv10

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NethermindEth/juno/adapters/adaptfeeder/adaptfeedertest"
	"github.com/NethermindEth/juno/adapters/sn2core"
	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/broadcaster"
	broadcastertestutils "github.com/NethermindEth/juno/broadcaster/testutils"
	"github.com/NethermindEth/juno/clients/feeder"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	statetestutils "github.com/NethermindEth/juno/core/state/testutils"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/db/memory"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/mocks"
	"github.com/NethermindEth/juno/rpc/rpccore"
	"github.com/NethermindEth/juno/sync"
	"github.com/NethermindEth/juno/sync/preconfirmed"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// mustNewChain builds a pre_confirmed ChainReader from statically valid test
// entries, failing the test if NewChain rejects them.
func mustNewChain(t *testing.T, entries ...*pending.PreConfirmed) preconfirmed.ChainReader {
	t.Helper()
	chain, err := preconfirmed.NewChain(entries...)
	require.NoError(t, err)
	return chain
}

type fakeConn struct {
	net.Conn
	w   io.Writer
	ctx context.Context
}

func (fc *fakeConn) Write(p []byte) (int, error) {
	return fc.w.Write(p)
}

func (fc *fakeConn) Equal(other jsonrpc.Conn) bool {
	fc2, ok := other.(*fakeConn)
	if !ok {
		return false
	}
	return fc.w == fc2.w
}

func (fc *fakeConn) Context() context.Context {
	return fc.ctx
}

func (fc *fakeConn) TryAcquireSubscription() bool { return true }

func (fc *fakeConn) ReleaseSubscription() {}

// fakeSyncer implements sync.Reader over broadcaster hubs. Tests inject events by
// publishing through the newHeads/reorgs/preConfirmed publishers; the handler
// subscribes to the matching Source hub in initSubscribables.
type fakeSyncer struct {
	newHeadsHub     broadcaster.BroadcastHub[*core.WithBloom[*core.Block]]
	reorgsHub       broadcaster.BroadcastHub[*sync.ReorgBlockRange]
	preConfirmedHub broadcaster.BroadcastHub[*core.WithBloom[*pending.PreConfirmed]]

	newHeads     broadcaster.Publisher[*core.WithBloom[*core.Block]]
	reorgs       broadcaster.Publisher[*sync.ReorgBlockRange]
	preConfirmed broadcaster.Publisher[*core.WithBloom[*pending.PreConfirmed]]
}

func newFakeSyncer() *fakeSyncer {
	newHeadsHub := broadcaster.New[*core.WithBloom[*core.Block]](
		broadcaster.WithKind(broadcastertestutils.Kind()),
	)
	reorgsHub := broadcaster.New[*sync.ReorgBlockRange](
		broadcaster.WithKind(broadcastertestutils.Kind()),
	)
	preConfirmedHub := broadcaster.New[*core.WithBloom[*pending.PreConfirmed]](
		broadcaster.WithKind(broadcastertestutils.Kind()),
	)
	newHeads := newHeadsHub.NewPublisher()
	reorgs := reorgsHub.NewPublisher()
	preConfirmed := preConfirmedHub.NewPublisher()
	return &fakeSyncer{
		newHeadsHub:     newHeadsHub,
		reorgsHub:       reorgsHub,
		preConfirmedHub: preConfirmedHub,
		newHeads:        newHeads,
		reorgs:          reorgs,
		preConfirmed:    preConfirmed,
	}
}

func (fs *fakeSyncer) NewHeadsSource() broadcaster.SubscribableSource[*core.WithBloom[*core.Block]] { //nolint:lll // generic type
	return fs.newHeadsHub
}

func (fs *fakeSyncer) ReorgsSource() broadcaster.SubscribableSource[*sync.ReorgBlockRange] {
	return fs.reorgsHub
}

func (fs *fakeSyncer) PreConfirmedSource() broadcaster.SubscribableSource[*core.WithBloom[*pending.PreConfirmed]] { //nolint:lll // generic type
	return fs.preConfirmedHub
}

// expectStreamSources lets mocked readers serve the streams a handler binds on subscribe.
func expectStreamSources(mockChain *mocks.MockReader, mockSyncer *mocks.MockSyncReader) {
	kind := broadcaster.WithKind(broadcastertestutils.Kind())
	mockSyncer.EXPECT().NewHeadsSource().
		Return(broadcaster.New[*core.WithBloom[*core.Block]](kind)).AnyTimes()
	mockSyncer.EXPECT().ReorgsSource().
		Return(broadcaster.New[*sync.ReorgBlockRange](kind)).AnyTimes()
	mockSyncer.EXPECT().PreConfirmedSource().
		Return(broadcaster.New[*core.WithBloom[*pending.PreConfirmed]](kind)).AnyTimes()
	mockChain.EXPECT().L1HeadsSource().Return(broadcaster.New[*core.L1Head](kind)).AnyTimes()
}

func (fs *fakeSyncer) StartingBlockHeader() (*core.Header, error) {
	return nil, errors.New("StartingBlockHeader() not implemented")
}

func (fs *fakeSyncer) HighestBlockHeader() *core.Header {
	return nil
}

func (fs *fakeSyncer) RequestPreConfirmedChain() (preconfirmed.ChainReader, error) {
	return preconfirmed.ChainReader{}, db.ErrKeyNotFound
}

func (fs *fakeSyncer) ReadPreConfirmedChain() (preconfirmed.ChainReader, error) {
	return preconfirmed.ChainReader{}, db.ErrKeyNotFound
}

// setupMockWithSingleEvent sets up mocks for a single event list
func setupMockEventFilterer(
	mockChain *mocks.MockReader,
	mockEventFilterer *mocks.MockEventFilterer,
	header *core.Header,
	l1HeadNumber uint64,
	filteredEvents []blockchain.FilteredEvent,
) {
	mockChain.EXPECT().Height().Return(header.Number, nil)
	mockChain.EXPECT().L1Head().Return(
		core.L1Head{BlockNumber: l1HeadNumber},
		nil,
	)
	mockEventFilterer.EXPECT().Events(gomock.Any(), gomock.Any()).
		Return(filteredEvents, blockchain.ContinuationToken{}, nil)
}

// setupMockEventFiltererWithMultiple sets up mocks for multiple event lists
func setupMockEventFiltererWithMultiple(
	mockChain *mocks.MockReader,
	mockEventFilterer *mocks.MockEventFilterer,
	header *core.Header,
	l1HeadNumber uint64,
	filteredEvents ...[]blockchain.FilteredEvent,
) {
	mockChain.EXPECT().Height().Return(header.Number, nil)
	mockChain.EXPECT().L1Head().Return(
		core.L1Head{BlockNumber: l1HeadNumber},
		nil,
	)

	// Combine multiple event lists
	result := make([]blockchain.FilteredEvent, 0)
	for _, events := range filteredEvents {
		result = append(result, events...)
	}

	mockEventFilterer.EXPECT().Events(gomock.Any(), gomock.Any()).Return(
		result,
		blockchain.ContinuationToken{},
		nil,
	)
}

func TestSubscribeEventsInvalidInputs(t *testing.T) {
	logger := log.NewNopZapLogger()

	t.Run("Return error if too many keys in filter", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockChain := mocks.NewMockReader(mockCtrl)
		mockSyncer := mocks.NewMockSyncReader(mockCtrl)
		handler := New(mockChain, mockSyncer, nil, logger)

		keys := make([][]felt.Felt, 1024+1)
		fromAddr := felt.FromBytes[felt.Address]([]byte("from_address"))

		serverConn, _ := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn.Close())
		})

		subCtx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, &fakeConn{w: serverConn})

		id, rpcErr := handler.SubscribeEvents(subCtx, []felt.Address{fromAddr}, keys, nil, nil)
		assert.Zero(t, id)
		assert.Equal(t, rpccore.ErrTooManyKeysInFilter, rpcErr)
	})

	t.Run("Return error if block is too far back", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockChain := mocks.NewMockReader(mockCtrl)
		mockSyncer := mocks.NewMockSyncReader(mockCtrl)
		handler := New(mockChain, mockSyncer, nil, logger)

		keys := make([][]felt.Felt, 1)
		fromAddr := felt.FromBytes[felt.Address]([]byte("from_address"))

		blockID := SubscriptionBlockID(BlockIDFromNumber(0))

		serverConn, _ := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn.Close())
		})

		subCtx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, &fakeConn{w: serverConn})

		// Note the end of the window doesn't need to be tested because if requested block number
		// is more than the head, a block not found error will be returned. This behaviour has been
		// tested in various other tests, and we don't need to test it here again.
		t.Run("head is 1024", func(t *testing.T) {
			mockChain.EXPECT().Height().Return(uint64(1024), nil)

			id, rpcErr := handler.SubscribeEvents(subCtx, []felt.Address{fromAddr}, keys, &blockID, nil)
			assert.Zero(t, id)
			assert.Equal(t, rpccore.ErrTooManyBlocksBack, rpcErr)
		})

		t.Run("head is more than 1024", func(t *testing.T) {
			mockChain.EXPECT().Height().Return(uint64(2024), nil)

			id, rpcErr := handler.SubscribeEvents(subCtx, []felt.Address{fromAddr}, keys, &blockID, nil)
			assert.Zero(t, id)
			assert.Equal(t, rpccore.ErrTooManyBlocksBack, rpcErr)
		})
	})
}

func TestSubscribeEvents(t *testing.T) {
	logger := log.NewNopZapLogger()

	n := &networks.Sepolia
	client := feeder.NewTestClient(t, n)

	b1 := adaptfeedertest.Block(t, client, 56377)
	b2 := adaptfeedertest.Block(t, client, 56378)
	b3 := adaptfeedertest.Block(t, client, 56379)
	b2WithBloom := newBlockWithBloom(b2)

	b1Filtered, b1Emitted := createTestEvents(
		t,
		b1,
		nil,
		nil,
		TxnAcceptedOnL2,
	)

	_, b1EmittedAsAcceptedOnL1 := createTestEvents(
		t,
		b1,
		nil,
		nil,
		TxnAcceptedOnL1,
	)
	b2Filtered, b2Emitted := createTestEvents(
		t,
		b2,
		nil,
		nil,
		TxnAcceptedOnL2,
	)

	b2PreConfirmedPartial := CreateTestPreConfirmed(t, b2, 3)
	b2PreConfirmedPartialWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedPartial)
	b2PreConfirmedExtended := CreateTestPreConfirmed(t, b2, 6)
	b2PreConfirmedExtendedWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedExtended)

	_, b2PreConfirmedPartialEmitted := createTestEvents(
		t,
		b2PreConfirmedPartial.Block,
		nil,
		nil,
		TxnPreConfirmed,
	)
	_, b2PreConfirmedExtendedEmitted := createTestEvents(
		t,
		b2PreConfirmedExtended.Block,
		nil,
		nil,
		TxnPreConfirmed,
	)

	b3PreConfirmedPartial := CreateTestPreConfirmed(t, b3, len(b3.Transactions)-1)
	b3PreConfirmedFull := CreateTestPreConfirmed(t, b3, len(b3.Transactions))
	_, b3PreConfirmedPartialEmitted := createTestEvents(
		t,
		b3PreConfirmedPartial.Block,
		nil,
		nil,
		TxnPreConfirmed,
	)
	_, b3PreConfirmedFullEmitted := createTestEvents(
		t,
		b3PreConfirmedFull.Block,
		nil,
		nil,
		TxnPreConfirmed,
	)
	targetAddrs := []felt.Address{
		felt.UnsafeFromString[felt.Address](
			"0x246ff8c7b475ddfb4cb5035867cba76025f08b22938e5684c18c2ab9d9f36d3",
		),
	}
	b1FilteredByAddr, b1EmittedByAddr := createTestEvents(
		t,
		b1,
		targetAddrs,
		nil,
		TxnAcceptedOnL2,
	)

	targetKey, err := felt.NewFromString[felt.Felt](
		"0x1dcde06aabdbca2f80aa51392b345d7549d7757aa855f7e37f5d335ac8243b1",
	)
	require.NoError(t, err)
	keys := [][]felt.Felt{{*targetKey}}

	b1FilteredByAddrAndKey, b1EmittedByAddrAndKey := createTestEvents(
		t,
		b1,
		targetAddrs,
		keys,
		TxnAcceptedOnL2,
	)

	b2PreConfirmedPartialFilteredByAddrAndKey,
		b2PreConfirmedPartialEmittedByAddrAndKey := createTestEvents(
		t,
		b2PreConfirmedPartial.Block,
		targetAddrs,
		keys,
		TxnPreConfirmed,
	)

	_, b2PreConfirmedExtendedEmittedByAddrAndKey := createTestEvents(
		t,
		b2PreConfirmedExtended.Block,
		targetAddrs,
		keys,
		TxnPreConfirmed,
	)

	_, b2EmittedByAddrAndKey := createTestEvents(
		t,
		b2,
		targetAddrs,
		keys,
		TxnAcceptedOnL2,
	)

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockChain := mocks.NewMockReader(mockCtrl)
	syncer := newFakeSyncer()
	mockEventFilterer := mocks.NewMockEventFilterer(mockCtrl)
	mockChain.EXPECT().EventFilter(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(mockEventFilterer, nil).AnyTimes()
	mockEventFilterer.EXPECT().SetRangeEndBlockByNumber(gomock.Any(), gomock.Any()).
		Return(nil).AnyTimes()
	mockEventFilterer.EXPECT().Close().AnyTimes()
	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()

	handler := New(mockChain, syncer, nil, logger)
	handler.initSubscribables()

	type stepInfo struct {
		description   string
		setupMocks    func()
		notify        func()
		expect        [][]SubscriptionEmittedEvent
		expectedReorg *ReorgEvent
	}

	type testCase struct {
		description    string
		blockID        *SubscriptionBlockID
		finalityStatus *TxnFinalityStatusWithoutL1
		keys           [][]felt.Felt
		fromAddrs      []felt.Address
		steps          []stepInfo
		setupMocks     func()
	}

	basicSubscription := testCase{
		description: "Events from new blocks - default status",
		blockID:     nil,
		keys:        nil,
		fromAddrs:   nil,
		setupMocks: func() {
			setupMockEventFilterer(
				mockChain,
				mockEventFilterer,
				b1.Header,
				b1.Header.Number-1,
				b1Filtered,
			)
		},
		steps: []stepInfo{
			{
				description: "events from latest on start",
				expect:      [][]SubscriptionEmittedEvent{b1Emitted},
			},
			{
				description: "on pre_confirmed block",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{},
			},
			{
				description: "on pre_confirmed block update, without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{},
			},
			{
				description: "on new head",
				notify: func() {
					syncer.newHeads.Send(b2WithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{b2Emitted},
			},
		},
	}

	basicSubscriptionWithPreConfirmed := testCase{
		description:    "Events from new blocks - status PRE_CONFIRMED",
		finalityStatus: new(TxnFinalityStatusWithoutL1(TxnPreConfirmed)),
		blockID:        nil,
		keys:           nil,
		fromAddrs:      nil,
		setupMocks: func() {
			setupMockEventFilterer(
				mockChain,
				mockEventFilterer,
				b1.Header,
				b1.Header.Number-1,
				b1Filtered,
			)
		},
		steps: []stepInfo{
			{
				description: "canonical events from latest on start",
				expect: [][]SubscriptionEmittedEvent{
					b1Emitted,
				},
			},
			{
				description: "pre_confirmed tip delivered via feed after handoff",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedPartialEmitted,
				},
			},
			{
				description: "on pre_confirmed block update, without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedExtendedEmitted[len(b2PreConfirmedPartialEmitted):],
				},
			},
			{
				description: "on new head",
				notify: func() {
					syncer.newHeads.Send(b2WithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{b2Emitted},
			},
		},
	}

	eventsFromHistoricalBlocks := testCase{
		description: "Events from historical blocks - default status, events from 2 block",
		blockID:     new(SubscriptionBlockID(BlockIDFromNumber(b1.Number))),
		keys:        nil,
		fromAddrs:   nil,
		setupMocks: func() {
			setupMockEventFiltererWithMultiple(
				mockChain,
				mockEventFilterer,
				b2.Header,
				b1.Header.Number,
				b1Filtered,
				b2Filtered,
			)
		},
		steps: []stepInfo{
			{
				description: "events from ACCEPTED_ON_L1 on start, with blockNumber query",
				expect:      [][]SubscriptionEmittedEvent{b1EmittedAsAcceptedOnL1},
			},
			{
				description: "events from ACCEPTED_ON_L2 on start",
				expect:      [][]SubscriptionEmittedEvent{b2Emitted},
			},
		},
	}

	eventsWithContinuationToken := testCase{
		description: "Events with continuation token - default status",
		blockID:     new(SubscriptionBlockID(BlockIDFromNumber(b1.Number))),
		keys:        nil,
		fromAddrs:   nil,
		setupMocks: func() {
			mockChain.EXPECT().Height().Return(b2.Number, nil)
			mockChain.EXPECT().L1Head().Return(
				core.L1Head{BlockNumber: uint64(max(0, int(b1.Header.Number)-1))},
				nil,
			)
			cToken := blockchain.ContinuationToken{}
			require.NoError(t, cToken.FromString(fmt.Sprintf("%d-0", b2.Number)))
			mockEventFilterer.EXPECT().Events(gomock.Any(), gomock.Any()).Return(b1Filtered, cToken, nil)
			mockEventFilterer.EXPECT().Events(gomock.Any(), gomock.Any()).
				Return(b2Filtered, blockchain.ContinuationToken{}, nil)
		},
		steps: []stepInfo{
			{
				description: "events from last 2 blocks with continuation token",
				expect: [][]SubscriptionEmittedEvent{
					b1Emitted, b2Emitted,
				},
			},
		},
	}

	b2PreConfirmedPartialFilteredByAddr, b2PreConfirmedPartialEmittedByAddr := createTestEvents(
		t,
		b2PreConfirmedPartial.Block,
		targetAddrs,
		nil,
		TxnPreConfirmed,
	)

	_, b2PreConfirmedExtendedEmittedByAddr := createTestEvents(
		t,
		b2PreConfirmedExtended.Block,
		targetAddrs,
		nil,
		TxnPreConfirmed,
	)

	_, b2EmittedByAddr := createTestEvents(
		t,
		b2,
		targetAddrs,
		nil,
		TxnAcceptedOnL2,
	)

	//nolint:dupl // params and return values are different
	eventsWithFromAddressAndPreConfirmed := testCase{
		description:    "Events with from_address filter, finality PRE_CONFIRMED",
		blockID:        nil,
		finalityStatus: new(TxnFinalityStatusWithoutL1(TxnPreConfirmed)),
		fromAddrs:      targetAddrs,
		keys:           nil,
		setupMocks: func() {
			setupMockEventFiltererWithMultiple(
				mockChain,
				mockEventFilterer,
				b1.Header,
				b1.Header.Number-1,
				b1FilteredByAddr,
				b2PreConfirmedPartialFilteredByAddr,
			)
		},
		steps: []stepInfo{
			{
				description: "events from latest and preconfirmed",
				expect: [][]SubscriptionEmittedEvent{
					b1EmittedByAddr, b2PreConfirmedPartialEmittedByAddr,
				},
			},
			{
				description: "on pre_confirmed block update, without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedExtendedEmittedByAddr[len(b2PreConfirmedPartialEmittedByAddr):],
				},
			},
			{
				description: "on new head",
				notify: func() {
					syncer.newHeads.Send(b2WithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{b2EmittedByAddr},
			},
		},
	}

	//nolint:dupl // params and return values are different
	eventsWithAllFilterAndPreConfirmed := testCase{
		description:    "Events with from_address and key, finality PRE_CONFIRMED",
		blockID:        nil,
		finalityStatus: new(TxnFinalityStatusWithoutL1(TxnPreConfirmed)),
		fromAddrs:      targetAddrs,
		keys:           keys,
		setupMocks: func() {
			setupMockEventFiltererWithMultiple(
				mockChain,
				mockEventFilterer,
				b1.Header,
				b1.Header.Number-1,
				b1FilteredByAddrAndKey,
				b2PreConfirmedPartialFilteredByAddrAndKey,
			)
		},
		steps: []stepInfo{
			{
				description: "events from latest and preconfirmed on start",
				expect: [][]SubscriptionEmittedEvent{
					b1EmittedByAddrAndKey, b2PreConfirmedPartialEmittedByAddrAndKey,
				},
			},
			{
				description: "on pre_confirmed block update, without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedExtendedEmittedByAddrAndKey[len(b2PreConfirmedPartialEmittedByAddrAndKey):],
				},
			},
			{
				description: "on new head",
				notify: func() {
					syncer.newHeads.Send(b2WithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{b2EmittedByAddrAndKey},
			},
		},
	}

	deduplication := testCase{
		description:    "deduplicate events",
		finalityStatus: new(TxnFinalityStatusWithoutL1(TxnPreConfirmed)),
		setupMocks: func() {
			setupMockEventFilterer(
				mockChain,
				mockEventFilterer,
				b1.Header,
				uint64(max(0, int(b1.Header.Number)-1)),
				b1Filtered,
			)
		},
		steps: []stepInfo{
			{
				description: "canonical events from latest on start",
				expect: [][]SubscriptionEmittedEvent{
					b1Emitted,
				},
			},
			{
				description: "pre_confirmed tip delivered via feed after handoff",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedPartialEmitted,
				},
			},
			{
				description: "on pre_confirmed block update, without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedExtendedEmitted[len(b2PreConfirmedPartialEmitted):],
				},
			},
			{
				description: "stale snapshot of the round, nothing sent",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
			},
			{
				description: "new round at the same height re-emits",
				notify: func() {
					newRound := b2PreConfirmedExtended
					newRound.BlockIdentifier = "round-2"
					syncer.preConfirmed.Send(newPreConfirmedWithBloom(&newRound))
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedExtendedEmitted,
				},
			},
			{
				description: "new pre_confirmed block",
				notify: func() {
					syncer.preConfirmed.Send(newPreConfirmedWithBloom(&b3PreConfirmedPartial))
				},
				expect: [][]SubscriptionEmittedEvent{b3PreConfirmedPartialEmitted},
			},
			{
				description: "pre_confirmed becomes head",
				notify: func() {
					syncer.newHeads.Send(b2WithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{b2Emitted},
			},
			{
				description: "pre_confirmed update - without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(newPreConfirmedWithBloom(&b3PreConfirmedFull))
				},
				expect: [][]SubscriptionEmittedEvent{
					b3PreConfirmedFullEmitted[len(b3PreConfirmedPartialEmitted):],
				},
			},
		},
	}

	reorg := sync.ReorgBlockRange{
		StartBlockHash: b1.Hash,
		StartBlockNum:  b1.Number,
		EndBlockHash:   b1.Hash,
		EndBlockNum:    b1.Number,
	}
	reorgEvent := testCase{
		description: "returns reorg event",
		blockID:     nil,
		keys:        nil,
		fromAddrs:   nil,
		setupMocks: func() {
			setupMockEventFilterer(
				mockChain,
				mockEventFilterer,
				b1.Header,
				b1.Header.Number-1,
				b1Filtered,
			)
		},
		steps: []stepInfo{
			{
				description: "events from latest on start",
				expect:      [][]SubscriptionEmittedEvent{b1Emitted},
			},
			{
				description: "on reorg event",
				notify: func() {
					syncer.reorgs.Send(&reorg)
				},
				expectedReorg: &ReorgEvent{
					StartBlockHash: reorg.StartBlockHash,
					StartBlockNum:  reorg.StartBlockNum,
					EndBlockHash:   reorg.EndBlockHash,
					EndBlockNum:    reorg.EndBlockNum,
				},
			},
			{
				description: "events from incoming block after reorg",
				notify: func() {
					syncer.newHeads.Send(newBlockWithBloom(b1))
				},
				expect: [][]SubscriptionEmittedEvent{b1Emitted},
			},
		},
	}

	testCases := []testCase{
		basicSubscription,
		basicSubscriptionWithPreConfirmed,
		eventsFromHistoricalBlocks,
		eventsWithContinuationToken,
		eventsWithFromAddressAndPreConfirmed,
		eventsWithAllFilterAndPreConfirmed,
		deduplication,
		reorgEvent,
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			if tc.setupMocks != nil {
				tc.setupMocks()
			}
			subID, conn := createTestEventsWebsocket(
				t,
				handler,
				tc.fromAddrs,
				tc.keys,
				tc.blockID,
				tc.finalityStatus,
			)

			for _, step := range tc.steps {
				if step.setupMocks != nil {
					step.setupMocks()
				}

				if step.notify != nil {
					step.notify()
				}

				if step.expectedReorg != nil {
					assertNextReorg(t, conn, subID, step.expectedReorg)
					continue
				}

				if len(step.expect) == 0 {
					// If no events are expected, wait for a short period to ensure no events are sent
					assertNoEvents(t, conn, 50*time.Millisecond)
				} else {
					for _, expectedEvents := range step.expect {
						assertNextEvents(t, conn, subID, expectedEvents)
					}
				}
			}
		})
	}
}

// A reorg that shortens the chain while the replay runs leaves the replay's end above the
// canonical head. The filter then reaches for the pre-confirmed chain to find that head, and the
// stored chain is enough for it: the replay sends the canonical events without requesting a
// fresh chain.
func TestSubscribeEventsReplayReadsStoredPreConfirmedChain(t *testing.T) {
	network := &networks.Sepolia
	chain := blockchain.New(
		memory.New(),
		network,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	client := feeder.NewTestClient(t, network)

	const reorgedHeight = uint64(4)
	var replayedEvents []SubscriptionEmittedEvent
	for number := range reorgedHeight + 1 {
		block := adaptfeedertest.Block(t, client, number)
		stateUpdate := adaptfeedertest.StateUpdate(t, client, number)
		require.NoError(t, chain.Store(
			block, &core.BlockCommitments{}, stateUpdate, nil, core.EventsBloom(block.Receipts),
		))
		if number >= reorgedHeight-1 {
			_, emitted := createTestEvents(t, block, nil, nil, TxnAcceptedOnL2)
			replayedEvents = append(replayedEvents, emitted...)
		}
	}
	require.NotEmpty(t, replayedEvents)

	emptyStateDiff := core.EmptyStateDiff()
	placeholder := pending.PreConfirmed{
		Block: &core.Block{
			Header:       &core.Header{Number: reorgedHeight + 1},
			Transactions: []core.Transaction{},
			Receipts:     []*core.TransactionReceipt{},
		},
		StateUpdate:     &core.StateUpdate{StateDiff: &emptyStateDiff},
		BlockIdentifier: feeder.PreConfirmedBlankIdentifier,
	}

	mockCtrl := gomock.NewController(t)
	mockChain := mocks.NewMockReader(mockCtrl)
	// The subscription was made at the height before the reorg; the filter runs on the
	// shortened chain.
	mockChain.EXPECT().Height().Return(reorgedHeight+1, nil)
	mockChain.EXPECT().L1Head().Return(core.L1Head{}, nil)
	mockChain.EXPECT().EventFilter(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(chain.EventFilter)
	// The calls are counted rather than left unexpected: the replay runs off the test goroutine,
	// where an unexpected call would leave the test waiting for events instead of failing it.
	var reads, requests atomic.Int32
	mockSyncer := mocks.NewMockSyncReader(mockCtrl)
	mockSyncer.EXPECT().ReadPreConfirmedChain().
		DoAndReturn(func() (preconfirmed.ChainReader, error) {
			reads.Add(1)
			return mustNewChain(t, &placeholder), nil
		}).AnyTimes()
	mockSyncer.EXPECT().RequestPreConfirmedChain().
		DoAndReturn(func() (preconfirmed.ChainReader, error) {
			requests.Add(1)
			return mustNewChain(t, &placeholder), nil
		}).AnyTimes()
	expectStreamSources(mockChain, mockSyncer)
	handler := New(mockChain, mockSyncer, nil, log.NewNopZapLogger())

	blockID := SubscriptionBlockID(BlockIDFromNumber(reorgedHeight - 1))
	subscriptionID, conn := createTestEventsWebsocket(t, handler, nil, nil, &blockID, nil)
	assertNextEvents(t, conn, subscriptionID, replayedEvents)
	require.Positive(t, reads.Load(), "the replay never reached for the pre-confirmed chain")
	require.Zero(t, requests.Load())
}

func TestSubscribeTxnStatus(t *testing.T) {
	logger := log.NewNopZapLogger()
	txHash := felt.NewFromUint64[felt.TransactionHash](1)
	cacheSize := uint(5)
	cacheEntryTimeOut := time.Second

	t.Run("Don't return error even when transaction is not found", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		oldTimeout, oldTicker := subscribeTxStatusTimeout, subscribeTxStatusTickerDuration
		subscribeTxStatusTimeout,
			subscribeTxStatusTickerDuration = 100*time.Millisecond, 10*time.Millisecond
		t.Cleanup(func() {
			subscribeTxStatusTimeout = oldTimeout
			subscribeTxStatusTickerDuration = oldTicker
		})

		mockChain := mocks.NewMockReader(mockCtrl)
		mockSyncer := mocks.NewMockSyncReader(mockCtrl)
		cache := rpccore.NewTransactionCache(cacheEntryTimeOut, cacheSize)
		handler := New(mockChain, mockSyncer, nil, logger).WithSubmittedTransactionsCache(cache)

		expectStreamSources(mockChain, mockSyncer)
		mockChain.EXPECT().BlockNumberAndIndexByTxHash(
			txHash,
		).Return(uint64(0), uint64(0), db.ErrKeyNotFound).AnyTimes()
		mockSyncer.EXPECT().
			ReadPreConfirmedChain().
			Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound).
			AnyTimes()
		mockSyncer.EXPECT().
			RequestPreConfirmedChain().
			Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound).
			AnyTimes()
		mockChain.EXPECT().HeadsHeader().Return(nil, db.ErrKeyNotFound).AnyTimes()
		id, _ := createTestTxStatusWebsocket(t, handler, txHash)

		_, hasSubscription := handler.subscriptions.Load(string(id))
		require.True(t, hasSubscription)

		time.Sleep(200 * time.Millisecond)
		_, hasSubscription = handler.subscriptions.Load(string(id))
		require.False(t, hasSubscription)
	})

	t.Run("Transaction status is final", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockChain := mocks.NewMockReader(mockCtrl)
		mockSyncer := mocks.NewMockSyncReader(mockCtrl)
		handler := New(mockChain, mockSyncer, nil, logger)
		handler.WithFeeder(feeder.NewTestClient(t, &networks.SepoliaIntegration))
		expectStreamSources(mockChain, mockSyncer)
		mockSyncer.EXPECT().
			ReadPreConfirmedChain().
			Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound).
			AnyTimes()
		mockSyncer.EXPECT().
			RequestPreConfirmedChain().
			Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound).
			AnyTimes()
		mockChain.EXPECT().HeadsHeader().Return(nil, db.ErrKeyNotFound).AnyTimes()
		t.Run("reverted", func(t *testing.T) {
			txHash, err := felt.NewFromString[felt.TransactionHash]("0x1011")
			require.NoError(t, err)

			mockChain.EXPECT().BlockNumberAndIndexByTxHash(
				txHash,
			).Return(uint64(0), uint64(0), db.ErrKeyNotFound).Times(2)

			id, conn := createTestTxStatusWebsocket(t, handler, txHash)
			assertNextTxnStatus(
				t,
				conn,
				id,
				txHash,
				TxnStatusAcceptedOnL2,
				TxnFailure,
				"some error",
			)
		})
		t.Run("accepted on L1", func(t *testing.T) {
			txHash, err := felt.NewFromString[felt.TransactionHash]("0x1010")
			require.NoError(t, err)

			mockChain.EXPECT().BlockNumberAndIndexByTxHash(
				txHash,
			).Return(uint64(0), uint64(0), db.ErrKeyNotFound).Times(2)
			id, conn := createTestTxStatusWebsocket(t, handler, txHash)
			assertNextTxnStatus(
				t,
				conn,
				id,
				txHash,
				TxnStatusAcceptedOnL1,
				TxnSuccess,
				"",
			)
		})
	})

	t.Run("Multiple transaction status update", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		client := feeder.NewTestClient(t, &networks.SepoliaIntegration)
		mockGateway := mocks.NewMockGateway(mockCtrl)
		mockChain := mocks.NewMockReader(mockCtrl)
		mockSyncer := mocks.NewMockSyncReader(mockCtrl)
		cache := rpccore.NewTransactionCache(cacheEntryTimeOut, cacheSize)
		handler := New(mockChain, mockSyncer, nil, logger).
			WithFeeder(client).
			WithGateway(mockGateway).
			WithSubmittedTransactionsCache(cache)

		newHeadsHub := broadcaster.New[*core.WithBloom[*core.Block]](
			broadcaster.WithKind(broadcastertestutils.Kind()),
		)
		reorgsHub := broadcaster.New[*sync.ReorgBlockRange](
			broadcaster.WithKind(broadcastertestutils.Kind()),
		)
		preConfirmedHub := broadcaster.New[*core.WithBloom[*pending.PreConfirmed]](
			broadcaster.WithKind(broadcastertestutils.Kind()),
		)
		l1Hub := broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind()))
		mockSyncer.EXPECT().NewHeadsSource().Return(newHeadsHub).AnyTimes()
		mockSyncer.EXPECT().ReorgsSource().Return(reorgsHub).AnyTimes()
		mockSyncer.EXPECT().PreConfirmedSource().Return(preConfirmedHub).AnyTimes()
		mockChain.EXPECT().L1HeadsSource().Return(l1Hub).AnyTimes()
		handler.initSubscribables()
		newHeadsPub := newHeadsHub.NewPublisher()
		preConfirmedPub := preConfirmedHub.NewPublisher()
		l1Pub := l1Hub.NewPublisher()

		block := adaptfeedertest.Block(t, client, 1164621)

		txToBroadcast := BroadcastedTransaction{
			Transaction: AdaptCoreTransaction(block.Transactions[0]),
		}

		var tempGatewayResponse struct {
			TransactionHash *felt.TransactionHash `json:"transaction_hash"`
			ContractAddress *felt.Felt            `json:"address"`
			ClassHash       *felt.Felt            `json:"class_hash"`
		}

		tempGatewayResponse.TransactionHash = txToBroadcast.Hash
		resRaw, err := json.Marshal(tempGatewayResponse)
		require.NoError(t, err)
		mockGateway.
			EXPECT().
			AddTransaction(gomock.Any(), gomock.Any()).Return(resRaw, nil).
			AnyTimes()

		addRes, addErr := handler.AddTransaction(
			t.Context(),
			&txToBroadcast,
		)
		require.Nil(t, addErr)
		txHash := addRes.TransactionHash
		mockChain.EXPECT().BlockNumberAndIndexByTxHash(
			&txHash,
		).Return(uint64(0), uint64(0), db.ErrKeyNotFound).Times(2)
		mockSyncer.EXPECT().ReadPreConfirmedChain().
			Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound)
		mockSyncer.EXPECT().RequestPreConfirmedChain().
			Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound).Times(1)

		id, conn := createTestTxStatusWebsocket(t, handler, &txHash)

		assertNextTxnStatus(
			t,
			conn,
			id,
			&txHash,
			TxnStatusReceived,
			UnknownExecution,
			"",
		)

		// PreConfirmed Status
		rpcTx := AdaptCoreTransaction(block.Transactions[0])
		rpcTx.Hash = &txHash

		preConfirmed := &pending.PreConfirmed{
			Block: &core.Block{
				Header: &core.Header{
					Number:           block.Number,
					TransactionCount: 1,
				},
				Transactions: []core.Transaction{
					block.Transactions[0],
				},
				Receipts: []*core.TransactionReceipt{block.Receipts[0]},
			},
		}
		// The stored pre_confirmed chain holds the transaction, so it answers on its own.
		mockSyncer.EXPECT().ReadPreConfirmedChain().Return(mustNewChain(t, preConfirmed), nil)
		preConfirmedPub.Send(newPreConfirmedWithBloom(preConfirmed))
		assertNextTxnStatus(
			t,
			conn,
			id,
			&txHash,
			TxnStatusPreConfirmed,
			TxnSuccess,
			"",
		)
		require.Equal(t, *block.Transactions[0].Hash(), txHash)

		// Accepted on l2 Status. The stored chain now starts above the committed block.
		chainAboveBlock := mustNewChain(t, &pending.PreConfirmed{
			Block: &core.Block{Header: &core.Header{Number: block.Number + 1}},
		})
		mockSyncer.EXPECT().ReadPreConfirmedChain().Return(chainAboveBlock, nil)
		mockChain.EXPECT().BlockNumberAndIndexByTxHash(
			&txHash,
		).Return(block.Number, uint64(0), nil)
		mockChain.EXPECT().TransactionExecutionStatusByBlockNumberAndIndex(
			block.Number, uint64(0),
		).Return(core.TransactionExecutionStatus{
			Reverted:     block.Receipts[0].Reverted,
			RevertReason: block.Receipts[0].RevertReason,
		}, nil)
		mockChain.EXPECT().L1Head().Return(core.L1Head{}, db.ErrKeyNotFound)

		newHeadsPub.Send(newBlockWithBloom(block))
		assertNextTxnStatus(
			t,
			conn,
			id,
			&txHash,
			TxnStatusAcceptedOnL2,
			TxnSuccess,
			"",
		)

		l1Head := core.L1Head{BlockNumber: block.Number}
		mockSyncer.EXPECT().ReadPreConfirmedChain().Return(chainAboveBlock, nil)
		mockChain.EXPECT().BlockNumberAndIndexByTxHash(
			&txHash,
		).Return(block.Number, uint64(0), nil)
		mockChain.EXPECT().TransactionExecutionStatusByBlockNumberAndIndex(
			block.Number, uint64(0),
		).Return(core.TransactionExecutionStatus{
			Reverted:     block.Receipts[0].Reverted,
			RevertReason: block.Receipts[0].RevertReason,
		}, nil)
		mockChain.EXPECT().L1Head().Return(l1Head, nil)
		l1Pub.Send(&l1Head)
		assertNextTxnStatus(
			t,
			conn,
			id,
			&txHash,
			TxnStatusAcceptedOnL1,
			TxnSuccess,
			"",
		)
	})

	t.Run("returns reorg event", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		client := feeder.NewTestClient(t, &networks.SepoliaIntegration)
		mockChain := mocks.NewMockReader(mockCtrl)
		mockSyncer := mocks.NewMockSyncReader(mockCtrl)
		handler := New(mockChain, mockSyncer, nil, logger)
		// The test publishes reorgs through its own hub, registered first so it is the one served.
		reorgsHub := broadcaster.New[*sync.ReorgBlockRange](
			broadcaster.WithKind(broadcastertestutils.Kind()),
		)
		mockSyncer.EXPECT().ReorgsSource().Return(reorgsHub).AnyTimes()
		expectStreamSources(mockChain, mockSyncer)
		reorgPub := reorgsHub.NewPublisher()
		block := adaptfeedertest.Block(t, client, 38748)

		targetTxn := block.Transactions[0]
		targetReceipt := block.Receipts[0]

		preConfirmedData1 := &pending.PreConfirmed{
			Block: &core.Block{
				Header: &core.Header{
					Number:           block.Number,
					ParentHash:       block.ParentHash,
					TransactionCount: 1,
				},
				Transactions: []core.Transaction{targetTxn},
				Receipts:     []*core.TransactionReceipt{targetReceipt},
			},
		}

		// The store would miss. The reorg drives a non-deterministic number of status checks,
		// so leave the count open.
		mockChain.EXPECT().BlockNumberAndIndexByTxHash(gomock.Any()).
			Return(uint64(0), uint64(0), db.ErrKeyNotFound).AnyTimes()
		// We need to return some status at start, otherwise it will re-try for a while. The
		// stored pre_confirmed chain answers it on its own.
		mockSyncer.EXPECT().ReadPreConfirmedChain().
			Return(mustNewChain(t, preConfirmedData1), nil).AnyTimes()
		id, conn := createTestTxStatusWebsocket(t, handler, targetTxn.Hash())
		assertNextTxnStatus(
			t,
			conn,
			id,
			targetTxn.Hash(),
			TxnStatusPreConfirmed,
			TxnSuccess,
			"",
		)

		reorg := sync.ReorgBlockRange{
			StartBlockHash: felt.NewUnsafeFromString[felt.Felt](
				"0x4e1f77f39545afe866ac151ac908bd1a347a2a8a7d58bef1276db4f06fdf2f6",
			),
			StartBlockNum: 0,
			EndBlockHash: felt.NewUnsafeFromString[felt.Felt](
				"0x34e815552e42c5eb5233b99de2d3d7fd396e575df2719bf98e7ed2794494f86",
			),
			EndBlockNum: 2,
		}
		reorgPub.Send(&reorg)
		expectedReorgEvent := ReorgEvent{
			StartBlockHash: reorg.StartBlockHash,
			StartBlockNum:  reorg.StartBlockNum,
			EndBlockHash:   reorg.EndBlockHash,
			EndBlockNum:    reorg.EndBlockNum,
		}
		assertNextReorg(t, conn, id, &expectedReorgEvent)
	})
}

func TestSubscribeNewHeadsErrorCases(t *testing.T) {
	logger := log.NewNopZapLogger()

	t.Run("BlockID - Number, Invalid Input", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockChain := mocks.NewMockReader(mockCtrl)
		mockSyncer := mocks.NewMockSyncReader(mockCtrl)
		handler := New(mockChain, mockSyncer, nil, logger)

		blockID := SubscriptionBlockID(BlockIDFromNumber(0))

		serverConn, _ := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn.Close())
		})

		subCtx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, &fakeConn{w: serverConn})

		t.Run("BlockID head is 1024", func(t *testing.T) {
			mockChain.EXPECT().Height().Return(uint64(1024), nil)

			id, rpcErr := handler.SubscribeNewHeads(subCtx, &blockID)
			assert.Zero(t, id)
			assert.Equal(t, rpccore.ErrTooManyBlocksBack, rpcErr)
		})

		t.Run("head is more than 1024", func(t *testing.T) {
			mockChain.EXPECT().Height().Return(uint64(2024), nil)

			id, rpcErr := handler.SubscribeNewHeads(subCtx, &blockID)
			assert.Zero(t, id)
			assert.Equal(t, rpccore.ErrTooManyBlocksBack, rpcErr)
		})
	})

	t.Run("BlockID - Hash", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockChain := mocks.NewMockReader(mockCtrl)
		mockSyncer := mocks.NewMockSyncReader(mockCtrl)
		handler := New(mockChain, mockSyncer, nil, logger)

		blockHash := felt.NewFromUint64[felt.Felt](1)
		blockID := SubscriptionBlockID(BlockIDFromHash(blockHash))

		serverConn, _ := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn.Close())
		})

		subCtx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, &fakeConn{w: serverConn})

		t.Run("block not found", func(t *testing.T) {
			mockChain.EXPECT().Height().Return(uint64(2), nil)
			mockChain.EXPECT().BlockNumberByHash(blockHash).Return(uint64(0), db.ErrKeyNotFound)

			id, rpcErr := handler.SubscribeNewHeads(subCtx, &blockID)
			assert.Zero(t, id)
			assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
		})

		t.Run("internal error", func(t *testing.T) {
			internalErr := errors.New("some internal error")
			mockChain.EXPECT().Height().Return(uint64(2), nil)
			mockChain.EXPECT().BlockNumberByHash(blockHash).Return(uint64(0), internalErr)

			id, rpcErr := handler.SubscribeNewHeads(subCtx, &blockID)
			assert.Zero(t, id)
			assert.Equal(t, rpccore.ErrInternal.CloneWithData(internalErr.Error()), rpcErr)
		})
	})
}

func TestSubscribeNewHeads(t *testing.T) {
	logger := log.NewNopZapLogger()
	client := feeder.NewTestClient(t, &networks.Sepolia)
	blockNumber1 := uint64(56377)
	blockNumber2 := uint64(56378)
	blockNumber3 := uint64(56379)
	block1, commitments1, _ := GetTestBlockWithCommitments(t, client, blockNumber1)
	block2, commitments2, _ := GetTestBlockWithCommitments(t, client, blockNumber2)
	block2WithBloom := newBlockWithBloom(block2)
	block3, commitments3, _ := GetTestBlockWithCommitments(t, client, blockNumber3)
	block3WithBloom := newBlockWithBloom(block3)

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockChain := mocks.NewMockReader(mockCtrl)
	syncer := newFakeSyncer()
	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()
	handler := New(mockChain, syncer, nil, logger)
	handler.initSubscribables()

	mockChain.EXPECT().Height().Return(block1.Number, nil)

	mockChain.EXPECT().BlockHeaderByNumber(block1.Number).Return(block1.Header, nil)
	mockChain.EXPECT().BlockCommitmentsByNumber(block1.Number).Return(commitments1, nil)
	blockIDLatest := BlockIDLatest()
	subID, conn := createTestNewHeadsWebsocket(
		t,
		handler,
		(*SubscriptionBlockID)(&blockIDLatest),
	)

	// Receive one historical head
	adaptedHeader := AdaptBlockHeader(block1.Header, commitments1)
	assertNextHead(t, conn, subID, &adaptedHeader)
	// Receive new block
	mockChain.EXPECT().BlockCommitmentsByNumber(block2.Number).Return(commitments2, nil)

	syncer.newHeads.Send(block2WithBloom)
	adaptedHeader2 := AdaptBlockHeader(block2.Header, commitments2)
	assertNextHead(t, conn, subID, &adaptedHeader2)
	// Receive new block
	mockChain.EXPECT().BlockCommitmentsByNumber(block3.Number).Return(commitments3, nil)

	syncer.newHeads.Send(block3WithBloom)
	adaptedHeader3 := AdaptBlockHeader(block3.Header, commitments3)
	assertNextHead(t, conn, subID, &adaptedHeader3)
}

func TestSubscribeNewHeadsHistorical(t *testing.T) {
	logger := log.NewNopZapLogger()
	client := feeder.NewTestClient(t, &networks.Sepolia)
	blockNumber1 := uint64(56377)
	blockNumber2 := uint64(56378)
	blockNumber3 := uint64(56379)
	block1, commitments1, _ := GetTestBlockWithCommitments(t, client, blockNumber1)
	block2, commitments2, _ := GetTestBlockWithCommitments(t, client, blockNumber2)
	block3, commitments3, _ := GetTestBlockWithCommitments(t, client, blockNumber3)
	block3WithBloom := newBlockWithBloom(block3)

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockChain := mocks.NewMockReader(mockCtrl)
	syncer := newFakeSyncer()
	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()
	handler := New(mockChain, syncer, nil, logger)
	handler.initSubscribables()

	mockChain.EXPECT().Height().Return(block2.Number, nil)
	mockChain.EXPECT().BlockHeaderByNumber(block1.Number).Return(block1.Header, nil)
	mockChain.EXPECT().BlockHeaderByNumber(block2.Number).Return(block2.Header, nil)

	mockChain.EXPECT().BlockCommitmentsByNumber(block1.Number).Return(commitments1, nil)
	mockChain.EXPECT().BlockCommitmentsByNumber(block2.Number).Return(commitments2, nil)

	blockID := BlockIDFromNumber(block1.Number)
	subID, conn := createTestNewHeadsWebsocket(
		t,
		handler,
		(*SubscriptionBlockID)(&blockID),
	)

	// Receive two historical heads
	adaptedHeader := AdaptBlockHeader(block1.Header, commitments1)
	assertNextHead(t, conn, subID, &adaptedHeader)

	adaptedHeader2 := AdaptBlockHeader(block2.Header, commitments2)
	assertNextHead(t, conn, subID, &adaptedHeader2)

	mockChain.EXPECT().BlockCommitmentsByNumber(block3.Number).Return(commitments3, nil)

	// Receive new block
	syncer.newHeads.Send(block3WithBloom)
	adaptedHeader3 := AdaptBlockHeader(block3.Header, commitments3)
	assertNextHead(t, conn, subID, &adaptedHeader3)
}

func TestSubscribeNewHeadsHistoricalByHash(t *testing.T) {
	logger := log.NewNopZapLogger()
	client := feeder.NewTestClient(t, &networks.Sepolia)
	blockNumber1 := uint64(56377)
	blockNumber2 := uint64(56378)
	block1, commitments1, _ := GetTestBlockWithCommitments(t, client, blockNumber1)
	block2, commitments2, _ := GetTestBlockWithCommitments(t, client, blockNumber2)

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockChain := mocks.NewMockReader(mockCtrl)
	syncer := newFakeSyncer()
	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()
	handler := New(mockChain, syncer, nil, logger)
	handler.initSubscribables()

	mockChain.EXPECT().Height().Return(block2.Number, nil)
	mockChain.EXPECT().BlockNumberByHash(block1.Hash).Return(block1.Number, nil)
	mockChain.EXPECT().BlockHeaderByNumber(block1.Number).Return(block1.Header, nil)
	mockChain.EXPECT().BlockHeaderByNumber(block2.Number).Return(block2.Header, nil)

	mockChain.EXPECT().BlockCommitmentsByNumber(block1.Number).Return(commitments1, nil)
	mockChain.EXPECT().BlockCommitmentsByNumber(block2.Number).Return(commitments2, nil)

	blockID := BlockIDFromHash(block1.Hash)
	subID, conn := createTestNewHeadsWebsocket(
		t,
		handler,
		(*SubscriptionBlockID)(&blockID),
	)

	// The hash resolves to block1's number, so the replay starts there and
	// covers the range up to the latest block.
	adaptedHeader := AdaptBlockHeader(block1.Header, commitments1)
	assertNextHead(t, conn, subID, &adaptedHeader)

	adaptedHeader2 := AdaptBlockHeader(block2.Header, commitments2)
	assertNextHead(t, conn, subID, &adaptedHeader2)
}

func TestSubscribeNewHeadsReturnsReorgNotification(t *testing.T) {
	logger := log.NewNopZapLogger()
	client := feeder.NewTestClient(t, &networks.Sepolia)
	blockNumber1 := uint64(56377)
	block1, commitments1, _ := GetTestBlockWithCommitments(t, client, blockNumber1)

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockChain := mocks.NewMockReader(mockCtrl)
	syncer := newFakeSyncer()
	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()
	handler := New(mockChain, syncer, nil, logger)
	handler.initSubscribables()

	mockChain.EXPECT().Height().Return(block1.Number, nil)

	mockChain.EXPECT().BlockHeaderByNumber(block1.Number).Return(block1.Header, nil)
	mockChain.EXPECT().BlockCommitmentsByNumber(block1.Number).Return(commitments1, nil)
	blockIDLatest := BlockIDLatest()
	subID, conn := createTestNewHeadsWebsocket(
		t,
		handler,
		(*SubscriptionBlockID)(&blockIDLatest),
	)

	// Receive one historical head
	adaptedHeader := AdaptBlockHeader(block1.Header, commitments1)
	assertNextHead(t, conn, subID, &adaptedHeader)

	// Receive reorg event
	reorg := sync.ReorgBlockRange{
		StartBlockHash: block1.Hash,
		StartBlockNum:  block1.Number,
		EndBlockHash:   block1.Hash,
		EndBlockNum:    block1.Number,
	}
	syncer.reorgs.Send(&reorg)
	expectedReorgEvent := ReorgEvent{
		StartBlockHash: reorg.StartBlockHash,
		StartBlockNum:  reorg.StartBlockNum,
		EndBlockHash:   reorg.EndBlockHash,
		EndBlockNum:    reorg.EndBlockNum,
	}
	assertNextReorg(t, conn, subID, &expectedReorgEvent)

	// Keep receiving incoming heads
	mockChain.EXPECT().BlockCommitmentsByNumber(block1.Number).Return(commitments1, nil)
	syncer.newHeads.Send(newBlockWithBloom(block1))
	adaptedHeader2 := AdaptBlockHeader(block1.Header, commitments1)
	assertNextHead(t, conn, subID, &adaptedHeader2)
}

func TestMultipleSubscribeNewHeadsAndUnsubscribe(t *testing.T) {
	logger := log.NewNopZapLogger()
	client := feeder.NewTestClient(t, &networks.Sepolia)
	blockNumber1 := uint64(56377)
	blockNumber2 := uint64(56378)

	block1, commitments1, _ := GetTestBlockWithCommitments(t, client, blockNumber1)
	block2, commitments2, _ := GetTestBlockWithCommitments(t, client, blockNumber2)
	block2WithBloom := newBlockWithBloom(block2)

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockChain := mocks.NewMockReader(mockCtrl)
	syncer := newFakeSyncer()
	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()
	handler := New(mockChain, syncer, nil, logger)
	handler.initSubscribables()

	mockChain.EXPECT().Height().Return(block1.Number, nil).Times(2)
	mockChain.EXPECT().BlockHeaderByNumber(block1.Number).Return(block1.Header, nil).Times(2)
	mockChain.EXPECT().BlockCommitmentsByNumber(block1.Number).Return(commitments1, nil).Times(2)

	blockIDLatest := SubscriptionBlockID(BlockIDLatest())
	// Create two subscriber
	subID1, conn1 := createTestNewHeadsWebsocket(t, handler, &blockIDLatest)
	subID2, conn2 := createTestNewHeadsWebsocket(t, handler, &blockIDLatest)

	// Both subscribers receives one historical head
	adaptedHeader1 := AdaptBlockHeader(block1.Header, commitments1)
	assertNextHead(t, conn1, subID1, &adaptedHeader1)
	assertNextHead(t, conn2, subID2, &adaptedHeader1)

	// Both subscribers receives new block
	mockChain.EXPECT().BlockCommitmentsByNumber(block2.Number).Return(commitments2, nil).Times(2)
	syncer.newHeads.Send(block2WithBloom)

	adaptedHeader2 := AdaptBlockHeader(block2.Header, commitments2)
	assertNextHead(t, conn1, subID1, &adaptedHeader2)
	assertNextHead(t, conn2, subID2, &adaptedHeader2)

	// Unsubscribe - use the same fakeConn instances that were stored during subscription
	subCtx1 := context.WithValue(t.Context(), jsonrpc.ConnKey{}, conn1)
	unsubDone, err := handler.Unsubscribe(subCtx1, string(subID1))
	require.Nil(t, err)
	require.True(t, unsubDone)

	subCtx2 := context.WithValue(t.Context(), jsonrpc.ConnKey{}, conn2)
	unsubDone, err = handler.Unsubscribe(subCtx2, string(subID2))
	require.True(t, unsubDone)
	require.Nil(t, err)
}

func TestSubscribeNewTransactions(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockChain := mocks.NewMockReader(mockCtrl)
	syncer := newFakeSyncer()
	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()
	receivedTxHub := broadcaster.New[core.Transaction](
		broadcaster.WithKind(broadcastertestutils.Kind()),
	)
	receivedTxPub := receivedTxHub.NewPublisher()
	handler := New(mockChain, syncer, nil, log.NewNopZapLogger()).
		WithReceivedTransactionHub(receivedTxHub)
	handler.initSubscribables()

	n := &networks.Sepolia
	client := feeder.NewTestClient(t, n)

	newHead1 := adaptfeedertest.Block(t, client, 56377)
	newHead1WithBloom := newBlockWithBloom(newHead1)

	newHead2 := adaptfeedertest.Block(t, client, 56378)
	newHead2WithBloom := newBlockWithBloom(newHead2)

	toTransactionsWithFinalityStatus := func(
		txs []core.Transaction,
		finalityStatus TxnStatusWithoutL1,
		includeProofFacts bool,
	) []*SubscriptionNewTransaction {
		txsWithStatus := make([]*SubscriptionNewTransaction, len(txs))
		for i, txn := range txs {
			txsWithStatus[i] = &SubscriptionNewTransaction{
				Transaction:    AdaptTransaction(txn, includeProofFacts),
				FinalityStatus: finalityStatus,
			}
		}
		return txsWithStatus
	}

	partialPreConfirmedCount := 3
	extendedPreConfirmedCount := 6

	// Pre-confirmed blocks for block 56377
	b1PreConfirmedPartial := CreateTestPreConfirmed(t, newHead1, partialPreConfirmedCount)
	b1PreConfirmedPartialWithBloom := newPreConfirmedWithBloom(&b1PreConfirmedPartial)
	b1PreConfirmedExtended := CreateTestPreConfirmed(t, newHead1, extendedPreConfirmedCount)
	b1PreConfirmedExtendedWithBloom := newPreConfirmedWithBloom(&b1PreConfirmedExtended)
	b1PreConfirmedFull := CreateTestPreConfirmed(t, newHead1, len(newHead1.Transactions))

	// Pre-confirmed blocks for block 56378
	b2PreConfirmedPartial := CreateTestPreConfirmed(t, newHead2, partialPreConfirmedCount)
	b2PreConfirmedPartialWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedPartial)
	b2PreConfirmedExtended := CreateTestPreConfirmed(t, newHead2, extendedPreConfirmedCount)
	b2PreConfirmedExtendedWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedExtended)
	b2PreConfirmedFull := CreateTestPreConfirmed(t, newHead2, len(newHead2.Transactions))
	b2PreConfirmedFullWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedFull)

	type stepInfo struct {
		description   string
		notify        func()
		expect        [][]*SubscriptionNewTransaction
		expectedReorg *ReorgEvent
	}

	type testCase struct {
		description   string
		statuses      []TxnStatusWithoutL1
		senderAddress []felt.Address
		tags          SubscriptionTags
		steps         []stepInfo
	}

	// Only ACCEPTED_ON_L2 as default
	defaultFinality := testCase{
		description:   "Basic subcription - default finality status. Starknet version >= 0.14.0",
		statuses:      nil,
		senderAddress: nil,
		steps: []stepInfo{
			{
				description: "on new head receive all txs with ACCEPTED_ON_L2",
				notify: func() {
					syncer.newHeads.Send(newHead1WithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						newHead1.Transactions,
						TxnStatusWithoutL1(TxnStatusAcceptedOnL2),
						false,
					),
				},
			},
			{
				description: "on new pre_confirmed no stream",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{},
			},
			{
				description: "pre_confirmed becomes new head, stream ACCEPTED_ON_L2 txs",
				notify: func() {
					syncer.newHeads.Send(newHead2WithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						newHead2.Transactions,
						TxnStatusWithoutL1(TxnStatusAcceptedOnL2),
						false,
					),
				},
			},
		},
	}

	onlyPreConfirmed := testCase{
		description:   "Basic subcription - only PRE_CONFIRMED",
		statuses:      []TxnStatusWithoutL1{TxnStatusWithoutL1(TxnStatusPreConfirmed)},
		senderAddress: nil,
		steps: []stepInfo{
			{
				description: "on new pre_confirmed",
				notify: func() {
					syncer.preConfirmed.Send(b1PreConfirmedPartialWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						b1PreConfirmedPartial.Block.Transactions,
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
						false,
					),
				},
			},
			{
				description: "extended pre_confirmed streams new PRE_CONFIRMED txs only",
				notify: func() {
					syncer.preConfirmed.Send(newPreConfirmedWithBloom(&b1PreConfirmedFull))
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						b1PreConfirmedFull.Block.Transactions[partialPreConfirmedCount:],
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
						false,
					),
				},
			},
			{
				description: "on new pre_confirmed",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						b2PreConfirmedPartial.Block.Transactions,
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
						false,
					),
				},
			},
			{
				description: "pre_confirmed becomes head, no stream",
				notify: func() {
					syncer.newHeads.Send(newHead1WithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{},
			},
		},
	}

	allStatuses := testCase{
		description: "Basic Subscription- all statuses",
		statuses: []TxnStatusWithoutL1{
			TxnStatusWithoutL1(TxnStatusReceived),
			TxnStatusWithoutL1(TxnStatusPreConfirmed),
			TxnStatusWithoutL1(TxnStatusAcceptedOnL2),
		},
		senderAddress: nil,
		steps: []stepInfo{
			{
				description: "on receiving new transaction",
				notify: func() {
					receivedTxPub.Send(newHead2.Transactions[0])
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						newHead2.Transactions[:1],
						TxnStatusWithoutL1(TxnStatusReceived),
						false,
					),
				},
			},
			{
				description: "on new head receive all txs with ACCEPTED_ON_L2",
				notify: func() {
					syncer.newHeads.Send(newHead1WithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						newHead1.Transactions,
						TxnStatusWithoutL1(TxnStatusAcceptedOnL2),
						false,
					),
				},
			},
			{
				description: "on new pre_confirmed receive PRE_CONFIRMED txs",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						b2PreConfirmedPartial.Block.Transactions,
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
						false,
					),
				},
			},
			{
				description: "on pre_confirmed update stream new PRE_CONFIRMED txs, no dup",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						b2PreConfirmedExtended.Block.Transactions[partialPreConfirmedCount:],
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
						false,
					),
				},
			},
			{
				description: "on pre_confirmed extended to full, stream remaining PRE_CONFIRMED txs, no dup",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedFullWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						b2PreConfirmedFull.Block.Transactions[extendedPreConfirmedCount:],
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
						false,
					),
				},
			},
			{
				description: "pre_confirmed becomes new head, stream ACCEPTED_ON_L2 txs (no PRE_CONFIRMED dup)",
				notify: func() {
					syncer.newHeads.Send(newHead2WithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						newHead2.Transactions,
						TxnStatusWithoutL1(TxnStatusAcceptedOnL2),
						false,
					),
				},
			},
		},
	}

	senderAddress := AdaptCoreTransaction(newHead2.Transactions[0]).SenderAddress
	senderFilter := []felt.Address{*senderAddress}
	senderTransactions := make([]core.Transaction, 0)
	for _, txn := range newHead2.Transactions {
		if filterTxBySender(txn, senderFilter) {
			senderTransactions = append(senderTransactions, txn)
		}
	}

	allStatusesWithFilter := testCase{
		description: "Subscription with sender filter - all statuses",
		statuses: []TxnStatusWithoutL1{
			TxnStatusWithoutL1(TxnStatusReceived),
			TxnStatusWithoutL1(TxnStatusPreConfirmed),
			TxnStatusWithoutL1(TxnStatusAcceptedOnL2),
		},
		senderAddress: []felt.Address{*senderAddress},
		steps: []stepInfo{
			{
				description: "on receiving new transaction",
				notify: func() {
					receivedTxPub.Send(newHead2.Transactions[0])
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						newHead2.Transactions[:1],
						TxnStatusWithoutL1(TxnStatusReceived),
						false,
					),
				},
			},
			{
				description: "on new pre_confirmed",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedFullWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						senderTransactions,
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
						false,
					),
				},
			},
			{
				description: "pre_confirmed becomes new head",
				notify: func() {
					syncer.newHeads.Send(newHead2WithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						senderTransactions,
						TxnStatusWithoutL1(TxnAcceptedOnL2),
						false,
					),
				},
			},
		},
	}

	deduplication := testCase{
		description: "deduplicate transactions",
		statuses: []TxnStatusWithoutL1{
			TxnStatusWithoutL1(TxnStatusReceived),
			TxnStatusWithoutL1(TxnStatusPreConfirmed),
			TxnStatusWithoutL1(TxnStatusAcceptedOnL2),
		},
		senderAddress: nil,
		steps: []stepInfo{
			{
				description: "on pre_confirmed block",
				notify: func() {
					syncer.preConfirmed.Send(b1PreConfirmedPartialWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						b1PreConfirmedPartial.Block.Transactions,
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
						false,
					),
				},
			},
			{
				description: "on pre_confirmed block update, without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(b1PreConfirmedExtendedWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						b1PreConfirmedExtended.Block.Transactions[partialPreConfirmedCount:],
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
						false,
					),
				},
			},
			{
				description: "stale snapshot of the round, nothing sent",
				notify: func() {
					syncer.preConfirmed.Send(b1PreConfirmedPartialWithBloom)
				},
			},
			{
				description: "new round at the same height re-emits",
				notify: func() {
					newRound := b1PreConfirmedExtended
					newRound.BlockIdentifier = "round-2"
					syncer.preConfirmed.Send(newPreConfirmedWithBloom(&newRound))
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						b1PreConfirmedExtended.Block.Transactions,
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
						false,
					),
				},
			},
			{
				description: "new pre_confirmed block",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						b2PreConfirmedPartial.Block.Transactions,
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
						false,
					),
				},
			},
			{
				description: "pre_confirmed becomes head",
				notify: func() {
					syncer.newHeads.Send(newHead1WithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						newHead1.Transactions,
						TxnStatusWithoutL1(TxnStatusAcceptedOnL2),
						false,
					),
				},
			},
			{
				description: "pre_confirmed update - without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						b2PreConfirmedExtended.Block.Transactions[partialPreConfirmedCount:],
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
						false,
					),
				},
			},
		},
	}

	reorg := sync.ReorgBlockRange{
		StartBlockHash: felt.NewUnsafeFromString[felt.Felt](
			"0x4e1f77f39545afe866ac151ac908bd1a347a2a8a7d58bef1276db4f06fdf2f6",
		),
		StartBlockNum: 0,
		EndBlockHash: felt.NewUnsafeFromString[felt.Felt](
			"0x34e815552e42c5eb5233b99de2d3d7fd396e575df2719bf98e7ed2794494f86",
		),
		EndBlockNum: 2,
	}
	reorgEvent := testCase{
		description:   "returns reorg event",
		statuses:      nil,
		senderAddress: nil,
		steps: []stepInfo{
			{
				description: "on reorg event",
				notify: func() {
					syncer.reorgs.Send(&reorg)
				},
				expectedReorg: &ReorgEvent{
					StartBlockHash: reorg.StartBlockHash,
					StartBlockNum:  reorg.StartBlockNum,
					EndBlockHash:   reorg.EndBlockHash,
					EndBlockNum:    reorg.EndBlockNum,
				},
			},
		},
	}

	// Create a block with two Invoke V3 transactions (one with proof facts, one without),
	// for proof facts testing.
	invokeV3WithProofFacts := &core.InvokeTransaction{
		TransactionHash: felt.NewFromUint64[felt.TransactionHash](124),
		Version:         felt.NewFromUint64[felt.TransactionVersion](3),
		SenderAddress:   felt.NewFromUint64[felt.Address](456),
		Nonce:           felt.NewFromUint64[felt.Felt](1),
		ResourceBounds: map[core.Resource]core.ResourceBounds{
			core.ResourceL1Gas: {
				MaxAmount:       1,
				MaxPricePerUnit: felt.NewFromUint64[felt.Felt](10),
			},
			core.ResourceL2Gas: {
				MaxAmount:       1,
				MaxPricePerUnit: felt.NewFromUint64[felt.Felt](10),
			},
		},
		ProofFacts: []felt.Felt{felt.FromUint64[felt.Felt](999)},
	}

	invokeV3WithoutProofFacts := &core.InvokeTransaction{
		TransactionHash: felt.NewFromUint64[felt.TransactionHash](123),
		Version:         felt.NewFromUint64[felt.TransactionVersion](3),
		SenderAddress:   felt.NewFromUint64[felt.Address](456),
		Nonce:           felt.NewFromUint64[felt.Felt](1),
		ResourceBounds: map[core.Resource]core.ResourceBounds{
			core.ResourceL1Gas: {
				MaxAmount:       1,
				MaxPricePerUnit: felt.NewFromUint64[felt.Felt](10),
			},
			core.ResourceL2Gas: {
				MaxAmount:       1,
				MaxPricePerUnit: felt.NewFromUint64[felt.Felt](10),
			},
		},
		// ProofFacts intentionally absent
	}

	proofFactsBlock := &core.Block{
		Header: &core.Header{
			Hash:             felt.NewFromUint64[felt.Felt](99999),
			ParentHash:       newHead2.ParentHash,
			Number:           newHead2.Number + 1,
			SequencerAddress: newHead2.SequencerAddress,
			TransactionCount: 2,
			Timestamp:        newHead2.Timestamp + 1,
			ProtocolVersion:  newHead2.ProtocolVersion,
			L1GasPriceETH:    newHead2.L1GasPriceETH,
			L1GasPriceSTRK:   newHead2.L1GasPriceSTRK,
			L2GasPrice:       newHead2.L2GasPrice,
			L1DataGasPrice:   newHead2.L1DataGasPrice,
			L1DAMode:         newHead2.L1DAMode,
		},
		Transactions: []core.Transaction{invokeV3WithProofFacts, invokeV3WithoutProofFacts},
		Receipts: []*core.TransactionReceipt{
			{
				TransactionHash: invokeV3WithProofFacts.TransactionHash,
				Events:          []*core.Event{},
			},
			{
				TransactionHash: invokeV3WithoutProofFacts.TransactionHash,
				Events:          []*core.Event{},
			},
		},
	}
	proofFactsBlockWithBloom := newBlockWithBloom(proofFactsBlock)

	proofFactsWithTag := testCase{
		description:   "Includes proof_facts when INCLUDE_PROOF_FACTS tag is passed",
		statuses:      nil,
		senderAddress: nil,
		tags:          SubscriptionTags{IncludeProofFacts: true},
		steps: []stepInfo{
			{
				description: "on new head with invoke v3 transaction",
				notify: func() {
					syncer.newHeads.Send(proofFactsBlockWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						proofFactsBlock.Transactions,
						TxnStatusWithoutL1(TxnStatusAcceptedOnL2),
						true,
					),
				},
			},
		},
	}

	proofFactsWithoutTag := testCase{
		description:   "Omits proof_facts when INCLUDE_PROOF_FACTS tag is not passed",
		statuses:      nil,
		senderAddress: nil,
		tags:          SubscriptionTags{IncludeProofFacts: false},
		steps: []stepInfo{
			{
				description: "on new head with invoke v3 transaction",
				notify: func() {
					syncer.newHeads.Send(proofFactsBlockWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						proofFactsBlock.Transactions,
						TxnStatusWithoutL1(TxnStatusAcceptedOnL2),
						false,
					),
				},
			},
		},
	}

	noProofFactsWithTag := testCase{
		description:   "Empty slice for INVOKE v3 with no proof_facts when INCLUDE_PROOF_FACTS is set",
		statuses:      nil,
		senderAddress: nil,
		tags:          SubscriptionTags{IncludeProofFacts: true},
		steps: []stepInfo{
			{
				description: "on new head with invoke v3 transaction without proof facts",
				notify: func() {
					syncer.newHeads.Send(proofFactsBlockWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						proofFactsBlock.Transactions,
						TxnStatusWithoutL1(TxnStatusAcceptedOnL2),
						true,
					),
				},
			},
		},
	}

	testCases := []testCase{
		defaultFinality, // onlyAcceptedOnL2
		onlyPreConfirmed,
		allStatuses,
		allStatusesWithFilter,
		deduplication,
		reorgEvent,
		proofFactsWithTag,
		proofFactsWithoutTag,
		noProofFactsWithTag,
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			subID, conn := createTestNewTransactionsWebsocket(
				t,
				handler,
				tc.statuses,
				tc.senderAddress,
				tc.tags,
			)
			for _, step := range tc.steps {
				if step.notify != nil {
					step.notify()
				}

				if step.expectedReorg != nil {
					assertNextReorg(t, conn, subID, step.expectedReorg)
					continue
				}

				if len(step.expect) == 0 {
					// If no transactions are expected, wait for a short period to ensure no transactions are sent
					assertNoEvents(t, conn, 50*time.Millisecond)
				} else {
					for _, expectedTransactions := range step.expect {
						assertNextTransactions(t, conn, subID, expectedTransactions)
					}
				}
			}
		})
	}

	t.Run("Return error if too many addresses in filter", func(t *testing.T) {
		addresses := make([]felt.Address, rpccore.MaxEventFilterKeys+1)

		serverConn, _ := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn.Close())
		})

		subCtx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, &fakeConn{w: serverConn})

		id, rpcErr := handler.SubscribeNewTransactions(subCtx, nil, addresses, SubscriptionTags{})
		assert.Zero(t, id)
		assert.Equal(t, rpccore.ErrTooManyAddressesInFilter, rpcErr)
	})
}

func TestSubscribeTransactionReceipts(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockChain := mocks.NewMockReader(mockCtrl)
	syncer := newFakeSyncer()
	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()
	handler := New(mockChain, syncer, nil, log.NewNopZapLogger())
	handler.initSubscribables()

	n := &networks.Sepolia
	client := feeder.NewTestClient(t, n)

	newHead1 := adaptfeedertest.Block(t, client, 56377)
	newHead1WithBloom := newBlockWithBloom(newHead1)

	newHead2 := adaptfeedertest.Block(t, client, 56378)
	newHead2WithBloom := newBlockWithBloom(newHead2)

	type stepInfo struct {
		description   string
		notify        func()
		expect        [][]TransactionReceiptWithBlockInfo
		expectedReorg *ReorgEvent
	}

	type testCase struct {
		description   string
		statuses      []TxnFinalityStatusWithoutL1
		senderAddress []felt.Address
		steps         []stepInfo
	}

	toAdaptedReceiptsWithFilter := func(
		b *core.Block,
		senderAddress []felt.Address,
		finalityStatus TxnFinalityStatus,
	) []TransactionReceiptWithBlockInfo {
		receipts := make([]TransactionReceiptWithBlockInfo, 0)
		for i, receipt := range b.Receipts {
			txn := b.Transactions[i]
			if filterTxBySender(txn, senderAddress) {
				receipts = append(
					receipts,
					AdaptReceiptWithBlockInfo(
						receipt,
						txn,
						finalityStatus,
						b.Hash,
						b.Number,
					),
				)
			}
		}
		return receipts
	}

	partialPreConfirmedCount := 3
	extendedPreConfirmedCount := 6
	b1PreConfirmedPartial := CreateTestPreConfirmed(t, newHead1, partialPreConfirmedCount)
	b1PreConfirmedPartialWithBloom := newPreConfirmedWithBloom(&b1PreConfirmedPartial)
	b1PreConfirmedExtended := CreateTestPreConfirmed(t, newHead1, extendedPreConfirmedCount)
	b1PreConfirmedExtendedWithBloom := newPreConfirmedWithBloom(&b1PreConfirmedExtended)

	b2PreConfirmedPartial := CreateTestPreConfirmed(t, newHead2, partialPreConfirmedCount)
	b2PreConfirmedPartialWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedPartial)
	b2PreConfirmedExtended := CreateTestPreConfirmed(t, newHead2, extendedPreConfirmedCount)
	b2PreConfirmedExtendedWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedExtended)
	b2PreConfirmedFull := CreateTestPreConfirmed(t, newHead2, len(newHead2.Transactions))
	b2PreConfirmedFullWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedFull)

	defaultFinalityStatus := testCase{
		description: "Basic subscription with default finality status",
		statuses:    nil,
		steps: []stepInfo{
			{
				description: "on new head",
				notify: func() {
					syncer.newHeads.Send(newHead1WithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(newHead1, nil, TxnAcceptedOnL2),
				},
			},
			{
				description: "on pre_confirmed",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{},
			},
			{
				description: "on next head",
				notify: func() {
					syncer.newHeads.Send(newHead2WithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						newHead2,
						nil,
						TxnAcceptedOnL2,
					),
				},
			},
		},
	}

	onlyPreConfirmed := testCase{
		description: "Basic subscription with only PRE_CONFIRMED status",
		statuses: []TxnFinalityStatusWithoutL1{
			TxnFinalityStatusWithoutL1(TxnPreConfirmed),
		},
		steps: []stepInfo{
			{
				description: "on new head, no response",
				notify: func() {
					syncer.newHeads.Send(newHead1WithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{},
			},
			{
				description: "on pre_confirmed",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						b2PreConfirmedPartial.Block,
						nil,
						TxnPreConfirmed,
					),
				},
			},
			{
				description: "on pre_confirmed update, without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						b2PreConfirmedExtended.Block,
						nil,
						TxnPreConfirmed,
					)[partialPreConfirmedCount:],
				},
			},
			{
				description: "on next head, no response",
				notify: func() {
					syncer.newHeads.Send(newHead2WithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{},
			},
		},
	}

	allStatuses := testCase{
		description: "Basic subscription with all statuses",
		statuses: []TxnFinalityStatusWithoutL1{
			TxnFinalityStatusWithoutL1(TxnPreConfirmed),
			TxnFinalityStatusWithoutL1(TxnAcceptedOnL2),
		},
		steps: []stepInfo{
			{
				description: "on new head",
				notify: func() {
					syncer.newHeads.Send(newHead1WithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(newHead1, nil, TxnAcceptedOnL2),
				},
			},
			{
				description: "on pre_confirmed",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						b2PreConfirmedPartial.Block,
						nil,
						TxnPreConfirmed,
					),
				},
			},
			{
				description: "on pre_confirmed update, without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						b2PreConfirmedExtended.Block,
						nil,
						TxnPreConfirmed,
					)[partialPreConfirmedCount:],
				},
			},
			{
				description: "on next head",
				notify: func() {
					syncer.newHeads.Send(newHead2WithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(newHead2, nil, TxnAcceptedOnL2),
				},
			},
		},
	}

	senderAddress := AdaptCoreTransaction(newHead2.Transactions[0]).SenderAddress
	senderFilter := []felt.Address{
		*senderAddress,
	}
	b2PreConfirmedPartialFilteredReceipts := toAdaptedReceiptsWithFilter(
		b2PreConfirmedPartial.Block,
		senderFilter,
		TxnPreConfirmed,
	)

	allStatusesWithFilter := testCase{
		description:   "subscription with filter and all statuses",
		senderAddress: senderFilter,
		statuses: []TxnFinalityStatusWithoutL1{
			TxnFinalityStatusWithoutL1(TxnPreConfirmed),
			TxnFinalityStatusWithoutL1(TxnAcceptedOnL2),
		},
		steps: []stepInfo{
			{
				description: "on pre_confirmed",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					b2PreConfirmedPartialFilteredReceipts,
				},
			},
			{
				description: "on pre_confirmed update, without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedFullWithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						b2PreConfirmedFull.Block,
						senderFilter,
						TxnPreConfirmed,
					)[len(b2PreConfirmedPartialFilteredReceipts):],
				},
			},
			{
				description: "on next head",
				notify: func() {
					syncer.newHeads.Send(newHead2WithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						newHead2,
						senderFilter,
						TxnAcceptedOnL2,
					),
				},
			},
		},
	}

	receiptDeduplication := testCase{
		description: "deduplicate receipts",
		statuses: []TxnFinalityStatusWithoutL1{
			TxnFinalityStatusWithoutL1(TxnPreConfirmed),
			TxnFinalityStatusWithoutL1(TxnAcceptedOnL2),
		},
		steps: []stepInfo{
			{
				description: "on pre_confirmed block",
				notify: func() {
					syncer.preConfirmed.Send(b1PreConfirmedPartialWithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						b1PreConfirmedPartial.Block,
						nil,
						TxnPreConfirmed,
					),
				},
			},
			{
				description: "on pre_confirmed block update, without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(b1PreConfirmedExtendedWithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						b1PreConfirmedExtended.Block,
						nil,
						TxnPreConfirmed,
					)[partialPreConfirmedCount:],
				},
			},
			{
				description: "stale snapshot of the round, nothing sent",
				notify: func() {
					syncer.preConfirmed.Send(b1PreConfirmedPartialWithBloom)
				},
			},
			{
				description: "new round at the same height re-emits",
				notify: func() {
					newRound := b1PreConfirmedExtended
					newRound.BlockIdentifier = "round-2"
					syncer.preConfirmed.Send(newPreConfirmedWithBloom(&newRound))
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						b1PreConfirmedExtended.Block,
						nil,
						TxnPreConfirmed,
					),
				},
			},
			{
				description: "new pre_confirmed block",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						b2PreConfirmedPartial.Block,
						nil,
						TxnPreConfirmed,
					),
				},
			},
			{
				description: "pre_confirmed becomes head",
				notify: func() {
					syncer.newHeads.Send(newHead1WithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						newHead1,
						nil,
						TxnAcceptedOnL2,
					),
				},
			},
			{
				description: "pre_confirmed update - without duplicates",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedFullWithBloom)
				},
				expect: [][]TransactionReceiptWithBlockInfo{
					toAdaptedReceiptsWithFilter(
						b2PreConfirmedFull.Block,
						nil,
						TxnPreConfirmed,
					)[partialPreConfirmedCount:],
				},
			},
		},
	}

	reorg := sync.ReorgBlockRange{
		StartBlockHash: felt.NewUnsafeFromString[felt.Felt](
			"0x4e1f77f39545afe866ac151ac908bd1a347a2a8a7d58bef1276db4f06fdf2f6",
		),
		StartBlockNum: 0,
		EndBlockHash: felt.NewUnsafeFromString[felt.Felt](
			"0x34e815552e42c5eb5233b99de2d3d7fd396e575df2719bf98e7ed2794494f86",
		),
		EndBlockNum: 2,
	}
	reorgEvent := testCase{
		description: "returns reorg event",
		statuses:    nil,
		steps: []stepInfo{
			{
				description: "on reorg event",
				notify: func() {
					syncer.reorgs.Send(&reorg)
				},
				expectedReorg: &ReorgEvent{
					StartBlockHash: reorg.StartBlockHash,
					StartBlockNum:  reorg.StartBlockNum,
					EndBlockHash:   reorg.EndBlockHash,
					EndBlockNum:    reorg.EndBlockNum,
				},
			},
		},
	}

	testCases := []testCase{
		defaultFinalityStatus,
		allStatuses,
		allStatusesWithFilter,
		onlyPreConfirmed,
		receiptDeduplication,
		reorgEvent,
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			subID, conn := createTestTransactionReceiptsWebsocket(t, handler, tc.senderAddress, tc.statuses)
			for _, step := range tc.steps {
				if step.notify != nil {
					step.notify()
				}

				if step.expectedReorg != nil {
					assertNextReorg(t, conn, subID, step.expectedReorg)
					continue
				}

				if len(step.expect) == 0 {
					// If no receipts are expected, wait for a short period to ensure no receipts are sent
					assertNoEvents(t, conn, 50*time.Millisecond)
				} else {
					for _, expectedReceipts := range step.expect {
						assertNextReceipts(t, conn, subID, expectedReceipts)
					}
				}
			}
		})
	}

	t.Run("Returns error if to many address in filter", func(t *testing.T) {
		addresses := make([]felt.Address, rpccore.MaxEventFilterKeys+1)

		serverConn, _ := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn.Close())
		})

		subCtx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, &fakeConn{w: serverConn})

		id, rpcErr := handler.SubscribeNewTransactionReceipts(subCtx, nil, addresses)
		assert.Zero(t, id)
		assert.Equal(t, rpccore.ErrTooManyAddressesInFilter, rpcErr)
	})
}

func TestUnsubscribe(t *testing.T) {
	logger := log.NewNopZapLogger()

	t.Run("error when no connection in context", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockChain := mocks.NewMockReader(mockCtrl)
		mockSyncer := mocks.NewMockSyncReader(mockCtrl)
		handler := New(mockChain, mockSyncer, nil, logger)

		success, rpcErr := handler.Unsubscribe(t.Context(), "1")
		assert.False(t, success)
		assert.Equal(t, jsonrpc.Err(jsonrpc.MethodNotFound, nil), rpcErr)
	})

	t.Run("error when subscription ID doesn't exist", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockChain := mocks.NewMockReader(mockCtrl)
		mockSyncer := mocks.NewMockSyncReader(mockCtrl)
		handler := New(mockChain, mockSyncer, nil, logger)

		serverConn, _ := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn.Close())
		})

		ctx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, &fakeConn{w: serverConn})
		success, rpcErr := handler.Unsubscribe(ctx, "999")
		assert.False(t, success)
		assert.Equal(t, rpccore.ErrInvalidSubscriptionID, rpcErr)
	})

	t.Run("return false when connection doesn't match", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockChain := mocks.NewMockReader(mockCtrl)
		mockSyncer := mocks.NewMockSyncReader(mockCtrl)
		handler := New(mockChain, mockSyncer, nil, logger)

		// Create original subscription
		serverConn1, _ := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn1.Close())
		})

		subCtx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, &fakeConn{w: serverConn1})
		_, subscriptionCtxCancel := context.WithCancel(subCtx)
		sub := &subscription{
			cancel: subscriptionCtxCancel,
			conn:   &fakeConn{w: serverConn1},
		}
		handler.subscriptions.Store(uint64(1), sub)

		// Try to unsubscribe with different connection
		serverConn2, _ := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn2.Close())
		})

		unsubCtx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, &fakeConn{w: serverConn2})
		success, rpcErr := handler.Unsubscribe(unsubCtx, "1")
		assert.False(t, success)
		assert.NotNil(t, rpcErr)
	})

	t.Run("successful unsubscribe", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockChain := mocks.NewMockReader(mockCtrl)
		mockSyncer := mocks.NewMockSyncReader(mockCtrl)
		handler := New(mockChain, mockSyncer, nil, logger)

		serverConn, _ := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn.Close())
		})

		conn := &fakeConn{w: serverConn}
		subCtx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, conn)
		_, subscriptionCtxCancel := context.WithCancel(subCtx)
		sub := &subscription{
			cancel: subscriptionCtxCancel,
			conn:   conn,
		}
		handler.subscriptions.Store("1", sub)

		success, rpcErr := handler.Unsubscribe(subCtx, "1")
		assert.True(t, success)
		assert.Nil(t, rpcErr)

		// Verify subscription was removed
		_, exists := handler.subscriptions.Load("1")
		assert.False(t, exists)
	})
}

func marshalSubEventsResp(method string, result any, id SubscriptionID) ([]byte, error) {
	return json.Marshal(SubscriptionResponse[any]{
		Version: "2.0",
		Method:  method,
		Params: SubscriptionParams[any]{
			Result:         result,
			SubscriptionID: string(id),
		},
	})
}

func assertNextMessage(t *testing.T, conn net.Conn, id SubscriptionID, method string, result any) {
	t.Helper()

	resp, err := marshalSubEventsResp(method, result, id)
	require.NoError(t, err)

	got := make([]byte, len(resp))
	_, err = conn.Read(got)
	require.NoError(t, err)
	require.Equal(t, string(resp), string(got))
}

func assertNextTxnStatus(
	t *testing.T,
	conn net.Conn,
	id SubscriptionID,
	txHash *felt.TransactionHash,
	finality TxnStatus,
	execution TxnExecutionStatus,
	failureReason string,
) {
	t.Helper()

	assertNextMessage(
		t,
		conn,
		id,
		"starknet_subscriptionTransactionStatus",
		SubscriptionTransactionStatus{
			TransactionHash: txHash,
			Status: TransactionStatus{
				Finality:      finality,
				Execution:     execution,
				FailureReason: failureReason,
			},
		})
}

func assertNextEvents(
	t *testing.T,
	conn net.Conn,
	id SubscriptionID,
	emittedEvents []SubscriptionEmittedEvent,
) {
	t.Helper()

	for _, emitted := range emittedEvents {
		assertNextMessage(t, conn, id, "starknet_subscriptionEvents", emitted)
	}
}

//nolint:unparam // waitDuration is always 50ms in tests but kept as a param for clarity
func assertNoEvents(t *testing.T, conn net.Conn, waitDuration time.Duration) {
	t.Helper()

	// Set a read deadline to wait for the specified duration
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(waitDuration)))

	// Try to read from the connection - this should timeout if no events are sent
	buffer := make([]byte, 1024)
	_, err := conn.Read(buffer)

	// Clear the read deadline to avoid affecting subsequent tests
	require.NoError(t, conn.SetReadDeadline(time.Time{}))

	// We expect a timeout error if no events are sent
	if err != nil {
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			// This is expected - no events were received within the timeout period
			return
		}
		// If it's not a timeout error, fail the test
		require.NoError(t, err)
	}

	// If we get here, it means we received data when we shouldn't have
	t.Errorf("Expected no events but received data: %s", string(buffer))
}

func assertNextReceipts(
	t *testing.T,
	conn net.Conn,
	id SubscriptionID,
	receipts []TransactionReceiptWithBlockInfo,
) {
	t.Helper()

	for i := range receipts {
		assertNextMessage(t, conn, id, "starknet_subscriptionNewTransactionReceipts", &receipts[i])
	}
}

func assertNextTransactions(
	t *testing.T,
	conn net.Conn,
	id SubscriptionID,
	transactions []*SubscriptionNewTransaction,
) {
	t.Helper()

	for _, txn := range transactions {
		assertNextMessage(t, conn, id, "starknet_subscriptionNewTransaction", txn)
	}
}

func assertNextHead(
	t *testing.T,
	conn net.Conn,
	id SubscriptionID,
	blockHeader *BlockHeader,
) {
	t.Helper()

	assertNextMessage(t, conn, id, "starknet_subscriptionNewHeads", blockHeader)
}

func assertNextReorg(t *testing.T, conn net.Conn, id SubscriptionID, reorg *ReorgEvent) {
	t.Helper()

	assertNextMessage(t, conn, id, "starknet_subscriptionReorg", reorg)
}

func CreateTestPreConfirmed(
	t *testing.T,
	b *core.Block,
	preConfirmedCount int,
) pending.PreConfirmed {
	t.Helper()

	var preConfirmed pending.PreConfirmed

	preConfirmedBlock := core.Block{
		Header: &core.Header{
			Hash:             nil,
			ParentHash:       nil,
			Number:           b.Number,
			SequencerAddress: b.SequencerAddress,
			TransactionCount: uint64(preConfirmedCount),
			Timestamp:        b.Timestamp,
			ProtocolVersion:  b.ProtocolVersion,
			L1GasPriceETH:    b.L1GasPriceETH,
			L1GasPriceSTRK:   b.L1GasPriceSTRK,
			L2GasPrice:       b.L2GasPrice,
			L1DataGasPrice:   b.L1DataGasPrice,
			L1DAMode:         b.L1DAMode,
		},
	}

	preConfirmedBlock.Transactions = b.Transactions[:preConfirmedCount]
	preConfirmedBlock.Receipts = b.Receipts[:preConfirmedCount]

	eventCount := 0
	for _, receipt := range preConfirmedBlock.Receipts {
		eventCount += len(receipt.Events)
	}
	preConfirmedBlock.EventCount = uint64(eventCount)
	preConfirmed.Block = &preConfirmedBlock
	return preConfirmed
}

func createTestEvents(
	t *testing.T,
	b *core.Block,
	fromAddresses []felt.Address,
	keys [][]felt.Felt,
	finalityStatus TxnFinalityStatus,
) ([]blockchain.FilteredEvent, []SubscriptionEmittedEvent) {
	t.Helper()
	eventMatcher := blockchain.NewEventMatcher(fromAddresses, keys)
	var filtered []blockchain.FilteredEvent
	var responses []SubscriptionEmittedEvent
	for txIndex, receipt := range b.Receipts {
		for i, event := range receipt.Events {
			// todo: remove the cast to felt.Felt
			if len(fromAddresses) > 0 && !slices.Contains(fromAddresses, *event.From) {
				continue
			}

			if !eventMatcher.MatchesEventKeys(event.Keys) {
				continue
			}

			filtered = append(filtered, blockchain.FilteredEvent{
				Event:            event,
				BlockNumber:      b.Number,
				BlockHash:        b.Hash,
				TransactionHash:  receipt.TransactionHash,
				TransactionIndex: uint(txIndex),
				EventIndex:       uint(i),
			})
			responses = append(responses, SubscriptionEmittedEvent{
				EmittedEvent: EmittedEvent{
					Event: &Event{
						From: event.From,
						Keys: event.Keys,
						Data: event.Data,
					},
					BlockNumber:      b.Number,
					BlockHash:        b.Hash,
					TransactionHash:  receipt.TransactionHash,
					TransactionIndex: uint(txIndex),
					EventIndex:       uint(i),
				},
				FinalityStatus: finalityStatus,
			})
		}
	}
	return filtered, responses
}

func createTestEventsWebsocket(
	t *testing.T,
	h *Handler,
	fromAddrs []felt.Address,
	keys [][]felt.Felt,
	blockID *SubscriptionBlockID,
	finalityStatus *TxnFinalityStatusWithoutL1,
) (SubscriptionID, net.Conn) {
	t.Helper()

	return createTestWebsocket(t, func(ctx context.Context) (SubscriptionID, *jsonrpc.Error) {
		return h.SubscribeEvents(ctx, fromAddrs, keys, blockID, finalityStatus)
	})
}

func createTestTxStatusWebsocket(
	t *testing.T, h *Handler, txHash *felt.TransactionHash,
) (SubscriptionID, net.Conn) {
	t.Helper()

	return createTestWebsocket(t, func(ctx context.Context) (SubscriptionID, *jsonrpc.Error) {
		return h.SubscribeTransactionStatus(ctx, txHash)
	})
}

func createTestNewTransactionsWebsocket(
	t *testing.T,
	h *Handler,
	finalityStatus []TxnStatusWithoutL1,
	senderAddress []felt.Address,
	tags SubscriptionTags,
) (SubscriptionID, net.Conn) {
	t.Helper()

	return createTestWebsocket(t, func(ctx context.Context) (SubscriptionID, *jsonrpc.Error) {
		return h.SubscribeNewTransactions(ctx, finalityStatus, senderAddress, tags)
	})
}

func createTestTransactionReceiptsWebsocket(
	t *testing.T,
	h *Handler,
	senderAddress []felt.Address,
	finalityStatus []TxnFinalityStatusWithoutL1,
) (SubscriptionID, net.Conn) {
	t.Helper()

	return createTestWebsocket(t, func(ctx context.Context) (SubscriptionID, *jsonrpc.Error) {
		return h.SubscribeNewTransactionReceipts(ctx, finalityStatus, senderAddress)
	})
}

func createTestNewHeadsWebsocket(
	t *testing.T,
	h *Handler,
	blockID *SubscriptionBlockID,
) (SubscriptionID, net.Conn) {
	t.Helper()

	return createTestWebsocket(t, func(ctx context.Context) (SubscriptionID, *jsonrpc.Error) {
		return h.SubscribeNewHeads(ctx, blockID)
	})
}

func createTestWebsocket(
	t *testing.T,
	subscribe func(context.Context) (SubscriptionID, *jsonrpc.Error),
) (SubscriptionID, net.Conn) {
	t.Helper()

	serverConn, clientConn := net.Pipe()

	ctx, cancel := context.WithCancel(t.Context())
	// Create fakeConn embedding clientConn for net.Conn methods, using serverConn for writing
	fakeConn := &fakeConn{Conn: clientConn, w: serverConn, ctx: ctx}
	reqCtx, reqCancel := context.WithCancel(ctx)
	subCtx := context.WithValue(reqCtx, jsonrpc.ConnKey{}, fakeConn)
	id, rpcErr := subscribe(subCtx)
	reqCancel()
	require.Nil(t, rpcErr)

	t.Cleanup(func() {
		require.NoError(t, serverConn.Close())
		require.NoError(t, clientConn.Close())
		cancel()
		time.Sleep(100 * time.Millisecond)
	})

	// Return the same fakeConn instance so it can be reused for unsubscribe
	return id, fakeConn
}

func GetTestBlockWithCommitments(
	t *testing.T,
	client feeder.Reader,
	blockNumber uint64,
) (*core.Block, *core.BlockCommitments, *core.StateUpdate) {
	t.Helper()

	blockID := strconv.FormatUint(blockNumber, 10)
	blockWithStateUpdate, err := client.StateUpdateWithBlockAndSignature(t.Context(), blockID)
	require.NoError(t, err)

	adaptedState, err := sn2core.AdaptStateUpdate(blockWithStateUpdate.StateUpdate)
	require.NoError(t, err)
	adaptedBlock, err := sn2core.AdaptBlock(blockWithStateUpdate.Block, blockWithStateUpdate.Signature)
	require.NoError(t, err)

	commitments := &core.BlockCommitments{
		TransactionCommitment: blockWithStateUpdate.Block.TransactionCommitment,
		EventCommitment:       blockWithStateUpdate.Block.EventCommitment,
		ReceiptCommitment:     blockWithStateUpdate.Block.ReceiptCommitment,
		StateDiffCommitment:   blockWithStateUpdate.Block.StateDiffCommitment,
		StateDiffLength:       adaptedState.StateDiff.Length(),
	}

	return adaptedBlock, commitments, adaptedState
}

// newBlockWithBloom wraps a block with its event bloom filter for feed tests.
func newBlockWithBloom(block *core.Block) *core.WithBloom[*core.Block] {
	return &core.WithBloom[*core.Block]{Value: block, Bloom: core.EventsBloom(block.Receipts)}
}

func newPreConfirmedWithBloom(
	preConfirmed *pending.PreConfirmed,
) *core.WithBloom[*pending.PreConfirmed] {
	withBloom := pending.NewPreConfirmedWithBloom(preConfirmed)
	return &withBloom
}

// limitedConn is a fakeConn that also caps its subscriptions, which is what a
// real websocket connection does. Equal is redeclared because fakeConn's asserts
// on *fakeConn and would not recognise this type, and Unsubscribe compares the
// stored connection to the caller's.
type limitedConn struct {
	*fakeConn
	held atomic.Int64
	max  int64
}

func (lc *limitedConn) Equal(other jsonrpc.Conn) bool {
	other2, ok := other.(*limitedConn)
	if !ok {
		return false
	}
	return lc.w == other2.w
}

func (lc *limitedConn) TryAcquireSubscription() bool {
	for {
		held := lc.held.Load()
		if held >= lc.max {
			return false
		}
		if lc.held.CompareAndSwap(held, held+1) {
			return true
		}
	}
}

func (lc *limitedConn) ReleaseSubscription() {
	lc.held.Add(-1)
}

func TestSubscribeRespectsConnectionLimit(t *testing.T) {
	logger := log.NewNopZapLogger()
	client := feeder.NewTestClient(t, &networks.Sepolia)
	block1, commitments1, _ := GetTestBlockWithCommitments(t, client, 56377)
	adaptedHeader := AdaptBlockHeader(block1.Header, commitments1)

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)
	mockChain := mocks.NewMockReader(mockCtrl)
	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()
	handler := New(mockChain, newFakeSyncer(), nil, logger)

	mockChain.EXPECT().Height().Return(block1.Number, nil).Times(3)
	mockChain.EXPECT().BlockHeaderByNumber(block1.Number).Return(block1.Header, nil).Times(2)
	mockChain.EXPECT().BlockCommitmentsByNumber(block1.Number).Return(commitments1, nil).Times(2)

	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() {
		require.NoError(t, serverConn.Close())
		require.NoError(t, clientConn.Close())
	})

	connCtx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	conn := &limitedConn{
		fakeConn: &fakeConn{Conn: clientConn, w: serverConn, ctx: connCtx},
		max:      1,
	}
	ctx := context.WithValue(connCtx, jsonrpc.ConnKey{}, conn)

	blockIDLatest := BlockIDLatest()
	subBlockID := (*SubscriptionBlockID)(&blockIDLatest)

	subID, rpcErr := handler.SubscribeNewHeads(ctx, subBlockID)
	require.Nil(t, rpcErr)
	assertNextHead(t, clientConn, subID, &adaptedHeader)
	assert.Equal(t, int64(1), conn.held.Load())

	_, rpcErr = handler.SubscribeNewHeads(ctx, subBlockID)
	assert.Equal(t, rpccore.ErrTooManySubscriptions, rpcErr)
	assert.Equal(t, int64(1), conn.held.Load(), "a refused call must not take a slot")

	ok, rpcErr := handler.Unsubscribe(ctx, string(subID))
	require.Nil(t, rpcErr)
	require.True(t, ok)
	assert.Equal(t, int64(0), conn.held.Load(), "the slot is free once Unsubscribe returns")

	subID, rpcErr = handler.SubscribeNewHeads(ctx, subBlockID)
	require.Nil(t, rpcErr)
	assertNextHead(t, clientConn, subID, &adaptedHeader)
}

func TestSubscribeRespectsMemoryLimit(t *testing.T) {
	// Fits one subscription without a filter, with no room for a filter
	newLimiter := func() *rpccore.SubscriptionMemoryLimiter {
		return rpccore.NewSubscriptionMemoryLimiter(rpccore.SubscriptionBaseSize + 1)
	}

	t.Run("filter counts toward the charge", func(t *testing.T) {
		handler := New(nil, nil, nil, log.NewNopZapLogger()).WithSubscriptionMemoryLimiter(newLimiter())
		conn := &limitedConn{fakeConn: &fakeConn{w: io.Discard, ctx: t.Context()}, max: 10}
		ctx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, conn)

		_, rpcErr := handler.SubscribeNewTransactionReceipts(ctx, nil, []felt.Address{{}})
		assert.Equal(t, rpccore.ErrSubscriptionMemoryExhausted, rpcErr)
		assert.Equal(t, int64(0), conn.held.Load(), "a refused call must return its connection slot")
	})

	t.Run("memory returned on unsubscribe", func(t *testing.T) {
		client := feeder.NewTestClient(t, &networks.Sepolia)
		block1, commitments1, _ := GetTestBlockWithCommitments(t, client, 56377)
		adaptedHeader := AdaptBlockHeader(block1.Header, commitments1)

		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)
		mockChain := mocks.NewMockReader(mockCtrl)
		mockChain.EXPECT().L1HeadsSource().Return(
			broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
		).AnyTimes()
		handler := New(mockChain, newFakeSyncer(), nil, log.NewNopZapLogger()).
			WithSubscriptionMemoryLimiter(newLimiter())

		mockChain.EXPECT().Height().Return(block1.Number, nil).Times(3)
		mockChain.EXPECT().BlockHeaderByNumber(block1.Number).Return(block1.Header, nil).Times(2)
		mockChain.EXPECT().BlockCommitmentsByNumber(block1.Number).Return(commitments1, nil).Times(2)

		serverConn, clientConn := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn.Close())
			require.NoError(t, clientConn.Close())
		})

		connCtx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		conn := &limitedConn{
			fakeConn: &fakeConn{Conn: clientConn, w: serverConn, ctx: connCtx},
			max:      10,
		}
		ctx := context.WithValue(connCtx, jsonrpc.ConnKey{}, conn)

		blockIDLatest := BlockIDLatest()
		subBlockID := (*SubscriptionBlockID)(&blockIDLatest)

		subID, rpcErr := handler.SubscribeNewHeads(ctx, subBlockID)
		require.Nil(t, rpcErr)
		assertNextHead(t, clientConn, subID, &adaptedHeader)

		_, rpcErr = handler.SubscribeNewHeads(ctx, subBlockID)
		assert.Equal(t, rpccore.ErrSubscriptionMemoryExhausted, rpcErr)
		assert.Equal(t, int64(1), conn.held.Load())

		// Unsubscribe waits for the subscription goroutine, which releases the memory on exit
		ok, rpcErr := handler.Unsubscribe(ctx, string(subID))
		require.Nil(t, rpcErr)
		require.True(t, ok)

		subID, rpcErr = handler.SubscribeNewHeads(ctx, subBlockID)
		require.Nil(t, rpcErr)
		assertNextHead(t, clientConn, subID, &adaptedHeader)
	})
}
