package trafficevents

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/netbirdio/netbird/management/server/eventstreaming"
)

// streamSource hands stored rows to event streaming. A new integration starts
// at the oldest row still kept, so it drains the local buffer first.
type streamSource struct {
	store *eventStore
}

func (s *streamSource) LogType() eventstreaming.LogType { return eventstreaming.LogTypeTraffic }

func (s *streamSource) StartPosition(context.Context, string) (uint64, error) { return 0, nil }

func (s *streamSource) After(ctx context.Context, accountID string, after uint64, limit int) ([]eventstreaming.Record, error) {
	rows, err := s.store.afterForAccount(ctx, accountID, after, limit)
	if err != nil {
		return nil, err
	}
	out := make([]eventstreaming.Record, 0, len(rows))
	for i := range rows {
		rec, err := toStreamRecord(&rows[i])
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

func toStreamRecord(r *eventRow) (eventstreaming.Record, error) {
	body, err := json.Marshal(exportLine{
		Timestamp:    r.WindowEnd,
		LogType:      logTypeTraffic,
		AccountID:    r.AccountID,
		trafficEvent: toTrafficEvent(r),
	})
	if err != nil {
		return eventstreaming.Record{}, fmt.Errorf("encode traffic event %s: %w", r.EventID, err)
	}
	return eventstreaming.Record{
		Position:    r.Seq,
		ID:          r.EventID,
		Timestamp:   r.WindowEnd.UTC(),
		LogType:     eventstreaming.LogTypeTraffic,
		AccountID:   r.AccountID,
		Message:     trafficMessage(r),
		InitiatorID: r.Source.ID,
		TargetID:    r.Destination.ID,
		Meta:        body,
		Body:        body,
	}, nil
}

// trafficMessage is a one-line summary for body templates and log viewers,
// such as "TCP felix-laptop 100.72.0.10:52313 -> orders-db 10.10.0.5:5432 (start, end)".
func trafficMessage(r *eventRow) string {
	var kinds []string
	if r.NumOfStarts > 0 {
		kinds = append(kinds, "start")
	}
	if r.NumOfEnds > 0 {
		kinds = append(kinds, "end")
	}
	if r.NumOfDrops > 0 {
		kinds = append(kinds, "drop")
	}
	msg := fmt.Sprintf("%s %s -> %s", protocolName(r.Protocol), endpointLabel(r.Source), endpointLabel(r.Destination))
	if len(kinds) > 0 {
		msg += " (" + strings.Join(kinds, ", ") + ")"
	}
	return msg
}

func endpointLabel(e endpointColumns) string {
	addr := e.IP
	if e.Port > 0 {
		addr = net.JoinHostPort(e.IP, strconv.Itoa(e.Port))
	}
	if e.Name == "" || e.Name == e.IP {
		return addr
	}
	return e.Name + " " + addr
}

func protocolName(p int) string {
	switch p {
	case 1:
		return "ICMP"
	case 6:
		return "TCP"
	case 17:
		return "UDP"
	case 58:
		return "ICMPv6"
	default:
		return "IP/" + strconv.Itoa(p)
	}
}
