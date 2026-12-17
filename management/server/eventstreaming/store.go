package eventstreaming

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/netbirdio/netbird/util/crypt"
)

var errNotFound = errors.New("integration not found")

// errNoEncryptionKey refuses to store credentials in plaintext.
var errNoEncryptionKey = errors.New("event streaming needs the store encryption key (DataStoreEncryptionKey)")

// decoded is an integration with its config decrypted.
type decoded struct {
	integration
	config map[string]string
}

// integrationStore keeps integrations and cursors in the main store, with
// configs encrypted by the store's field encryption key.
type integrationStore struct {
	db      *gorm.DB
	encrypt *crypt.FieldEncrypt
}

func newIntegrationStore(db *gorm.DB, encrypt *crypt.FieldEncrypt) (*integrationStore, error) {
	if err := db.AutoMigrate(&integration{}, &cursorRow{}); err != nil {
		return nil, fmt.Errorf("migrate event streaming tables: %w", err)
	}
	return &integrationStore{db: db, encrypt: encrypt}, nil
}

func (s *integrationStore) seal(cfg map[string]string) (string, error) {
	if s.encrypt == nil {
		return "", errNoEncryptionKey
	}
	plain, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("encode config: %w", err)
	}
	return s.encrypt.Encrypt(string(plain))
}

func (s *integrationStore) open(in integration) (*decoded, error) {
	if s.encrypt == nil {
		return nil, errNoEncryptionKey
	}
	plain, err := s.encrypt.Decrypt(in.Config)
	if err != nil {
		return nil, fmt.Errorf("decrypt config of integration %d: %w", in.ID, err)
	}
	var cfg map[string]string
	if err := json.Unmarshal([]byte(plain), &cfg); err != nil {
		return nil, fmt.Errorf("decode config of integration %d: %w", in.ID, err)
	}
	return &decoded{integration: in, config: cfg}, nil
}

func (s *integrationStore) list(ctx context.Context, accountID string) ([]*decoded, error) {
	var rows []integration
	if err := s.db.WithContext(ctx).Where("account_id = ?", accountID).Order("id").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list integrations: %w", err)
	}
	return s.openAll(rows)
}

func (s *integrationStore) listEnabled(ctx context.Context) ([]*decoded, error) {
	var rows []integration
	if err := s.db.WithContext(ctx).Where("enabled = ?", true).Order("id").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list enabled integrations: %w", err)
	}
	return s.openAll(rows)
}

// openAll decrypts rows, skipping any that cannot be read (for example after
// the encryption key changed) so one bad row does not hide the others.
func (s *integrationStore) openAll(rows []integration) ([]*decoded, error) {
	out := make([]*decoded, 0, len(rows))
	for _, row := range rows {
		d, err := s.open(row)
		if errors.Is(err, errNoEncryptionKey) {
			return nil, err
		}
		if err != nil {
			log.Errorf("event streaming: skipping integration %d: %v", row.ID, err)
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

func (s *integrationStore) get(ctx context.Context, accountID string, id int64) (*decoded, error) {
	var row integration
	err := s.db.WithContext(ctx).Where("account_id = ? AND id = ?", accountID, id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get integration: %w", err)
	}
	return s.open(row)
}

// create stores a new integration together with its starting cursors.
func (s *integrationStore) create(ctx context.Context, d *decoded, start map[LogType]uint64) error {
	sealed, err := s.seal(d.config)
	if err != nil {
		return err
	}
	d.Config = sealed
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&d.integration).Error; err != nil {
			return fmt.Errorf("create integration: %w", err)
		}
		return writeCursors(tx, d.ID, start)
	})
}

func (s *integrationStore) update(ctx context.Context, d *decoded) error {
	sealed, err := s.seal(d.config)
	if err != nil {
		return err
	}
	d.Config = sealed
	res := s.db.WithContext(ctx).Model(&integration{}).
		Where("account_id = ? AND id = ?", d.AccountID, d.ID).
		Updates(map[string]any{"enabled": d.Enabled, "config": d.Config, "updated_at": d.UpdatedAt})
	if res.Error != nil {
		return fmt.Errorf("update integration: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return errNotFound
	}
	return nil
}

func (s *integrationStore) delete(ctx context.Context, accountID string, id int64) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Where("account_id = ? AND id = ?", accountID, id).Delete(&integration{})
		if res.Error != nil {
			return fmt.Errorf("delete integration: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return errNotFound
		}
		if err := tx.Where("integration_id = ?", id).Delete(&cursorRow{}).Error; err != nil {
			return fmt.Errorf("delete cursors: %w", err)
		}
		return nil
	})
}

// cursor returns the position of an integration in a source, and false when
// none is stored yet.
func (s *integrationStore) cursor(ctx context.Context, id int64, lt LogType) (uint64, bool, error) {
	var row cursorRow
	err := s.db.WithContext(ctx).Where("integration_id = ? AND log_type = ?", id, lt).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read cursor: %w", err)
	}
	return row.Position, true, nil
}

func (s *integrationStore) setCursor(ctx context.Context, id int64, lt LogType, pos uint64) error {
	return writeCursors(s.db.WithContext(ctx), id, map[LogType]uint64{lt: pos})
}

func writeCursors(tx *gorm.DB, id int64, positions map[LogType]uint64) error {
	now := time.Now().UTC()
	for lt, pos := range positions {
		row := cursorRow{IntegrationID: id, LogType: lt, Position: pos, UpdatedAt: now}
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
			return fmt.Errorf("save cursor: %w", err)
		}
	}
	return nil
}

// cursors returns the positions of enabled integrations in one source.
func (s *integrationStore) cursors(ctx context.Context, lt LogType) ([]Cursor, error) {
	var out []Cursor
	err := s.db.WithContext(ctx).Table("event_streaming_cursors AS c").
		Select("c.integration_id AS integration_id, i.account_id AS account_id, c.position AS position").
		Joins("JOIN event_streaming_integrations AS i ON i.id = c.integration_id").
		Where("c.log_type = ? AND i.enabled = ?", lt, true).
		Scan(&out).Error
	if err != nil {
		return nil, fmt.Errorf("read cursors: %w", err)
	}
	return out, nil
}
