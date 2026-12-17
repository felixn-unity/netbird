package trafficevents

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	flowproto "github.com/netbirdio/netbird/flow/proto"
	"github.com/netbirdio/netbird/management/internals/shared/db"
	"github.com/netbirdio/netbird/management/server/integrations/extra_settings"
	"github.com/netbirdio/netbird/management/server/store"
)

const (
	retentionInterval = 5 * time.Minute
	// allRows is an upper seq bound covering every row. SQL drivers refuse
	// uint64 values with the high bit set, so it stops at MaxInt64.
	allRows uint64 = math.MaxInt64
)

// Deps are the management components the service reads from.
type Deps struct {
	Accounts    Accounts
	Permissions PermissionValidator
	// MainDB holds the settings table.
	MainDB     *gorm.DB
	MainEngine db.Engine
	DataDir    string
	DNSDomain  string
}

// Accounts loads accounts and resolves the account of a peer.
type Accounts interface {
	AccountSource
	accountLookup
}

// Service owns the receiver, the spool store, the exporter and retention.
type Service struct {
	cfg        *Config
	conn       *db.Conn
	store      *eventStore
	settings   *SettingsManager
	flowConfig *FlowConfigBuilder
	receiver   *receiver
	sink       *fileSink

	mu      sync.Mutex
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	stopped bool
}

// NewService opens the spool database and builds the components. Start runs them.
func NewService(ctx context.Context, cfg *Config, deps Deps) (*Service, error) {
	settings, err := NewSettingsManager(deps.MainDB, cfg)
	if err != nil {
		return nil, err
	}
	conn, err := openConn(ctx, cfg, deps.DataDir, deps.MainEngine)
	if err != nil {
		return nil, err
	}
	evStore, err := newEventStore(conn.DB(nil))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	var sink *fileSink
	if cfg.ExportDir != "" {
		if sink, err = newFileSink(cfg.ExportDir, cfg.ExportFileMaxMB); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}

	tokens := newTokenSigner(cfg.Secret)
	return &Service{
		cfg:        cfg,
		conn:       conn,
		store:      evStore,
		settings:   settings,
		flowConfig: &FlowConfigBuilder{cfg: cfg, tokens: tokens},
		receiver:   newReceiver(tokens, deps.Accounts, newEnricher(deps.Accounts, deps.DNSDomain), settings),
		sink:       sink,
	}, nil
}

// Settings returns the manager that stores the dashboard's traffic events toggles.
func (s *Service) Settings() extra_settings.Manager { return s.settings }

// OnSettingsChange registers fn to run after an account's traffic events
// settings change, so peers can be sent their new flow configuration.
func (s *Service) OnSettingsChange(fn func(accountID string)) { s.settings.OnChange(fn) }

// FlowConfigBuilder returns the builder for the per-peer FlowConfig.
func (s *Service) FlowConfigBuilder() *FlowConfigBuilder { return s.flowConfig }

// RegisterGRPC registers the flow receiver on the management gRPC server.
func (s *Service) RegisterGRPC(reg grpc.ServiceRegistrar) {
	flowproto.RegisterFlowServiceServer(reg, s.receiver)
}

// RegisterRoutes mounts /events/network-traffic on the authenticated API router.
func (s *Service) RegisterRoutes(router *mux.Router, permissions PermissionValidator) {
	(&apiHandler{store: s.store, permissions: permissions}).register(router)
}

// Start runs the batch writer, the exporter and the retention loop.
func (s *Service) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil || s.stopped {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel

	s.goRun(func() { runWriter(ctx, s.receiver.queue, s.store) })
	if s.sink != nil {
		s.goRun(func() { runExporter(ctx, s.store, s.sink) })
	}
	s.goRun(func() { s.runRetention(ctx) })
}

func (s *Service) goRun(fn func()) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		fn()
	}()
}

// Stop flushes the last batch, stops the loops and closes the spool database.
// It is safe to call more than once.
func (s *Service) Stop(ctx context.Context) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	cancel := s.cancel
	s.mu.Unlock()

	if cancel != nil {
		cancel()
		done := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
			log.Warn("traffic events: stop timed out before the writer finished")
			return
		}
	}
	if err := s.conn.Close(); err != nil {
		log.Debugf("traffic events: close store: %v", err)
	}
}

func (s *Service) runRetention(ctx context.Context) {
	ticker := time.NewTicker(retentionInterval)
	defer ticker.Stop()
	for {
		s.applyRetention(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// applyRetention deletes shipped rows after Retention and any row after
// MaxRetention. Without an exporter every row counts as shipped.
func (s *Service) applyRetention(ctx context.Context) {
	now := time.Now().UTC()
	shipped := allRows
	if s.sink != nil {
		cursor, err := s.store.cursor(ctx, fileSinkName)
		if err != nil {
			log.Warnf("traffic events: retention skipped: %v", err)
			return
		}
		shipped = cursor
		s.sink.removeOlderThan(now.Add(-s.cfg.ExportRetention))
	}

	if n, err := s.store.deleteReceivedBefore(ctx, now.Add(-s.cfg.Retention), shipped); err != nil {
		log.Warnf("traffic events: retention: %v", err)
	} else if n > 0 {
		log.Debugf("traffic events: retention removed %d events", n)
	}

	if s.sink == nil {
		return
	}
	hardCutoff := now.Add(-s.cfg.MaxRetention)
	if n, err := s.store.countReceivedBefore(ctx, hardCutoff, shipped); err == nil && n > 0 {
		log.Warnf("traffic events: dropping %d events older than %s that were never exported", n, s.cfg.MaxRetention)
	}
	if _, err := s.store.deleteReceivedBefore(ctx, hardCutoff, allRows); err != nil {
		log.Warnf("traffic events: retention: %v", err)
	}
}

// openConn opens the spool database. It follows the main store's engine unless
// configured otherwise: SQLite gets its own file, Postgres reuses the main DSN.
func openConn(ctx context.Context, cfg *Config, dataDir string, mainEngine db.Engine) (*db.Conn, error) {
	engine := mainEngine
	if cfg.StoreEngine != "" {
		engine = db.Engine(strings.ToLower(cfg.StoreEngine))
	}
	switch engine {
	case db.SqliteStoreEngine:
		log.WithContext(ctx).Infof("traffic events store: SQLite %s", cfg.SqliteFile)
		return db.OpenSqliteFile(ctx, dataDir, cfg.SqliteFile)
	case db.PostgresStoreEngine:
		log.WithContext(ctx).Info("traffic events store: Postgres")
		dsn := cfg.PostgresDSN
		if dsn == "" {
			if mainDSN, ok := store.LookupPostgresDSN(); ok {
				dsn = mainDSN
			}
		}
		if dsn == "" {
			return nil, fmt.Errorf("neither %s nor %s is set", EnvPostgresDSN, store.PostgresDsnEnv)
		}
		return db.OpenPostgresWithoutPool(ctx, dsn)
	default:
		return nil, fmt.Errorf("unsupported traffic events store engine: %s", engine)
	}
}
