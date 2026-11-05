package sequencer

import (
	"context"
	"errors"
	syncLock "sync"
	"time"

	"github.com/NethermindEth/juno/broadcaster"
	"github.com/NethermindEth/juno/builder"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	"github.com/NethermindEth/juno/mempool"
	"github.com/NethermindEth/juno/plugin"
	"github.com/NethermindEth/juno/service"
	"github.com/NethermindEth/juno/sync"
	"github.com/NethermindEth/juno/sync/preconfirmed"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/juno/vm"
	"github.com/consensys/gnark-crypto/ecc/stark-curve/ecdsa"
	"go.uber.org/zap"
)

var (
	_                     service.Service = (*Sequencer)(nil)
	_                     sync.Reader     = (*Sequencer)(nil)
	NumTxnsToBatchExecute                 = 10
)

type Sequencer struct {
	builder          *builder.Builder
	buildState       *builder.BuildState
	sequencerAddress *felt.Address
	privKey          *ecdsa.PrivateKey
	logger           log.Logger
	blockTime        time.Duration
	mempool          *mempool.SequencerMempool

	newHeadsHub     broadcaster.BroadcastHub[*core.WithBloom[*core.Block]]
	newHeadsPub     broadcaster.Publisher[*core.WithBloom[*core.Block]]
	preConfirmedHub broadcaster.BroadcastHub[*core.WithBloom[*pending.PreConfirmed]]
	preConfirmedPub broadcaster.Publisher[*core.WithBloom[*pending.PreConfirmed]]
	reorgHub        broadcaster.BroadcastHub[*sync.ReorgBlockRange]
	reorgPub        broadcaster.Publisher[*sync.ReorgBlockRange]
	plugin          plugin.JunoPlugin

	mu syncLock.RWMutex
}

// Stream capacities bound each hub on the ring backend (KindBroadcast); ignored
// by KindFeed. Pre-confirmed updates are cumulative snapshots that supersede one
// another, so a lagged consumer wants the tip rather than history.
const (
	newHeadsCapacity     = 64
	preConfirmedCapacity = 8
	reorgsCapacity       = 16
)

func New(
	b *builder.Builder,
	mempool *mempool.SequencerMempool,
	sequencerAddress *felt.Address,
	privKey *ecdsa.PrivateKey,
	blockTime time.Duration,
	logger log.Logger,
	broadcasterKind broadcaster.Kind,
) Sequencer {
	newHeadsHub := broadcaster.New[*core.WithBloom[*core.Block]](
		broadcaster.WithKind(broadcasterKind), broadcaster.WithCapacity(newHeadsCapacity),
	)
	preConfirmedHub := broadcaster.New[*core.WithBloom[*pending.PreConfirmed]](
		broadcaster.WithKind(broadcasterKind), broadcaster.WithCapacity(preConfirmedCapacity),
	)
	reorgHub := broadcaster.New[*sync.ReorgBlockRange](
		broadcaster.WithKind(broadcasterKind), broadcaster.WithCapacity(reorgsCapacity),
	)
	newHeadsPub := newHeadsHub.NewPublisher()
	preConfirmedPub := preConfirmedHub.NewPublisher()
	reorgPub := reorgHub.NewPublisher()

	return Sequencer{
		builder:          b,
		buildState:       &builder.BuildState{},
		mempool:          mempool,
		sequencerAddress: sequencerAddress,
		privKey:          privKey,
		logger:           logger,
		blockTime:        blockTime,
		newHeadsHub:      newHeadsHub,
		newHeadsPub:      newHeadsPub,
		preConfirmedHub:  preConfirmedHub,
		preConfirmedPub:  preConfirmedPub,
		reorgHub:         reorgHub,
		reorgPub:         reorgPub,
	}
}

func (s *Sequencer) WithPlugin(junoPlugin plugin.JunoPlugin) *Sequencer {
	s.plugin = junoPlugin
	return s
}

func (s *Sequencer) Run(ctx context.Context) error {
	defer s.mempool.Close()

	// Clear pre-confirmed state on shutdown
	defer func() {
		if pErr := s.buildState.ClearPreConfirmed(); pErr != nil {
			s.logger.Error("clearing pre-confirmed", zap.Error(pErr))
		}
	}()

	if err := s.initPreConfirmedBlock(); err != nil {
		return err
	}

	doneListen := make(chan struct{})
	go func() {
		if pErr := s.listenPool(ctx); pErr != nil {
			if pErr != mempool.ErrTxnPoolEmpty {
				s.logger.Warn("listening pool", zap.Error(pErr))
			}
		}
		close(doneListen)
	}()

	for {
		select {
		case <-ctx.Done():
			<-doneListen
			return nil
		case <-time.After(s.blockTime):
			s.mu.Lock()

			preConfirmed := s.buildState.PreConfirmed
			eventsBloom := core.EventsBloom(preConfirmed.Block.Receipts)
			err := s.builder.Finalise(
				preConfirmed,
				newBlockSigner(s.privKey),
				s.privKey,
				eventsBloom,
			)
			if err != nil {
				return err
			}
			s.logger.Infof("Finalised new block")
			if s.plugin != nil {
				err := s.plugin.NewBlock(preConfirmed.Block, preConfirmed.StateUpdate, preConfirmed.NewClasses)
				if err != nil {
					s.logger.Error("error sending new block to plugin", zap.Error(err))
				}
			}
			// push the new head to subscribers
			s.newHeadsPub.Send(&core.WithBloom[*core.Block]{Value: preConfirmed.Block, Bloom: eventsBloom})

			if err := s.initPreConfirmedBlock(); err != nil {
				return err
			}
			s.mu.Unlock()
		}
	}
}

func (s *Sequencer) initPreConfirmedBlock() error {
	buildParams := builder.BuildParams{
		Builder:           *s.sequencerAddress,
		L2GasPriceFRI:     felt.One[felt.Felt](),
		L1GasPriceWEI:     felt.One[felt.Felt](),
		L1DataGasPriceWEI: felt.One[felt.Felt](),
		EthToStrkRate:     felt.One[felt.Felt](),
		L1DAMode:          core.Calldata,
	}

	var err error
	if err = s.buildState.ClearPreConfirmed(); err != nil {
		return err
	}

	if s.buildState, err = s.builder.InitPreconfirmedBlock(&buildParams); err != nil {
		return err
	}

	return nil
}

// listenPool waits until the mempool has transactions, then
// executes them one by one until the mempool is empty.
func (s *Sequencer) listenPool(ctx context.Context) error {
	for {
		if err := s.depletePool(ctx); err != nil {
			if !errors.Is(err, mempool.ErrTxnPoolEmpty) {
				return err
			}
		}

		// push the preconfirmed block to subscribers
		preconfirmed := pending.NewPreConfirmed(s.buildState.PreConfirmedBlock(), nil, nil, "")
		preConfirmedWithBloom := pending.NewPreConfirmedWithBloom(&preconfirmed)
		s.preConfirmedPub.Send(&preConfirmedWithBloom)
		select {
		case <-ctx.Done():
			return nil
		// We wait for the mempool to get more txns before we continue
		case <-s.mempool.Wait():
			continue
		}
	}
}

// depletePool pops all available transactions from the mempool,
// and executes them in sequence, applying the state changes
// to the pre-confirmed state
func (s *Sequencer) depletePool(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for {
		userTxns, err := s.mempool.PopBatch(NumTxnsToBatchExecute)
		if err != nil {
			return err
		}
		s.logger.Debug("running txns", zap.Int("txns", len(userTxns)))
		if err = s.builder.RunTxns(s.buildState, userTxns); err != nil {
			s.logger.Debug("failed running txn", zap.Error(err))
			var txnExecutionError vm.TransactionExecutionError
			if !errors.As(err, &txnExecutionError) {
				return err
			}
		}
		s.logger.Debug("running txns success")
		select {
		case <-ctx.Done():
			return nil
		default:
		}
	}
}

// RequestPreConfirmedChain is the same as [Sequencer.ReadPreConfirmedChain]: the sequencer
// builds the pre-confirmed block itself, so there is nothing to poll for.
func (s *Sequencer) RequestPreConfirmedChain() (preconfirmed.ChainReader, error) {
	return s.ReadPreConfirmedChain()
}

func (s *Sequencer) ReadPreConfirmedChain() (preconfirmed.ChainReader, error) {
	if s.buildState.PreConfirmed == nil {
		return preconfirmed.ChainReader{}, pending.ErrPreConfirmedNotFound
	}
	return preconfirmed.NewChain(s.buildState.PreConfirmed)
}

func (s *Sequencer) PreConfirmedBlock() *core.Block {
	return s.buildState.PreConfirmedBlock()
}

func (s *Sequencer) PreConfirmedState() (core.StateReader, func() error, error) {
	return s.builder.PreConfirmedState(s.buildState)
}

func (s *Sequencer) HighestBlockHeader() *core.Header {
	return nil // Not relevant for Sequencer. Todo: clean Reader
}

func (s *Sequencer) StartingBlockHeader() (*core.Header, error) {
	// Not relevant for Sequencer. Todo: clean Reader.
	return nil, errors.New("StartingBlockHeader() not implemented")
}

// The builder has no reorg logic (centralised sequencer that can't reorg)
func (s *Sequencer) ReorgsSource() broadcaster.SubscribableSource[*sync.ReorgBlockRange] {
	return s.reorgHub
}

func (s *Sequencer) NewHeadsSource() broadcaster.SubscribableSource[*core.WithBloom[*core.Block]] {
	return s.newHeadsHub
}

func (s *Sequencer) PreConfirmedSource() broadcaster.SubscribableSource[*core.WithBloom[*pending.PreConfirmed]] { //nolint:lll // generic type
	return s.preConfirmedHub
}
