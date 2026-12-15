package devnet

import (
	"sync/atomic"
	"testing"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/sync"
	"github.com/NethermindEth/juno/sync/preconfirmed"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/stretchr/testify/require"
)

// PreConfirmedNode is a node with a manually driven pre-confirmed poller.
type PreConfirmedNode struct {
	*Node
	poller *preconfirmed.Poller
}

// PollPreConfirmed applies the next updates from the fixture source.
func (n *PreConfirmedNode) PollPreConfirmed(t testing.TB) {
	t.Helper()
	require.NoError(t, n.poller.PollOnce(t.Context()))
}

type preConfirmedReader struct {
	sync.Reader
	poller *preconfirmed.Poller
}

func newPreConfirmedReader(
	t testing.TB, chain *blockchain.Blockchain, reader sync.Reader,
	source preconfirmed.DataSource, logger log.StructuredLogger,
) preConfirmedReader {
	t.Helper()
	head, err := chain.HeadsHeader()
	require.NoError(t, err)
	highest := new(atomic.Pointer[core.Header])
	highest.Store(head)
	return preConfirmedReader{
		Reader: reader,
		poller: preconfirmed.NewPoller(source, chain, highest, logger),
	}
}

func (r preConfirmedReader) ReadPreConfirmedChain() (preconfirmed.ChainReader, error) {
	return r.poller.ReadPreConfirmedChain()
}

func (r preConfirmedReader) RequestPreConfirmedChain() (preconfirmed.ChainReader, error) {
	return r.poller.ReadPreConfirmedChain()
}

func (r preConfirmedReader) SubscribePreConfirmed() preconfirmed.Subscription {
	return r.poller.Subscribe()
}

// NodeWithPreConfirmedSource serves the devnet's confirmed chain and imports pending updates.
func (d *Devnet) NodeWithPreConfirmedSource(
	t testing.TB, version Version, source preconfirmed.DataSource,
) *PreConfirmedNode {
	t.Helper()
	logger := log.NewNopZapLogger()
	reader := newPreConfirmedReader(t, d.Chain, d.sequencer, source, logger)
	handler := newHandler(d.Chain, reader, d.network, logger)
	return &PreConfirmedNode{Node: newNode(t, version, d.Chain, handler), poller: reader.poller}
}
