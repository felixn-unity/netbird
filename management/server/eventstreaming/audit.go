package eventstreaming

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/netbirdio/netbird/management/server/activity"
	"github.com/netbirdio/netbird/management/server/store"
	"github.com/netbirdio/netbird/management/server/types"
)

// AuditLister reads an account's activity events in ID order. The SQL activity
// store implements it.
type AuditLister interface {
	ListAfterID(ctx context.Context, accountID string, afterID uint64, limit int) ([]*activity.Event, error)
	LastIDBefore(ctx context.Context, accountID string, t time.Time) (uint64, error)
}

// UserSource resolves initiator names and emails.
type UserSource interface {
	GetAccountUsers(ctx context.Context, lockStrength store.LockingStrength, accountID string) ([]*types.User, error)
}

// auditSource yields activity events. Audit history is never pruned, so a new
// integration starts backfill before now instead of at the first event ever.
type auditSource struct {
	events   AuditLister
	users    UserSource
	backfill time.Duration
	now      func() time.Time
}

// NewAuditSource returns the source of activity events. A new integration
// first ships the events of the last backfill period.
func NewAuditSource(events AuditLister, users UserSource, backfill time.Duration) Source {
	return &auditSource{events: events, users: users, backfill: backfill, now: time.Now}
}

func (s *auditSource) LogType() LogType { return LogTypeAudit }

func (s *auditSource) StartPosition(ctx context.Context, accountID string) (uint64, error) {
	return s.events.LastIDBefore(ctx, accountID, s.now().UTC().Add(-s.backfill))
}

// auditLine is the shipped form of an activity event.
type auditLine struct {
	Timestamp      time.Time      `json:"@timestamp"`
	LogType        LogType        `json:"log_type"`
	AccountID      string         `json:"account_id"`
	ID             string         `json:"id"`
	Activity       string         `json:"activity"`
	ActivityCode   int            `json:"activity_code"`
	Message        string         `json:"message"`
	InitiatorID    string         `json:"initiator_id"`
	InitiatorName  string         `json:"initiator_name"`
	InitiatorEmail string         `json:"initiator_email"`
	TargetID       string         `json:"target_id"`
	Meta           map[string]any `json:"meta"`
}

func (s *auditSource) After(ctx context.Context, accountID string, after uint64, limit int) ([]Record, error) {
	events, err := s.events.ListAfterID(ctx, accountID, after, limit)
	if err != nil || len(events) == 0 {
		return nil, err
	}
	users, err := s.userIndex(ctx, accountID)
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(events))
	for _, e := range events {
		rec, err := toAuditRecord(e, users)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

func (s *auditSource) userIndex(ctx context.Context, accountID string) (map[string]*types.User, error) {
	users, err := s.users.GetAccountUsers(ctx, store.LockingStrengthNone, accountID)
	if err != nil {
		return nil, fmt.Errorf("load users: %w", err)
	}
	idx := make(map[string]*types.User, len(users))
	for _, u := range users {
		idx[u.Id] = u
	}
	return idx, nil
}

func toAuditRecord(e *activity.Event, users map[string]*types.User) (Record, error) {
	line := auditLine{
		Timestamp:      e.Timestamp.UTC(),
		LogType:        LogTypeAudit,
		AccountID:      e.AccountID,
		ID:             strconv.FormatUint(e.ID, 10),
		Activity:       e.Activity.StringCode(),
		ActivityCode:   int(e.Activity),
		Message:        e.Activity.Message(),
		InitiatorID:    e.InitiatorID,
		InitiatorName:  e.InitiatorName,
		InitiatorEmail: e.InitiatorEmail,
		TargetID:       e.TargetID,
		Meta:           e.Meta,
	}
	if u, ok := users[e.InitiatorID]; ok {
		line.InitiatorName, line.InitiatorEmail = u.Name, u.Email
	}
	if line.Meta == nil {
		line.Meta = map[string]any{}
	}
	body, err := json.Marshal(line)
	if err != nil {
		return Record{}, fmt.Errorf("encode audit event %d: %w", e.ID, err)
	}
	meta, err := json.Marshal(line.Meta)
	if err != nil {
		return Record{}, fmt.Errorf("encode audit event %d meta: %w", e.ID, err)
	}
	return Record{
		Position:    e.ID,
		ID:          line.ID,
		Timestamp:   line.Timestamp,
		LogType:     LogTypeAudit,
		AccountID:   e.AccountID,
		Message:     line.Message,
		InitiatorID: e.InitiatorID,
		TargetID:    e.TargetID,
		Meta:        meta,
		Body:        body,
	}, nil
}
