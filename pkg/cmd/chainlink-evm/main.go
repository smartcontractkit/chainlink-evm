package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/hashicorp/go-plugin"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	clhttp "github.com/smartcontractkit/chainlink-common/pkg/http"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/loop"
	"github.com/smartcontractkit/chainlink-common/pkg/sqlutil"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/mailbox"
	"github.com/smartcontractkit/chainlink-data-streams/llo/retirement"
	mercurytransmitter "github.com/smartcontractkit/chainlink-data-streams/llo/transmitter/dataengine"
	"github.com/smartcontractkit/chainlink-data-streams/mercury/wsrpc"
	"github.com/smartcontractkit/chainlink-data-streams/mercury/wsrpc/cache"
	"github.com/smartcontractkit/chainlink-evm/pkg/chains/legacyevm"
	evmcfg "github.com/smartcontractkit/chainlink-evm/pkg/config/toml"
	"github.com/smartcontractkit/chainlink-evm/pkg/keys"
	evm "github.com/smartcontractkit/chainlink-evm/pkg/relay"
)

const (
	nodeURLKeyHTTP           = "HTTPURL"
	nodeURLKeyWS             = "WSURL"
	nodeURLKeyHTTPExtraWrite = "HTTPURLExtraWrite"
)

// Full HTTP(S)/WS(S) URLs, including paths,
// query params, credentials, and API keys.
// Apostrophes are valid URL characters, so only whitespace and double quotes end a match.
var sensitiveURLRegexp = regexp.MustCompile(`(?i)(?:https?|wss?)://[^\s"]+`)

func main() {
	s := loop.MustNewStartedServer("PluginEVM")
	defer s.Stop()

	p := &pluginRelayer{EnvConfig: s.EnvConfig, Plugin: loop.Plugin{Logger: s.Logger}, DataSource: s.DataSource, beholderClient: s.BeholderClient()}
	defer s.Logger.ErrorIfFn(p.Close, "Failed to close")

	s.MustRegister(p)

	stopCh := make(chan struct{})
	defer close(stopCh)

	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: loop.PluginRelayerHandshakeConfig(),
		Plugins: map[string]plugin.Plugin{
			loop.PluginRelayerName: &loop.GRPCPluginRelayer{
				PluginServer: p,
				BrokerConfig: loop.BrokerConfig{
					StopCh:   stopCh,
					Logger:   s.Logger,
					GRPCOpts: s.GRPCOpts,
				},
			},
		},
		GRPCServer: s.GRPCOpts.NewServer,
	})
}

type pluginRelayer struct {
	loop.EnvConfig
	loop.Plugin
	sqlutil.DataSource
	beholderClient *beholder.Client
}

func (c *pluginRelayer) NewRelayer(ctx context.Context, configTOML string, keystore, csaKeystore core.Keystore, capRegistry registry.CapabilitiesRegistry) (loop.Relayer, error) {
	var cfg struct {
		EVM evmcfg.EVMConfig
	}

	if err := decodePluginConfig(configTOML, &cfg); err != nil {
		return nil, err
	}

	// TODO validate?

	rawNodes := make([]map[string]string, 0, len(cfg.EVM.Nodes))
	for _, n := range cfg.EVM.Nodes {
		if n == nil {
			continue
		}
		nodeURLs := make(map[string]string)
		if n.HTTPURL != nil {
			nodeURLs[nodeURLKeyHTTP] = n.HTTPURL.String()
		}
		if n.WSURL != nil {
			nodeURLs[nodeURLKeyWS] = n.WSURL.String()
		}
		if n.HTTPURLExtraWrite != nil {
			nodeURLs[nodeURLKeyHTTPExtraWrite] = n.HTTPURLExtraWrite.String()
		}
		if len(nodeURLs) == 0 {
			continue
		}
		rawNodes = append(rawNodes, nodeURLs)
	}
	chainID := ""
	if cfg.EVM.ChainID != nil {
		chainID = cfg.EVM.ChainID.String()
	}
	emitter := loop.NewPluginRelayerConfigEmitter(
		c.Logger,
		c.beholderClient.Config.AuthPublicKeyHex,
		chainID,
		rawNodes,
	)
	if err := emitter.Start(ctx); err != nil {
		return nil, fmt.Errorf("failed to start plugin relayer config emitter: %w", err)
	}
	c.SubService(emitter)

	evmKeystore := keys.NewChainStore(keystore, cfg.EVM.ChainID.ToInt())

	mailMon := mailbox.NewMonitor(c.AppID, logger.Named(c.Logger, "Mailbox"))
	if err := mailMon.Start(ctx); err != nil {
		return nil, fmt.Errorf("failed to start mailbox monitor: %w", err)
	}
	c.SubService(mailMon)

	chain, err := legacyevm.NewTOMLChain(&cfg.EVM, legacyevm.ChainRelayOpts{
		Logger:   c.Logger,
		KeyStore: evmKeystore,
		ChainOpts: legacyevm.ChainOpts{
			ChainConfigs: evmcfg.EVMConfigs{&cfg.EVM},
			DatabaseConfig: &DatabaseConfig{
				defaultQueryTimeout: c.DatabaseQueryTimeout,
				logSQL:              c.DatabaseLogSQL,
			},
			FeatureConfig: &FeatureConfig{
				logPoller: c.FeatureLogPoller,
			},
			ListenerConfig: &ListenerConfig{
				fallbackPollInterval: c.DatabaseListenerFallbackPollInterval,
			},
			MailMon: mailMon,
			DS:      c.DataSource,
			Meter:   c.beholderClient.Meter,
		},
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create chain: %w", err)
	}

	ra, err := evm.NewRelayer(c.Logger, chain, evm.RelayerOpts{
		DS:          c.DataSource,
		Registerer:  prometheus.DefaultRegisterer,
		EVMKeystore: evmKeystore,
		CSAKeystore: csaKeystore,
		MercuryPool: wsrpc.NewPool(c.Logger, cache.Config{
			LatestReportTTL:      c.MercuryCacheLatestReportTTL,
			MaxStaleAge:          c.MercuryCacheMaxStaleAge,
			LatestReportDeadline: c.MercuryCacheLatestReportDeadline,
		}),
		RetirementReportCache: retirement.NewRetirementReportCache(c.Logger, c.DataSource),
		MercuryConfig: &MercuryConfig{
			transmitter: &Transmitter{
				protocol:             mercurytransmitter.MercuryTransmitterProtocol(c.MercuryTransmitterProtocol),
				transmitQueueMaxSize: c.MercuryTransmitterTransmitQueueMaxSize,
				transmitTimeout:      c.MercuryTransmitterTransmitTimeout,
				transmitConcurrency:  c.MercuryTransmitterTransmitConcurrency,
				reaperFrequency:      c.MercuryTransmitterReaperFrequency,
				reaperMaxAge:         c.MercuryTransmitterReaperMaxAge,
			},
			verboseLogging: c.MercuryVerboseLogging,
		},
		CapabilitiesRegistry: capRegistry,
		HTTPClient:           clhttp.NewUnrestrictedClient(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create relayer: %w", err)
	}

	c.SubService(ra)

	return ra, nil
}

// decodePluginConfig decodes configTOML into cfg. The raw document is not
// included in the error: it can contain provider URLs with API keys. The
// decoder error is scrubbed as well, because it quotes the value that failed
// and, in strict mode, nearby document lines.
func decodePluginConfig(configTOML string, cfg any) error {
	if err := commonconfig.DecodeTOML(strings.NewReader(configTOML), cfg); err != nil {
		return fmt.Errorf("failed to decode config toml: %s", sanitizeURLs(err.Error()))
	}
	return nil
}

func sanitizeURLs(s string) string {
	return sensitiveURLRegexp.ReplaceAllString(s, "[REDACTED URL]")
}

type DatabaseConfig struct {
	defaultQueryTimeout time.Duration
	logSQL              bool
}

func (d *DatabaseConfig) DefaultQueryTimeout() time.Duration {
	return d.defaultQueryTimeout
}

func (d *DatabaseConfig) LogSQL() bool {
	return d.logSQL
}

type FeatureConfig struct {
	logPoller bool
}

func (f *FeatureConfig) LogPoller() bool {
	return f.logPoller
}

type ListenerConfig struct {
	fallbackPollInterval time.Duration
}

func (l *ListenerConfig) FallbackPollInterval() time.Duration {
	return l.fallbackPollInterval
}

type MercuryConfig struct {
	transmitter    *Transmitter
	verboseLogging bool
}

func (m *MercuryConfig) Transmitter() mercurytransmitter.MercuryTransmitter {
	return m.transmitter
}

func (m *MercuryConfig) VerboseLogging() bool {
	return m.verboseLogging
}

type Transmitter struct {
	protocol             mercurytransmitter.MercuryTransmitterProtocol
	transmitQueueMaxSize uint32
	transmitTimeout      time.Duration
	transmitConcurrency  uint32
	reaperFrequency      time.Duration
	reaperMaxAge         time.Duration
}

func (t *Transmitter) Protocol() mercurytransmitter.MercuryTransmitterProtocol {
	return t.protocol
}

func (t *Transmitter) TransmitQueueMaxSize() uint32 {
	return t.transmitQueueMaxSize
}

func (t *Transmitter) TransmitTimeout() time.Duration {
	return t.transmitTimeout
}

func (t *Transmitter) TransmitConcurrency() uint32 {
	return t.transmitConcurrency
}

func (t *Transmitter) ReaperFrequency() time.Duration {
	return t.reaperFrequency
}

func (t *Transmitter) ReaperMaxAge() time.Duration {
	return t.reaperMaxAge
}
