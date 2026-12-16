package scim

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/gorilla/mux"
	log "github.com/sirupsen/logrus"
	"golang.org/x/time/rate"

	"github.com/netbirdio/netbird/management/server/http/middleware/bypass"
	"github.com/netbirdio/netbird/shared/management/status"
)

const (
	// PathPrefix is where the SCIM endpoint is mounted, below the API router.
	PathPrefix      = "/scim/v2"
	contentType     = "application/scim+json"
	maxBodyBytes    = 1 << 20
	maxPageSize     = 100
	failedAuthRate  = 5
	failedAuthBurst = 20
)

type handler struct {
	svc        *Service
	tokenHash  [sha256.Size]byte
	authFailed *rate.Limiter
}

// RegisterRoutes mounts the SCIM endpoint on the API router (prefix /api). The
// paths bypass the regular API authentication and use the SCIM bearer token.
func RegisterRoutes(apiRouter *mux.Router, svc *Service, cfg Config) error {
	for _, p := range []string{"/api" + PathPrefix + "/*", "/api" + PathPrefix + "/*/*"} {
		if err := bypass.AddBypassPath(p); err != nil {
			return fmt.Errorf("add bypass path %s: %w", p, err)
		}
	}

	h := &handler{
		svc:        svc,
		tokenHash:  cfg.TokenHash,
		authFailed: rate.NewLimiter(failedAuthRate, failedAuthBurst),
	}

	r := apiRouter.PathPrefix(PathPrefix).Subrouter()
	r.Use(h.authenticate)

	r.HandleFunc("/ServiceProviderConfig", h.serviceProviderConfig).Methods(http.MethodGet)
	r.HandleFunc("/ResourceTypes", h.resourceTypes).Methods(http.MethodGet)
	r.HandleFunc("/Schemas", h.schemas).Methods(http.MethodGet)

	r.HandleFunc("/Users", h.listUsers).Methods(http.MethodGet)
	r.HandleFunc("/Users", h.createUser).Methods(http.MethodPost)
	r.HandleFunc("/Users/{id}", h.getUser).Methods(http.MethodGet)
	r.HandleFunc("/Users/{id}", h.replaceUser).Methods(http.MethodPut)
	r.HandleFunc("/Users/{id}", h.patchUser).Methods(http.MethodPatch)
	r.HandleFunc("/Users/{id}", h.deleteUser).Methods(http.MethodDelete)

	r.HandleFunc("/Groups", h.listGroups).Methods(http.MethodGet)
	r.HandleFunc("/Groups", h.createGroup).Methods(http.MethodPost)
	r.HandleFunc("/Groups/{id}", h.getGroup).Methods(http.MethodGet)
	r.HandleFunc("/Groups/{id}", h.replaceGroup).Methods(http.MethodPut)
	r.HandleFunc("/Groups/{id}", h.patchGroup).Methods(http.MethodPatch)
	r.HandleFunc("/Groups/{id}", h.deleteGroup).Methods(http.MethodDelete)

	return nil
}

// authenticate checks the bearer token against the configured hash. Failed
// attempts share a rate limit, so the token cannot be guessed at speed.
func (h *handler) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.validToken(r.Header.Get("Authorization")) {
			next.ServeHTTP(w, r)
			return
		}

		if !h.authFailed.Allow() {
			writeError(w, &scimError{status: http.StatusTooManyRequests, detail: "too many failed authentication attempts"})
			return
		}
		log.WithContext(r.Context()).Warn("SCIM: request with a missing or invalid bearer token")
		log.WithContext(r.Context()).Debugf("SCIM: rejected token from %s", r.RemoteAddr)
		w.Header().Set("WWW-Authenticate", `Bearer realm="scim"`)
		writeError(w, &scimError{status: http.StatusUnauthorized, detail: "invalid bearer token"})
	})
}

func (h *handler) validToken(header string) bool {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	sum := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(sum[:], h.tokenHash[:]) == 1
}

func (h *handler) listUsers(w http.ResponseWriter, r *http.Request) {
	filter, err := parseFilter(r.URL.Query().Get("filter"))
	if err != nil {
		writeError(w, badRequest("invalidFilter", "%s", err.Error()))
		return
	}
	users, err := h.svc.ListUsers(r.Context(), filter)
	if err != nil {
		writeError(w, err)
		return
	}
	writeList(w, r, toAny(users))
}

func (h *handler) createUser(w http.ResponseWriter, r *http.Request) {
	var res userResource
	if !decode(w, r, &res) {
		return
	}
	user, err := h.svc.CreateUser(r.Context(), &res)
	respond(w, http.StatusCreated, user, err)
}

func (h *handler) getUser(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	user, err := h.svc.GetUser(r.Context(), id)
	respond(w, http.StatusOK, user, err)
}

func (h *handler) replaceUser(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var res userResource
	if !decode(w, r, &res) {
		return
	}
	user, err := h.svc.ReplaceUser(r.Context(), id, &res)
	respond(w, http.StatusOK, user, err)
}

func (h *handler) patchUser(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req patchRequest
	if !decode(w, r, &req) {
		return
	}
	logPatch(r, "user", id, &req)
	user, err := h.svc.PatchUser(r.Context(), id, &req)
	respond(w, http.StatusOK, user, err)
}

func (h *handler) deleteUser(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := h.svc.DeactivateUser(r.Context(), id); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) listGroups(w http.ResponseWriter, r *http.Request) {
	filter, err := parseFilter(r.URL.Query().Get("filter"))
	if err != nil {
		writeError(w, badRequest("invalidFilter", "%s", err.Error()))
		return
	}
	groups, err := h.svc.ListGroups(r.Context(), filter)
	if err != nil {
		writeError(w, err)
		return
	}
	if excludesMembers(r) {
		for _, g := range groups {
			g.Members = nil
		}
	}
	writeList(w, r, toAny(groups))
}

// excludesMembers honours excludedAttributes=members, which Okta sends when it
// only needs to find a group.
func excludesMembers(r *http.Request) bool {
	for _, attr := range strings.Split(r.URL.Query().Get("excludedAttributes"), ",") {
		if strings.EqualFold(strings.TrimSpace(attr), "members") {
			return true
		}
	}
	return false
}

func (h *handler) createGroup(w http.ResponseWriter, r *http.Request) {
	var res groupResource
	if !decode(w, r, &res) {
		return
	}
	group, err := h.svc.CreateGroup(r.Context(), &res)
	respond(w, http.StatusCreated, group, err)
}

func (h *handler) getGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	group, err := h.svc.GetGroup(r.Context(), id)
	respond(w, http.StatusOK, group, err)
}

func (h *handler) replaceGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var res groupResource
	if !decode(w, r, &res) {
		return
	}
	log.WithContext(r.Context()).Debugf("SCIM: PUT group %s: displayName set=%t members=%v", id, res.DisplayName != "", referenceValues(res.Members))
	group, err := h.svc.ReplaceGroup(r.Context(), id, &res)
	respond(w, http.StatusOK, group, err)
}

func (h *handler) patchGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req patchRequest
	if !decode(w, r, &req) {
		return
	}
	logPatch(r, "group", id, &req)
	if _, err := h.svc.PatchGroup(r.Context(), id, &req); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) deleteGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := h.svc.DeleteGroup(r.Context(), id); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// logPatch records the shape of a PATCH at debug level: op, path and the value's
// keys or member IDs, never attribute values such as emails.
func logPatch(r *http.Request, kind, id string, req *patchRequest) {
	if !log.IsLevelEnabled(log.DebugLevel) {
		return
	}
	ops := make([]string, 0, len(req.Operations))
	for _, op := range req.Operations {
		ops = append(ops, fmt.Sprintf("%s path=%q value=%s", op.Op, op.Path, describeValue(op.Value)))
	}
	log.WithContext(r.Context()).Debugf("SCIM: PATCH %s %s: %s", kind, id, strings.Join(ops, "; "))
}

func describeValue(v any) string {
	switch val := v.(type) {
	case nil:
		return "none"
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return "{" + strings.Join(keys, ",") + "}"
	case []any:
		ids := make([]string, 0, len(val))
		for _, item := range val {
			if m, ok := item.(map[string]any); ok {
				ids = append(ids, fmt.Sprint(m["value"]))
			}
		}
		return fmt.Sprintf("list%v", ids)
	default:
		return fmt.Sprintf("%T", v)
	}
}

func pathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := mux.Vars(r)["id"]
	if !validResourceID(id) {
		writeError(w, notFound("resource %q not found", id))
		return "", false
	}
	return id, true
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	body := http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := json.NewDecoder(body).Decode(dst); err != nil {
		writeError(w, badRequest("invalidSyntax", "invalid JSON body"))
		return false
	}
	return true
}

func respond(w http.ResponseWriter, code int, body any, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, code, body)
}

func toAny[T any](items []T) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}

// writeList pages the resources with SCIM's 1-based startIndex and count.
func writeList(w http.ResponseWriter, r *http.Request, all []any) {
	start := queryInt(r, "startIndex", 1)
	if start < 1 {
		start = 1
	}
	count := queryInt(r, "count", maxPageSize)
	if count < 0 {
		count = 0
	}
	if count > maxPageSize {
		count = maxPageSize
	}

	from := min(start-1, len(all))
	to := min(from+count, len(all))
	page := all[from:to]

	writeJSON(w, http.StatusOK, listResponse{
		Schemas:      []string{schemaListResponse},
		TotalResults: len(all),
		StartIndex:   start,
		ItemsPerPage: len(page),
		Resources:    page,
	})
}

func queryInt(r *http.Request, key string, def int) int {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Debugf("SCIM: failed to write response: %v", err)
	}
}

// writeError renders err as a SCIM error. Errors from the account manager keep
// their meaning; anything unexpected is logged and reported without detail.
func writeError(w http.ResponseWriter, err error) {
	se := toSCIMError(err)
	writeJSON(w, se.status, errorResponse{
		Schemas:  []string{schemaError},
		Status:   strconv.Itoa(se.status),
		ScimType: se.scimType,
		Detail:   se.detail,
	})
}

func toSCIMError(err error) *scimError {
	var se *scimError
	if errors.As(err, &se) {
		return se
	}

	if st, ok := status.FromError(err); ok && st != nil {
		switch st.Type() {
		case status.NotFound:
			return &scimError{status: http.StatusNotFound, detail: st.Message}
		case status.InvalidArgument, status.BadRequest:
			return &scimError{status: http.StatusBadRequest, scimType: "invalidValue", detail: st.Message}
		case status.PermissionDenied:
			return &scimError{status: http.StatusForbidden, detail: st.Message}
		case status.AlreadyExists, status.UserAlreadyExists:
			return &scimError{status: http.StatusConflict, scimType: "uniqueness", detail: st.Message}
		}
	}

	log.Errorf("SCIM: request failed: %v", err)
	return &scimError{status: http.StatusInternalServerError, detail: "internal error"}
}

func (h *handler) serviceProviderConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"schemas":        []string{"urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"},
		"patch":          map[string]any{"supported": true},
		"bulk":           map[string]any{"supported": false, "maxOperations": 0, "maxPayloadSize": 0},
		"filter":         map[string]any{"supported": true, "maxResults": maxPageSize},
		"changePassword": map[string]any{"supported": false},
		"sort":           map[string]any{"supported": false},
		"etag":           map[string]any{"supported": false},
		"authenticationSchemes": []map[string]any{{
			"type":        "oauthbearertoken",
			"name":        "Bearer token",
			"description": "Authorization: Bearer <SCIM token>",
			"primary":     true,
		}},
		"meta": map[string]any{"resourceType": "ServiceProviderConfig"},
	})
}

func (h *handler) resourceTypes(w http.ResponseWriter, r *http.Request) {
	writeList(w, r, []any{
		map[string]any{
			"schemas":  []string{"urn:ietf:params:scim:schemas:core:2.0:ResourceType"},
			"id":       "User",
			"name":     "User",
			"endpoint": "/Users",
			"schema":   schemaUser,
		},
		map[string]any{
			"schemas":  []string{"urn:ietf:params:scim:schemas:core:2.0:ResourceType"},
			"id":       "Group",
			"name":     "Group",
			"endpoint": "/Groups",
			"schema":   schemaGroup,
		},
	})
}

func (h *handler) schemas(w http.ResponseWriter, r *http.Request) {
	writeList(w, r, []any{
		map[string]any{"id": schemaUser, "name": "User"},
		map[string]any{"id": schemaGroup, "name": "Group"},
	})
}
