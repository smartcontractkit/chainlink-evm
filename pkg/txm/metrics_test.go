package txm

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder/beholdertest"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/sqlutil"
	"github.com/smartcontractkit/chainlink-evm/pkg/testutils"
	"github.com/smartcontractkit/chainlink-evm/pkg/txm/types"
	svrv1 "github.com/smartcontractkit/chainlink-protos/svr/v1"

	"google.golang.org/protobuf/proto"
)

func TestEmitTxMessage(t *testing.T) {
	t.Run("overrides 0x0 as ToAddress if tx is purgeable", func(t *testing.T) {
		// GIVEN
		ctx := t.Context()
		beholderTester := beholdertest.NewObserver(t)

		toAddress := testutils.NewAddress()
		fromAddress := testutils.NewAddress()

		expectedFromAddress := fromAddress
		expectedToAddress := common.Address{}
		expectedHash := common.Hash{}
		expectedChain := testutils.FixtureChainID
		expectedNonce := uint64(256)
		var err error
		var actualMessage svrv1.TxMessage

		txmMetrics := NewTxmMetrics(logger.Test(t), expectedChain)

		tx := &types.Transaction{
			IsPurgeable: true,
			FromAddress: fromAddress,
			ToAddress:   toAddress,
			Nonce:       &expectedNonce,
		}

		// WHEN
		err = txmMetrics.EmitTxMessage(
			ctx,
			expectedHash,
			fromAddress,
			tx,
			0,
		)
		require.NoError(t, err)

		// THEN
		messages := beholderTester.Messages(t)

		assert.Len(t, messages, 1)
		actualMessageBody := messages[0]
		err = proto.Unmarshal(actualMessageBody.Body, &actualMessage)
		require.NoError(t, err)

		assert.Equal(t, expectedFromAddress.String(), actualMessage.FromAddress)
		assert.Equal(t, expectedToAddress.String(), actualMessage.ToAddress)
		assert.Equal(t, strconv.FormatUint(expectedNonce, 10), actualMessage.Nonce)
		assert.Equal(t, expectedChain.String(), actualMessage.ChainId)
		assert.Equal(t, "", actualMessage.FeedAddress)
	})

	t.Run("sends original ToAddress if tx is not purgeable", func(t *testing.T) {
		// GIVEN
		ctx := t.Context()
		beholderTester := beholdertest.NewObserver(t)

		toAddress := testutils.NewAddress()
		fromAddress := testutils.NewAddress()

		expectedFromAddress := fromAddress
		expectedToAddress := toAddress
		expectedHash := common.Hash{}
		expectedChain := testutils.FixtureChainID
		expectedNonce := uint64(256)
		var err error
		var actualMessage svrv1.TxMessage

		txmMetrics := NewTxmMetrics(logger.Test(t), expectedChain)

		tx := &types.Transaction{
			IsPurgeable: false,
			FromAddress: fromAddress,
			ToAddress:   toAddress,
			Nonce:       &expectedNonce,
		}

		// WHEN
		err = txmMetrics.EmitTxMessage(
			ctx,
			expectedHash,
			fromAddress,
			tx,
			0,
		)
		require.NoError(t, err)

		// THEN
		messages := beholderTester.Messages(t)

		assert.Len(t, messages, 1)
		actualMessageBody := messages[0]
		err = proto.Unmarshal(actualMessageBody.Body, &actualMessage)
		require.NoError(t, err)

		assert.Equal(t, expectedFromAddress.String(), actualMessage.FromAddress)
		assert.Equal(t, expectedToAddress.String(), actualMessage.ToAddress)
		assert.Equal(t, strconv.FormatUint(expectedNonce, 10), actualMessage.Nonce)
		assert.Equal(t, expectedChain.String(), actualMessage.ChainId)
		assert.Equal(t, "", actualMessage.FeedAddress)
	})

	t.Run("populates dual_broadcast_params when tx is a dual-broadcast secondary tx", func(t *testing.T) {
		// GIVEN
		ctx := t.Context()
		beholderTester := beholdertest.NewObserver(t)

		toAddress := testutils.NewAddress()
		fromAddress := testutils.NewAddress()
		expectedNonce := uint64(7)
		expectedChain := testutils.FixtureChainID
		expectedParams := "hint=calldata&hint=logs&builder=flashbots"
		expectedGasLimit := uint64(210000)
		isDualBroadcast := true

		metaBytes, err := json.Marshal(types.TxMeta{
			DualBroadcast:       &isDualBroadcast,
			DualBroadcastParams: &expectedParams,
		})
		require.NoError(t, err)
		meta := sqlutil.JSON(metaBytes)

		txmMetrics := NewTxmMetrics(logger.Test(t), expectedChain)

		tx := &types.Transaction{
			IsPurgeable: false,
			FromAddress: fromAddress,
			ToAddress:   toAddress,
			Nonce:       &expectedNonce,
			Meta:        &meta,
		}

		// WHEN
		err = txmMetrics.EmitTxMessage(ctx, common.Hash{}, fromAddress, tx, expectedGasLimit)
		require.NoError(t, err)

		// THEN
		messages := beholderTester.Messages(t)
		assert.Len(t, messages, 1)

		var actualMessage svrv1.TxMessage
		err = proto.Unmarshal(messages[0].Body, &actualMessage)
		require.NoError(t, err)

		require.NotNil(t, actualMessage.DualBroadcastParams)
		assert.Equal(t, expectedParams, *actualMessage.DualBroadcastParams)
		require.NotNil(t, actualMessage.GasLimit)
		assert.Equal(t, expectedGasLimit, *actualMessage.GasLimit)
	})

	t.Run("does not set gas_limit when gasLimit is zero", func(t *testing.T) {
		// GIVEN
		ctx := t.Context()
		beholderTester := beholdertest.NewObserver(t)

		fromAddress := testutils.NewAddress()
		expectedNonce := uint64(9)
		expectedChain := testutils.FixtureChainID

		txmMetrics := NewTxmMetrics(logger.Test(t), expectedChain)

		tx := &types.Transaction{
			IsPurgeable: false,
			FromAddress: fromAddress,
			ToAddress:   testutils.NewAddress(),
			Nonce:       &expectedNonce,
		}

		// WHEN
		err := txmMetrics.EmitTxMessage(ctx, common.Hash{}, fromAddress, tx, 0)
		require.NoError(t, err)

		// THEN
		messages := beholderTester.Messages(t)
		assert.Len(t, messages, 1)

		var actualMessage svrv1.TxMessage
		err = proto.Unmarshal(messages[0].Body, &actualMessage)
		require.NoError(t, err)

		assert.Nil(t, actualMessage.GasLimit)
	})

	t.Run("does not set dual_broadcast_params for a primary (non-dual-broadcast) tx", func(t *testing.T) {
		// GIVEN
		ctx := t.Context()
		beholderTester := beholdertest.NewObserver(t)

		toAddress := testutils.NewAddress()
		fromAddress := testutils.NewAddress()
		expectedNonce := uint64(3)
		expectedChain := testutils.FixtureChainID

		txmMetrics := NewTxmMetrics(logger.Test(t), expectedChain)

		tx := &types.Transaction{
			IsPurgeable: false,
			FromAddress: fromAddress,
			ToAddress:   toAddress,
			Nonce:       &expectedNonce,
		}

		// WHEN
		err := txmMetrics.EmitTxMessage(ctx, common.Hash{}, fromAddress, tx, 0)
		require.NoError(t, err)

		// THEN
		messages := beholderTester.Messages(t)
		assert.Len(t, messages, 1)

		var actualMessage svrv1.TxMessage
		err = proto.Unmarshal(messages[0].Body, &actualMessage)
		require.NoError(t, err)

		assert.Nil(t, actualMessage.DualBroadcastParams)
	})
}

func TestReachedMaxAttempts(t *testing.T) {
	ctx := t.Context()

	expectedChain := testutils.FixtureChainID
	address := testutils.NewAddress()
	otherAddress := testutils.NewAddress()
	txmMetrics := NewTxmMetrics(logger.Test(t), expectedChain)

	txmMetrics.ReachedMaxAttempts(ctx, true, address)
	value := testutil.ToFloat64(promReachedMaxAttempts.WithLabelValues(expectedChain.String(), address.String()))
	require.InEpsilon(t, float64(1), value, 0.00001)

	// Another address must not overwrite the series of the first one.
	txmMetrics.ReachedMaxAttempts(ctx, false, otherAddress)
	value = testutil.ToFloat64(promReachedMaxAttempts.WithLabelValues(expectedChain.String(), address.String()))
	require.InEpsilon(t, float64(1), value, 0.00001)

	txmMetrics.ReachedMaxAttempts(ctx, false, address)
	value = testutil.ToFloat64(promReachedMaxAttempts.WithLabelValues(expectedChain.String(), address.String()))
	require.InDelta(t, float64(0), value, 0.00001)
}

func TestRecordTimeUntilTxConfirmed(t *testing.T) {
	ctx := t.Context()
	chainID := testutils.FixtureChainID
	address := testutils.NewAddress()
	m := NewTxmMetrics(logger.Test(t), chainID)

	m.RecordTimeUntilTxConfirmed(ctx, 3, address)
	assert.Equal(t, 1, testutil.CollectAndCount(promTimeUntilTxConfirmed.WithLabelValues(chainID.String(), address.String()).(prometheus.Collector)))
}

func TestSetRPCNonce(t *testing.T) {
	ctx := t.Context()
	chainID := testutils.FixtureChainID
	address := testutils.NewAddress()

	m := NewTxmMetrics(logger.Test(t), chainID)

	m.SetRPCNonce(ctx, address, 10)
	value := testutil.ToFloat64(promRPCNonce.WithLabelValues(chainID.String(), address.String()))
	assert.InDelta(t, float64(10), value, 0.00001)

	m.SetRPCNonce(ctx, address, 25)
	value = testutil.ToFloat64(promRPCNonce.WithLabelValues(chainID.String(), address.String()))
	assert.InDelta(t, float64(25), value, 0.00001)
}

func TestNoopTxmMetrics(t *testing.T) {
	ctx := t.Context()
	address := testutils.NewAddress()
	nonce := uint64(1)
	m := NewNoopTxmMetrics()

	assert.NotPanics(t, func() {
		m.IncrementLifecycleFailure(ctx, StageBroadcast)
		m.IncrementNumBroadcastedTxs(ctx, address)
		m.IncrementNumConfirmedTxs(ctx, 1, address)
		m.IncrementNumNonceGaps(ctx, address)
		m.ReachedMaxAttempts(ctx, true, address)
		m.RecordTimeUntilTxConfirmed(ctx, 1, address)
		m.SetRPCNonce(ctx, address, nonce)
	})
	assert.NoError(t, m.EmitTxMessage(ctx, common.Hash{}, address, &types.Transaction{Nonce: &nonce}, 0))
}
