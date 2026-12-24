package sequencer

import (
	"context"
	"errors"

	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/crypto"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	"github.com/NethermindEth/juno/mempool"
	"github.com/consensys/gnark-crypto/ecc/stark-curve/ecdsa"
	"go.uber.org/zap"
)

// ExecutePendingTransactions executes queued transactions without finalising the block.
// It is for manually stepped sequencers and must not be used alongside Run.
func (s *Sequencer) ExecutePendingTransactions(ctx context.Context) error {
	if s.buildState.PreConfirmedBlock() == nil {
		if err := s.initPreConfirmedBlock(); err != nil {
			return err
		}
	}

	previousCount := s.buildState.PreConfirmedBlock().TransactionCount
	if err := s.depletePool(ctx); err != nil && !errors.Is(err, mempool.ErrTxnPoolEmpty) {
		return err
	}
	if s.buildState.PreConfirmedBlock().TransactionCount != previousCount {
		snapshot := s.buildState.Clone()
		update := pending.NewPreConfirmedWithBloom(snapshot.PreConfirmed)
		s.subPreConfirmed.Send(&update)
	}
	return nil
}

// RunOnce executes queued transactions and finalises the current block.
func (s *Sequencer) RunOnce() (*core.Header, error) {
	if err := s.ExecutePendingTransactions(context.Background()); err != nil {
		return nil, err
	}
	preConfirmed := s.buildState.PreConfirmed
	eventsBloom := core.EventsBloom(preConfirmed.Block.Receipts)
	err := s.builder.Finalise(
		preConfirmed,
		newBlockSigner(s.privKey),
		s.privKey,
		eventsBloom,
	)
	if err != nil {
		return nil, err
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
		return nil, err
	}
	return preConfirmed.Block.Header, nil
}

func newBlockSigner(privKey *ecdsa.PrivateKey) core.BlockSignFunc {
	return func(blockHash, stateDiffCommitment *felt.Felt) ([]*felt.Felt, error) {
		data := crypto.PoseidonElems[felt.Felt](blockHash, stateDiffCommitment)
		dataBytes := data.Bytes()
		signatureBytes, err := privKey.Sign(dataBytes[:], nil)
		if err != nil {
			return nil, err
		}

		return []*felt.Felt{
			felt.NewFromBytes[felt.Felt](signatureBytes[:felt.Bytes]),
			felt.NewFromBytes[felt.Felt](signatureBytes[felt.Bytes:]),
		}, nil
	}
}
