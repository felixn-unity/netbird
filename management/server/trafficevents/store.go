package trafficevents

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	insertChunk  = 500
	deleteChunk  = 5000
	maxCountRows = 50000
)

// endpointColumns is one side of a flow, resolved to names when written.
type endpointColumns struct {
	ID          string `gorm:"index"`
	Type        string
	Name        string
	IP          string
	Port        int
	DNSLabel    string
	OS          string
	CountryCode string
	CityName    string
}

// eventRow is one reported flow event. It is denormalized so the API and the
// exporters never join against the management store.
type eventRow struct {
	Seq            uint64    `gorm:"primaryKey;autoIncrement;index:idx_traffic_events_account_seq,priority:2"`
	EventID        string    `gorm:"uniqueIndex;not null"`
	AccountID      string    `gorm:"not null;index:idx_traffic_events_account_window,priority:1;index:idx_traffic_events_account_seq,priority:1"`
	WindowStart    time.Time `gorm:"index:idx_traffic_events_account_window,priority:2"`
	WindowEnd      time.Time
	Timestamp      time.Time
	ReceivedAt     time.Time `gorm:"index"`
	FlowID         string
	ReporterID     string `gorm:"index"`
	Direction      string
	Protocol       int
	Type           string
	ICMPType       int
	ICMPCode       int
	ConnectionType string

	Source      endpointColumns `gorm:"embedded;embeddedPrefix:source_"`
	Destination endpointColumns `gorm:"embedded;embeddedPrefix:destination_"`

	UserID     string `gorm:"index"`
	UserEmail  string
	UserName   string
	PolicyID   string
	PolicyName string

	RxBytes     int64
	TxBytes     int64
	RxPackets   int64
	TxPackets   int64
	NumOfStarts int64
	NumOfEnds   int64
	NumOfDrops  int64

	// SearchText holds the lowercased names and addresses the API's search matches.
	SearchText string
}

func (eventRow) TableName() string { return "traffic_events" }

// exportCursor records the last row a sink has shipped.
type exportCursor struct {
	Sink      string `gorm:"primaryKey"`
	Seq       uint64
	UpdatedAt time.Time
}

func (exportCursor) TableName() string { return "traffic_export_cursors" }

// eventStore is the local spool database.
type eventStore struct {
	db *gorm.DB
}

func newEventStore(db *gorm.DB) (*eventStore, error) {
	if err := db.AutoMigrate(&eventRow{}, &exportCursor{}); err != nil {
		return nil, fmt.Errorf("migrate traffic events store: %w", err)
	}
	return &eventStore{db: db}, nil
}

// insert writes rows in one transaction. Rows whose event_id is already stored
// are skipped, which absorbs the client's retries of unacknowledged events.
func (s *eventStore) insert(ctx context.Context, rows []*eventRow) error {
	if len(rows) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "event_id"}}, DoNothing: true}).
			CreateInBatches(rows, insertChunk).Error
	})
}

// queryFilter narrows an API query. Times bound window_start.
type queryFilter struct {
	AccountID      string
	From, To       time.Time
	UserID         string
	ReporterID     string
	SourceID       string
	DestinationID  string
	Protocol       *int
	Type           string
	ConnectionType string
	Direction      string
	Search         string
	Offset, Limit  int
}

// query returns one page, newest first, and the number of matching rows
// counted up to maxCountRows.
func (s *eventStore) query(ctx context.Context, f queryFilter) ([]eventRow, int, error) {
	base := s.filtered(s.db.WithContext(ctx).Model(&eventRow{}), f)

	var total int64
	capped := base.Session(&gorm.Session{}).Select("1").Limit(maxCountRows)
	if err := s.db.WithContext(ctx).Table("(?) AS capped", capped).Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count traffic events: %w", err)
	}

	var rows []eventRow
	err := base.Session(&gorm.Session{}).Order("window_start DESC, seq DESC").
		Offset(f.Offset).Limit(f.Limit).Find(&rows).Error
	if err != nil {
		return nil, 0, fmt.Errorf("query traffic events: %w", err)
	}
	return rows, int(total), nil
}

func (s *eventStore) filtered(q *gorm.DB, f queryFilter) *gorm.DB {
	q = q.Where("account_id = ?", f.AccountID)
	if !f.From.IsZero() {
		q = q.Where("window_start >= ?", f.From)
	}
	if !f.To.IsZero() {
		q = q.Where("window_start <= ?", f.To)
	}
	q = whereEq(q, "user_id", f.UserID)
	q = whereEq(q, "reporter_id", f.ReporterID)
	q = whereEq(q, "connection_type", f.ConnectionType)
	q = whereEq(q, "direction", f.Direction)
	if f.SourceID != "" {
		q = q.Where("source_id = ?", f.SourceID)
	}
	if f.DestinationID != "" {
		q = q.Where("destination_id = ?", f.DestinationID)
	}
	if f.Protocol != nil {
		q = q.Where("protocol = ?", *f.Protocol)
	}
	q = whereType(q, f.Type)
	if f.Search != "" {
		q = q.Where("search_text LIKE ? ESCAPE '\\'", "%"+escapeLike(strings.ToLower(f.Search))+"%")
	}
	return q
}

func whereEq(q *gorm.DB, column, value string) *gorm.DB {
	if value == "" {
		return q
	}
	return q.Where(column+" = ?", value)
}

// whereType matches an event kind on its aggregated counter or, for an event
// the client did not aggregate, on its type.
func whereType(q *gorm.DB, eventType string) *gorm.DB {
	switch eventType {
	case typeStart:
		return q.Where("(num_of_starts > 0 OR type = ?)", typeStart)
	case typeEnd:
		return q.Where("(num_of_ends > 0 OR type = ?)", typeEnd)
	case typeDrop:
		return q.Where("(num_of_drops > 0 OR type = ?)", typeDrop)
	case typeUnknown:
		return q.Where("type = ? AND num_of_starts = 0 AND num_of_ends = 0 AND num_of_drops = 0", typeUnknown)
	default:
		return q
	}
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// after returns up to limit rows with seq greater than seq, oldest first.
func (s *eventStore) after(ctx context.Context, seq uint64, limit int) ([]eventRow, error) {
	var rows []eventRow
	err := s.db.WithContext(ctx).Where("seq > ?", seq).Order("seq ASC").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("read traffic events after %d: %w", seq, err)
	}
	return rows, nil
}

func (s *eventStore) cursor(ctx context.Context, sink string) (uint64, error) {
	var c exportCursor
	err := s.db.WithContext(ctx).Where("sink = ?", sink).Take(&c).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read export cursor %s: %w", sink, err)
	}
	return c.Seq, nil
}

func (s *eventStore) setCursor(ctx context.Context, sink string, seq uint64) error {
	c := exportCursor{Sink: sink, Seq: seq, UpdatedAt: time.Now().UTC()}
	err := s.db.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&c).Error
	if err != nil {
		return fmt.Errorf("save export cursor %s: %w", sink, err)
	}
	return nil
}

// afterForAccount returns up to limit rows of an account with seq greater
// than seq, oldest first.
func (s *eventStore) afterForAccount(ctx context.Context, accountID string, seq uint64, limit int) ([]eventRow, error) {
	var rows []eventRow
	err := s.db.WithContext(ctx).Where("account_id = ? AND seq > ?", accountID, seq).
		Order("seq ASC").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("read traffic events after %d: %w", seq, err)
	}
	return rows, nil
}

// capSeq returns the highest seq that falls outside the newest keep rows, or 0
// when the store holds no more than keep rows' worth of seqs.
func (s *eventStore) capSeq(ctx context.Context, keep int) (uint64, error) {
	var maxSeq *uint64
	if err := s.db.WithContext(ctx).Model(&eventRow{}).Select("MAX(seq)").Scan(&maxSeq).Error; err != nil {
		return 0, fmt.Errorf("read max seq: %w", err)
	}
	if maxSeq == nil || *maxSeq <= uint64(keep) {
		return 0, nil
	}
	return *maxSeq - uint64(keep), nil
}

// deleteExpired removes rows received before cutoff or with seq at most
// maxSeq, in chunks so a large purge never holds a long lock.
func (s *eventStore) deleteExpired(ctx context.Context, cutoff time.Time, maxSeq uint64) (int64, error) {
	var deleted int64
	for {
		sub := s.db.Model(&eventRow{}).Select("seq").
			Where("received_at < ? OR seq <= ?", cutoff, maxSeq).Limit(deleteChunk)
		res := s.db.WithContext(ctx).Where("seq IN (?)", sub).Delete(&eventRow{})
		if res.Error != nil {
			return deleted, fmt.Errorf("delete traffic events: %w", res.Error)
		}
		deleted += res.RowsAffected
		if res.RowsAffected < deleteChunk {
			return deleted, nil
		}
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
	}
}

// countExpiredAfter counts the rows deleteExpired would remove that have seq
// above minSeq, limited to one account unless accountID is empty: rows a
// consumer has not shipped yet.
func (s *eventStore) countExpiredAfter(ctx context.Context, cutoff time.Time, maxSeq, minSeq uint64, accountID string) (int64, error) {
	q := s.db.WithContext(ctx).Model(&eventRow{}).
		Where("(received_at < ? OR seq <= ?) AND seq > ?", cutoff, maxSeq, minSeq)
	if accountID != "" {
		q = q.Where("account_id = ?", accountID)
	}
	var n int64
	err := q.Count(&n).Error
	return n, err
}
