package channeldefinitions

import (
	"bytes"
	"context"
	"crypto/sha3"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jpillora/backoff"
	"github.com/klauspost/compress/zstd"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	clhttp "github.com/smartcontractkit/chainlink-common/pkg/http"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/types/query"
	"github.com/smartcontractkit/chainlink-common/pkg/types/query/primitives"
	"github.com/smartcontractkit/chainlink-data-streams/llo/channelsource"
	"github.com/smartcontractkit/chainlink-evm/gethwrappers/llo-feeds/generated/channel_config_store"
	"github.com/smartcontractkit/chainlink-evm/pkg/logpoller"
)

const (
	// MaxChannelDefinitionsFileSize is a sanity limit to avoid OOM for a
	// maliciously large file. It should be much larger than any real expected
	// channel definitions file. It limits both the downloaded file and the
	// decompressed JSON of a zstd compressed file.
	MaxChannelDefinitionsFileSize = 25 * 1024 * 1024 // 25MB
	// How often we query logpoller for new logs
	defaultLogPollInterval = 1 * time.Second
	// dbPersistLoopInterval is the interval at which we check for failed persistence and attempt to save again
	dbPersistLoopInterval = 1 * time.Second
	// defaultFetchTimeout is the default timeout for fetching channel definitions.
	defaultFetchTimeout = 15 * time.Second
	// fetchRetryTimeout is the timeout for retrying to fetch channel definitions.
	fetchRetryTimeout = 4 * defaultFetchTimeout

	// MaxChannelsPerAdder is the maximum number of channels allowed per adder source. This limit
	// is enforced based on existing channels from the same source in currentDefinitions plus new
	// channels being added incrementally. The limit check occurs during processing, not on the
	// total file size.
	MaxChannelsPerAdder = 100

	// newChannelDefinitionEventName is the ABI event name for NewChannelDefinition events.
	newChannelDefinitionEventName = "NewChannelDefinition"
	// channelDefinitionAddedEventName is the ABI event name for ChannelDefinitionAdded events.
	channelDefinitionAddedEventName = "ChannelDefinitionAdded"

	// SourceOwner represents the owner source for channel definitions, which has full authority.
	// This defaults to 0 as the SourceOwner has no adder ID and is the contract owner.
	// Only NewChannelDefinition events are marked as SourceOwner.
	SourceOwner uint32 = 0

	// SingleChannelDefinitionsFormat is the format of the channel definitions for a single source.
	SingleChannelDefinitionsFormat uint32 = 0

	// MultiChannelDefinitionsFormat is the format of the channel definitions for multiple sources.
	MultiChannelDefinitionsFormat uint32 = 1
)

var (
	// channelConfigStoreABI is the parsed ABI for the ChannelConfigStore contract.
	channelConfigStoreABI abi.ABI
	// NewChannelDefinition is the topic hash for the NewChannelDefinition event.
	NewChannelDefinition = (channel_config_store.ChannelConfigStoreNewChannelDefinition{}).Topic()
	// ChannelDefinitionAdded is the topic hash for the ChannelDefinitionAdded event.
	ChannelDefinitionAdded = (channel_config_store.ChannelConfigStoreChannelDefinitionAdded{}).Topic()
	// NoLimitSortAsc is a query configuration that sorts results by sequence in ascending order with no limit.
	NoLimitSortAsc = query.NewLimitAndSort(query.Limit{}, query.NewSortBySequence(query.Asc))

	cdcCommonLabels = []string{"don_id", "addr"}

	channelDefinitionCacheChannels = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "llo",
		Subsystem: "channeldefinitions",
		Name:      "channels",
		Help:      "Channels in the merged outcome definitions, by source and tombstone state",
	},
		[]string{"don_id", "addr", "source", "tombstone"},
	)

	// reason is one of: feed_id_collision, adder_tombstone, adder_backfill, adder_conflict, adder_limit, unknown_source
	channelDefinitionCacheMergeRejects = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "channeldefinitions",
		Name:      "merge_rejects_total",
		Help:      "Channel definitions rejected during merge, by reason",
	},
		[]string{"don_id", "addr", "source", "reason"},
	)

	channelDefinitionCacheTombstonesReaped = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "channeldefinitions",
		Name:      "tombstones_reaped_total",
		Help:      "Tombstoned channels fully dropped after being omitted by the owner",
	},
		cdcCommonLabels,
	)

	channelDefinitionCacheVersion = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "llo",
		Subsystem: "channeldefinitions",
		Name:      "version",
		Help:      "Latest owner definitions version",
	},
		cdcCommonLabels,
	)

	channelDefinitionCacheLastBlockNum = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "llo",
		Subsystem: "channeldefinitions",
		Name:      "last_block_num",
		Help:      "Latest block number from which channel definitions were processed",
	},
		cdcCommonLabels,
	)

	// outcome is one of: success, invalid_url, http_error, sha_mismatch, decompress_error, decode_error, gave_up
	channelDefinitionCacheFetches = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "channeldefinitions",
		Name:      "fetches_total",
		Help:      "Channel definitions fetch attempts, by outcome",
	},
		[]string{"don_id", "addr", "source", "outcome"},
	)

	channelDefinitionCacheFetchDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "llo",
		Subsystem: "channeldefinitions",
		Name:      "fetch_duration_seconds",
		Help:      "Time taken to fetch and verify a channel definitions file",
		Buckets:   []float64{.1, .5, 1, 2.5, 5, 10, 15, 30, 60},
	},
		[]string{"don_id", "addr", "source"},
	)

	channelDefinitionCacheFetchBytes = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "llo",
		Subsystem: "channeldefinitions",
		Name:      "fetch_bytes",
		Help:      "Size of fetched channel definitions files, to be watched against MaxChannelDefinitionsFileSize",
		Buckets:   prometheus.ExponentialBuckets(1024, 4, 8),
	},
		[]string{"don_id", "addr", "source"},
	)

	channelDefinitionCachePersistErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "channeldefinitions",
		Name:      "persist_errors_total",
		Help:      "Failures persisting channel definitions to the database",
	},
		cdcCommonLabels,
	)
)

func init() {
	var err error
	channelConfigStoreABI, err = abi.JSON(strings.NewReader(channel_config_store.ChannelConfigStoreABI))
	if err != nil {
		panic(err)
	}
}

type ChannelDefinitionCacheORM interface {
	LoadChannelDefinitions(ctx context.Context, addr common.Address, donID uint32) (pd *channelsource.PersistedDefinitions, err error)
	StoreChannelDefinitions(ctx context.Context, addr common.Address, donID, version uint32, dfns json.RawMessage, blockNum int64, format uint32) (err error)
	CleanupChannelDefinitions(ctx context.Context, addr common.Address, donID uint32) error
}

var _ llotypes.ChannelDefinitionCache = &channelDefinitionCache{}

// LogPoller is an interface for querying blockchain logs. It provides methods to get the latest block,
// filter logs by expressions, and manage log filters.
type LogPoller interface {
	LatestBlock(ctx context.Context) (logpoller.Block, error)
	FilteredLogs(ctx context.Context, filter []query.Expression, limitAndSort query.LimitAndSort, queryName string) ([]logpoller.Log, error)
	RegisterFilter(ctx context.Context, filter logpoller.Filter) error
	UnregisterFilter(ctx context.Context, filterName string) error
}

// Option is a function type for configuring channelDefinitionCache options.
type Option func(*channelDefinitionCache)

// WithLogPollInterval returns an Option that sets the log polling interval for the cache.
func WithLogPollInterval(d time.Duration) Option {
	return func(c *channelDefinitionCache) {
		c.logPollInterval = d
	}
}

// Definitions holds the in-memory state of channel definitions for a channel definition cache.
// It tracks the latest block number processed, the version (for owner sources), and
// source definitions keyed by source ID.
type Definitions struct {
	LastBlockNum int64                                     // The latest block number from which channel definitions were processed
	Version      uint32                                    // The version number from the owner source (only updated for SourceOwner)
	Sources      map[uint32]channelsource.SourceDefinition // Channel definitions grouped by source ID
}

// channelDefinitionCache maintains an in-memory cache of channel definitions fetched from on-chain
// events and external URLs. It polls the blockchain for new channel definition events, fetches
// definitions from URLs, verifies SHA hashes, merges definitions from multiple sources according
// to authority rules, and persists source definitions (map[uint32]channelsource.SourceDefinition) to the database.
type channelDefinitionCache struct {
	services.StateMachine

	orm       ChannelDefinitionCacheORM
	client    HTTPClient
	httpLimit int64

	filterName      string
	lp              LogPoller
	logPollInterval time.Duration
	addr            common.Address
	donID           uint32
	donIDTopic      common.Hash
	// Cached metric label values for addr and donID, to avoid re-formatting them on every
	// Definitions() call, which runs once per OCR round.
	donIDLabel       string
	addrLabel        string
	ownerFilterExprs []query.Expression
	adderFilterExprs []query.Expression
	lggr             logger.SugaredLogger
	initialBlockNum  int64

	fetchTriggerCh chan channelsource.Trigger

	definitionsMu sync.RWMutex
	definitions   Definitions

	persistMu         sync.RWMutex
	persistedBlockNum int64

	// gaugedSources tracks the sources currently reported by channelDefinitionCacheChannels, so
	// that sources which stop contributing channels can have their stale gauges removed.
	gaugedSourcesMu sync.Mutex
	gaugedSources   map[uint32]struct{}

	wg     sync.WaitGroup
	chStop services.StopChan
}

// HTTPClient is an interface for making HTTP requests. It matches the standard library's
// http.Client interface.
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// NewChannelDefinitionCache creates a new channel definition cache that monitors on-chain events
// for channel definition updates. It configures log polling filters for both owner and adder events,
// sets up the initial state, and applies any provided options. The cache must be started via Start()
// before it begins polling and fetching definitions.
func NewChannelDefinitionCache(lggr logger.Logger, orm ChannelDefinitionCacheORM, client HTTPClient, lp logpoller.LogPoller, addr common.Address, donID uint32, fromBlock int64, options ...Option) llotypes.ChannelDefinitionCache {
	cdc := &channelDefinitionCache{
		orm:             orm,
		client:          client,
		httpLimit:       MaxChannelDefinitionsFileSize,
		filterName:      ChannelDefinitionCacheFilterName(addr, donID),
		lp:              lp,
		logPollInterval: defaultLogPollInterval,
		addr:            addr,
		donID:           donID,
		donIDTopic:      common.BigToHash(big.NewInt(int64(donID))),
		donIDLabel:      strconv.FormatUint(uint64(donID), 10),
		addrLabel:       addr.Hex(),
		lggr:            logger.Sugared(lggr).Named("ChannelDefinitionCache").With("addr", addr, "fromBlock", fromBlock),
		fetchTriggerCh:  make(chan channelsource.Trigger, 1),
		initialBlockNum: fromBlock,
		chStop:          make(chan struct{}),
		definitions: Definitions{
			Sources: make(map[uint32]channelsource.SourceDefinition),
		},
	}

	cdc.ownerFilterExprs = []query.Expression{
		logpoller.NewAddressFilter(addr),
		logpoller.NewEventSigFilter(NewChannelDefinition),
		logpoller.NewEventByTopicFilter(1, []logpoller.HashedValueComparator{
			{Values: []common.Hash{cdc.donIDTopic}, Operator: primitives.Eq},
		}),
		// Optimize for fast pickup of new channel definitions.
		// On Arbitrum, finalization can take a long time.
		query.Confidence(primitives.Unconfirmed),
	}

	cdc.adderFilterExprs = []query.Expression{
		logpoller.NewAddressFilter(addr),
		logpoller.NewEventSigFilter(ChannelDefinitionAdded),
		logpoller.NewEventByTopicFilter(1, []logpoller.HashedValueComparator{
			{Values: []common.Hash{cdc.donIDTopic}, Operator: primitives.Eq},
		}),
		// Optimize for fast pickup of new channel definitions.
		// On Arbitrum, finalization can take a long time.
		query.Confidence(primitives.Unconfirmed),
	}

	for _, option := range options {
		option(cdc)
	}
	return cdc
}

// Start initializes the channel definition cache by loading persisted state from the database,
// registering logpoller filters, and launching three concurrent asynchronous loops:
// 1. pollChainLoop: Periodically queries logpoller for new channel definition events
// 2. fetchLatestLoop: Receives fetch triggers and coordinates fetching definitions from URLs
// 3. persistLoop: Periodically persists the in-memory source definitions to the database
// All loops run until the cache is stopped via Close().
func (c *channelDefinitionCache) Start(ctx context.Context) error {
	return c.StartOnce("ChannelDefinitionCache", func() (err error) {
		err = c.lp.RegisterFilter(ctx, logpoller.Filter{
			Name:      c.filterName,
			EventSigs: []common.Hash{NewChannelDefinition, ChannelDefinitionAdded},
			Topic2:    []common.Hash{c.donIDTopic},
			Addresses: []common.Address{c.addr},
		})

		if err != nil {
			return err
		}

		var pd *channelsource.PersistedDefinitions
		if pd, err = c.orm.LoadChannelDefinitions(ctx, c.addr, c.donID); err != nil {
			return err
		}

		c.definitions.Sources = make(map[uint32]channelsource.SourceDefinition)
		if pd != nil {
			if pd.Format == MultiChannelDefinitionsFormat {
				var sources map[uint32]channelsource.SourceDefinition
				if sources, err = decodePersistedSourceDefinitions(pd.Definitions); err != nil {
					return err
				}
				c.definitions.Sources = sources
			}
			c.definitions.Version = pd.Version
			c.definitions.LastBlockNum = pd.BlockNum
			c.persistedBlockNum = pd.BlockNum
			if pd.BlockNum+1 > c.initialBlockNum {
				c.initialBlockNum = pd.BlockNum
			}
		}

		channelDefinitionCacheVersion.
			WithLabelValues(c.donIDLabel, c.addrLabel).Set(float64(c.definitions.Version))
		channelDefinitionCacheLastBlockNum.
			WithLabelValues(c.donIDLabel, c.addrLabel).Set(float64(c.definitions.LastBlockNum))

		c.lggr.Infow("started channel definition cache", "definitions", c.definitions, "initialBlockNum", c.initialBlockNum, "persistedBlockNum", c.persistedBlockNum, "definitionsVersion", c.definitions.Version)

		c.wg.Add(3)
		// We have three concurrent loops
		// 1. Poll chain for new logs
		// 2. Fetch latest definitions from URL and verify SHA, according to latest log
		// 3. Persist definitions to database
		go c.pollChainLoop()
		go c.fetchLatestLoop()
		go c.persistLoop()
		return nil
	})
}

// blockNumFromUint64 converts a uint64 block number to int64.
// This is safe as block numbers are well within int64 range.
func blockNumFromUint64(blockNum uint64) int64 {
	//nolint:gosec // disable G115
	return int64(blockNum)
}

// unpackOwnerLog unpacks and validates an owner log from logpoller.
// Returns the unpacked log and an error if unpacking or validation fails.
func (c *channelDefinitionCache) unpackOwnerLog(log logpoller.Log) (*channel_config_store.ChannelConfigStoreNewChannelDefinition, error) {
	if log.EventSig != NewChannelDefinition {
		return nil, fmt.Errorf("log event signature mismatch: expected %x, got %x", NewChannelDefinition, log.EventSig)
	}

	unpacked := new(channel_config_store.ChannelConfigStoreNewChannelDefinition)
	err := channelConfigStoreABI.UnpackIntoInterface(unpacked, newChannelDefinitionEventName, log.Data)
	if err != nil {
		return nil, fmt.Errorf("failed to unpack log data: %w", err)
	}

	if len(log.Topics) < 2 {
		return nil, fmt.Errorf("log missing expected topics: got %d, expected at least 2", len(log.Topics))
	}

	unpacked.DonId = new(big.Int).SetBytes(log.Topics[1])
	//nolint:gosec // disable G115
	unpacked.Raw.BlockNumber = uint64(log.BlockNumber)

	// Validate donID matches
	if unpacked.DonId.Cmp(big.NewInt(int64(c.donID))) != 0 {
		return nil, fmt.Errorf("donID mismatch: expected %d, got %s", c.donID, unpacked.DonId.String())
	}

	return unpacked, nil
}

// unpackAdderLog unpacks and validates an adder log from logpoller.
// Returns the unpacked log and an error if unpacking or validation fails.
func (c *channelDefinitionCache) unpackAdderLog(log logpoller.Log) (*channel_config_store.ChannelConfigStoreChannelDefinitionAdded, error) {
	if log.EventSig != ChannelDefinitionAdded {
		return nil, fmt.Errorf("log event signature mismatch: expected %x, got %x", ChannelDefinitionAdded, log.EventSig)
	}

	unpacked := new(channel_config_store.ChannelConfigStoreChannelDefinitionAdded)
	err := channelConfigStoreABI.UnpackIntoInterface(unpacked, channelDefinitionAddedEventName, log.Data)
	if err != nil {
		return nil, fmt.Errorf("failed to unpack adder log data: %w", err)
	}

	if len(log.Topics) < 3 {
		return nil, fmt.Errorf("adder log missing expected topics: got %d, expected at least 3", len(log.Topics))
	}

	unpacked.DonId = new(big.Int).SetBytes(log.Topics[1])
	//nolint:gosec // disable G115
	unpacked.ChannelAdderId = uint32(new(big.Int).SetBytes(log.Topics[2]).Uint64())
	//nolint:gosec // disable G115
	unpacked.Raw.BlockNumber = uint64(log.BlockNumber)

	// Validate donID matches
	if unpacked.DonId.Cmp(big.NewInt(int64(c.donID))) != 0 {
		return nil, fmt.Errorf("donID mismatch: expected %d, got %s", c.donID, unpacked.DonId.String())
	}

	return unpacked, nil
}

// buildFilterExprs builds filter expressions by appending block range filters to base expressions.
func buildFilterExprs(baseExprs []query.Expression, fromBlock, toBlock int64) []query.Expression {
	exprs := make([]query.Expression, 0, len(baseExprs)+2)
	exprs = append(exprs, baseExprs...)
	exprs = append(exprs,
		query.Block(strconv.FormatInt(fromBlock, 10), primitives.Gte),
		query.Block(strconv.FormatInt(toBlock, 10), primitives.Lte),
	)
	return exprs
}

// pollChainLoop is an asynchronous goroutine that periodically polls logpoller for new channel
// definition events (both owner and adder events). It processes logs sequentially by block number,
// unpacks them into fetch triggers, and sends triggers to the fetch channel for asynchronous
// processing. The loop runs until the cache is stopped, with failures logged and retried on
// the next polling interval.
func (c *channelDefinitionCache) pollChainLoop() {
	defer c.wg.Done()

	ctx, cancel := c.chStop.NewCtx()
	defer cancel()

	pollT := services.NewTicker(c.logPollInterval)
	defer pollT.Stop()

	for {
		select {
		case <-c.chStop:
			return
		case <-pollT.C:
			// failures will be tried again on the next tick
			if err := c.readLogs(ctx); err != nil {
				c.lggr.Errorw("Failed to fetch channel definitions from chain", "err", err)
				continue
			}
		}
	}
}

// readLogs queries logpoller for new channel definition events within the block range from
// the last processed block to the latest available block. It fetches adder events
// (ChannelDefinitionAdded) and owner events (NewChannelDefinition) separately, each sorted
// individually by block number (ascending), and processes them separately by passing each
// batch to processLogs for unpacking and trigger generation.
func (c *channelDefinitionCache) readLogs(ctx context.Context) (err error) {
	latestBlock, err := c.lp.LatestBlock(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		c.lggr.Debug("Logpoller has no logs yet, skipping poll")
		return nil
	} else if err != nil {
		return err
	}

	toBlock := latestBlock.BlockNumber
	fromBlock := c.scanFromBlockNum()
	if toBlock <= fromBlock {
		return nil
	}

	exprs := buildFilterExprs(c.adderFilterExprs, fromBlock, toBlock)
	logs, err := c.lp.FilteredLogs(ctx, exprs, NoLimitSortAsc, "ChannelDefinitionCachePoller - NewAdderChannelDefinition")
	if err != nil {
		return err
	}
	c.lggr.Debugw("read adder logs", "fromBlock", fromBlock, "toBlock", toBlock, "logsCount", len(logs))
	c.processLogs(logs)

	exprs = buildFilterExprs(c.ownerFilterExprs, fromBlock, toBlock)
	logs, err = c.lp.FilteredLogs(ctx, exprs, NoLimitSortAsc, "ChannelDefinitionCachePoller - NewOwnerChannelDefinition")
	if err != nil {
		return err
	}
	c.lggr.Debugw("read owner logs", "fromBlock", fromBlock, "toBlock", toBlock, "logsCount", len(logs))
	c.processLogs(logs)

	return nil
}

// scanFromBlockNum returns the next block number to scan from, ensuring no gaps between
// persisted and in-memory state.
// It returns the max between the in-memory definitions block number and the initial block number.
func (c *channelDefinitionCache) scanFromBlockNum() int64 {
	c.definitionsMu.RLock()
	defer c.definitionsMu.RUnlock()
	return max(c.definitions.LastBlockNum, c.initialBlockNum)
}

// processLogs unpacks channel definition logs into fetch triggers by extracting URL, SHA hash,
// block number, and source information. It validates logs and handles unpacking errors gracefully,
// continuing to process remaining logs even if individual logs fail. Valid triggers are sent to
// the fetch channel for asynchronous processing by fetchLatestLoop.
func (c *channelDefinitionCache) processLogs(logs []logpoller.Log) {
	for _, log := range logs {
		var trigger channelsource.Trigger
		switch log.EventSig {
		case NewChannelDefinition:
			unpacked, err := c.unpackOwnerLog(log)
			if err != nil {
				// Log warning but continue processing other logs
				c.lggr.Warnw("Failed to unpack owner log", "err", err, "blockNumber", log.BlockNumber)
				continue
			}
			trigger = channelsource.Trigger{
				Source:   SourceOwner,
				URL:      unpacked.Url,
				SHA:      unpacked.Sha,
				LogIndex: log.LogIndex,
				BlockNum: blockNumFromUint64(unpacked.Raw.BlockNumber),
				Version:  unpacked.Version,
				TxHash:   log.TxHash,
			}
		case ChannelDefinitionAdded:
			unpacked, err := c.unpackAdderLog(log)
			if err != nil {
				// Log warning but continue processing other logs
				c.lggr.Warnw("Failed to unpack adder log", "err", err, "blockNumber", log.BlockNumber)
				continue
			}
			trigger = channelsource.Trigger{
				Source:   unpacked.ChannelAdderId,
				URL:      unpacked.Url,
				SHA:      unpacked.Sha,
				LogIndex: log.LogIndex,
				BlockNum: blockNumFromUint64(unpacked.Raw.BlockNumber),
				TxHash:   log.TxHash,
			}
		default:
			c.lggr.Warnw("Unknown log event signature",
				"blockNumber", log.BlockNumber, "eventSig", log.EventSig, "logHash", log.TxHash.Hex())
			continue
		}

		c.lggr.Debugw("Got new logs", "source", trigger.Source, "url", trigger.URL, "sha", hex.EncodeToString(trigger.SHA[:]), "blockNum", trigger.BlockNum)
		select {
		case c.fetchTriggerCh <- trigger:
		case <-c.chStop:
			return
		}
	}
}

type chOpts struct {
	FeedID common.Hash `json:"feedID"`
}

// extractFeedID attempts to extract the FeedID from channel options JSON.
// Returns the FeedID if found, or an empty hash if not found or if parsing fails.
func extractFeedID(opts llotypes.ChannelOpts) common.Hash {
	if len(opts) == 0 {
		return common.Hash{}
	}

	var optsJSON chOpts
	if err := json.Unmarshal(opts, &optsJSON); err != nil {
		// If unmarshaling fails, return empty hash (not all channel types have FeedID)
		return common.Hash{}
	}
	return optsJSON.FeedID
}

// buildFeedIDMap extracts FeedIDs from channel definitions and builds a map
// from FeedID to channel ID for collision detection.
func buildFeedIDMap(definitions llotypes.ChannelDefinitions) map[common.Hash]uint32 {
	feedIDToChannelID := make(map[common.Hash]uint32)
	for channelID, def := range definitions {
		feedID := extractFeedID(def.Opts)
		if feedID != (common.Hash{}) {
			feedIDToChannelID[feedID] = channelID
		}
	}
	return feedIDToChannelID
}

// mergeDefinitions reconciles new channel definitions with the current set according to source
// authority rules. Owner definitions (SourceOwner) have full authority: they can add, update, or
// tombstone (delete) channels. Non-tombstoned channels missing from newDefinitions are preserved;
// channels must be explicitly tombstoned to be removed. Previously tombstoned channels that are
// omitted from the owner's newDefinitions are dropped (fully removed) from currentDefinitions.
// Adder definitions (non-owner sources) have limited authority: they can only add new channels,
// not overwrite, tombstone channels or add history_backfills.
//
// Adder limits are enforced:
//   - MaxChannelsPerAdder: The limit is enforced based on existing channels from the same source
//     in currentDefinitions plus new channels being added incrementally. The check occurs before
//     each new channel addition. Existing channels that are already in currentDefinitions are
//     skipped and do not count toward new additions.
//
// FeedID uniqueness is enforced:
//   - All channels must have unique FeedIDs in their options. If a new channel has a FeedID that
//     collides with an existing channel, the new channel is logged and skipped (not added).
func (c *channelDefinitionCache) mergeDefinitions(source uint32, currentDefinitions llotypes.ChannelDefinitions, newDefinitions llotypes.ChannelDefinitions, feedIDToChannelID map[common.Hash]uint32) {
	sourceLabel := strconv.FormatUint(uint64(source), 10)

	// Drop previously tombstoned channels that the owner has omitted from newDefinitions.
	// Only tombstoned channels are allowed to be dropped by the owner to eventually remove them from the OCR state.
	// Reap before the owner's channels are merged, so the FeedIDs the reaped channels release are
	// claimed by the owner before the adders that follow.
	if source == SourceOwner {
		var reaped float64
		for channelID, def := range currentDefinitions {
			if def.Tombstone {
				if _, exists := newDefinitions[channelID]; !exists {
					delete(currentDefinitions, channelID)
					reaped++
					feedID := extractFeedID(def.Opts)
					if feedID != (common.Hash{}) {
						delete(feedIDToChannelID, feedID)
					}
				}
			}
		}
		if reaped > 0 {
			channelDefinitionCacheTombstonesReaped.
				WithLabelValues(c.donIDLabel, c.addrLabel).Add(reaped)
		}
	}

	// Count the number of channels for adder sources in the current definitions
	var numberOfChannels uint32
	if source > SourceOwner {
		for _, def := range currentDefinitions {
			if def.Source == source {
				numberOfChannels++
			}
		}
	}

	// process new definitions in a deterministic order
	channelIDs := make([]llotypes.ChannelID, 0, len(newDefinitions))
	for channelID := range newDefinitions {
		channelIDs = append(channelIDs, channelID)
	}
	slices.Sort(channelIDs)

	for i, channelID := range channelIDs {
		def := newDefinitions[channelID]

		// Check for FeedID collision before adding the channel
		newFeedID := extractFeedID(def.Opts)
		if newFeedID != (common.Hash{}) {
			if existingChannelID, exists := feedIDToChannelID[newFeedID]; exists && existingChannelID != channelID {
				c.lggr.Warnw("feedID collision detected, skipping channel definition",
					"channelID", channelID, "feedID", newFeedID.Hex(), "existingChannelID", existingChannelID, "source", source)
				c.countMergeReject(sourceLabel, "feed_id_collision")
				continue
			}
		}

		switch {
		case source == SourceOwner:
			currentDefinitions[channelID] = def

			// Update FeedID map after adding the channel
			if newFeedID != (common.Hash{}) {
				feedIDToChannelID[newFeedID] = channelID
			}

		case source > SourceOwner:
			if def.Tombstone {
				c.lggr.Debugw("invalid channel tombstone, cannot be added by source",
					"channelID", channelID, "source", source)
				c.countMergeReject(sourceLabel, "adder_tombstone")
				continue
			}

			if def.ReportFormat == llotypes.ReportFormatHistoryBackfill {
				c.lggr.Warnw("history_backfill channel cannot be added by source",
					"channelID", channelID, "source", source)
				c.countMergeReject(sourceLabel, "adder_backfill")
				continue
			}

			if existing, exists := currentDefinitions[channelID]; exists {
				if existing.Source != def.Source {
					c.lggr.Debugw("channel adder conflict, skipping definition",
						"channelID", channelID, "existingSourceID", existing.Source, "newSourceID", def.Source)
					c.countMergeReject(sourceLabel, "adder_conflict")
				}
				// Adders do not overwrite existing definitions, they can only add new ones
				continue
			}

			// stop processing new definitions if the adder limit is exceeded
			if numberOfChannels >= MaxChannelsPerAdder {
				c.lggr.Warnw("adder limit exceeded, skipping remaining definitions for source",
					"source", source, "numberOfChannels", numberOfChannels, "max", MaxChannelsPerAdder)
				// Account for every remaining channel this early return skips, not just this one.
				channelDefinitionCacheMergeRejects.
					WithLabelValues(c.donIDLabel, c.addrLabel, sourceLabel, "adder_limit").
					Add(float64(len(channelIDs) - i))
				return
			}

			currentDefinitions[channelID] = def
			numberOfChannels++
			// Update FeedID map after adding the channel
			if newFeedID != (common.Hash{}) {
				feedIDToChannelID[newFeedID] = channelID
			}

		default:
			c.lggr.Warnw("undefined source, skipping definition",
				"channelID", channelID, "source", source)
			c.countMergeReject(sourceLabel, "unknown_source")
			continue
		}
	}
}

// countMergeReject records a single channel definition rejected during merge for the given
// source and reason.
func (c *channelDefinitionCache) countMergeReject(sourceLabel, reason string) {
	channelDefinitionCacheMergeRejects.
		WithLabelValues(c.donIDLabel, c.addrLabel, sourceLabel, reason).Inc()
}

// after reports whether trigger a comes from a later log than trigger b.
func after(a, b channelsource.Trigger) bool {
	if a.BlockNum != b.BlockNum {
		return a.BlockNum > b.BlockNum
	}
	return a.LogIndex > b.LogIndex
}

// isStale reports whether the source already holds definitions from this trigger's log or a later one.
// The caller must hold definitionsMu.
func (c *channelDefinitionCache) isStale(trigger channelsource.Trigger) bool {
	current, exists := c.definitions.Sources[trigger.Source]
	return exists && !after(trigger, current.Trigger)
}

// sourceWorker fetches the definitions of a single source, one trigger at a time. A running fetch
// attempt always completes, so its definitions still apply if a newer file turns out broken. Once
// a newer trigger is waiting, a failed fetch is not retried. Of the triggers waiting only the
// newest is kept: each source file holds the full set of that source, so the older ones are not needed.
type sourceWorker struct {
	mu      sync.Mutex
	pending *channelsource.Trigger
	running *channelsource.Trigger
	wake    chan struct{}
	// newer signals the running fetch that a newer trigger is waiting.
	newer chan struct{}
}

func newSourceWorker() *sourceWorker {
	return &sourceWorker{wake: make(chan struct{}, 1), newer: make(chan struct{}, 1)}
}

// submit queues the trigger unless the worker already runs or queues the same or a later log.
// A newer trigger replaces the queued one.
func (w *sourceWorker) submit(trigger channelsource.Trigger) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running != nil && !after(trigger, *w.running) {
		return
	}
	if w.pending != nil && !after(trigger, *w.pending) {
		return
	}
	w.pending = &trigger
	signal(w.wake)
	if w.running != nil {
		signal(w.newer)
	}
}

// signal sends on a channel with a buffer of one without blocking.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// next moves the queued trigger to running and returns it.
func (w *sourceWorker) next() (channelsource.Trigger, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending == nil {
		return channelsource.Trigger{}, false
	}
	trigger := *w.pending
	w.pending = nil
	w.running = &trigger
	// Drop a signal meant for the previous fetch, as the trigger it announced is the one now running.
	select {
	case <-w.newer:
	default:
	}
	return trigger, true
}

func (w *sourceWorker) done() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.running = nil
}

// fetchLatestLoop is an asynchronous goroutine that receives fetch triggers from the poll chain
// loop via a channel and hands each to the worker of its source. Sources fetch concurrently, so a
// slow or failing URL of one source does not delay the others. Within a source, fetches run one at
// a time and only the newest waiting trigger is kept.
func (c *channelDefinitionCache) fetchLatestLoop() {
	defer c.wg.Done()

	workers := make(map[uint32]*sourceWorker)
	for {
		select {
		case trigger := <-c.fetchTriggerCh:
			w, ok := workers[trigger.Source]
			if !ok {
				w = newSourceWorker()
				workers[trigger.Source] = w
				c.wg.Add(1)
				go c.runSourceWorker(w)
			}
			// readLogs scans from the last processed block inclusive, so the latest log is read
			// again on every poll. The worker drops it while it runs or queues that log.
			w.submit(trigger)

		case <-c.chStop:
			return
		}
	}
}

// runSourceWorker runs the queued triggers of a source until the cache is stopped.
func (c *channelDefinitionCache) runSourceWorker(w *sourceWorker) {
	defer c.wg.Done()

	ctx, cancel := c.chStop.NewCtx()
	defer cancel()

	for {
		select {
		case <-c.chStop:
			return
		case <-w.wake:
		}
		for {
			trigger, ok := w.next()
			if !ok {
				break
			}
			c.fetchLoop(ctx, trigger, w.newer)
			w.done()
		}
	}
}

// fetchLoop fetches the definitions of a trigger and retries with exponential backoff until the
// fetch succeeds, fetchRetryTimeout is reached, a newer trigger of the same source is waiting or
// the cache is stopped. A signal on newer does not interrupt a running attempt.
func (c *channelDefinitionCache) fetchLoop(ctx context.Context, trigger channelsource.Trigger, newer <-chan struct{}) {
	b := newHTTPFetchBackoff()

	ctx, cancel := context.WithTimeout(ctx, fetchRetryTimeout)
	defer cancel()

	err := c.fetchAndSetChannelDefinitions(ctx, trigger)
	for err != nil {
		c.lggr.Warnw("Error while fetching channel definitions", "donID",
			c.donID, "err", err, "source", trigger.Source, "attempt", b.Attempt())

		select {
		case <-ctx.Done():
			// Retries exhausted by fetchRetryTimeout or cache shutdown; the definitions for this
			// trigger were never fetched.
			channelDefinitionCacheFetches.
				WithLabelValues(c.donIDLabel, c.addrLabel,
					strconv.FormatUint(uint64(trigger.Source), 10), "gave_up").Inc()
			return
		case <-newer:
			c.lggr.Infow("Skipping channel definitions fetch retries, a newer trigger is waiting",
				"source", trigger.Source, "blockNum", trigger.BlockNum, "logIndex", trigger.LogIndex)
			return
		case <-time.After(b.Duration()):
			err = c.fetchAndSetChannelDefinitions(ctx, trigger)
		}
	}
}

// fetchAndSetChannelDefinitions orchestrates fetching and storing channel definitions from a trigger.
// It checks that the trigger block number is newer than the current state to avoid processing stale
// events, fetches definitions from the URL and verifies the SHA hash, then stores them in
// c.definitions.Sources keyed by source ID. It also updates c.definitions.LastBlockNum and, for owner
// sources, c.definitions.Version. The actual merging of source definitions happens later when
// Definitions() is called.
//
// Returns an error if fetching, SHA verification, or JSON decoding fails. Note that adder limit
// checks occur during merging in Definitions(), where violations are handled by logging warnings
// and stopping processing for that source, not by returning errors.
func (c *channelDefinitionCache) fetchAndSetChannelDefinitions(ctx context.Context, trigger channelsource.Trigger) error {
	// Skip the download for a log already applied. Repeat the check after the fetch, as a later
	// trigger for the same source may have been applied meanwhile.
	c.definitionsMu.RLock()
	stale := c.isStale(trigger)
	c.definitionsMu.RUnlock()
	if stale {
		return nil
	}

	defs, err := c.fetchChannelDefinitions(ctx, trigger)
	if err != nil {
		return fmt.Errorf("failed to fetch channel definitions: %w", err)
	}

	c.definitionsMu.Lock()
	defer c.definitionsMu.Unlock()
	if c.isStale(trigger) {
		return nil
	}

	c.definitions.Sources[trigger.Source] = channelsource.SourceDefinition{
		Trigger:     trigger,
		Definitions: defs,
	}

	if trigger.Source == SourceOwner {
		c.definitions.Version = trigger.Version
	}

	if trigger.BlockNum > c.definitions.LastBlockNum {
		c.definitions.LastBlockNum = trigger.BlockNum
	}

	channelDefinitionCacheVersion.
		WithLabelValues(c.donIDLabel, c.addrLabel).Set(float64(c.definitions.Version))
	channelDefinitionCacheLastBlockNum.
		WithLabelValues(c.donIDLabel, c.addrLabel).Set(float64(c.definitions.LastBlockNum))

	c.lggr.Infow("Set channel definitions for source",
		"source", trigger.Source, "blockNum", trigger.BlockNum, "url", trigger.URL, "sha", hex.EncodeToString(trigger.SHA[:]))

	return nil
}

// fetchChannelDefinitions fetches channel definitions from the URL specified in the trigger,
// verifies the response SHA3 hash matches the expected hash from the on-chain event, decodes
// the JSON response, and annotates each definition with its source identifier. Returns an
// error if the URL is invalid, the HTTP request fails, the hash verification fails, or the
// JSON cannot be decoded.
func (c *channelDefinitionCache) fetchChannelDefinitions(ctx context.Context, trigger channelsource.Trigger) (llotypes.ChannelDefinitions, error) {
	sourceLabel := strconv.FormatUint(uint64(trigger.Source), 10)
	start := time.Now()
	// outcome is set at each return site below and reported once on the way out.
	outcome := "invalid_url"
	defer func() {
		channelDefinitionCacheFetches.
			WithLabelValues(c.donIDLabel, c.addrLabel, sourceLabel, outcome).Inc()
		channelDefinitionCacheFetchDuration.
			WithLabelValues(c.donIDLabel, c.addrLabel, sourceLabel).Observe(time.Since(start).Seconds())
	}()

	u, err := url.ParseRequestURI(trigger.URL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse URL %s: %w", trigger.URL, err)
	}

	ctx, cancel := context.WithTimeout(ctx, defaultFetchTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP request for channel definitions URL %s: %w", trigger.URL, err)
	}
	request.Header.Set("Content-Type", "application/json")

	httpRequest := clhttp.Request{
		Client:  c.client,
		Request: request,
		Config:  clhttp.RequestConfig{SizeLimit: c.httpLimit},
		Logger:  c.lggr.Named("HTTPRequest").With("url", trigger.URL, "expectedSHA", hex.EncodeToString(trigger.SHA[:])),
	}

	outcome = "http_error"
	reader, statusCode, _, err := httpRequest.SendRequestReader()
	if err != nil {
		return nil, fmt.Errorf("failed to make HTTP request to channel definitions URL %s: %w", trigger.URL, err)
	}

	if statusCode >= 400 {
		// NOTE: Truncate the returned body here as we don't want to spam the
		// logs with potentially huge messages
		body := http.MaxBytesReader(nil, reader, 1024)
		defer body.Close()
		bodyBytes, err := io.ReadAll(body)
		if err != nil {
			return nil, fmt.Errorf("HTTP error from channel definitions URL %s (status %d): failed to read response body: %w (partial body: %s)", trigger.URL, statusCode, err, bodyBytes)
		}
		return nil, fmt.Errorf("HTTP error from channel definitions URL %s (status %d): %s", trigger.URL, statusCode, string(bodyBytes))
	}
	defer reader.Close()

	var buf bytes.Buffer
	// Use a teeReader to avoid excessive copying
	teeReader := io.TeeReader(reader, &buf)

	hash := hash.Hash(sha3.New256())
	// Stream the data directly into the hash and copy to buf as we go
	if _, err := io.Copy(hash, teeReader); err != nil {
		return nil, fmt.Errorf("failed to read channel definitions response body from %s: %w", trigger.URL, err)
	}

	channelDefinitionCacheFetchBytes.
		WithLabelValues(c.donIDLabel, c.addrLabel, sourceLabel).Observe(float64(buf.Len()))

	outcome = "sha_mismatch"
	actualSha := hash.Sum(nil)
	if !bytes.Equal(trigger.SHA[:], actualSha) {
		return nil, fmt.Errorf("SHA3 mismatch for channel definitions from %s: expected %s, got %x", trigger.URL, hex.EncodeToString(trigger.SHA[:]), actualSha)
	}

	outcome = "decode_error"
	cd, err := decodeChannelDefinitions(buf.Bytes(), c.httpLimit)
	if err != nil {
		if errors.Is(err, errDecompress) {
			outcome = "decompress_error"
		}
		return nil, fmt.Errorf("failed to decode channel definitions JSON from %s: %w", trigger.URL, err)
	}

	// Annotate each definition with its source identifier.
	for channelID, def := range cd {
		def.Source = trigger.Source
		cd[channelID] = def
	}

	outcome = "success"
	return cd, nil
}

// zstdMagic is the magic number that starts a zstd frame. A JSON document cannot start with
// these bytes, so they tell a compressed file from a plain one.
var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

// errDecompress marks a failure to decompress a zstd compressed channel definitions file.
var errDecompress = errors.New("failed to decompress zstd channel definitions")

// readErrRecorder keeps the first error returned by the underlying reader, so that a
// decompression failure can be told apart from invalid JSON.
type readErrRecorder struct {
	r   io.Reader
	err error
}

func (r *readErrRecorder) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}

// decodeChannelDefinitions decodes a verified channel definitions file, either plain JSON or zstd
// compressed JSON. The file is decompressed while decoding and its decompressed size is limited
// to limit bytes, so a small file cannot expand without bound.
func decodeChannelDefinitions(data []byte, limit int64) (llotypes.ChannelDefinitions, error) {
	var r io.Reader = bytes.NewReader(data)
	var src *readErrRecorder

	if bytes.HasPrefix(data, zstdMagic) {
		dec, err := zstd.NewReader(r,
			zstd.WithDecoderConcurrency(1),
			// Limits the window size, and with it the decoder memory, for streaming decodes.
			//nolint:gosec // disable G115: limit is a positive constant
			zstd.WithDecoderMaxMemory(uint64(limit)),
		)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errDecompress, err)
		}
		defer dec.Close()
		src = &readErrRecorder{r: http.MaxBytesReader(nil, io.NopCloser(dec), limit)}
		r = src
	}

	var cd llotypes.ChannelDefinitions
	if err := json.NewDecoder(r).Decode(&cd); err != nil {
		if src != nil && src.err != nil {
			return nil, fmt.Errorf("%w: %w", errDecompress, src.err)
		}
		return nil, err
	}
	return cd, nil
}

// persist atomically writes the in-memory source definitions (c.definitions.Sources) to the database.
// Returns the memory and persisted block numbers along with any error that occurred during persistence.
func (c *channelDefinitionCache) persist(ctx context.Context) (int64, int64, error) {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()

	c.definitionsMu.RLock()
	definitions := maps.Clone(c.definitions.Sources)
	definitionsBlockNum := c.definitions.LastBlockNum
	definitionsVersion := c.definitions.Version
	c.definitionsMu.RUnlock()

	if c.persistedBlockNum >= definitionsBlockNum {
		return definitionsBlockNum, c.persistedBlockNum, nil
	}

	definitionsJSON, err := json.Marshal(definitions)
	if err != nil {
		return definitionsBlockNum, c.persistedBlockNum, fmt.Errorf("failed to marshal definitions: %w", err)
	}

	err = c.orm.StoreChannelDefinitions(ctx, c.addr, c.donID, definitionsVersion,
		definitionsJSON, definitionsBlockNum, MultiChannelDefinitionsFormat)
	if err != nil {
		return definitionsBlockNum, c.persistedBlockNum, fmt.Errorf("failed to store definitions: %w", err)
	}

	c.persistedBlockNum = definitionsBlockNum
	return definitionsBlockNum, c.persistedBlockNum, nil
}

// persistLoop is an asynchronous goroutine that periodically persists the in-memory source definitions to the database.
func (c *channelDefinitionCache) persistLoop() {
	defer c.wg.Done()
	ctx, cancel := c.chStop.NewCtx()
	defer cancel()

	for {
		select {
		case <-time.After(dbPersistLoopInterval):
			if memoryVersion, persistedVersion, err := c.persist(ctx); err != nil {
				channelDefinitionCachePersistErrors.WithLabelValues(c.donIDLabel, c.addrLabel).Inc()
				c.lggr.Warnw("Failed to persist channel definitions", "err", err, "memoryVersion", memoryVersion,
					"persistedVersion", persistedVersion)
			}
		case <-c.chStop:
			// Try one final persist with a short-ish timeout, then return
			ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
			if memoryVersion, persistedVersion, err := c.persist(ctx); err != nil {
				channelDefinitionCachePersistErrors.WithLabelValues(c.donIDLabel, c.addrLabel).Inc()
				c.lggr.Errorw("Failed to persist channel definitions on shutdown",
					"err", err, "memoryVersion", memoryVersion, "persistedVersion", persistedVersion)
			}
			// Call cancel explicitly to avoid calling defer inside the for loop.
			cancel()
			return
		}
	}
}

// Close stops the channel definition cache by canceling all contexts, closing the stop channel,
// and waiting for all goroutines to finish. It implements the services.Service interface.
func (c *channelDefinitionCache) Close() error {
	return c.StopOnce("ChannelDefinitionCache", func() error {
		// Cancel all contexts by closing the stop channel and wait for all goroutines to finish
		close(c.chStop)
		c.wg.Wait()
		c.deleteMetrics()
		return nil
	})
}

// deleteMetrics removes every metric series belonging to this cache. Without this, a stopped
// cache leaves frozen gauges behind that are indistinguishable from a live one.
func (c *channelDefinitionCache) deleteMetrics() {
	labels := prometheus.Labels{"don_id": c.donIDLabel, "addr": c.addrLabel}
	for _, v := range []interface{ DeletePartialMatch(prometheus.Labels) int }{
		channelDefinitionCacheChannels,
		channelDefinitionCacheMergeRejects,
		channelDefinitionCacheTombstonesReaped,
		channelDefinitionCacheVersion,
		channelDefinitionCacheLastBlockNum,
		channelDefinitionCacheFetches,
		channelDefinitionCacheFetchDuration,
		channelDefinitionCacheFetchBytes,
		channelDefinitionCachePersistErrors,
	} {
		v.DeletePartialMatch(labels)
	}
}

// HealthReport returns a health report map containing the cache's health status.
// It implements the services.Service interface.
func (c *channelDefinitionCache) HealthReport() map[string]error {
	report := map[string]error{c.Name(): c.Healthy()}
	return report
}

// Name returns the name of the channel definition cache service.
// It implements the services.Service interface.
func (c *channelDefinitionCache) Name() string { return c.lggr.Name() }

// Definitions merges all source definitions stored in c.definitions.Sources with the provided previous
// outcome definitions and returns the merged result. It starts with a clone of the prev parameter,
// applying source authority rules and adder limits. If adder limit violations occur, warnings are
// logged and processing stops for that source, but processing continues with other sources. After merging all
// sources, it does not update any in-memory fields (merging is read-only). Persistence of source definitions
// happens separately via the persistLoop goroutine, not directly triggered by this method.
// This is the main method that performs the actual reconciliation of channel definitions from
// multiple sources with the previous outcome definitions.
func (c *channelDefinitionCache) Definitions(prev llotypes.ChannelDefinitions) llotypes.ChannelDefinitions {
	c.definitionsMu.RLock()
	defer c.definitionsMu.RUnlock()

	// nothing to merge
	if len(c.definitions.Sources) == 0 {
		return prev
	}

	merged := maps.Clone(prev)
	if merged == nil {
		merged = make(llotypes.ChannelDefinitions)
	}

	src := make([]channelsource.SourceDefinition, 0, len(c.definitions.Sources))
	for _, sourceDefinition := range c.definitions.Sources {
		src = append(src, sourceDefinition)
	}

	// Process definitions deterministically. The owner merges first, so its channels and tombstones
	// claim their FeedIDs before any adder's, also when prev is empty, as it is for a new protocol
	// instance. Adders follow in the order their files were posted.
	sort.Slice(src, func(i, j int) bool {
		if iOwner, jOwner := src[i].Trigger.Source == SourceOwner, src[j].Trigger.Source == SourceOwner; iOwner != jOwner {
			return iOwner
		}
		if src[i].Trigger.BlockNum == src[j].Trigger.BlockNum {
			return src[i].Trigger.LogIndex < src[j].Trigger.LogIndex
		}
		return src[i].Trigger.BlockNum < src[j].Trigger.BlockNum
	})

	feedIDToChannelID := buildFeedIDMap(merged)
	for _, sourceDefinition := range src {
		c.lggr.Debugw("merging definitions", "source", sourceDefinition.Trigger.Source)
		c.mergeDefinitions(sourceDefinition.Trigger.Source, merged, sourceDefinition.Definitions, feedIDToChannelID)
	}

	defer c.setChannelGauges(merged)

	c.lggr.Debugw("returning merged definitions", "definitions", merged)
	return merged
}

// setChannelGauges reports the channel counts of the merged outcome definitions, broken down by
// source and tombstone state. Existing series for this cache are deleted first so that sources
// which no longer contribute any channels do not leave stale gauges behind.
func (c *channelDefinitionCache) setChannelGauges(merged llotypes.ChannelDefinitions) {
	type counts struct{ live, tombstoned float64 }
	perSource := make(map[uint32]counts)
	for _, def := range merged {
		v := perSource[def.Source]
		if def.Tombstone {
			v.tombstoned++
		} else {
			v.live++
		}
		perSource[def.Source] = v
	}

	c.gaugedSourcesMu.Lock()
	defer c.gaugedSourcesMu.Unlock()

	if c.gaugedSources == nil {
		c.gaugedSources = make(map[uint32]struct{}, len(perSource))
	}

	for source, v := range perSource {
		sourceLabel := strconv.FormatUint(uint64(source), 10)
		channelDefinitionCacheChannels.
			WithLabelValues(c.donIDLabel, c.addrLabel, sourceLabel, "false").Set(v.live)
		channelDefinitionCacheChannels.
			WithLabelValues(c.donIDLabel, c.addrLabel, sourceLabel, "true").Set(v.tombstoned)
	}

	// Drop only the sources that stopped contributing channels, so that a concurrent scrape
	// never observes a gap in the series that are still current.
	for source := range c.gaugedSources {
		if _, ok := perSource[source]; ok {
			continue
		}
		sourceLabel := strconv.FormatUint(uint64(source), 10)
		channelDefinitionCacheChannels.
			DeleteLabelValues(c.donIDLabel, c.addrLabel, sourceLabel, "false")
		channelDefinitionCacheChannels.
			DeleteLabelValues(c.donIDLabel, c.addrLabel, sourceLabel, "true")
		delete(c.gaugedSources, source)
	}
	for source := range perSource {
		c.gaugedSources[source] = struct{}{}
	}
}

func decodePersistedSourceDefinitions(definitionsJSON json.RawMessage) (map[uint32]channelsource.SourceDefinition, error) {
	var sources map[uint32]channelsource.SourceDefinition
	if err := json.Unmarshal(definitionsJSON, &sources); err != nil {
		return nil, fmt.Errorf("failed to unmarshal persisted definitions: %w", err)
	}

	// Ensure that if we had a channel definition set before
	// all nodes are migrated to the new SourceOwner format,
	// we migrate the channel definition to the new SourceOwner format.
	legacyKey := uint32(1)
	for sourceID, sourceDefinition := range sources {
		if sourceID == legacyKey {
			sourceDefinition.Trigger.Source = SourceOwner
			for channelID, def := range sourceDefinition.Definitions {
				def.Source = SourceOwner
				sourceDefinition.Definitions[channelID] = def
			}
			delete(sources, 1)
			sources[SourceOwner] = sourceDefinition
		}
	}

	return sources, nil
}

func newHTTPFetchBackoff() backoff.Backoff {
	return backoff.Backoff{
		Min:    100 * time.Millisecond,
		Max:    15 * time.Second,
		Jitter: true,
	}
}

func ChannelDefinitionCacheFilterName(addr common.Address, donID uint32) string {
	return logpoller.FilterName("OCR3 LLO ChannelDefinitionCachePoller", addr.String(), strconv.FormatUint(uint64(donID), 10))
}
