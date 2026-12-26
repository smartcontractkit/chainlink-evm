package txmgr

import (
	"context"
	"fmt"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	"github.com/smartcontractkit/chainlink-framework/metrics"
)

var (
	promNumSuccessfulTxs = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tx_manager_num_successful_transactions",
		Help: "Total number of successful transactions. Note that this can err to be too high since transactions are counted on each confirmation, which can happen multiple times per transaction in the case of re-orgs",
	}, []string{"chainID"})
	promRevertedTxCount = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tx_manager_num_tx_reverted",
		Help: "Number of times a transaction reverted on-chain. Note that this can err to be too high since transactions are counted on each confirmation, which can happen multiple times per transaction in the case of re-orgs",
	}, []string{"chainID"})
	promFwdTxCount = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tx_manager_fwd_tx_count",
		Help: "The number of forwarded transaction attempts labeled by status",
	}, []string{"chainID", "successful"})
	promTxAttemptCount = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tx_manager_tx_attempt_count",
		Help: "The number of transaction attempts that are currently being processed by the transaction manager",
	}, []string{"chainID"})
	promNumFinalizedTxs = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tx_manager_num_finalized_transactions",
		Help: "Total number of finalized transactions",
	}, []string{"chainID"})
	promPendingTxQueueUtilization = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "txm_pending_tx_queue_utilization",
		Help: "Queue utilization in [0,1] = depth/capacity.",
	}, []string{"chainID"})
	promOldestNonTerminalTxAgeSeconds = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tx_manager_tx_oldest_non_terminal_age_seconds",
		Help: "Age in seconds of the oldest evm.tx not in a terminal state (finalized or fatal_error); 0 if none. Useful for stuck-tx alerts (unlike a simple count, steady load can still show ~0 if txs complete quickly).",
	}, []string{"chainID"})
	promRPCNonce = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tx_manager_rpc_nonce",
		Help: "The mined transaction count reported by the RPC node for a given address at the latest block, i.e. the next nonce to be mined (highest mined nonce + 1).",
	}, []string{"chainID", "address"})
)

type evmTxmMetrics struct {
	metrics.GenericTXMMetrics
	chainID                       string
	numSuccessfulTxs              metric.Int64Counter
	numRevertedTxs                metric.Int64Counter
	fwdTxCount                    metric.Int64Counter
	txAttemptCount                metric.Float64Gauge
	numFinalizedTxs               metric.Int64Counter
	pendingTxQueueUtilization     metric.Float64Gauge
	oldestNonTerminalTxAgeSeconds metric.Float64Gauge
	rpcNonce                      metric.Int64Gauge
}

func NewEVMTxmMetrics(chainID string) (*evmTxmMetrics, error) {
	genericTXMMetrics, err := metrics.NewGenericTxmMetrics(chainID)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize generic TXM metrics: %w", err)
	}

	numSuccessfulTxs, err := beholder.GetMeter().Int64Counter("tx_manager_num_successful_transactions")
	if err != nil {
		return nil, fmt.Errorf("failed to register number of successful transactions metric: %w", err)
	}

	numRevertedTxs, err := beholder.GetMeter().Int64Counter("tx_manager_num_tx_reverted")
	if err != nil {
		return nil, fmt.Errorf("failed to register number of reverted transactions metric: %w", err)
	}

	fwdTxCount, err := beholder.GetMeter().Int64Counter("tx_manager_fwd_tx_count")
	if err != nil {
		return nil, fmt.Errorf("failed to register forward transaction count metric: %w", err)
	}

	txAttemptCount, err := beholder.GetMeter().Float64Gauge("tx_manager_tx_attempt_count")
	if err != nil {
		return nil, fmt.Errorf("failed to register transaction attempt count metric: %w", err)
	}

	numFinalizedTxs, err := beholder.GetMeter().Int64Counter("tx_manager_num_finalized_transactions")
	if err != nil {
		return nil, fmt.Errorf("failed to register number of finalized transactions metric: %w", err)
	}

	pendingTxQueueUtilization, err := beholder.GetMeter().Float64Gauge("txm_pending_tx_queue_utilization")
	if err != nil {
		return nil, fmt.Errorf("failed to register pending tx queue utilization: %w", err)
	}

	oldestNonTerminalTxAgeSeconds, err := beholder.GetMeter().Float64Gauge("tx_manager_tx_oldest_non_terminal_age_seconds")
	if err != nil {
		return nil, fmt.Errorf("failed to register oldest non-terminal transaction age metric: %w", err)
	}

	rpcNonce, err := beholder.GetMeter().Int64Gauge("tx_manager_rpc_nonce") //nolint:staticcheck // consistent with the other metrics here; injecting a meter would change the exported constructor
	if err != nil {
		return nil, fmt.Errorf("failed to register RPC nonce metric: %w", err)
	}

	return &evmTxmMetrics{
		chainID:                       chainID,
		GenericTXMMetrics:             genericTXMMetrics,
		numSuccessfulTxs:              numSuccessfulTxs,
		numRevertedTxs:                numRevertedTxs,
		fwdTxCount:                    fwdTxCount,
		txAttemptCount:                txAttemptCount,
		numFinalizedTxs:               numFinalizedTxs,
		pendingTxQueueUtilization:     pendingTxQueueUtilization,
		oldestNonTerminalTxAgeSeconds: oldestNonTerminalTxAgeSeconds,
		rpcNonce:                      rpcNonce,
	}, nil
}

func (m *evmTxmMetrics) RecordPendingTxQueueUtilization(ctx context.Context, utilization float64) {
	promPendingTxQueueUtilization.WithLabelValues(m.chainID).Set(utilization)
	m.pendingTxQueueUtilization.Record(ctx, utilization, metric.WithAttributes(attribute.String("chainID", m.chainID)))
}

func (m *evmTxmMetrics) IncrementNumSuccessfulTxs(ctx context.Context) {
	promNumSuccessfulTxs.WithLabelValues(m.chainID).Add(float64(1))
	m.numSuccessfulTxs.Add(ctx, 1, metric.WithAttributes(attribute.String("chainID", m.chainID)))
}

func (m *evmTxmMetrics) IncrementNumRevertedTxs(ctx context.Context) {
	promRevertedTxCount.WithLabelValues(m.chainID).Add(float64(1))
	m.numRevertedTxs.Add(ctx, 1, metric.WithAttributes(attribute.String("chainID", m.chainID)))
}

func (m *evmTxmMetrics) IncrementFwdTxCount(ctx context.Context, successful bool) {
	promFwdTxCount.WithLabelValues(m.chainID, strconv.FormatBool(successful)).Add(float64(1))
	m.fwdTxCount.Add(ctx, 1, metric.WithAttributes(attribute.String("chainID", m.chainID), attribute.Bool("successful", successful)))
}

func (m *evmTxmMetrics) RecordTxAttemptCount(ctx context.Context, value float64) {
	promTxAttemptCount.WithLabelValues(m.chainID).Set(value)
	m.txAttemptCount.Record(ctx, value, metric.WithAttributes(attribute.String("chainID", m.chainID)))
}

func (m *evmTxmMetrics) AddNumFinalizedTxs(ctx context.Context, n int64) {
	if n <= 0 {
		return
	}
	promNumFinalizedTxs.WithLabelValues(m.chainID).Add(float64(n))
	m.numFinalizedTxs.Add(ctx, n, metric.WithAttributes(attribute.String("chainID", m.chainID)))
}

func (m *evmTxmMetrics) RecordOldestNonTerminalTxAgeSeconds(ctx context.Context, seconds float64) {
	promOldestNonTerminalTxAgeSeconds.WithLabelValues(m.chainID).Set(seconds)
	m.oldestNonTerminalTxAgeSeconds.Record(ctx, seconds, metric.WithAttributes(attribute.String("chainID", m.chainID)))
}

func (m *evmTxmMetrics) RecordRPCNonce(ctx context.Context, address common.Address, nonce int64) {
	promRPCNonce.WithLabelValues(m.chainID, address.String()).Set(float64(nonce))
	m.rpcNonce.Record(ctx, nonce, metric.WithAttributes(attribute.String("chainID", m.chainID), attribute.String("address", address.String())))
}
