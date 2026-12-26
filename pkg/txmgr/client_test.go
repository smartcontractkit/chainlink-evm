package txmgr_test

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-evm/pkg/client/clienttest"
	"github.com/smartcontractkit/chainlink-evm/pkg/testutils"
	"github.com/smartcontractkit/chainlink-evm/pkg/txmgr"
)

// rpcNonceGauge returns the value of tx_manager_rpc_nonce for the given address, and whether the series exists.
func rpcNonceGauge(t *testing.T, chainID *big.Int, address common.Address) (float64, bool) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != "tx_manager_rpc_nonce" {
			continue
		}
		for _, m := range family.GetMetric() {
			labels := make(map[string]string)
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["chainID"] == chainID.String() && labels["address"] == address.String() {
				return m.GetGauge().GetValue(), true
			}
		}
	}
	return 0, false
}

func TestEvmTxmClient_SequenceAt_NonceMetric(t *testing.T) {
	t.Parallel()
	latest := (*big.Int)(nil)

	t.Run("reports the latest nonce and keeps it on RPC errors", func(t *testing.T) {
		t.Parallel()
		address := testutils.NewAddress()
		ethClient := clienttest.NewClientWithDefaultChainID(t)
		metrics, err := txmgr.NewEVMTxmMetrics(ethClient.ConfiguredChainID().String())
		require.NoError(t, err)
		c := txmgr.NewEvmTxmClient(ethClient, nil).WithMetrics(metrics)

		ethClient.On("NonceAt", mock.Anything, address, latest).Return(uint64(42), nil).Once()
		nonce, err := c.SequenceAt(t.Context(), address, nil)
		require.NoError(t, err)
		require.EqualValues(t, 42, nonce)

		ethClient.On("NonceAt", mock.Anything, address, latest).Return(uint64(0), errors.New("rpc down")).Once()
		_, err = c.SequenceAt(t.Context(), address, nil)
		require.Error(t, err)

		value, ok := rpcNonceGauge(t, c.ConfiguredChainID(), address)
		require.True(t, ok)
		require.InDelta(t, 42, value, 0)
	})

	t.Run("does not report nonces at historical blocks", func(t *testing.T) {
		t.Parallel()
		address := testutils.NewAddress()
		ethClient := clienttest.NewClientWithDefaultChainID(t)
		metrics, err := txmgr.NewEVMTxmMetrics(ethClient.ConfiguredChainID().String())
		require.NoError(t, err)
		c := txmgr.NewEvmTxmClient(ethClient, nil).WithMetrics(metrics)

		ethClient.On("NonceAt", mock.Anything, address, big.NewInt(10)).Return(uint64(7), nil).Once()
		_, err = c.SequenceAt(t.Context(), address, big.NewInt(10))
		require.NoError(t, err)

		_, ok := rpcNonceGauge(t, c.ConfiguredChainID(), address)
		require.False(t, ok)
	})

	t.Run("works without metrics", func(t *testing.T) {
		t.Parallel()
		address := testutils.NewAddress()
		ethClient := clienttest.NewClientWithDefaultChainID(t)
		c := txmgr.NewEvmTxmClient(ethClient, nil)

		ethClient.On("NonceAt", mock.Anything, address, latest).Return(uint64(5), nil).Once()
		nonce, err := c.SequenceAt(t.Context(), address, nil)
		require.NoError(t, err)
		require.EqualValues(t, 5, nonce)

		_, ok := rpcNonceGauge(t, c.ConfiguredChainID(), address)
		require.False(t, ok)
	})
}
