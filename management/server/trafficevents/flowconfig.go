package trafficevents

import (
	"slices"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/netbirdio/netbird/management/server/types"
	"github.com/netbirdio/netbird/shared/management/proto"
)

// FlowConfigBuilder builds the per-peer FlowConfig management sends in NetbirdConfig.
type FlowConfigBuilder struct {
	cfg    *Config
	tokens *tokenSigner
}

// FlowConfig returns the flow configuration for one peer. Collection is enabled
// only when the account has it on and the peer is in a selected group, or no
// group is selected.
func (b *FlowConfigBuilder) FlowConfig(peerID string, peerGroups []string, extra *types.ExtraSettings) *proto.FlowConfig {
	fc := &proto.FlowConfig{
		Url:      b.cfg.URL,
		Interval: durationpb.New(b.cfg.Interval),
	}
	if !peerSelected(extra, peerGroups) {
		return fc
	}

	fc.TokenPayload, fc.TokenSignature = b.tokens.issue(peerID)
	fc.Enabled = true
	fc.Counters = extra.FlowPacketCounterEnabled
	fc.ExitNodeCollection = extra.FlowENCollectionEnabled
	fc.DnsCollection = extra.FlowDnsCollectionEnabled
	return fc
}

// peerSelected reports whether traffic events are on for a peer with these groups.
func peerSelected(extra *types.ExtraSettings, peerGroups []string) bool {
	if extra == nil || !extra.FlowEnabled {
		return false
	}
	if len(extra.FlowGroups) == 0 {
		return true
	}
	return slices.ContainsFunc(peerGroups, func(g string) bool {
		return slices.Contains(extra.FlowGroups, g)
	})
}
