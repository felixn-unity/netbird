package trafficevents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/netbirdio/netbird/management/server/integrations/extra_settings"
	"github.com/netbirdio/netbird/management/server/types"
)

// accountSettings is the per-account traffic events setting, kept in its own
// table so the account settings schema and both account loaders stay untouched.
type accountSettings struct {
	AccountID      string   `gorm:"primaryKey"`
	Enabled        bool     `gorm:"not null;default:false"`
	Groups         []string `gorm:"serializer:json"`
	PacketCounters bool     `gorm:"not null;default:false"`
	UpdatedAt      time.Time
}

func (accountSettings) TableName() string { return "traffic_event_settings" }

// SettingsManager stores the dashboard's traffic events toggles. It implements
// extra_settings.Manager in place of the upstream integrations stub, which
// discards them. Reads are cached because every peer sync asks for them.
type SettingsManager struct {
	db  *gorm.DB
	cfg *Config

	mu       sync.RWMutex
	cache    map[string]accountSettings
	onChange atomic.Pointer[func(accountID string)]
}

// OnChange registers fn to run, in its own goroutine, after an account's
// settings change.
func (m *SettingsManager) OnChange(fn func(accountID string)) {
	m.onChange.Store(&fn)
}

var _ extra_settings.Manager = (*SettingsManager)(nil)

// NewSettingsManager creates the settings table if needed and returns the manager.
func NewSettingsManager(db *gorm.DB, cfg *Config) (*SettingsManager, error) {
	if err := db.AutoMigrate(&accountSettings{}); err != nil {
		return nil, fmt.Errorf("migrate traffic event settings: %w", err)
	}
	return &SettingsManager{db: db, cfg: cfg, cache: make(map[string]accountSettings)}, nil
}

// GetExtraSettings returns the account's traffic events fields. Only the Flow
// fields are set; the caller merges them into the account's extra settings.
func (m *SettingsManager) GetExtraSettings(ctx context.Context, accountID string) (*types.ExtraSettings, error) {
	s, err := m.load(ctx, accountID)
	if err != nil {
		return nil, err
	}
	return &types.ExtraSettings{
		FlowEnabled:              s.Enabled,
		FlowGroups:               slices.Clone(s.Groups),
		FlowPacketCounterEnabled: s.PacketCounters,
		FlowENCollectionEnabled:  m.cfg.ExitNodeCollection,
		FlowDnsCollectionEnabled: m.cfg.DNSCollection,
	}, nil
}

// UpdateExtraSettings saves the Flow fields and reports whether they changed,
// which makes the account manager push new config to the peers.
func (m *SettingsManager) UpdateExtraSettings(ctx context.Context, accountID, _ string, extra *types.ExtraSettings) (bool, error) {
	if extra == nil {
		return false, nil
	}
	current, err := m.load(ctx, accountID)
	if err != nil {
		return false, err
	}
	next := accountSettings{
		AccountID:      accountID,
		Enabled:        extra.FlowEnabled,
		Groups:         normalizeGroups(extra.FlowGroups),
		PacketCounters: extra.FlowPacketCounterEnabled,
		UpdatedAt:      time.Now().UTC(),
	}
	if current.Enabled == next.Enabled && current.PacketCounters == next.PacketCounters &&
		slices.Equal(current.Groups, next.Groups) {
		return false, nil
	}

	err = m.db.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&next).Error
	if err != nil {
		return false, fmt.Errorf("save traffic event settings: %w", err)
	}
	m.mu.Lock()
	m.cache[accountID] = next
	m.mu.Unlock()
	if fn := m.onChange.Load(); fn != nil {
		go (*fn)(accountID)
	}
	return true, nil
}

// load returns the stored settings, or the zero value (disabled) when none exist.
func (m *SettingsManager) load(ctx context.Context, accountID string) (accountSettings, error) {
	m.mu.RLock()
	s, ok := m.cache[accountID]
	m.mu.RUnlock()
	if ok {
		return s, nil
	}

	err := m.db.WithContext(ctx).Where("account_id = ?", accountID).Take(&s).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		s = accountSettings{AccountID: accountID}
	case err != nil:
		return accountSettings{}, fmt.Errorf("load traffic event settings: %w", err)
	}
	s.Groups = normalizeGroups(s.Groups)

	m.mu.Lock()
	m.cache[accountID] = s
	m.mu.Unlock()
	return s, nil
}

func normalizeGroups(groups []string) []string {
	out := slices.Clone(groups)
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil
	}
	return out
}
