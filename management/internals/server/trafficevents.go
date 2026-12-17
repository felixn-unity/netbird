package server

import (
	"context"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/netbirdio/management-integrations/integrations"

	nbgrpc "github.com/netbirdio/netbird/management/internals/shared/grpc"
	"github.com/netbirdio/netbird/management/server/integrations/extra_settings"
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
		s.AfterInit(func(s *BaseServer) {
			pusher, ok := s.SecretsManager().(configPusher)
			if !ok {
				return
			}
			svc.OnSettingsChange(func(accountID string) {
				pusher.PushConfig(context.Background(), accountID)
			})
		})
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

// configPusher re-sends NetbirdConfig to an account's connected peers.
type configPusher interface {
	PushConfig(ctx context.Context, accountID string)
}

// extraSettingsManager stores the dashboard's traffic events toggles when the
// feature is configured, and otherwise keeps the upstream integrations stub.
func (s *BaseServer) extraSettingsManager() extra_settings.Manager {
	if te := s.TrafficEvents(); te != nil {
		return te.Settings()
	}
	return integrations.NewManager(s.EventStore())
}
