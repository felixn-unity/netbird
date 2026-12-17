package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/netbirdio/netbird/management/internals/controllers/network_map"
	"github.com/netbirdio/netbird/management/internals/controllers/network_map/update_channel"
	"github.com/netbirdio/netbird/management/internals/server/config"
	"github.com/netbirdio/netbird/management/server/groups"
	"github.com/netbirdio/netbird/management/server/settings"
	"github.com/netbirdio/netbird/management/server/types"
	"github.com/netbirdio/netbird/shared/management/proto"
	"github.com/netbirdio/netbird/util"
)

type staticFlowBuilder struct{}

func (staticFlowBuilder) FlowConfig(peerID string, _ []string, extra *types.ExtraSettings) *proto.FlowConfig {
	return &proto.FlowConfig{Url: "https://flow.example.com", Enabled: extra.FlowEnabled, TokenPayload: peerID}
}

func TestPushConfigSendsFlowToConnectedPeersOfAccount(t *testing.T) {
	SetFlowConfigBuilder(staticFlowBuilder{})
	t.Cleanup(func() { flowBuilder.Store(nil) })

	updates := update_channel.NewPeersUpdateManager(nil)
	ch := updates.CreateChannel(context.Background(), "peer-a")

	ctrl := gomock.NewController(t)
	settingsManager := settings.NewMockManager(ctrl)
	settingsManager.EXPECT().GetExtraSettings(gomock.Any(), "acc").Return(&types.ExtraSettings{FlowEnabled: true}, nil).AnyTimes()

	// A long TTL keeps the periodic refresh out of the way.
	relay := &config.Relay{Addresses: []string{"rels://relay.example.com:443"}, CredentialsTTL: util.Duration{Duration: time.Hour}, Secret: "relay-secret"}
	m, err := NewTimeBasedAuthSecretsManager(updates, nil, relay, settingsManager, groups.NewManagerMock())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.SetupRefresh(ctx, "acc", "peer-a", PeerAuthKeys{})

	m.PushConfig(ctx, "other-account")
	assertNoUpdate(t, ch, "peers of other accounts must not be pushed")

	m.PushConfig(ctx, "acc")
	select {
	case msg := <-ch:
		cfg := msg.Update.GetNetbirdConfig()
		require.NotNil(t, cfg, "the push must carry NetbirdConfig")
		assert.True(t, cfg.GetFlow().GetEnabled(), "the push should carry the flow config")
		assert.NotEmpty(t, cfg.GetRelay().GetTokenPayload(), "the push must carry fresh relay credentials")
		assert.Equal(t, network_map.MessageTypeControlConfig, msg.MessageType)
	case <-time.After(5 * time.Second):
		t.Fatal("no config push within 5s")
	}

	m.CancelRefresh("peer-a")
	m.PushConfig(ctx, "acc")
	assertNoUpdate(t, ch, "a disconnected peer must not be pushed")
}

func assertNoUpdate(t *testing.T, ch chan *network_map.UpdateMessage, msg string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatal(msg)
	case <-time.After(200 * time.Millisecond):
	}
}
