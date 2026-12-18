package rpcv9

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NethermindEth/juno/adapters/adaptfeeder/adaptfeedertest"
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
	"github.com/coder/websocket"
	"github.com/sourcegraph/conc/pool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

var emptyCommitments = core.BlockCommitments{}

// mustNewChain builds a pre_confirmed ChainReader from statically valid test
// entries, failing the test if NewChain rejects them.
func mustNewChain(t *testing.T, entries ...*pending.PreConfirmed) preconfirmed.ChainReader {
	t.Helper()
	chain, err := preconfirmed.NewChain(entries...)
	require.NoError(t, err)
	return chain
}

type fakeConn struct {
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

// fakeSyncer exposes broadcaster hubs as the sync.Reader stream sources and holds
// a publisher per stream so tests can inject values via fs.newHeads.Send(...) etc.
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

	newHeadsPub := newHeadsHub.NewPublisher()
	reorgsPub := reorgsHub.NewPublisher()
	preConfirmedPub := preConfirmedHub.NewPublisher()

	return &fakeSyncer{
		newHeadsHub:     newHeadsHub,
		reorgsHub:       reorgsHub,
		preConfirmedHub: preConfirmedHub,
		newHeads:        newHeadsPub,
		reorgs:          reorgsPub,
		preConfirmed:    preConfirmedPub,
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
		fromAddr := felt.NewFromBytes[felt.Address]([]byte("from_address"))

		serverConn, _ := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn.Close())
		})

		subCtx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, &fakeConn{w: serverConn})

		id, rpcErr := handler.SubscribeEvents(subCtx, fromAddr, keys, nil, nil)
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
		fromAddr := felt.NewFromBytes[felt.Address]([]byte("from_address"))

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

			id, rpcErr := handler.SubscribeEvents(subCtx, fromAddr, keys, &blockID, nil)
			assert.Zero(t, id)
			assert.Equal(t, rpccore.ErrTooManyBlocksBack, rpcErr)
		})

		t.Run("head is more than 1024", func(t *testing.T) {
			mockChain.EXPECT().Height().Return(uint64(2024), nil)

			id, rpcErr := handler.SubscribeEvents(subCtx, fromAddr, keys, &blockID, nil)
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
	b2WithBloom := newBlockWithBloom(b2)
	b3 := adaptfeedertest.Block(t, client, 56379)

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

	b2PreConfirmedPartial := createTestPreConfirmed(t, b2, 3)
	b2PreConfirmedPartialWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedPartial)
	b2PreConfirmedExtended := createTestPreConfirmed(t, b2, 6)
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

	b3PreConfirmedPartial := createTestPreConfirmed(t, b3, len(b3.Transactions)-1)
	b3PreConfirmedPartialWithBloom := newPreConfirmedWithBloom(&b3PreConfirmedPartial)
	b3PreConfirmedFull := createTestPreConfirmed(t, b3, len(b3.Transactions))
	b3PreConfirmedFullWithBloom := newPreConfirmedWithBloom(&b3PreConfirmedFull)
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
	targetAddr, err := felt.NewFromString[felt.Address](
		"0x246ff8c7b475ddfb4cb5035867cba76025f08b22938e5684c18c2ab9d9f36d3",
	)
	require.NoError(t, err)
	b1FilteredByAddr, b1EmittedByAddr := createTestEvents(
		t,
		b1,
		targetAddr,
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
		targetAddr,
		keys,
		TxnAcceptedOnL2,
	)

	b2PreConfirmedPartialFilteredByAddrAndKey,
		b2PreConfirmedPartialEmittedByAddrAndKey := createTestEvents(
		t,
		b2PreConfirmedPartial.Block,
		targetAddr,
		keys,
		TxnPreConfirmed,
	)

	_, b2PreConfirmedExtendedEmittedByAddrAndKey := createTestEvents(
		t,
		b2PreConfirmedExtended.Block,
		targetAddr,
		keys,
		TxnPreConfirmed,
	)

	_, b2EmittedByAddrAndKey := createTestEvents(
		t,
		b2,
		targetAddr,
		keys,
		TxnAcceptedOnL2,
	)

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockChain := mocks.NewMockReader(mockCtrl)
	mockSyncer := mocks.NewMockSyncReader(mockCtrl)
	mockEventFilterer := mocks.NewMockEventFilterer(mockCtrl)
	mockChain.EXPECT().EventFilter(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(mockEventFilterer, nil).AnyTimes()
	mockEventFilterer.EXPECT().SetRangeEndBlockByNumber(gomock.Any(), gomock.Any()).
		Return(nil).AnyTimes()
	mockEventFilterer.EXPECT().Close().AnyTimes()

	newHeadsHub := broadcaster.New[*core.WithBloom[*core.Block]](
		broadcaster.WithKind(broadcastertestutils.Kind()),
	)
	preConfirmedHub := broadcaster.New[*core.WithBloom[*pending.PreConfirmed]](
		broadcaster.WithKind(broadcastertestutils.Kind()),
	)
	mockSyncer.EXPECT().NewHeadsSource().Return(newHeadsHub).AnyTimes()
	mockSyncer.EXPECT().ReorgsSource().Return(
		broadcaster.New[*sync.ReorgBlockRange](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()
	mockSyncer.EXPECT().PreConfirmedSource().Return(preConfirmedHub).AnyTimes()
	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()

	newHeadsPub := newHeadsHub.NewPublisher()
	preConfirmedPub := preConfirmedHub.NewPublisher()

	handler := New(mockChain, mockSyncer, nil, logger)
	handler.initSubscribables()

	type stepInfo struct {
		description string
		setupMocks  func()
		notify      func()
		expect      [][]SubscriptionEmittedEvent
	}

	type testCase struct {
		description    string
		blockID        *SubscriptionBlockID
		finalityStatus *TxnFinalityStatusWithoutL1
		keys           [][]felt.Felt
		fromAddr       *felt.Address
		steps          []stepInfo
		setupMocks     func()
	}

	basicSubscription := testCase{
		description: "Events from new blocks - default status",
		blockID:     nil,
		keys:        nil,
		fromAddr:    nil,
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
					preConfirmedPub.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{},
			},
			{
				description: "on pre_confirmed block update, without duplicates",
				notify: func() {
					preConfirmedPub.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{},
			},
			{
				description: "on new head",
				notify: func() {
					newHeadsPub.Send(b2WithBloom)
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
		fromAddr:       nil,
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
					preConfirmedPub.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedPartialEmitted,
				},
			},
			{
				description: "on pre_confirmed block update, without duplicates",
				notify: func() {
					preConfirmedPub.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedExtendedEmitted[len(b2PreConfirmedPartialEmitted):],
				},
			},
			{
				description: "on new head",
				notify: func() {
					newHeadsPub.Send(b2WithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{b2Emitted},
			},
		},
	}

	eventsFromHistoricalBlocks := testCase{
		description: "Events from historical blocks - default status, events from 2 block",
		blockID:     new(SubscriptionBlockID(BlockIDFromNumber(b1.Number))),
		keys:        nil,
		fromAddr:    nil,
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
		fromAddr:    nil,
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
		targetAddr,
		nil,
		TxnPreConfirmed,
	)

	_, b2PreConfirmedExtendedEmittedByAddr := createTestEvents(
		t,
		b2PreConfirmedExtended.Block,
		targetAddr,
		nil,
		TxnPreConfirmed,
	)

	_, b2EmittedByAddr := createTestEvents(
		t,
		b2,
		targetAddr,
		nil,
		TxnAcceptedOnL2,
	)

	eventsWithFromAddressAndPreConfirmed := testCase{ //nolint:dupl // params and return values are different
		description:    "Events with from_address filter, finality PRE_CONFIRMED",
		blockID:        nil,
		finalityStatus: new(TxnFinalityStatusWithoutL1(TxnPreConfirmed)),
		fromAddr:       targetAddr,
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
					preConfirmedPub.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedExtendedEmittedByAddr[len(b2PreConfirmedPartialEmittedByAddr):],
				},
			},
			{
				description: "on new head",
				notify: func() {
					newHeadsPub.Send(b2WithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{b2EmittedByAddr},
			},
		},
	}

	eventsWithAllFilterAndPreConfirmed := testCase{ //nolint:dupl // params and return values are different
		description:    "Events with from_address and key, finality PRE_CONFIRMED",
		blockID:        nil,
		finalityStatus: new(TxnFinalityStatusWithoutL1(TxnPreConfirmed)),
		fromAddr:       targetAddr,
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
					preConfirmedPub.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedExtendedEmittedByAddrAndKey[len(b2PreConfirmedPartialEmittedByAddrAndKey):],
				},
			},
			{
				description: "on new head",
				notify: func() {
					newHeadsPub.Send(b2WithBloom)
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
					preConfirmedPub.Send(b2PreConfirmedPartialWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedPartialEmitted,
				},
			},
			{
				description: "on pre_confirmed block update, without duplicates",
				notify: func() {
					preConfirmedPub.Send(b2PreConfirmedExtendedWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedExtendedEmitted[len(b2PreConfirmedPartialEmitted):],
				},
			},
			{
				description: "stale snapshot of the round, nothing sent",
				notify: func() {
					preConfirmedPub.Send(b2PreConfirmedPartialWithBloom)
				},
			},
			{
				description: "new round at the same height re-emits",
				notify: func() {
					newRound := b2PreConfirmedExtended
					newRound.BlockIdentifier = "round-2"
					preConfirmedPub.Send(newPreConfirmedWithBloom(&newRound))
				},
				expect: [][]SubscriptionEmittedEvent{
					b2PreConfirmedExtendedEmitted,
				},
			},
			{
				description: "new pre_confirmed block",
				notify: func() {
					preConfirmedPub.Send(b3PreConfirmedPartialWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{b3PreConfirmedPartialEmitted},
			},
			{
				description: "pre_confirmed update - without duplicates",
				notify: func() {
					preConfirmedPub.Send(b3PreConfirmedFullWithBloom)
				},
				expect: [][]SubscriptionEmittedEvent{
					b3PreConfirmedFullEmitted[len(b3PreConfirmedPartialEmitted):],
				},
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
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			if tc.setupMocks != nil {
				tc.setupMocks()
			}
			subID, conn := createTestEventsWebsocket(
				t,
				handler,
				tc.fromAddr,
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
		subscribeTxStatusTimeout, subscribeTxStatusTickerDuration = 100*time.Millisecond, 10*time.Millisecond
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
			assertNextTxnStatus(t, conn, id, txHash, TxnStatusAcceptedOnL2, TxnFailure, "some error")
		})
		t.Run("accepted on L1", func(t *testing.T) {
			txHash, err := felt.NewFromString[felt.TransactionHash]("0x1010")
			require.NoError(t, err)

			mockChain.EXPECT().BlockNumberAndIndexByTxHash(
				txHash,
			).Return(uint64(0), uint64(0), db.ErrKeyNotFound).Times(2)
			id, conn := createTestTxStatusWebsocket(t, handler, txHash)
			assertNextTxnStatus(t, conn, id, txHash, TxnStatusAcceptedOnL1, TxnSuccess, "")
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
		preConfirmedHub := broadcaster.New[*core.WithBloom[*pending.PreConfirmed]](
			broadcaster.WithKind(broadcastertestutils.Kind()),
		)
		l1HeadHub := broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind()))
		mockSyncer.EXPECT().NewHeadsSource().Return(newHeadsHub).AnyTimes()
		mockSyncer.EXPECT().ReorgsSource().Return(
			broadcaster.New[*sync.ReorgBlockRange](broadcaster.WithKind(broadcastertestutils.Kind())),
		).AnyTimes()
		mockSyncer.EXPECT().PreConfirmedSource().Return(preConfirmedHub).AnyTimes()
		mockChain.EXPECT().L1HeadsSource().Return(l1HeadHub).AnyTimes()

		newHeadsPub := newHeadsHub.NewPublisher()
		preConfirmedPub := preConfirmedHub.NewPublisher()
		l1HeadPub := l1HeadHub.NewPublisher()

		handler.initSubscribables()

		block := adaptfeedertest.Block(t, client, 38748)

		txToBroadcast := BroadcastedTransaction{Transaction: AdaptTransaction(block.Transactions[0])}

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
		mockChain.EXPECT().BlockNumberAndIndexByTxHash(txHash).Return(
			uint64(0), uint64(0), db.ErrKeyNotFound,
		).Times(2)
		mockSyncer.EXPECT().ReadPreConfirmedChain().
			Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound)
		mockSyncer.EXPECT().RequestPreConfirmedChain().
			Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound).Times(1)

		id, conn := createTestTxStatusWebsocket(t, handler, txHash)

		assertNextTxnStatus(t, conn, id, txHash, TxnStatusReceived, UnknownExecution, "")

		// PreConfirmed Status
		rpcTx := AdaptTransaction(block.Transactions[0])
		rpcTx.Hash = txHash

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
		mockSyncer.EXPECT().ReadPreConfirmedChain().Return(mustNewChain(t, preConfirmed), nil)
		preConfirmedPub.Send(newPreConfirmedWithBloom(preConfirmed))
		assertNextTxnStatus(t, conn, id, txHash, TxnStatusPreConfirmed, TxnSuccess, "")

		// Accepted on l2 Status. The stored chain now starts above the committed block.
		chainAboveBlock := mustNewChain(t, &pending.PreConfirmed{
			Block: &core.Block{Header: &core.Header{Number: block.Number + 1}},
		})
		mockSyncer.EXPECT().ReadPreConfirmedChain().Return(chainAboveBlock, nil)
		mockChain.EXPECT().BlockNumberAndIndexByTxHash(
			txHash,
		).Return(block.Number, uint64(0), nil)
		mockChain.EXPECT().TransactionExecutionStatusByBlockNumberAndIndex(
			block.Number, uint64(0),
		).Return(core.TransactionExecutionStatus{
			Reverted:     block.Receipts[0].Reverted,
			RevertReason: block.Receipts[0].RevertReason,
		}, nil)
		mockChain.EXPECT().L1Head().Return(core.L1Head{}, db.ErrKeyNotFound)

		newHeadsPub.Send(newBlockWithBloom(block))
		assertNextTxnStatus(t, conn, id, txHash, TxnStatusAcceptedOnL2, TxnSuccess, "")

		l1Head := core.L1Head{BlockNumber: block.Number}
		mockSyncer.EXPECT().ReadPreConfirmedChain().Return(chainAboveBlock, nil)
		mockChain.EXPECT().BlockNumberAndIndexByTxHash(
			txHash,
		).Return(block.Number, uint64(0), nil)
		mockChain.EXPECT().TransactionExecutionStatusByBlockNumberAndIndex(
			block.Number, uint64(0),
		).Return(core.TransactionExecutionStatus{
			Reverted:     block.Receipts[0].Reverted,
			RevertReason: block.Receipts[0].RevertReason,
		}, nil)
		mockChain.EXPECT().L1Head().Return(l1Head, nil)
		l1HeadPub.Send(&l1Head)
		assertNextTxnStatus(t, conn, id, txHash, TxnStatusAcceptedOnL1, TxnSuccess, "")
	})
}

func TestSubscribeNewHeads(t *testing.T) {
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

	t.Run("new block is received", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)

		mockChain := mocks.NewMockReader(mockCtrl)
		syncer := newFakeSyncer()

		mockChain.EXPECT().Height().Return(uint64(0), nil)
		mockChain.EXPECT().BlockHeaderByNumber(uint64(0)).Return(&core.Header{}, nil)
		mockChain.EXPECT().L1HeadsSource().Return(
			broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
		).AnyTimes()

		handler, server := setupRPC(t, mockChain, syncer)
		conn := createWsConn(t, ctx, server)

		id := "1"
		handler.WithIDGen(func() string { return id })

		got := sendWsMessage(t, ctx, conn, subMsg("starknet_subscribeNewHeads"))
		require.Equal(t, subResp(id), got)

		// Ignore the first mock header
		_, _, err := conn.Read(ctx)
		require.NoError(t, err)

		// Simulate a new block
		syncer.newHeads.Send(newBlockWithBloom(testHeadBlock(t)))

		// Receive a block header.
		_, headerGot, err := conn.Read(ctx)
		require.NoError(t, err)
		require.Equal(t, newHeadsResponse(id), string(headerGot))
	})
}

func TestSubscribeNewHeadsHistorical(t *testing.T) {
	client := feeder.NewTestClient(t, &networks.Mainnet)

	block0 := adaptfeedertest.Block(t, client, 0)
	stateUpdate0 := adaptfeedertest.StateUpdate(t, client, 0)

	testDB := memory.New()
	chain := blockchain.New(
		testDB,
		&networks.Mainnet,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	assert.NoError(t, chain.Store(
		block0, &emptyCommitments, stateUpdate0, nil, core.EventsBloom(block0.Receipts),
	))

	chain = blockchain.New(
		testDB,
		&networks.Mainnet,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	syncer := newFakeSyncer()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	handler, server := setupRPC(t, chain, syncer)

	conn := createWsConn(t, ctx, server)

	id := "1"
	handler.WithIDGen(func() string { return id })

	subMsg := `{"jsonrpc":"2.0","id":"1","method":"starknet_subscribeNewHeads", "params":{"block_id":{"block_number":0}}}`
	got := sendWsMessage(t, ctx, conn, subMsg)
	require.Equal(t, subResp(id), got)

	// Check block 0 content
	want := `{"jsonrpc":"2.0","method":"starknet_subscriptionNewHeads","params":{"result":{"block_hash":"0x47c3637b57c2b079b93c61539950c17e868a28f46cdef28f88521067f21e943","parent_hash":"0x0","block_number":0,"new_root":"0x21870ba80540e7831fb21c591ee93481f5ae1bb71ff85a86ddd465be4eddee6","timestamp":1637069048,"sequencer_address":"0x0","l1_gas_price":{"price_in_fri":"0x0","price_in_wei":"0x0"},"l1_data_gas_price":{"price_in_fri":"0x0","price_in_wei":"0x0"},"l1_da_mode":"CALLDATA","starknet_version":"","l2_gas_price":{"price_in_fri":"0x0","price_in_wei":"0x0"}},"subscription_id":"%s"}}`
	want = fmt.Sprintf(want, id)
	_, block0Got, err := conn.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, want, string(block0Got))

	// Simulate a new block
	syncer.newHeads.Send(newBlockWithBloom(testHeadBlock(t)))

	// Check new block content
	_, newBlockGot, err := conn.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, newHeadsResponse(id), string(newBlockGot))
}

func TestSubscribeNewHeadsHistoricalByHash(t *testing.T) {
	client := feeder.NewTestClient(t, &networks.Mainnet)

	block0 := adaptfeedertest.Block(t, client, 0)
	stateUpdate0 := adaptfeedertest.StateUpdate(t, client, 0)

	testDB := memory.New()
	chain := blockchain.New(
		testDB,
		&networks.Mainnet,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	assert.NoError(t, chain.Store(
		block0, &emptyCommitments, stateUpdate0, nil, core.EventsBloom(block0.Receipts),
	))

	chain = blockchain.New(
		testDB,
		&networks.Mainnet,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	syncer := newFakeSyncer()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	handler, server := setupRPC(t, chain, syncer)

	conn := createWsConn(t, ctx, server)

	id := "1"
	handler.WithIDGen(func() string { return id })

	// Subscribe with block0's hash: the handler resolves it to its block
	// number and replays from there.
	subMsg := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":"1","method":"starknet_subscribeNewHeads",`+
			` "params":{"block_id":{"block_hash":"%s"}}}`,
		block0.Hash,
	)
	got := sendWsMessage(t, ctx, conn, subMsg)
	require.Equal(t, subResp(id), got)

	// The first streamed header is block 0, the block the hash resolves to.
	_, block0Got, err := conn.Read(ctx)
	require.NoError(t, err)

	var resp struct {
		Params struct {
			Result struct {
				BlockHash   *felt.Felt `json:"block_hash"`
				BlockNumber uint64     `json:"block_number"`
			} `json:"result"`
			SubscriptionID string `json:"subscription_id"`
		} `json:"params"`
	}
	require.NoError(t, json.Unmarshal(block0Got, &resp))
	assert.Equal(t, block0.Hash, resp.Params.Result.BlockHash)
	assert.Equal(t, block0.Number, resp.Params.Result.BlockNumber)
	assert.Equal(t, id, resp.Params.SubscriptionID)
}

func TestMultipleSubscribeNewHeadsAndUnsubscribe(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	mockChain := mocks.NewMockReader(mockCtrl)
	syncer := newFakeSyncer()

	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()

	handler, server := setupRPC(t, mockChain, syncer)

	mockChain.EXPECT().Height().Return(uint64(0), nil).Times(2)
	mockChain.EXPECT().BlockHeaderByNumber(uint64(0)).Return(&core.Header{}, nil).Times(2)

	ws := jsonrpc.NewWebsocket(server, nil, log.NewNopZapLogger())
	httpSrv := httptest.NewServer(ws)

	conn1, _, err := websocket.Dial(ctx, httpSrv.URL, nil) //nolint:bodyclose
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn1.Close(websocket.StatusNormalClosure, ""))
	})

	conn2, _, err := websocket.Dial(ctx, httpSrv.URL, nil) //nolint:bodyclose
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn2.Close(websocket.StatusNormalClosure, ""))
	})

	firstID := "1"
	secondID := "2"

	handler.WithIDGen(func() string { return firstID })
	firstGot := sendWsMessage(t, ctx, conn1, subMsg("starknet_subscribeNewHeads"))
	require.NoError(t, err)
	require.Equal(t, subResp(firstID), firstGot)

	handler.WithIDGen(func() string { return secondID })
	secondGot := sendWsMessage(t, ctx, conn2, subMsg("starknet_subscribeNewHeads"))
	require.NoError(t, err)
	require.Equal(t, subResp(secondID), secondGot)

	// Ignore the first mock header
	_, _, err = conn1.Read(ctx)
	require.NoError(t, err)
	_, _, err = conn2.Read(ctx)
	require.NoError(t, err)

	// Simulate a new block
	syncer.newHeads.Send(newBlockWithBloom(testHeadBlock(t)))

	// Receive a block header.
	_, firstHeaderGot, err := conn1.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, newHeadsResponse(firstID), string(firstHeaderGot))

	_, secondHeaderGot, err := conn2.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, newHeadsResponse(secondID), string(secondHeaderGot))

	// Unsubscribe
	unsubMsg := `{"jsonrpc":"2.0","id":"1","method":"starknet_unsubscribe","params":[%s]}`
	require.NoError(
		t, conn1.Write(ctx, websocket.MessageBinary, fmt.Appendf([]byte{}, unsubMsg, firstID)),
	)
	require.NoError(
		t, conn2.Write(ctx, websocket.MessageBinary, fmt.Appendf([]byte{}, unsubMsg, secondID)),
	)
}

func TestSubscriptionReorg(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockChain := mocks.NewMockReader(mockCtrl)
	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()
	mockChain.EXPECT().L1Head().Return(core.L1Head{BlockNumber: 0}, nil)
	syncer := newFakeSyncer()
	handler, server := setupRPC(t, mockChain, syncer)

	testCases := []struct {
		name            string
		subscribeMethod string
		ignoreFirst     bool
	}{
		{
			name:            "reorg event in starknet_subscribeNewHeads",
			subscribeMethod: "starknet_subscribeNewHeads",
			ignoreFirst:     true,
		},
		{
			name:            "reorg event in starknet_subscribeEvents",
			subscribeMethod: "starknet_subscribeEvents",
			ignoreFirst:     false,
		},
		{
			name:            "reorg event in starknet_subscribeNewTransactionReceipts",
			subscribeMethod: "starknet_subscribeNewTransactionReceipts",
			ignoreFirst:     false,
		},
		{
			name:            "reorg event in starknet_subscribeNewTransactions",
			subscribeMethod: "starknet_subscribeNewTransactions",
			ignoreFirst:     false,
		},
		// TODO: test reorg event in TransactionStatus
	}

	mockEventFilterer := mocks.NewMockEventFilterer(mockCtrl)
	mockEventFilterer.EXPECT().SetRangeEndBlockByNumber(gomock.Any(), gomock.Any()).
		Return(nil).AnyTimes()
	mockEventFilterer.EXPECT().Events(gomock.Any(), gomock.Any()).
		Return(nil, blockchain.ContinuationToken{}, nil).AnyTimes()
	mockEventFilterer.EXPECT().Close().Return(nil).AnyTimes()

	mockChain.EXPECT().Height().Return(uint64(0), nil).Times(2)
	mockChain.EXPECT().BlockHeaderByNumber(uint64(0)).Return(&core.Header{}, nil)
	mockChain.EXPECT().EventFilter(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(mockEventFilterer, nil).AnyTimes()

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			conn := createWsConn(t, ctx, server)

			id := "1"
			handler.WithIDGen(func() string { return id })

			got := sendWsMessage(t, ctx, conn, subMsg(tc.subscribeMethod))
			require.Equal(t, subResp(id), got)

			if tc.ignoreFirst {
				_, _, err := conn.Read(ctx)
				require.NoError(t, err)
			}

			// Simulate a reorg
			syncer.reorgs.Send(&sync.ReorgBlockRange{
				StartBlockHash: felt.NewUnsafeFromString[felt.Felt](
					"0x4e1f77f39545afe866ac151ac908bd1a347a2a8a7d58bef1276db4f06fdf2f6",
				),
				StartBlockNum: 0,
				EndBlockHash: felt.NewUnsafeFromString[felt.Felt](
					"0x34e815552e42c5eb5233b99de2d3d7fd396e575df2719bf98e7ed2794494f86",
				),
				EndBlockNum: 2,
			})

			// Receive reorg event
			expectedRes := `{"jsonrpc":"2.0","method":"starknet_subscriptionReorg","params":{"result":{"starting_block_hash":"0x4e1f77f39545afe866ac151ac908bd1a347a2a8a7d58bef1276db4f06fdf2f6","starting_block_number":0,"ending_block_hash":"0x34e815552e42c5eb5233b99de2d3d7fd396e575df2719bf98e7ed2794494f86","ending_block_number":2},"subscription_id":"%s"}}`
			want := fmt.Sprintf(expectedRes, id)
			_, reorgGot, err := conn.Read(ctx)
			require.NoError(t, err)
			require.Equal(t, want, string(reorgGot))
		})
	}
}

func TestSubscribeNewTransactions(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockChain := mocks.NewMockReader(mockCtrl)
	syncer := newFakeSyncer()
	mockChain.EXPECT().L1HeadsSource().Return(
		broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
	).AnyTimes()
	handler, _ := setupRPC(t, mockChain, syncer)

	n := &networks.Sepolia
	client := feeder.NewTestClient(t, n)

	newHead1 := adaptfeedertest.Block(t, client, 56377)
	newHead1WithBloom := newBlockWithBloom(newHead1)

	newHead2 := adaptfeedertest.Block(t, client, 56378)
	newHead2WithBloom := newBlockWithBloom(newHead2)

	toTransactionsWithFinalityStatus := func(txs []core.Transaction, finalityStatus TxnStatusWithoutL1) []*SubscriptionNewTransaction {
		txsWithStatus := make([]*SubscriptionNewTransaction, len(txs))
		for i, txn := range txs {
			txsWithStatus[i] = &SubscriptionNewTransaction{
				Transaction:    AdaptTransaction(txn),
				FinalityStatus: finalityStatus,
			}
		}
		return txsWithStatus
	}

	partialPreConfirmedCount := 3
	extendedPreConfirmedCount := 6

	// Pre-confirmed blocks for block 56377
	b1PreConfirmedPartial := createTestPreConfirmed(t, newHead1, partialPreConfirmedCount)
	b1PreConfirmedPartialWithBloom := newPreConfirmedWithBloom(&b1PreConfirmedPartial)
	b1PreConfirmedExtended := createTestPreConfirmed(t, newHead1, extendedPreConfirmedCount)
	b1PreConfirmedExtendedWithBloom := newPreConfirmedWithBloom(&b1PreConfirmedExtended)
	b1PreConfirmedFull := createTestPreConfirmed(t, newHead1, len(newHead1.Transactions))
	b1PreConfirmedFullWithBloom := newPreConfirmedWithBloom(&b1PreConfirmedFull)

	// Pre-confirmed blocks for block 56378
	b2PreConfirmedPartial := createTestPreConfirmed(t, newHead2, partialPreConfirmedCount)
	b2PreConfirmedPartialWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedPartial)
	b2PreConfirmedExtended := createTestPreConfirmed(t, newHead2, extendedPreConfirmedCount)
	b2PreConfirmedExtendedWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedExtended)
	b2PreConfirmedFull := createTestPreConfirmed(t, newHead2, len(newHead2.Transactions))
	b2PreConfirmedFullWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedFull)

	type stepInfo struct {
		description string
		notify      func()
		expect      [][]*SubscriptionNewTransaction
	}

	type testCase struct {
		description   string
		statuses      []TxnStatusWithoutL1
		senderAddress []felt.Address
		steps         []stepInfo
	}

	// Only ACCEPTED_ON_L2 as default
	defaultFinality := testCase{
		description:   "Basic subcription - default finality status",
		statuses:      nil,
		senderAddress: nil,
		steps: []stepInfo{
			{
				description: "on new head receive all txs with ACCEPTED_ON_L2",
				notify: func() {
					syncer.newHeads.Send(newHead1WithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(newHead1.Transactions, TxnStatusWithoutL1(TxnStatusAcceptedOnL2)),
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
					),
				},
			},
			{
				description: "extended pre_confirmed streams new PRE_CONFIRMED txs without dup.",
				notify: func() {
					syncer.preConfirmed.Send(b1PreConfirmedFullWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						b1PreConfirmedFull.Block.Transactions[partialPreConfirmedCount:],
						TxnStatusWithoutL1(TxnStatusPreConfirmed),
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
					handler.receivedTransactionPub.Send(newHead2.Transactions[0])
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						newHead2.Transactions[:1],
						TxnStatusWithoutL1(TxnStatusReceived),
					),
				},
			},
			{
				description: "on new head receive all txs with ACCEPTED_ON_L2",
				notify: func() {
					syncer.newHeads.Send(newHead1WithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(newHead1.Transactions, TxnStatusWithoutL1(TxnStatusAcceptedOnL2)),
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
					),
				},
			},
		},
	}

	senderAddress := AdaptTransaction(newHead2.Transactions[0]).SenderAddress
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
					handler.receivedTransactionPub.Send(newHead2.Transactions[0])
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(
						newHead2.Transactions[:1],
						TxnStatusWithoutL1(TxnStatusReceived),
					),
				},
			},
			{
				description: "on new pre_confirmed full of preconfirmed",
				notify: func() {
					syncer.preConfirmed.Send(b2PreConfirmedFullWithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(senderTransactions, TxnStatusWithoutL1(TxnStatusPreConfirmed)),
				},
			},
			{
				description: "pre_confirmed becomes new head",
				notify: func() {
					syncer.newHeads.Send(newHead2WithBloom)
				},
				expect: [][]*SubscriptionNewTransaction{
					toTransactionsWithFinalityStatus(senderTransactions, TxnStatusWithoutL1(TxnAcceptedOnL2)),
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
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			subID, conn := createTestNewTransactionsWebsocket(t, handler, tc.statuses, tc.senderAddress)
			for _, step := range tc.steps {
				if step.notify != nil {
					step.notify()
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

	t.Run("Return error if too many addresses in filter", func(t *testing.T) { //nolint:dupl // not duplicate, similar test for different method
		addresses := make([]felt.Address, rpccore.MaxEventFilterKeys+1)

		serverConn, _ := net.Pipe()
		t.Cleanup(func() {
			require.NoError(t, serverConn.Close())
		})

		subCtx := context.WithValue(t.Context(), jsonrpc.ConnKey{}, &fakeConn{w: serverConn})

		id, rpcErr := handler.SubscribeNewTransactions(subCtx, nil, addresses)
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
	handler, _ := setupRPC(t, mockChain, syncer)

	n := &networks.Sepolia
	client := feeder.NewTestClient(t, n)

	newHead1 := adaptfeedertest.Block(t, client, 56377)
	newHead1WithBloom := newBlockWithBloom(newHead1)

	newHead2 := adaptfeedertest.Block(t, client, 56378)
	newHead2WithBloom := newBlockWithBloom(newHead2)

	type stepInfo struct {
		description string
		notify      func()
		expect      [][]TransactionReceiptWithBlockInfo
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
	b1PreConfirmedPartial := createTestPreConfirmed(t, newHead1, partialPreConfirmedCount)
	b1PreConfirmedPartialWithBloom := newPreConfirmedWithBloom(&b1PreConfirmedPartial)
	b1PreConfirmedExtended := createTestPreConfirmed(t, newHead1, extendedPreConfirmedCount)
	b1PreConfirmedExtendedWithBloom := newPreConfirmedWithBloom(&b1PreConfirmedExtended)

	b2PreConfirmedPartial := createTestPreConfirmed(t, newHead2, partialPreConfirmedCount)
	b2PreConfirmedPartialWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedPartial)
	b2PreConfirmedExtended := createTestPreConfirmed(t, newHead2, extendedPreConfirmedCount)
	b2PreConfirmedExtendedWithBloom := newPreConfirmedWithBloom(&b2PreConfirmedExtended)
	b2PreConfirmedFull := createTestPreConfirmed(t, newHead2, len(newHead2.Transactions))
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
					toAdaptedReceiptsWithFilter(newHead2, nil, TxnAcceptedOnL2),
				},
			},
		},
	}

	onlyPreConfirmed := testCase{
		description: "Basic subscription with only PRE_CONFIRMED status",
		statuses:    []TxnFinalityStatusWithoutL1{TxnFinalityStatusWithoutL1(TxnPreConfirmed)},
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

	senderAddress := AdaptTransaction(newHead2.Transactions[0]).SenderAddress
	senderFilter := []felt.Address{*senderAddress}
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

	testCases := []testCase{
		defaultFinalityStatus,
		allStatuses,
		allStatusesWithFilter,
		onlyPreConfirmed,
		receiptDeduplication,
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			subID, conn := createTestTransactionReceiptsWebsocket(t, handler, tc.senderAddress, tc.statuses)
			for _, step := range tc.steps {
				if step.notify != nil {
					step.notify()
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

	t.Run("Returns error if to many address in filter", func(t *testing.T) { //nolint:dupl // not duplicate, similar test for different method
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

func createWsConn(t *testing.T, ctx context.Context, server *jsonrpc.Server) *websocket.Conn {
	ws := jsonrpc.NewWebsocket(server, nil, log.NewNopZapLogger())
	httpSrv := httptest.NewServer(ws)

	conn, _, err := websocket.Dial(ctx, httpSrv.URL, nil) //nolint:bodyclose
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, conn.Close(websocket.StatusNormalClosure, ""))
	})

	return conn
}

func subResp(id string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","result":%q,"id":"1"}`, id)
}

func subMsg(method string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":"1","method":%q}`, method)
}

func testHeadBlock(t *testing.T) *core.Block {
	t.Helper()

	n := new(networks.Sepolia)
	client := feeder.NewTestClient(t, n)

	b1 := adaptfeedertest.Block(t, client, 56377)

	return b1
}

func newHeadsResponse(id string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","method":"starknet_subscriptionNewHeads","params":{"result":{"block_hash":"0x609e8ffabfdca05b5a2e7c1bd99fc95a757e7b4ef9186aeb1f301f3741458ce","parent_hash":"0x5d5e7c03c7ef4419c0847d7ae1d1079b6f91fa952ebdb20b74ca2e621017f02","block_number":56377,"new_root":"0x2a899e1200baa9b843cbfb65d63f4f746cec27f8edb42f8446ae349b532f8b3","timestamp":1712213818,"sequencer_address":"0x1176a1bd84444c89232ec27754698e5d2e7e1a7f1539f12027f28b23ec9f3d8","l1_gas_price":{"price_in_fri":"0x1d1a94a20000","price_in_wei":"0x4a817c800"},"l1_data_gas_price":{"price_in_fri":"0x2dfb78bf913d","price_in_wei":"0x6b85dda55"},"l1_da_mode":"BLOB","starknet_version":"0.13.1","l2_gas_price":{"price_in_fri":"0x0","price_in_wei":"0x0"}},"subscription_id":%q}}`, id)
}

// setupRPC creates a RPC handler that runs in a goroutine and a JSONRPC server that can be used to test subscriptions
func setupRPC(
	t *testing.T, chain blockchain.Reader, syncer sync.Reader,
) (*Handler, *jsonrpc.Server) {
	t.Helper()

	logger := log.NewNopZapLogger()
	receivedTxHub := broadcaster.New[core.Transaction](
		broadcaster.WithKind(broadcastertestutils.Kind()),
	)
	handler := New(chain, syncer, nil, logger).WithReceivedTransactionHub(receivedTxHub)

	// Build the per-stream Subscribables synchronously so they are fully written
	// before any subscription reads them (Run would do this in a goroutine, racing
	// with subscribe).
	handler.initSubscribables()

	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), logger)
	methods, _ := handler.methods()
	require.NoError(t, server.RegisterMethods(methods...))

	return handler, server
}

// sendWsMessage sends a message to a websocket connection and returns the response
func sendWsMessage(t *testing.T, ctx context.Context, conn *websocket.Conn, message string) string {
	t.Helper()

	err := conn.Write(ctx, websocket.MessageText, []byte(message))
	require.NoError(t, err)

	_, response, err := conn.Read(ctx)
	require.NoError(t, err)
	return string(response)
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

	assertNextMessage(t, conn, id, "starknet_subscriptionTransactionStatus", SubscriptionTransactionStatus{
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

func assertNextTransactions(t *testing.T, conn net.Conn, id SubscriptionID, transactions []*SubscriptionNewTransaction) {
	t.Helper()

	for _, txn := range transactions {
		assertNextMessage(t, conn, id, "starknet_subscriptionNewTransaction", txn)
	}
}

func createTestPreConfirmed(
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
			GlobalStateRoot:  b.GlobalStateRoot,
			SequencerAddress: b.SequencerAddress,
			TransactionCount: uint64(preConfirmedCount),
		},
	}

	preConfirmedBlock.Transactions = b.Transactions[:preConfirmedCount]
	preConfirmedBlock.Receipts = b.Receipts[:preConfirmedCount]
	preConfirmed.Block = &preConfirmedBlock
	return preConfirmed
}

func createTestEvents(
	t *testing.T,
	b *core.Block,
	fromAddress *felt.Address,
	keys [][]felt.Felt,
	finalityStatus TxnFinalityStatus,
) ([]blockchain.FilteredEvent, []SubscriptionEmittedEvent) {
	t.Helper()

	var addresses []felt.Address
	if fromAddress != nil {
		addresses = []felt.Address{*fromAddress}
	}
	eventMatcher := blockchain.NewEventMatcher(addresses, keys)
	var filtered []blockchain.FilteredEvent
	var responses []SubscriptionEmittedEvent
	for txIndex, receipt := range b.Receipts {
		for i, event := range receipt.Events {
			// todo: remove the cast to felt.Felt
			if fromAddress != nil && !event.From.Equal(fromAddress) {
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
					BlockNumber:     b.Number,
					BlockHash:       b.Hash,
					TransactionHash: receipt.TransactionHash,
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
	fromAddr *felt.Address,
	keys [][]felt.Felt,
	blockID *SubscriptionBlockID,
	finalityStatus *TxnFinalityStatusWithoutL1,
) (SubscriptionID, net.Conn) {
	t.Helper()

	return createTestWebsocket(t, func(ctx context.Context) (SubscriptionID, *jsonrpc.Error) {
		return h.SubscribeEvents(ctx, fromAddr, keys, blockID, finalityStatus)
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
	t *testing.T, h *Handler, finalityStatus []TxnStatusWithoutL1, senderAddress []felt.Address,
) (SubscriptionID, net.Conn) {
	t.Helper()

	return createTestWebsocket(t, func(ctx context.Context) (SubscriptionID, *jsonrpc.Error) {
		return h.SubscribeNewTransactions(ctx, finalityStatus, senderAddress)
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

func createTestWebsocket(t *testing.T, subscribe func(context.Context) (SubscriptionID, *jsonrpc.Error)) (SubscriptionID, net.Conn) {
	t.Helper()

	serverConn, clientConn := net.Pipe()

	ctx, cancel := context.WithCancel(t.Context())
	reqCtx, reqCancel := context.WithCancel(ctx)
	subCtx := context.WithValue(reqCtx, jsonrpc.ConnKey{}, &fakeConn{w: serverConn, ctx: ctx})
	id, rpcErr := subscribe(subCtx)
	reqCancel()
	require.Nil(t, rpcErr)

	t.Cleanup(func() {
		require.NoError(t, serverConn.Close())
		require.NoError(t, clientConn.Close())
		cancel()
		time.Sleep(100 * time.Millisecond)
	})

	return id, clientConn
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

func TestSubscribeRespectsMemoryLimit(t *testing.T) {
	// Fits one subscription without a filter, with no room for a filter
	newHandler := func(t *testing.T) *Handler {
		mockChain := mocks.NewMockReader(gomock.NewController(t))
		mockChain.EXPECT().L1HeadsSource().Return(
			broadcaster.New[*core.L1Head](broadcaster.WithKind(broadcastertestutils.Kind())),
		).AnyTimes()
		return New(mockChain, newFakeSyncer(), nil, log.NewNopZapLogger()).
			WithSubscriptionMemoryLimiter(
				rpccore.NewSubscriptionMemoryLimiter(rpccore.SubscriptionBaseSize + 1),
			)
	}
	newCtx := func(t *testing.T) context.Context {
		conn := &fakeConn{w: io.Discard, ctx: t.Context()}
		return context.WithValue(t.Context(), jsonrpc.ConnKey{}, conn)
	}

	t.Run("filter counts toward the charge", func(t *testing.T) {
		handler, ctx := newHandler(t), newCtx(t)
		_, rpcErr := handler.SubscribeNewTransactionReceipts(ctx, nil, []felt.Address{{}})
		assert.Equal(t, rpccore.ErrSubscriptionMemoryExhausted, rpcErr)
	})

	t.Run("memory returned on unsubscribe", func(t *testing.T) {
		handler, ctx := newHandler(t), newCtx(t)
		subID, rpcErr := handler.SubscribeNewTransactions(ctx, nil, nil)
		require.Nil(t, rpcErr)

		_, rpcErr = handler.SubscribeNewTransactions(ctx, nil, nil)
		assert.Equal(t, rpccore.ErrSubscriptionMemoryExhausted, rpcErr)

		// Unsubscribe waits for the subscription goroutine, which releases the memory on exit
		ok, rpcErr := handler.Unsubscribe(ctx, string(subID))
		require.Nil(t, rpcErr)
		require.True(t, ok)

		_, rpcErr = handler.SubscribeNewTransactions(ctx, nil, nil)
		require.Nil(t, rpcErr)
	})
}
