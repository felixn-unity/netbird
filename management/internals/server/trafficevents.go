package server

import (
	"context"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/netbirdio/management-integrations/integrations"

	nbgrpc "github.com/netbirdio/netbird/management/internals/shared/grpc"
	"github.com/netbirdio/netbird/management/server/integrations/extra_settings"
	"github.com/netbirdio/netbird/management/server/store"
	"github.com/netbirdio/netbird/management/server/trafficevents"
)

const trafficEventsStopTimeout = 30 * time.Second

// TrafficEvents returns the traffic events service, or nil when
// NB_TRAFFIC_EVENTS_URL and NB_TRAFFIC_EVENTS_SECRET are unset. A malformed
// setting stops the server rather than leaving the feature half configured.
func (s *BaseServer) TrafficEvents() *trafficevents.Service {
	return Create(s, func() *trafficevents.Service {
		cfg, err := trafficevents.ConfigFromEnv()
		if err != nil {
			log.Fatalf("traffic events config: %v", err)
		}
		if cfg == nil {
			return nil
		}

		conn := s.DBConn()
		svc, err := trafficevents.NewService(context.Background(), cfg, trafficevents.Deps{
			Accounts:    s.Store(),
			Groups:      storePeerGroups{s.Store()},
			Permissions: s.PermissionsManager(),
			MainDB:      conn.DB(nil),
			MainEngine:  conn.Engine(),
			DataDir:     s.Config.Datadir,
			DNSDomain:   s.DNSDomain(),
		})
		if err != nil {
			log.Fatalf("traffic events: %v", err)
		}

		nbgrpc.SetFlowConfigBuilder(svc.FlowConfigBuilder())
		svc.Start()
		s.OnStop(func() {
			ctx, cancel := context.WithTimeout(context.Background(), trafficEventsStopTimeout)
			defer cancel()
			svc.Stop(ctx)
		})
		log.Infof("traffic events enabled, peers report to %s", cfg.URL)
		return svc
	})
}

// extraSettingsManager stores the dashboard's traffic events toggles when the
// feature is configured, and otherwise keeps the upstream integrations stub.
func (s *BaseServer) extraSettingsManager() extra_settings.Manager {
	if te := s.TrafficEvents(); te != nil {
		return te.Settings()
	}
	return integrations.NewManager(s.EventStore())
}

// storePeerGroups reads group membership straight from the store; the groups
// manager depends on the account manager, which depends on this service.
type storePeerGroups struct {
	store store.Store
}

func (g storePeerGroups) GetPeerGroupIDs(ctx context.Context, accountID, peerID string) ([]string, error) {
	return g.store.GetPeerGroupIDs(ctx, store.LockingStrengthNone, accountID, peerID)
}
