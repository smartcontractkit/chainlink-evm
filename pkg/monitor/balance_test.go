package monitor_test

import (
	"context"
	"math/big"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/onsi/gomega"
	pkgerrors "github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services/servicetest"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"

	"github.com/smartcontractkit/chainlink-evm/gethwrappers/shared/generated/latest/erc20"
	"github.com/smartcontractkit/chainlink-evm/pkg/assets"
	"github.com/smartcontractkit/chainlink-evm/pkg/client/clienttest"
	"github.com/smartcontractkit/chainlink-evm/pkg/keys/keystest"
	"github.com/smartcontractkit/chainlink-evm/pkg/monitor"
	"github.com/smartcontractkit/chainlink-evm/pkg/testutils"
)

var nilBigInt *big.Int

func newEthClientMock(t *testing.T) *clienttest.Client {
	c := clienttest.NewClientWithDefaultChainID(t)
	// Balance tests don't assert on the nonce gauge; nonce behaviour is covered in nonce_test.go.
	c.On("NonceAt", mock.Anything, mock.Anything, nilBigInt).Return(uint64(0), nil).Maybe()
	return c
}

func TestBalanceMonitor_Start(t *testing.T) {
	t.Parallel()

	t.Run("updates balance from nil for multiple keys", func(t *testing.T) {
		k0Addr := testutils.NewAddress()
		k1Addr := testutils.NewAddress()
		ethKeyStore := keystest.Addresses{k0Addr, k1Addr}
		ethClient := newEthClientMock(t)

		bm, err := monitor.NewBalanceMonitor(ethClient, ethKeyStore, logger.Test(t), nil)
		require.NoError(t, err)

		k0bal := big.NewInt(42)
		k1bal := big.NewInt(43)
		assert.Nil(t, bm.GetEthBalance(k0Addr))
		assert.Nil(t, bm.GetEthBalance(k1Addr))

		ethClient.On("BalanceAt", mock.Anything, k0Addr, nilBigInt).Once().Return(k0bal, nil)
		ethClient.On("BalanceAt", mock.Anything, k1Addr, nilBigInt).Once().Return(k1bal, nil)

		servicetest.RunHealthy(t, bm)

		gomega.NewWithT(t).Eventually(func() *big.Int {
			return bm.GetEthBalance(k0Addr).ToInt()
		}).Should(gomega.Equal(k0bal))
		gomega.NewWithT(t).Eventually(func() *big.Int {
			return bm.GetEthBalance(k1Addr).ToInt()
		}).Should(gomega.Equal(k1bal))
	})

	t.Run("handles nil head", func(t *testing.T) {
		k0Addr := testutils.NewAddress()
		ethKeyStore := keystest.Addresses{k0Addr}
		ethClient := newEthClientMock(t)

		bm, err := monitor.NewBalanceMonitor(ethClient, ethKeyStore, logger.Test(t), nil)
		require.NoError(t, err)
		k0bal := big.NewInt(42)

		ethClient.On("BalanceAt", mock.Anything, k0Addr, nilBigInt).Once().Return(k0bal, nil)

		servicetest.RunHealthy(t, bm)

		gomega.NewWithT(t).Eventually(func() *big.Int {
			return bm.GetEthBalance(k0Addr).ToInt()
		}).Should(gomega.Equal(k0bal))
	})

	t.Run("cancelled context", func(t *testing.T) {
		k0Addr := testutils.NewAddress()
		ethKeyStore := keystest.Addresses{k0Addr}
		ethClient := newEthClientMock(t)

		bm, err := monitor.NewBalanceMonitor(ethClient, ethKeyStore, logger.Test(t), nil)
		require.NoError(t, err)
		ctxCancelledAwaiter := testutils.NewAwaiter()

		ethClient.On("BalanceAt", mock.Anything, k0Addr, nilBigInt).Once().Run(func(args mock.Arguments) {
			ctx := args.Get(0).(context.Context)
			select {
			case <-time.After(tests.WaitTimeout(t)):
			case <-ctx.Done():
				ctxCancelledAwaiter.ItHappened()
			}
		}).Return(nil, nil)

		ctx, cancel := context.WithCancel(tests.Context(t))
		go func() {
			<-time.After(time.Second)
			cancel()
		}()
		assert.NoError(t, bm.Start(ctx))

		ctxCancelledAwaiter.AwaitOrFail(t)
	})

	t.Run("recovers on error", func(t *testing.T) {
		k0Addr := testutils.NewAddress()
		ethKeyStore := keystest.Addresses{k0Addr}
		ethClient := newEthClientMock(t)

		bm, err := monitor.NewBalanceMonitor(ethClient, ethKeyStore, logger.Test(t), nil)
		require.NoError(t, err)

		ethClient.On("BalanceAt", mock.Anything, k0Addr, nilBigInt).
			Once().
			Return(nil, pkgerrors.New("a little easter egg for the 4chan link marines error"))

		servicetest.RunHealthy(t, bm)

		gomega.NewWithT(t).Consistently(func() *big.Int {
			return bm.GetEthBalance(k0Addr).ToInt()
		}).Should(gomega.BeNil())
	})
}

func TestBalanceMonitor_OnNewLongestChain_UpdatesBalance(t *testing.T) {
	t.Parallel()

	t.Run("updates balance for multiple keys", func(t *testing.T) {
		k0Addr := testutils.NewAddress()
		k1Addr := testutils.NewAddress()
		ethKeyStore := keystest.Addresses{k0Addr, k1Addr}
		ethClient := newEthClientMock(t)

		bm, err := monitor.NewBalanceMonitor(ethClient, ethKeyStore, logger.Test(t), nil)
		require.NoError(t, err)
		k0bal := big.NewInt(42)
		// Deliberately larger than a 64 bit unsigned integer to test overflow
		k1bal := big.NewInt(0)
		k1bal.SetString("19223372036854776000", 10)

		head := testutils.Head(0)

		ethClient.On("BalanceAt", mock.Anything, k0Addr, nilBigInt).Once().Return(k0bal, nil)
		ethClient.On("BalanceAt", mock.Anything, k1Addr, nilBigInt).Once().Return(k1bal, nil)

		servicetest.RunHealthy(t, bm)

		ethClient.On("BalanceAt", mock.Anything, k0Addr, nilBigInt).Once().Return(k0bal, nil)
		ethClient.On("BalanceAt", mock.Anything, k1Addr, nilBigInt).Once().Return(k1bal, nil)

		// Do the thing
		bm.OnNewLongestChain(tests.Context(t), head)

		<-bm.WorkDone()
		assert.Equal(t, k0bal, bm.GetEthBalance(k0Addr).ToInt())
		assert.Equal(t, k1bal, bm.GetEthBalance(k1Addr).ToInt())

		// Do it again
		k0bal2 := big.NewInt(142)
		k1bal2 := big.NewInt(142)

		head = testutils.Head(1)

		ethClient.On("BalanceAt", mock.Anything, k0Addr, nilBigInt).Once().Return(k0bal2, nil)
		ethClient.On("BalanceAt", mock.Anything, k1Addr, nilBigInt).Once().Return(k1bal2, nil)

		bm.OnNewLongestChain(tests.Context(t), head)

		<-bm.WorkDone()
		assert.Equal(t, k0bal2, bm.GetEthBalance(k0Addr).ToInt())
		assert.Equal(t, k1bal2, bm.GetEthBalance(k1Addr).ToInt())
	})
}

func TestBalanceMonitor_FewerRPCCallsWhenBehind(t *testing.T) {
	t.Parallel()

	ethKeyStore := keystest.Addresses{testutils.NewAddress()}
	ethClient := newEthClientMock(t)

	bm, err := monitor.NewBalanceMonitor(ethClient, ethKeyStore, logger.Test(t), nil)
	require.NoError(t, err)
	ethClient.On("BalanceAt", mock.Anything, mock.Anything, mock.Anything).
		Once().
		Return(big.NewInt(1), nil)
	servicetest.RunHealthy(t, bm)

	head := testutils.Head(0)

	// Only expect this twice, even though 10 heads will come in
	mockUnblocker := make(chan time.Time)
	ethClient.On("BalanceAt", mock.Anything, mock.Anything, mock.Anything).
		WaitUntil(mockUnblocker).
		Once().
		Return(big.NewInt(42), nil)
	// This second call is Maybe because the SleeperTask may not have started
	// before we call `OnNewLongestChain` 10 times, in which case it's only
	// executed once
	var callCount atomic.Int32
	ethClient.On("BalanceAt", mock.Anything, mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { callCount.Add(1) }).
		Maybe().
		Return(big.NewInt(42), nil)

	// Do the thing multiple times
	for range 10 {
		bm.OnNewLongestChain(tests.Context(t), head)
	}

	// Unblock the first mock
	callbackOrTimeout(t, "FewerRPCCallsWhenBehind unblock BalanceAt", func() {
		mockUnblocker <- time.Time{}
	})

	// Make sure the BalanceAt mock wasn't called more than once
	assert.LessOrEqual(t, callCount.Load(), int32(1))
}

func TestBalanceMonitor_ERC20TokenBalance(t *testing.T) {
	t.Parallel()

	// setUpTokenMonitor mocks the one-time `decimals()` call made when the balanceMonitor starts,
	// then constructs a balanceMonitor configured to check the given token's balance.
	setUpTokenMonitor := func(t *testing.T, ethClient *clienttest.Client, ethKeyStore keystest.Addresses, tokenAddress common.Address, tokenDecimals uint8, erc20ABI abi.ABI) monitor.BalanceMonitor {
		t.Helper()

		decimalsCalldata, err := erc20ABI.Pack("decimals")
		require.NoError(t, err)

		ethClient.On("CallContract", mock.Anything, mock.Anything, nilBigInt).
			Run(func(args mock.Arguments) {
				callMsg := args.Get(1).(ethereum.CallMsg)
				require.NotNil(t, callMsg.To)
				assert.Equal(t, tokenAddress, *callMsg.To)
				assert.Equal(t, decimalsCalldata, callMsg.Data)
			}).
			Once().
			Return(common.LeftPadBytes([]byte{tokenDecimals}, 32), nil)

		bm, err := monitor.NewBalanceMonitor(ethClient, ethKeyStore, logger.Test(t), &tokenAddress)
		require.NoError(t, err)
		return bm
	}

	// GetEthBalance stores and returns the balanceOf result scaled to an 18-decimal (wei-equivalent)
	// value, so it can be compared and reported alongside native balances using the same units.
	testCases := []struct {
		name          string
		tokenDecimals uint8
		rawTokenBal   *big.Int
		wantWeiBal    *big.Int
	}{
		{
			name:          "scales up a token with fewer than 18 decimals (e.g. USDC-style 6 decimals)",
			tokenDecimals: 6,
			rawTokenBal:   big.NewInt(12345),
			wantWeiBal:    new(big.Int).Mul(big.NewInt(12345), big.NewInt(1_000_000_000_000)),
		},
		{
			name:          "does not scale a token with exactly 18 decimals",
			tokenDecimals: 18,
			rawTokenBal:   big.NewInt(12345),
			wantWeiBal:    big.NewInt(12345),
		},
		{
			name:          "scales down a token with more than 18 decimals",
			tokenDecimals: 20,
			rawTokenBal:   big.NewInt(1234500),
			wantWeiBal:    big.NewInt(12345),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			k0Addr := testutils.NewAddress()
			ethKeyStore := keystest.Addresses{k0Addr}
			ethClient := newEthClientMock(t)
			tokenAddress := testutils.NewAddress()

			erc20ABI, err := abi.JSON(strings.NewReader(erc20.ERC20ABI))
			require.NoError(t, err)

			bm := setUpTokenMonitor(t, ethClient, ethKeyStore, tokenAddress, tc.tokenDecimals, erc20ABI)

			balanceOfCalldata, err := erc20ABI.Pack("balanceOf", k0Addr)
			require.NoError(t, err)

			ethClient.On("CallContract", mock.Anything, mock.Anything, nilBigInt).
				Run(func(args mock.Arguments) {
					callMsg := args.Get(1).(ethereum.CallMsg)
					require.NotNil(t, callMsg.To)
					assert.Equal(t, tokenAddress, *callMsg.To)
					assert.Equal(t, balanceOfCalldata, callMsg.Data)
				}).
				Once().
				Return(common.BigToHash(tc.rawTokenBal).Bytes(), nil)

			servicetest.RunHealthy(t, bm)

			gomega.NewWithT(t).Eventually(func() *big.Int {
				bal := bm.GetEthBalance(k0Addr)
				if bal == nil {
					return nil
				}
				return bal.ToInt()
			}).Should(gomega.Equal(tc.wantWeiBal))

			ethClient.AssertNotCalled(t, "BalanceAt", mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func Test_ApproximateFloat64(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		input     string
		want      float64
		wantError bool
	}{
		{"zero", "0", 0, false},
		{"small", "1", 0.000000000000000001, false},
		{"rounding", "12345678901234567890", 12.345678901234567, false},
		{"large", "123456789012345678901234567890", 123456789012.34567, false},
		{"extreme", "1234567890123456789012345678901234567890123456789012345678901234567890", 1.2345678901234568e+51, false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			eth := assets.NewEth(0)
			eth.SetString(test.input, 10)
			float, err := monitor.ApproximateFloat64(eth)
			require.NoError(t, err)
			require.Equal(t, test.want, float)
		})
	}
}

func callbackOrTimeout(t testing.TB, msg string, callback func()) {
	t.Helper()

	duration := 100 * time.Millisecond

	done := make(chan struct{})
	go func() {
		defer close(done)
		callback()
	}()

	select {
	case <-done:
	case <-time.After(duration):
		t.Fatalf("CallbackOrTimeout: %s timed out", msg)
	}
}
