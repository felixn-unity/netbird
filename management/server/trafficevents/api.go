package trafficevents

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/mux"

	nbcontext "github.com/netbirdio/netbird/management/server/context"
	"github.com/netbirdio/netbird/management/server/permissions/modules"
	"github.com/netbirdio/netbird/management/server/permissions/operations"
	"github.com/netbirdio/netbird/shared/management/http/api"
	"github.com/netbirdio/netbird/shared/management/http/util"
	"github.com/netbirdio/netbird/shared/management/status"
)

const (
	defaultPage     = 1
	defaultPageSize = 1000
	maxPageSize     = 50000
)

// trafficEvent is the API event. The OpenAPI schema requires id and
// receive_timestamp but does not define them, so the generated type lacks them.
type trafficEvent struct {
	ID               string    `json:"id"`
	ReceiveTimestamp time.Time `json:"receive_timestamp"`
	api.NetworkTrafficEvent
}

// PermissionValidator checks a user's permission on a module.
type PermissionValidator interface {
	ValidateUserPermissions(ctx context.Context, accountID, userID string, module modules.Module, operation operations.Operation) (bool, context.Context, error)
}

type apiHandler struct {
	store       *eventStore
	permissions PermissionValidator
}

func (h *apiHandler) register(router *mux.Router) {
	router.HandleFunc("/events/network-traffic", h.list).Methods(http.MethodGet, http.MethodOptions)
}

func (h *apiHandler) list(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userAuth, err := nbcontext.GetUserAuthFromContext(ctx)
	if err != nil {
		util.WriteError(ctx, err, w)
		return
	}
	allowed, _, err := h.permissions.ValidateUserPermissions(ctx, userAuth.AccountId, userAuth.UserId, modules.Events, operations.Read)
	if err != nil {
		util.WriteError(ctx, status.NewPermissionValidationError(err), w)
		return
	}
	if !allowed {
		util.WriteError(ctx, status.NewPermissionDeniedError(), w)
		return
	}

	filter, page, pageSize, err := parseQuery(r)
	if err != nil {
		util.WriteError(ctx, status.Errorf(status.InvalidArgument, "%s", err.Error()), w)
		return
	}
	filter.AccountID = userAuth.AccountId

	rows, total, err := h.store.query(ctx, filter)
	if err != nil {
		util.WriteError(ctx, err, w)
		return
	}

	resp := struct {
		Data         []trafficEvent `json:"data"`
		Page         int            `json:"page"`
		PageSize     int            `json:"page_size"`
		TotalRecords int            `json:"total_records"`
		TotalPages   int            `json:"total_pages"`
	}{
		Data:         make([]trafficEvent, len(rows)),
		Page:         page,
		PageSize:     pageSize,
		TotalRecords: total,
		TotalPages:   (total + pageSize - 1) / pageSize,
	}
	for i := range rows {
		resp.Data[i] = toTrafficEvent(&rows[i])
	}
	util.WriteJSONObject(ctx, w, resp)
}

func parseQuery(r *http.Request) (queryFilter, int, int, error) {
	q := r.URL.Query()
	var f queryFilter

	page, err := intParam(q.Get("page"), defaultPage, 1, 1<<20)
	if err != nil {
		return f, 0, 0, fmt.Errorf("page: %w", err)
	}
	pageSize, err := intParam(q.Get("page_size"), defaultPageSize, 1, maxPageSize)
	if err != nil {
		return f, 0, 0, fmt.Errorf("page_size: %w", err)
	}
	f.Offset, f.Limit = (page-1)*pageSize, pageSize

	if f.From, err = timeParam(q.Get("start_date")); err != nil {
		return f, 0, 0, fmt.Errorf("start_date: %w", err)
	}
	if f.To, err = timeParam(q.Get("end_date")); err != nil {
		return f, 0, 0, fmt.Errorf("end_date: %w", err)
	}
	if v := q.Get("protocol"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			return f, 0, 0, fmt.Errorf("protocol: %w", err)
		}
		f.Protocol = &p
	}

	f.UserID = q.Get("user_id")
	f.ReporterID = q.Get("reporter_id")
	f.SourceID = q.Get("source_id")
	f.DestinationID = q.Get("destination_id")
	f.Search = q.Get("search")
	if f.Type, err = enumParam(q.Get("type"), typeUnknown, typeStart, typeEnd, typeDrop); err != nil {
		return f, 0, 0, fmt.Errorf("type: %w", err)
	}
	if f.ConnectionType, err = enumParam(q.Get("connection_type"), connectionP2P, connectionRouted); err != nil {
		return f, 0, 0, fmt.Errorf("connection_type: %w", err)
	}
	if f.Direction, err = enumParam(q.Get("direction"), "INGRESS", "EGRESS", "DIRECTION_UNKNOWN"); err != nil {
		return f, 0, 0, fmt.Errorf("direction: %w", err)
	}
	return f, page, pageSize, nil
}

func intParam(v string, fallback, minimum, maximum int) (int, error) {
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, err
	}
	if n < minimum || n > maximum {
		return 0, fmt.Errorf("must be between %d and %d", minimum, maximum)
	}
	return n, nil
}

func timeParam(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func enumParam(v string, allowed ...string) (string, error) {
	if v == "" {
		return "", nil
	}
	for _, a := range allowed {
		if v == a {
			return v, nil
		}
	}
	return "", fmt.Errorf("unsupported value %q", v)
}

func toTrafficEvent(r *eventRow) trafficEvent {
	return trafficEvent{
		ID:               r.EventID,
		ReceiveTimestamp: r.ReceivedAt,
		NetworkTrafficEvent: api.NetworkTrafficEvent{
			FlowId:      r.FlowID,
			ReporterId:  r.ReporterID,
			Source:      toEndpoint(&r.Source),
			Destination: toEndpoint(&r.Destination),
			User:        api.NetworkTrafficUser{Id: r.UserID, Email: r.UserEmail, Name: r.UserName},
			Policy:      api.NetworkTrafficPolicy{Id: r.PolicyID, Name: r.PolicyName},
			Icmp:        api.NetworkTrafficICMP{Type: r.ICMPType, Code: r.ICMPCode},
			Protocol:    r.Protocol,
			Direction:   r.Direction,
			RxBytes:     int(r.RxBytes),
			TxBytes:     int(r.TxBytes),
			RxPackets:   int(r.RxPackets),
			TxPackets:   int(r.TxPackets),
			NumOfStarts: int(r.NumOfStarts),
			NumOfEnds:   int(r.NumOfEnds),
			NumOfDrops:  int(r.NumOfDrops),
			WindowStart: r.WindowStart,
			WindowEnd:   r.WindowEnd,
			Events:      subEvents(r),
		},
	}
}

func toEndpoint(e *endpointColumns) api.NetworkTrafficEndpoint {
	ep := api.NetworkTrafficEndpoint{
		Id:          e.ID,
		Type:        e.Type,
		Name:        e.Name,
		Address:     e.IP,
		GeoLocation: api.NetworkTrafficLocation{CountryCode: e.CountryCode, CityName: e.CityName},
	}
	if e.Port > 0 {
		ep.Address = net.JoinHostPort(e.IP, strconv.Itoa(e.Port))
	}
	if e.DNSLabel != "" {
		ep.DnsLabel = &e.DNSLabel
	}
	if e.OS != "" {
		ep.Os = &e.OS
	}
	return ep
}

// subEvents lists the kinds of event an aggregated row covers.
func subEvents(r *eventRow) []api.NetworkTrafficSubEvent {
	var out []api.NetworkTrafficSubEvent
	add := func(n int64, kind string) {
		if n > 0 {
			out = append(out, api.NetworkTrafficSubEvent{Type: kind, Timestamp: r.Timestamp})
		}
	}
	add(r.NumOfStarts, typeStart)
	add(r.NumOfEnds, typeEnd)
	add(r.NumOfDrops, typeDrop)
	if len(out) == 0 {
		out = append(out, api.NetworkTrafficSubEvent{Type: r.Type, Timestamp: r.Timestamp})
	}
	return out
}
