package channeldefinitions

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

// A CDC that loads a static JSON of channel definitions; useful for
// benchmarking and testing

var _ llotypes.ChannelDefinitionCache = &staticCDC{}

type staticCDC struct {
	services.Service
	lggr logger.Logger

	definitions llotypes.ChannelDefinitions
}

func NewStaticChannelDefinitionCache(lggr logger.Logger, dfnstr string) (llotypes.ChannelDefinitionCache, error) {
	var definitions llotypes.ChannelDefinitions
	if err := json.Unmarshal([]byte(dfnstr), &definitions); err != nil {
		return nil, fmt.Errorf("failed to unmarshal static channel definitions: %w", err)
	}
	svc, eng := services.NewEngine("StaticChannelDefinitionCache", lggr)
	s := &staticCDC{Service: svc, lggr: logger.Named(lggr, "StaticChannelDefinitionCache"), definitions: definitions}
	eng.OnStart(s.start)
	return s, nil
}

func (s *staticCDC) start(context.Context) error {
	s.lggr.Infow("Initialized static channel definition cache", "definitions", s.definitions)
	return nil
}

func (s *staticCDC) Definitions(prev llotypes.ChannelDefinitions) llotypes.ChannelDefinitions {
	return s.definitions
}
