// Package eventstreaming forwards audit and traffic events to the log platforms
// an account connects in the dashboard: Datadog, Amazon S3, Amazon Data
// Firehose and generic HTTP endpoints.
package eventstreaming

import (
	"context"
	"encoding/json"
	"time"
)

// LogType names the stream a record belongs to.
type LogType string

const (
	// LogTypeAudit marks account activity events.
	LogTypeAudit LogType = "audit"
	// LogTypeTraffic marks network traffic events.
	LogTypeTraffic LogType = "traffic"
)

// Record is one event ready to ship.
type Record struct {
	// Position orders records within their source and is the cursor value.
	Position  uint64
	ID        string
	Timestamp time.Time
	LogType   LogType
	AccountID string

	// Message, InitiatorID, TargetID and Meta feed body templates, which the
	// dashboard writes in terms of audit event fields.
	Message     string
	InitiatorID string
	TargetID    string
	Meta        json.RawMessage

	// Body is the full JSON object shipped when no template is set.
	Body json.RawMessage
}

// Source yields an account's records in position order.
type Source interface {
	// LogType names the records the source yields.
	LogType() LogType
	// After returns up to limit records with a position above after.
	After(ctx context.Context, accountID string, after uint64, limit int) ([]Record, error)
	// StartPosition is where a new integration starts reading.
	StartPosition(ctx context.Context, accountID string) (uint64, error)
}

// Cursor is how far an enabled integration has shipped one source.
type Cursor struct {
	IntegrationID int64
	AccountID     string
	Position      uint64
}
