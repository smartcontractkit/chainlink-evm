package monitor

import (
	"math/big"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"

	"github.com/smartcontractkit/chainlink-evm/pkg/client/clienttest"
	"github.com/smartcontractkit/chainlink-evm/pkg/keys/keystest"
	"github.com/smartcontractkit/chainlink-evm/pkg/testutils"
)

func TestNonceRecorder_Due(t *testing.T) {
	r, err := newNonceRecorder("1")
	require.NoError(t, err)
	now := time.Unix(1_000, 0)
	r.nowFunc = func() time.Time { return now }
	addr := testutils.NewAddress()

	require.True(t, r.due(addr), "first check is always due")
	require.False(t, r.due(addr), "second check within the interval is throttled")

	now = now.Add(nonceCheckInterval)
	require.True(t, r.due(addr), "due again once the interval has passed")
	require.True(t, r.due(testutils.NewAddress()), "throttling is per address")
}

func TestBalanceMonitor_RecordsLatestMinedNonce(t *testing.T) {
	addr := testutils.NewAddress()
	ethClient := clienttest.NewClientWithDefaultChainID(t)
	ethClient.On("BalanceAt", mock.Anything, addr, (*big.Int)(nil)).Return(big.NewInt(1), nil)
	ethClient.On("NonceAt", mock.Anything, addr, (*big.Int)(nil)).Once().Return(uint64(42), nil)

	bm, err := NewBalanceMonitor(ethClient, keystest.Addresses{addr}, logger.Test(t), nil)
	require.NoError(t, err)

	w := &worker{bm: bm}
	w.Work(t.Context())
	// Throttled: a second wake-up within nonceCheckInterval must not call NonceAt again (Once above).
	w.Work(t.Context())

	got := testutil.ToFloat64(promAccountNonce.WithLabelValues(addr.Hex(), bm.chainIDStr))
	require.InDelta(t, 42, got, 0)
}

func TestBalanceMonitor_WithoutNonceMetric(t *testing.T) {
	addr := testutils.NewAddress()
	ethClient := clienttest.NewClientWithDefaultChainID(t)
	// No NonceAt expectation: the strict mock fails the test if it is called.
	ethClient.On("BalanceAt", mock.Anything, addr, (*big.Int)(nil)).Once().Return(big.NewInt(7), nil)

	bm, err := NewBalanceMonitor(ethClient, keystest.Addresses{addr}, logger.Test(t), nil, WithoutNonceMetric())
	require.NoError(t, err)

	(&worker{bm: bm}).Work(t.Context())

	require.Equal(t, big.NewInt(7), bm.GetEthBalance(addr).ToInt(), "balance is still monitored")
}
