package eventstreaming

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"

	"github.com/netbirdio/netbird/util/crypt"
)

const (
	minBackoff = time.Second
	maxBackoff = 5 * time.Minute
)

// Manager stores an account's integrations and runs one shipper per enabled
// integration. Shippers read each source from the integration's cursor, send
// a batch, and move the cursor only after the platform accepted it, so
// delivery is at least once.
type Manager struct {
	store       *integrationStore
	permissions PermissionValidator
	opts        sinkOptions
	now         func() time.Time

	// opMu serializes runner restarts, so two concurrent edits of one
	// integration cannot leave two shippers running.
	opMu    sync.Mutex
	mu      sync.Mutex
	sources []Source
	runners map[int64]*runner
	ctx     context.Context
	cancel  context.CancelFunc
	stopped bool
}

type runner struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// NewManager prepares the integration tables. Without an encryption key the
// API refuses to store integrations rather than keep credentials in plaintext.
func NewManager(db *gorm.DB, encryptionKey string, permissions PermissionValidator) (*Manager, error) {
	var encrypt *crypt.FieldEncrypt
	if encryptionKey != "" {
		var err error
		if encrypt, err = crypt.NewFieldEncrypt(encryptionKey); err != nil {
			return nil, fmt.Errorf("event streaming encryption: %w", err)
		}
	}
	store, err := newIntegrationStore(db, encrypt)
	if err != nil {
		return nil, err
	}
	return &Manager{
		store:       store,
		permissions: permissions,
		now:         func() time.Time { return time.Now().UTC() },
		runners:     make(map[int64]*runner),
	}, nil
}

// AddSource registers a source of records. Call it before Start.
func (m *Manager) AddSource(src Source) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sources = append(m.sources, src)
}

// Start runs the shippers of every enabled integration and returns how many
// it started.
func (m *Manager) Start(ctx context.Context) (int, error) {
	m.mu.Lock()
	if m.ctx != nil || m.stopped {
		m.mu.Unlock()
		return 0, nil
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.mu.Unlock()

	enabled, err := m.store.listEnabled(ctx)
	if errors.Is(err, errNoEncryptionKey) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	for _, d := range enabled {
		m.restart(d)
	}
	return len(enabled), nil
}

// Stop ends every shipper and waits for them. It is safe to call more than once.
func (m *Manager) Stop() {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	m.stopped = true
	cancel := m.cancel
	runners := m.runners
	m.runners = make(map[int64]*runner)
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, r := range runners {
		<-r.done
	}
}

// Cursors returns how far each enabled integration has shipped one source.
func (m *Manager) Cursors(ctx context.Context, lt LogType) ([]Cursor, error) {
	return m.store.cursors(ctx, lt)
}

// restart replaces the shipper of an integration, or stops it when the
// integration is disabled or nil.
func (m *Manager) restart(d *decoded) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.stopRunner(d.ID)
	if !d.Enabled {
		return
	}
	sk, err := newSink(d, m.opts)
	if err != nil {
		log.Errorf("event streaming: integration %d (%s) not started: %v", d.ID, d.Platform, err)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx == nil || m.stopped {
		log.Warnf("event streaming: integration %d not started, the manager is not running", d.ID)
		return
	}
	ctx, cancel := context.WithCancel(m.ctx)
	r := &runner{cancel: cancel, done: make(chan struct{})}
	m.runners[d.ID] = r
	sources := append([]Source(nil), m.sources...)
	go func(d decoded) {
		defer close(r.done)
		m.ship(ctx, &d, sk, sources)
	}(*d)
}

func (m *Manager) stopRunner(id int64) {
	m.mu.Lock()
	r := m.runners[id]
	delete(m.runners, id)
	m.mu.Unlock()
	if r != nil {
		r.cancel()
		<-r.done
	}
}

func (m *Manager) ship(ctx context.Context, d *decoded, sk sink, sources []Source) {
	limits := sk.limits()
	backoff := time.Duration(0)
	for {
		full, err := m.shipOnce(ctx, d, sk, sources, limits.maxRecords)
		wait := limits.interval
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			backoff = nextBackoff(backoff)
			wait = backoff
			log.Warnf("event streaming: integration %d (%s): %v; retrying in %s", d.ID, d.Platform, err, wait)
		case full:
			backoff, wait = 0, 0
		default:
			backoff = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// shipOnce sends one batch per source and reports whether any batch was full,
// meaning more records are waiting.
func (m *Manager) shipOnce(ctx context.Context, d *decoded, sk sink, sources []Source, limit int) (bool, error) {
	full := false
	for _, src := range sources {
		lt := src.LogType()
		pos, err := m.position(ctx, d, src)
		if err != nil {
			return false, err
		}
		recs, err := src.After(ctx, d.AccountID, pos, limit)
		if err != nil {
			return false, fmt.Errorf("read %s records: %w", lt, err)
		}
		if len(recs) == 0 {
			continue
		}
		if err := sk.send(ctx, lt, recs); err != nil {
			return false, fmt.Errorf("send %d %s records: %w", len(recs), lt, err)
		}
		if err := m.store.setCursor(ctx, d.ID, lt, recs[len(recs)-1].Position); err != nil {
			return false, err
		}
		full = full || len(recs) == limit
	}
	return full, nil
}

func (m *Manager) position(ctx context.Context, d *decoded, src Source) (uint64, error) {
	pos, ok, err := m.store.cursor(ctx, d.ID, src.LogType())
	if err != nil || ok {
		return pos, err
	}
	if pos, err = src.StartPosition(ctx, d.AccountID); err != nil {
		return 0, fmt.Errorf("start position of %s: %w", src.LogType(), err)
	}
	return pos, m.store.setCursor(ctx, d.ID, src.LogType(), pos)
}

func (m *Manager) startPositions(ctx context.Context, accountID string) (map[LogType]uint64, error) {
	m.mu.Lock()
	sources := append([]Source(nil), m.sources...)
	m.mu.Unlock()
	out := make(map[LogType]uint64, len(sources))
	for _, src := range sources {
		pos, err := src.StartPosition(ctx, accountID)
		if err != nil {
			return nil, fmt.Errorf("start position of %s: %w", src.LogType(), err)
		}
		out[src.LogType()] = pos
	}
	return out, nil
}

func nextBackoff(cur time.Duration) time.Duration {
	if cur < minBackoff {
		return minBackoff
	}
	if cur*2 > maxBackoff {
		return maxBackoff
	}
	return cur * 2
}

// list returns an account's integrations.
func (m *Manager) list(ctx context.Context, accountID string) ([]*decoded, error) {
	return m.store.list(ctx, accountID)
}

func (m *Manager) get(ctx context.Context, accountID string, id int64) (*decoded, error) {
	return m.store.get(ctx, accountID, id)
}

func (m *Manager) create(ctx context.Context, accountID string, p Platform, cfg map[string]string, enabled bool) (*decoded, error) {
	if err := validateConfig(p, cfg); err != nil {
		return nil, err
	}
	start, err := m.startPositions(ctx, accountID)
	if err != nil {
		return nil, err
	}
	now := m.now()
	d := &decoded{
		integration: integration{AccountID: accountID, Platform: p, Enabled: enabled, CreatedAt: now, UpdatedAt: now},
		config:      cfg,
	}
	if err := m.store.create(ctx, d, start); err != nil {
		return nil, err
	}
	m.restart(d)
	return d, nil
}

func (m *Manager) update(ctx context.Context, accountID string, id int64, cfg map[string]string, enabled bool) (*decoded, error) {
	d, err := m.store.get(ctx, accountID, id)
	if err != nil {
		return nil, err
	}
	merged, err := mergeConfig(d.config, cfg)
	if err != nil {
		return nil, err
	}
	if err := validateConfig(d.Platform, merged); err != nil {
		return nil, err
	}
	d.config, d.Enabled, d.UpdatedAt = merged, enabled, m.now()
	if err := m.store.update(ctx, d); err != nil {
		return nil, err
	}
	m.restart(d)
	return d, nil
}

func (m *Manager) delete(ctx context.Context, accountID string, id int64) error {
	if _, err := m.store.get(ctx, accountID, id); err != nil {
		return err
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	// Stop first, so the shipper cannot write a cursor for a deleted integration.
	m.stopRunner(id)
	return m.store.delete(ctx, accountID, id)
}
