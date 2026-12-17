package grpc

import (
	"context"
)

// refreshingPeer is what a credentials refresh needs to run for a peer again.
type refreshingPeer struct {
	accountID string
	keys      PeerAuthKeys
}

// PushConfig sends every connected peer of the account its NetbirdConfig now,
// the way the periodic credentials refresh does. Network-map pushes carry no
// NetbirdConfig, so a settings change that lives there, such as traffic
// events, would otherwise wait for the next refresh. A config without fresh
// credentials is never sent: it would withdraw the peer's Signal token.
func (m *TimeBasedAuthSecretsManager) PushConfig(ctx context.Context, accountID string) {
	m.mux.Lock()
	peers := make(map[string]PeerAuthKeys)
	for peerID, p := range m.refreshing {
		if p.accountID == accountID {
			peers[peerID] = p.keys
		}
	}
	m.mux.Unlock()

	for peerID, keys := range peers {
		switch {
		case m.turnCfg != nil && m.turnCfg.TimeBasedCredentials:
			m.pushNewTURNAndRelayTokens(ctx, accountID, peerID, keys)
		case m.relayCfg != nil:
			m.pushNewRelayTokens(ctx, accountID, peerID, keys)
		case m.peerAuth != nil && keys.AuthPubKey != "":
			m.pushNewAuthToken(ctx, accountID, peerID, keys)
		}
	}
}
