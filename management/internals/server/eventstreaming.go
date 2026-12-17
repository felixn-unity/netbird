package server

import (
	"context"
	"os"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/netbirdio/netbird/management/server/eventstreaming"
)

const (
	// envEventStreamingAuditBackfill is how far back a new integration ships audit events.
	envEventStreamingAuditBackfill = "NB_EVENT_STREAMING_AUDIT_BACKFILL"
	defaultAuditBackfill           = 24 * time.Hour
)

// EventStreaming returns the manager of the dashboard's event streaming
// integrations. It ships audit events always, and traffic events when the
// traffic events receiver is configured.
func (s *BaseServer) EventStreaming() *eventstreaming.Manager {
	return Create(s, func() *eventstreaming.Manager {
		// Resolve the traffic service first: stop handlers run in reverse, so
		// the shippers stop before the traffic store closes.
		traffic := s.TrafficEvents()

		m, err := eventstreaming.NewManager(s.DBConn().DB(nil), s.Config.DataStoreEncryptionKey, s.PermissionsManager())
		if err != nil {
			log.Fatalf("event streaming: %v", err)
		}
		if s.Config.DataStoreEncryptionKey == "" {
			log.Warn("event streaming: no store encryption key configured; integrations cannot be saved")
		}

		sources := []string{}
		if lister, ok := s.EventStore().(eventstreaming.AuditLister); ok {
			m.AddSource(eventstreaming.NewAuditSource(lister, s.Store(), auditBackfill()))
			sources = append(sources, string(eventstreaming.LogTypeAudit))
		} else {
			log.Warn("event streaming: the activity store cannot be streamed; audit events are not shipped")
		}
		if traffic != nil {
			m.AddSource(traffic.StreamSource())
			traffic.SetStreamingCursors(func(ctx context.Context) ([]eventstreaming.Cursor, error) {
				return m.Cursors(ctx, eventstreaming.LogTypeTraffic)
			})
			sources = append(sources, string(eventstreaming.LogTypeTraffic))
		}

		// Started here rather than in AfterInit: the API handler that first
		// builds this component is created after the AfterInit hooks ran.
		started, err := m.Start(context.Background())
		if err != nil {
			log.Errorf("event streaming: start shippers: %v", err)
		}
		s.OnStop(m.Stop)
		log.Infof("event streaming: sources %v, %d enabled integrations started", sources, started)
		return m
	})
}

func auditBackfill() time.Duration {
	raw := os.Getenv(envEventStreamingAuditBackfill)
	if raw == "" {
		return defaultAuditBackfill
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		log.Warnf("failed to parse %s %q, using %s", envEventStreamingAuditBackfill, raw, defaultAuditBackfill)
		return defaultAuditBackfill
	}
	return d
}
