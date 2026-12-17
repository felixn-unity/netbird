package eventstreaming

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/gorilla/mux"
	log "github.com/sirupsen/logrus"

	nbcontext "github.com/netbirdio/netbird/management/server/context"
	"github.com/netbirdio/netbird/management/server/permissions/modules"
	"github.com/netbirdio/netbird/management/server/permissions/operations"
	"github.com/netbirdio/netbird/shared/management/http/api"
	"github.com/netbirdio/netbird/shared/management/http/util"
)

const maxRequestBody = 256 << 10

// PermissionValidator checks a user's permission on a module.
type PermissionValidator interface {
	ValidateUserPermissions(ctx context.Context, accountID, userID string, module modules.Module, operation operations.Operation) (bool, context.Context, error)
}

// RegisterRoutes mounts the integration API on the authenticated router, at
// the path the dashboard calls and at the path of the upstream OpenAPI spec.
func (m *Manager) RegisterRoutes(router *mux.Router) {
	for _, base := range []string{"/integrations/event-streaming", "/event-streaming"} {
		router.HandleFunc(base, m.handleList).Methods(http.MethodGet, http.MethodOptions)
		router.HandleFunc(base, m.handleCreate).Methods(http.MethodPost)
		router.HandleFunc(base+"/{id}", m.handleGet).Methods(http.MethodGet, http.MethodOptions)
		router.HandleFunc(base+"/{id}", m.handleUpdate).Methods(http.MethodPut)
		router.HandleFunc(base+"/{id}", m.handleDelete).Methods(http.MethodDelete)
	}
}

// authorize returns the caller's account when they hold op on event streaming.
func (m *Manager) authorize(w http.ResponseWriter, r *http.Request, op operations.Operation) (string, bool) {
	userAuth, err := nbcontext.GetUserAuthFromContext(r.Context())
	if err != nil {
		util.WriteErrorResponse("unauthorized", http.StatusUnauthorized, w)
		return "", false
	}
	allowed, _, err := m.permissions.ValidateUserPermissions(r.Context(), userAuth.AccountId, userAuth.UserId, modules.EventStreaming, op)
	if err != nil || !allowed {
		util.WriteErrorResponse("permission denied", http.StatusForbidden, w)
		return "", false
	}
	return userAuth.AccountId, true
}

func (m *Manager) handleList(w http.ResponseWriter, r *http.Request) {
	accountID, ok := m.authorize(w, r, operations.Read)
	if !ok {
		return
	}
	items, err := m.list(r.Context(), accountID)
	if err != nil {
		writeError(r.Context(), w, err)
		return
	}
	out := make([]api.IntegrationResponse, 0, len(items))
	for _, d := range items {
		out = append(out, toResponse(d))
	}
	util.WriteJSONObject(r.Context(), w, out)
}

func (m *Manager) handleGet(w http.ResponseWriter, r *http.Request) {
	accountID, ok := m.authorize(w, r, operations.Read)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	d, err := m.get(r.Context(), accountID, id)
	if err != nil {
		writeError(r.Context(), w, err)
		return
	}
	util.WriteJSONObject(r.Context(), w, toResponse(d))
}

func (m *Manager) handleCreate(w http.ResponseWriter, r *http.Request) {
	accountID, ok := m.authorize(w, r, operations.Create)
	if !ok {
		return
	}
	req, ok := decodeRequest(w, r)
	if !ok {
		return
	}
	d, err := m.create(r.Context(), accountID, Platform(req.Platform), req.Config, req.Enabled)
	if err != nil {
		writeError(r.Context(), w, err)
		return
	}
	util.WriteJSONObject(r.Context(), w, toResponse(d))
}

func (m *Manager) handleUpdate(w http.ResponseWriter, r *http.Request) {
	accountID, ok := m.authorize(w, r, operations.Update)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	req, ok := decodeRequest(w, r)
	if !ok {
		return
	}
	d, err := m.update(r.Context(), accountID, id, req.Config, req.Enabled)
	if err != nil {
		writeError(r.Context(), w, err)
		return
	}
	util.WriteJSONObject(r.Context(), w, toResponse(d))
}

func (m *Manager) handleDelete(w http.ResponseWriter, r *http.Request) {
	accountID, ok := m.authorize(w, r, operations.Delete)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := m.delete(r.Context(), accountID, id); err != nil {
		writeError(r.Context(), w, err)
		return
	}
	util.WriteJSONObject(r.Context(), w, util.EmptyObject{})
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(mux.Vars(r)["id"], 10, 64)
	if err != nil || id <= 0 {
		util.WriteErrorResponse("invalid integration id", http.StatusBadRequest, w)
		return 0, false
	}
	return id, true
}

func decodeRequest(w http.ResponseWriter, r *http.Request) (*api.CreateIntegrationRequest, bool) {
	var req api.CreateIntegrationRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody)).Decode(&req); err != nil {
		util.WriteErrorResponse("invalid request body", http.StatusBadRequest, w)
		return nil, false
	}
	if req.Config == nil {
		req.Config = map[string]string{}
	}
	return &req, true
}

func writeError(ctx context.Context, w http.ResponseWriter, err error) {
	var invalid *validationError
	switch {
	case errors.As(err, &invalid):
		util.WriteErrorResponse(invalid.msg, http.StatusBadRequest, w)
	case errors.Is(err, errNotFound):
		util.WriteErrorResponse("integration not found", http.StatusNotFound, w)
	case errors.Is(err, errNoEncryptionKey):
		util.WriteErrorResponse(errNoEncryptionKey.Error(), http.StatusPreconditionFailed, w)
	default:
		log.WithContext(ctx).Errorf("event streaming: %v", err)
		util.WriteErrorResponse("internal error", http.StatusInternalServerError, w)
	}
}

func toResponse(d *decoded) api.IntegrationResponse {
	id := d.ID
	accountID := d.AccountID
	enabled := d.Enabled
	platform := api.IntegrationResponsePlatform(d.Platform)
	created, updated := d.CreatedAt, d.UpdatedAt
	cfg := maskConfig(d.Platform, d.config)
	return api.IntegrationResponse{
		Id:        &id,
		AccountId: &accountID,
		Enabled:   &enabled,
		Platform:  &platform,
		CreatedAt: &created,
		UpdatedAt: &updated,
		Config:    &cfg,
	}
}
