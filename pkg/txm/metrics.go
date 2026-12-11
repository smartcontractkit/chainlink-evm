package txm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/metrics"
	"github.com/smartcontractkit/chainlink-evm/pkg/txm/types"
	svrv1 "github.com/smartcontractkit/chainlink-protos/svr/v1"
)

var (
	promNumBroadcastedTxs = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "txm_num_broadcasted_transactions",
		Help: "Total number of successful broadcasted transactions.",
	}, []string{"chainID", "address"})
	promNumConfirmedTxs = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "txm_num_confirmed_transactions",
		Help: "Total number of confirmed transactions. Note that this can happen multiple times per transaction in the case of re-orgs or when filling the nonce for untracked transactions.",
	}, []string{"chainID", "address"})
	promNumNonceGaps = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "txm_num_nonce_gaps",
		Help: "Total number of nonce gaps created that the transaction manager had to fill.",
	}, []string{"chainID", "address"})
	promReachedMaxAttempts = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "txm_reached_max_attempts",
		Help: "A gauge that is treated as boolean; 1 if the condition is true, 0 otherwise. Controls whether the TXM has reached max attempts threshold or not.",
	}, []string{"chainID", "address"})
	timeUntilTxConfirmedBuckets = []float64{0.5, 1, 2, 5, 10, 20, 30, 60, 120, 300, 600, 1800}
	promTimeUntilTxConfirmed    = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "txm_time_until_tx_confirmed",
		Help:    "Time in seconds from initial broadcast until TXM observes confirmation.",
		Buckets: timeUntilTxConfirmedBuckets,
	}, []string{"chainID", "address"})
	promRPCNonce = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "txm_rpc_nonce",
		Help: "The latest confirmed nonce reported by the RPC node for a given address.",
	}, []string{"chainID", "address"})
)

// Metrics is the metrics contract for the TXMv2 transaction lifecycle.
type Metrics interface {
	IncrementLifecycleFailure(context.Context, LifecycleFailureStage)
	IncrementNumBroadcastedTxs(context.Context, common.Address)
	IncrementNumConfirmedTxs(context.Context, int, common.Address)
	IncrementNumNonceGaps(context.Context, common.Address)
	ReachedMaxAttempts(context.Context, bool, common.Address)
	RecordTimeUntilTxConfirmed(context.Context, float64, common.Address)
	SetRPCNonce(context.Context, common.Address, uint64)
	EmitTxMessage(context.Context, common.Hash, common.Address, *types.Transaction, uint64) error
}

// txmMetrics is the default metrics recorder for the TXMv2 transaction lifecycle.
type txmMetrics struct {
	metrics.Labeler
	lggr                 logger.Logger
	chainID              *big.Int
	numBroadcastedTxs    metric.Int64Counter
	numConfirmedTxs      metric.Int64Counter
	numNonceGaps         metric.Int64Counter
	reachedMaxAttempts   metric.Int64Gauge
	timeUntilTxConfirmed metric.Float64Histogram
	rpcNonce             metric.Int64Gauge
	lifecycleFailure     metric.Int64Counter
}

func NewTxmMetrics(lggr logger.Logger, chainID *big.Int) Metrics {
	var initErr error
	numBroadcastedTxs, err := beholder.GetMeter().Int64Counter("txm_num_broadcasted_transactions")
	if err != nil {
		initErr = errors.Join(initErr, fmt.Errorf("txm_num_broadcasted_transactions: %w", err))
	}

	numConfirmedTxs, err := beholder.GetMeter().Int64Counter("txm_num_confirmed_transactions")
	if err != nil {
		initErr = errors.Join(initErr, fmt.Errorf("txm_num_confirmed_transactions: %w", err))
	}

	numNonceGaps, err := beholder.GetMeter().Int64Counter("txm_num_nonce_gaps")
	if err != nil {
		initErr = errors.Join(initErr, fmt.Errorf("txm_num_nonce_gaps: %w", err))
	}

	timeUntilTxConfirmed, err := beholder.GetMeter().Float64Histogram(
		"txm_time_until_tx_confirmed",
		metric.WithExplicitBucketBoundaries(timeUntilTxConfirmedBuckets...),
	)
	if err != nil {
		initErr = errors.Join(initErr, fmt.Errorf("txm_time_until_tx_confirmed: %w", err))
	}

	reachedMaxAttempts, err := beholder.GetMeter().Int64Gauge("txm_reached_max_attempts")
	if err != nil {
		initErr = errors.Join(initErr, fmt.Errorf("txm_reached_max_attempts: %w", err))
	}

	rpcNonce, err := beholder.GetMeter().Int64Gauge("txm_rpc_nonce")
	if err != nil {
		initErr = errors.Join(initErr, fmt.Errorf("txm_rpc_nonce: %w", err))
	}

	lifecycleFailure, err := beholder.GetMeter().Int64Counter("txm_transaction_lifecycle_failure_total")
	if err != nil {
		initErr = errors.Join(initErr, fmt.Errorf("txm_transaction_lifecycle_failure_total: %w", err))
	}

	// It is very unlikely that another metric will be initialized correctly if there is even a single failure,
	// so it's safer if we use a NOOP metric struct for everything and log an error instead.
	if initErr != nil {
		lggr.Errorw("Failed to initialize TXM metrics; using noop metrics", "err", initErr)
		return NewNoopTxmMetrics()
	}

	return &txmMetrics{
		lggr:                 lggr,
		chainID:              chainID,
		Labeler:              metrics.NewLabeler().With("chainID", chainID.String()),
		numBroadcastedTxs:    numBroadcastedTxs,
		numConfirmedTxs:      numConfirmedTxs,
		numNonceGaps:         numNonceGaps,
		reachedMaxAttempts:   reachedMaxAttempts,
		timeUntilTxConfirmed: timeUntilTxConfirmed,
		rpcNonce:             rpcNonce,
		lifecycleFailure:     lifecycleFailure,
	}
}

func NewNoopTxmMetrics() Metrics {
	return noopTxmMetrics{}
}

// LifecycleFailureStage represents a stage in the transaction lifecycle where a failure can occur.
type LifecycleFailureStage string

const (
	StageCreate         LifecycleFailureStage = "create"
	StageInFlightSubset LifecycleFailureStage = "in_flight_subset"
	StageMaxInFlight    LifecycleFailureStage = "max_in_flight"
	StageBroadcast      LifecycleFailureStage = "broadcast"
	StageNonceAt        LifecycleFailureStage = "nonce_at"

	// SVR-specific stages.
	StageCreatePrimary LifecycleFailureStage = "create_primary"
	StageAuction       LifecycleFailureStage = "auction"
)

// IncrementLifecycleFailure increments the lifecycle failure counter for the given stage.
func (m *txmMetrics) IncrementLifecycleFailure(ctx context.Context, stage LifecycleFailureStage) {
	m.lifecycleFailure.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String("chainID", m.chainID.String()),
			attribute.String("stage", string(stage)),
		),
	)
}

func (m *txmMetrics) IncrementNumBroadcastedTxs(ctx context.Context, address common.Address) {
	promNumBroadcastedTxs.WithLabelValues(m.chainID.String(), address.String()).Add(float64(1))
	m.numBroadcastedTxs.Add(ctx, 1, metric.WithAttributes(
		attribute.String("address", address.String()),
		attribute.String("chainID", m.chainID.String())),
	)
}

func (m *txmMetrics) IncrementNumConfirmedTxs(ctx context.Context, confirmedTransactions int, address common.Address) {
	promNumConfirmedTxs.WithLabelValues(m.chainID.String(), address.String()).Add(float64(confirmedTransactions))
	m.numConfirmedTxs.Add(ctx, int64(confirmedTransactions), metric.WithAttributes(
		attribute.String("address", address.String()),
		attribute.String("chainID", m.chainID.String())),
	)
}

func (m *txmMetrics) IncrementNumNonceGaps(ctx context.Context, address common.Address) {
	promNumNonceGaps.WithLabelValues(m.chainID.String(), address.String()).Add(float64(1))
	m.numNonceGaps.Add(ctx, 1, metric.WithAttributes(
		attribute.String("address", address.String()),
		attribute.String("chainID", m.chainID.String())),
	)
}

func (m *txmMetrics) ReachedMaxAttempts(ctx context.Context, reached bool, address common.Address) {
	var value float64
	if reached {
		value = 1
	}
	promReachedMaxAttempts.WithLabelValues(m.chainID.String(), address.String()).Set(value)
	m.reachedMaxAttempts.Record(ctx, int64(value), metric.WithAttributes(
		attribute.String("address", address.String()),
		attribute.String("chainID", m.chainID.String())),
	)
}

// RecordTimeUntilTxConfirmed records the broadcast-to-inclusion time in seconds.
func (m *txmMetrics) RecordTimeUntilTxConfirmed(ctx context.Context, duration float64, address common.Address) {
	promTimeUntilTxConfirmed.WithLabelValues(m.chainID.String(), address.String()).Observe(duration)
	m.timeUntilTxConfirmed.Record(ctx, duration, metric.WithAttributes(
		attribute.String("address", address.String()),
		attribute.String("chainID", m.chainID.String())),
	)
}

func (m *txmMetrics) SetRPCNonce(ctx context.Context, address common.Address, nonce uint64) {
	promRPCNonce.WithLabelValues(m.chainID.String(), address.String()).Set(float64(nonce))
	if nonce > math.MaxInt64 {
		m.lggr.Warnw("RPC nonce exceeds Beholder gauge range; skipping sample", "chainID", m.chainID.String(), "address", address.String(), "nonce", nonce)
		return
	}
	m.rpcNonce.Record(ctx, int64(nonce), metric.WithAttributes(
		attribute.String("address", address.String()),
		attribute.String("chainID", m.chainID.String())),
	)
}

func (m *txmMetrics) EmitTxMessage(ctx context.Context, txHash common.Hash, fromAddress common.Address, tx *types.Transaction, gasLimit uint64) error {
	return EmitTxMessage(ctx, m.chainID.String(), txHash, fromAddress, tx, gasLimit)
}

func EmitTxMessage(ctx context.Context, chainID string, txHash common.Hash, fromAddress common.Address, tx *types.Transaction, gasLimit uint64) error {
	meta, err := tx.GetMeta()
	if err != nil {
		return fmt.Errorf("failed to get meta for tx %s: %w", txHash, err)
	}

	var destAddress string
	if meta != nil && meta.FwdrDestAddress != nil {
		destAddress = meta.FwdrDestAddress.String()
	}

	toAddress := common.Address{}
	if !tx.IsPurgeable {
		toAddress = tx.ToAddress
	}

	var dualBroadcastParams *string
	if meta != nil && meta.DualBroadcast != nil && *meta.DualBroadcast {
		dualBroadcastParams = meta.DualBroadcastParams
	}

	var gasLimitPtr *uint64
	if gasLimit != 0 {
		gasLimitPtr = &gasLimit
	}

	message := &svrv1.TxMessage{
		Hash:                txHash.String(),
		FromAddress:         fromAddress.String(),
		ToAddress:           toAddress.String(),
		Nonce:               strconv.FormatUint(*tx.Nonce, 10),
		CreatedAt:           time.Now().UnixMicro(),
		ChainId:             chainID,
		FeedAddress:         destAddress,
		DualBroadcastParams: dualBroadcastParams,
		GasLimit:            gasLimitPtr,
	}

	messageBytes, err := proto.Marshal(message)
	if err != nil {
		return err
	}

	return beholder.GetEmitter().Emit(
		ctx,
		messageBytes,
		"beholder_domain", "svr",
		"beholder_entity", "svr.v1.TxMessage",
		"beholder_data_schema", "/beholder-tx-message/versions/2",
	)
}

// noopTxmMetrics is a no-op implementation of the Metrics interface.
// It allows the app to run without being blocked in case of metrics initialization errors.
type noopTxmMetrics struct{}

func (noopTxmMetrics) IncrementLifecycleFailure(context.Context, LifecycleFailureStage) {}

func (noopTxmMetrics) IncrementNumBroadcastedTxs(context.Context, common.Address) {}

func (noopTxmMetrics) IncrementNumConfirmedTxs(context.Context, int, common.Address) {}

func (noopTxmMetrics) IncrementNumNonceGaps(context.Context, common.Address) {}

func (noopTxmMetrics) ReachedMaxAttempts(context.Context, bool, common.Address) {}

func (noopTxmMetrics) RecordTimeUntilTxConfirmed(context.Context, float64, common.Address) {}

func (noopTxmMetrics) SetRPCNonce(context.Context, common.Address, uint64) {}

func (noopTxmMetrics) EmitTxMessage(context.Context, common.Hash, common.Address, *types.Transaction, uint64) error {
	return nil
}
