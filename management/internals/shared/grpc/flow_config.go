package grpc

import (
	"sync/atomic"

	integrationsConfig "github.com/netbirdio/management-integrations/integrations/config"

	"github.com/netbirdio/netbird/management/server/types"
	"github.com/netbirdio/netbird/shared/management/proto"
)

// FlowConfigBuilder builds the per-peer traffic events configuration.
type FlowConfigBuilder interface {
	FlowConfig(peerID string, peerGroups []string, extra *types.ExtraSettings) *proto.FlowConfig
}

type flowBuilderHolder struct {
	builder FlowConfigBuilder
}

var flowBuilder atomic.Pointer[flowBuilderHolder]

// SetFlowConfigBuilder installs the builder that fills NetbirdConfig.Flow. It
// is set once at startup when traffic events are configured.
func SetFlowConfigBuilder(b FlowConfigBuilder) {
	flowBuilder.Store(&flowBuilderHolder{builder: b})
}

// extendNetbirdConfig applies the integrations hook and then the traffic events
// configuration. Every place that sends NetbirdConfig goes through it, so a
// peer that leaves the selected groups is told to stop collecting.
func extendNetbirdConfig(peerID string, peerGroups []string, config *proto.NetbirdConfig, extra *types.ExtraSettings) *proto.NetbirdConfig {
	config = integrationsConfig.ExtendNetBirdConfig(peerID, peerGroups, config, extra)
	holder := flowBuilder.Load()
	if holder == nil || config == nil {
		return config
	}
	config.Flow = holder.builder.FlowConfig(peerID, peerGroups, extra)
	return config
}
