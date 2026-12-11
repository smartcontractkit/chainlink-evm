package monitor

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
)

// nonceCheckInterval throttles the per-key NonceAt call. The balance worker wakes on every new
// head, which would otherwise double RPC load on fast chains; the nonce only needs to show
// progress over hours.
const nonceCheckInterval = time.Minute

const accountNonceMetricName = "evm_account_nonce"

// promAccountNonce is the latest on-chain (mined) nonce of each enabled key. It is read from the
// chain rather than counted locally, so it survives node restarts and is reported for every
// enabled key from startup, including keys that have not landed a transaction since. A nonce
// that stops advancing while peers' nonces advance means the key is not transmitting.
var promAccountNonce = promauto.NewGaugeVec(
	prometheus.GaugeOpts{Name: accountNonceMetricName, Help: "Latest mined nonce of each enabled EVM account"},
	[]string{"account", "chainID"},
)

type nonceRecorder struct {
	chainID   string
	gauge     metric.Int64Gauge
	lastMtx   sync.Mutex
	lastCheck map[common.Address]time.Time
	interval  time.Duration
	nowFunc   func() time.Time
}

func newNonceRecorder(chainID string) (*nonceRecorder, error) {
	gauge, err := beholder.GetMeter().Int64Gauge(accountNonceMetricName)
	if err != nil {
		return nil, fmt.Errorf("failed to register %s metric: %w", accountNonceMetricName, err)
	}
	return &nonceRecorder{
		chainID:   chainID,
		gauge:     gauge,
		lastCheck: make(map[common.Address]time.Time),
		interval:  nonceCheckInterval,
		nowFunc:   time.Now,
	}, nil
}

// due reports whether address has not been checked within the interval, and if so marks it as
// checked now so concurrent workers do not issue duplicate calls.
func (r *nonceRecorder) due(address common.Address) bool {
	r.lastMtx.Lock()
	defer r.lastMtx.Unlock()
	now := r.nowFunc()
	if last, ok := r.lastCheck[address]; ok && now.Sub(last) < r.interval {
		return false
	}
	r.lastCheck[address] = now
	return true
}

func (r *nonceRecorder) record(ctx context.Context, address common.Address, nonce uint64) {
	promAccountNonce.WithLabelValues(address.Hex(), r.chainID).Set(float64(nonce))
	r.gauge.Record(ctx, int64(nonce), metric.WithAttributes( //nolint:gosec // nonces fit in int64
		attribute.String("chainID", r.chainID),
		attribute.String("account", address.Hex())))
}

func (w *worker) checkAccountNonce(ctx context.Context, address common.Address) {
	if w.bm.nonces == nil || !w.bm.nonces.due(address) {
		return
	}
	// nil block number = latest mined nonce. PendingNonceAt would count transactions still in
	// the mempool and advance even when nothing lands.
	nonce, err := w.bm.ethClient.NonceAt(ctx, address, nil)
	if err != nil {
		w.bm.eng.Warnw("BalanceMonitor: error getting nonce for key "+address.Hex(), "err", err, "address", address)
		return
	}
	w.bm.nonces.record(ctx, address, nonce)
}
