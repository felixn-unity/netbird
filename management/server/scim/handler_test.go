package scim

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netbirdio/netbird/idp/dex"
	"github.com/netbirdio/netbird/management/server/account"
	"github.com/netbirdio/netbird/management/server/http/testing/testing_tools/channel"
	"github.com/netbirdio/netbird/management/server/store"
	"github.com/netbirdio/netbird/management/server/types"
)

const (
	testToken     = "nbscim_test-token"
	testAccountID = "testAccountId"
	testConnector = "okta-testconnector"
	oktaUserA     = "00ujl29u0le5T6Aj10h7"
	oktaUserB     = "00ujl29u0le5T6Aj10h8"
)

type testEnv struct {
	t      *testing.T
	router *mux.Router
	am     account.Manager
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	_, am, _ := channel.BuildApiBlackBoxWithDBState(t, "../http/testing/testdata/users.sql", nil, false)

	cfg := Config{TokenHash: sha256.Sum256([]byte(testToken)), AccountID: testAccountID}
	svc := NewService(am, cfg)
	svc.listConnectors = func(context.Context, string) ([]*types.IdentityProvider, error) {
		return []*types.IdentityProvider{
			{ID: "local", Type: "local"},
			{ID: testConnector, Type: types.IdentityProviderTypeOkta},
		}, nil
	}

	router := mux.NewRouter()
	require.NoError(t, RegisterRoutes(router.PathPrefix("/api").Subrouter(), svc, cfg))
	return &testEnv{t: t, router: router, am: am}
}

func (e *testEnv) do(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.doWithToken(method, path, body, testToken)
}

func (e *testEnv) doWithToken(method, path string, body any, token string) *httptest.ResponseRecorder {
	e.t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		require.NoError(e.t, err)
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, "/api/scim/v2"+path, reader)
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func (e *testEnv) storedUser(oktaID string) *types.User {
	e.t.Helper()
	u, err := e.am.GetStore().GetUserByUserID(context.Background(), store.LockingStrengthNone, dex.EncodeDexUserID(oktaID, testConnector))
	require.NoError(e.t, err)
	return u
}

func decodeBody[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &v), rec.Body.String())
	return v
}

// oktaCreateUser is the body Okta sends to create a user, per its SCIM 2.0 guide.
func oktaCreateUser(oktaID, email string) map[string]any {
	return map[string]any{
		"schemas":     []string{schemaUser},
		"userName":    email,
		"externalId":  oktaID,
		"name":        map[string]any{"givenName": "Test", "familyName": "User"},
		"emails":      []map[string]any{{"primary": true, "value": email, "type": "work"}},
		"displayName": "Test User",
		"active":      true,
		"password":    "placeholder",
		"groups":      []any{},
	}
}

func (e *testEnv) createUser(oktaID, email string) {
	e.t.Helper()
	rec := e.do(http.MethodPost, "/Users", oktaCreateUser(oktaID, email))
	require.Equal(e.t, http.StatusCreated, rec.Code, rec.Body.String())
}

func TestAuthentication(t *testing.T) {
	e := newTestEnv(t)

	tests := []struct {
		name  string
		token string
		want  int
	}{
		{"no token", "", http.StatusUnauthorized},
		{"wrong token", "nbscim_wrong", http.StatusUnauthorized},
		{"valid token", testToken, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := e.doWithToken(http.MethodGet, "/ServiceProviderConfig", nil, tt.token)
			assert.Equal(t, tt.want, rec.Code, "status for %s", tt.name)
		})
	}

	// A PAT-style header or a non-Bearer scheme must not pass either.
	req := httptest.NewRequest(http.MethodGet, "/api/scim/v2/Users", nil)
	req.Header.Set("Authorization", "Token "+testToken)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code, "Token scheme must be rejected")
}

func TestUserLifecycle(t *testing.T) {
	e := newTestEnv(t)

	// Okta looks the user up before creating it.
	rec := e.do(http.MethodGet, `/Users?filter=userName%20eq%20%22test.user%40okta.local%22&startIndex=1&count=100`, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	list := decodeBody[listResponse](t, rec)
	assert.Equal(t, 0, list.TotalResults, "no user before create")

	rec = e.do(http.MethodPost, "/Users", oktaCreateUser(oktaUserA, "test.user@okta.local"))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	created := decodeBody[userResource](t, rec)
	assert.Equal(t, oktaUserA, created.ID, "SCIM id is the Okta user ID")
	assert.Equal(t, "test.user@okta.local", created.UserName)
	require.NotNil(t, created.Active)
	assert.True(t, *created.Active, "created user is active")

	stored := e.storedUser(oktaUserA)
	assert.Equal(t, testAccountID, stored.AccountID)
	assert.Equal(t, "test.user@okta.local", stored.Email)
	assert.Equal(t, "Test User", stored.Name)
	assert.Equal(t, types.UserRoleUser, stored.Role)
	assert.Equal(t, types.UserIssuedIntegration, stored.Issued)
	assert.False(t, stored.Blocked, "new user is not blocked")
	assert.False(t, stored.PendingApproval, "SCIM users need no approval")

	rec = e.do(http.MethodPost, "/Users", oktaCreateUser(oktaUserA, "test.user@okta.local"))
	assert.Equal(t, http.StatusConflict, rec.Code, "duplicate create")
	assert.Equal(t, "uniqueness", decodeBody[errorResponse](t, rec).ScimType)

	rec = e.do(http.MethodGet, `/Users?filter=userName%20eq%20%22TEST.user%40okta.local%22`, nil)
	list = decodeBody[listResponse](t, rec)
	assert.Equal(t, 1, list.TotalResults, "userName filter is case-insensitive")

	// Custom Okta apps deactivate with PUT.
	put := oktaCreateUser(oktaUserA, "test.user@okta.local")
	put["active"] = false
	put["displayName"] = "Renamed User"
	rec = e.do(http.MethodPut, "/Users/"+oktaUserA, put)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored = e.storedUser(oktaUserA)
	assert.True(t, stored.Blocked, "PUT active=false blocks")
	assert.Equal(t, "Renamed User", stored.Name)

	// Catalog-style apps reactivate with PATCH.
	rec = e.do(http.MethodPatch, "/Users/"+oktaUserA, map[string]any{
		"schemas":    []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
		"Operations": []map[string]any{{"op": "replace", "value": map[string]any{"active": true}}},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.False(t, e.storedUser(oktaUserA).Blocked, "PATCH active=true unblocks")

	rec = e.do(http.MethodDelete, "/Users/"+oktaUserA, nil)
	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.True(t, e.storedUser(oktaUserA).Blocked, "DELETE blocks instead of deleting")

	rec = e.do(http.MethodGet, "/Users/00unknown000000000000", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestCreateUserRejectsMissingExternalID(t *testing.T) {
	e := newTestEnv(t)

	body := oktaCreateUser("", "no.id@okta.local")
	delete(body, "externalId")
	rec := e.do(http.MethodPost, "/Users", body)
	assert.Equal(t, http.StatusBadRequest, rec.Code, "a user ID is never invented")

	for _, id := range []string{"bad/id", "abc123", "00u"} {
		rec = e.do(http.MethodPost, "/Users", oktaCreateUser(id, "bad.id@okta.local"))
		assert.Equal(t, http.StatusBadRequest, rec.Code, "externalId %q is not an Okta user ID", id)
	}
}

func TestActivatingPendingUserApprovesIt(t *testing.T) {
	e := newTestEnv(t)

	// A user who logged in through Okta while approval was required.
	nbID := dex.EncodeDexUserID(oktaUserB, testConnector)
	pending := types.NewRegularUser(nbID, "pending@okta.local", "Pending User")
	pending.AccountID = testAccountID
	pending.Blocked = true
	pending.PendingApproval = true
	require.NoError(t, e.am.GetStore().SaveUser(context.Background(), pending))

	user := decodeBody[userResource](t, e.do(http.MethodGet, "/Users/"+oktaUserB, nil))
	require.NotNil(t, user.Active)
	assert.False(t, *user.Active, "pending user reports inactive")

	rec := e.do(http.MethodPut, "/Users/"+oktaUserB, oktaCreateUser(oktaUserB, "pending@okta.local"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	stored := e.storedUser(oktaUserB)
	assert.False(t, stored.PendingApproval, "assignment in Okta approves the user")
	assert.False(t, stored.Blocked, "approved user is unblocked")
	assert.Equal(t, types.UserIssuedIntegration, stored.Issued)
}

func TestListUsersHidesUsersOfOtherConnectors(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(oktaUserA, "a@okta.local")

	rec := e.do(http.MethodGet, "/Users", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	list := decodeBody[listResponse](t, rec)
	// users.sql holds local/api users and service users; only the Okta user shows.
	assert.Equal(t, 1, list.TotalResults, "only users of the SCIM connector are listed")

	// The SCIM service user was created to act as initiator.
	users, err := e.am.GetStore().GetAccountUsers(context.Background(), store.LockingStrengthNone, testAccountID)
	require.NoError(t, err)
	found := slices.ContainsFunc(users, func(u *types.User) bool {
		return u.IsServiceUser && u.ServiceUserName == serviceUserName && u.Role == types.UserRoleAdmin
	})
	assert.True(t, found, "admin service user for SCIM exists")
}

func TestExistingLoginUserIsAdopted(t *testing.T) {
	e := newTestEnv(t)

	// A user who logged in through Okta before SCIM was enabled.
	nbID := dex.EncodeDexUserID(oktaUserB, testConnector)
	existing := types.NewRegularUser(nbID, "early@okta.local", "Early Bird")
	existing.AccountID = testAccountID
	require.NoError(t, e.am.GetStore().SaveUser(context.Background(), existing))

	rec := e.do(http.MethodGet, `/Users?filter=userName%20eq%20%22early%40okta.local%22`, nil)
	list := decodeBody[listResponse](t, rec)
	require.Equal(t, 1, list.TotalResults, "Okta can link the existing user")

	put := oktaCreateUser(oktaUserB, "early@okta.local")
	rec = e.do(http.MethodPut, "/Users/"+oktaUserB, put)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, types.UserIssuedIntegration, e.storedUser(oktaUserB).Issued, "SCIM takes over the user")
}

func TestGroupPushAndMembership(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(oktaUserA, "a@okta.local")
	e.createUser(oktaUserB, "b@okta.local")

	rec := e.do(http.MethodPost, "/Groups", map[string]any{
		"schemas":     []string{schemaGroup},
		"displayName": "Engineering",
		"members":     []map[string]any{{"value": oktaUserA, "display": "a@okta.local"}},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	group := decodeBody[groupResource](t, rec)
	require.NotEmpty(t, group.ID)
	assert.Equal(t, []reference{{Value: oktaUserA, Display: "a@okta.local"}}, group.Members)

	stored, err := e.am.GetStore().GetGroupByID(context.Background(), store.LockingStrengthNone, testAccountID, group.ID)
	require.NoError(t, err)
	assert.Equal(t, types.GroupIssuedIntegration, stored.Issued)
	assert.Equal(t, "Engineering", stored.Name)
	assert.Contains(t, e.storedUser(oktaUserA).AutoGroups, group.ID, "member holds the group")
	assert.NotContains(t, e.storedUser(oktaUserB).AutoGroups, group.ID, "non-member does not")

	// Catalog-style membership PATCH: add B, remove A.
	rec = e.do(http.MethodPatch, "/Groups/"+group.ID, map[string]any{
		"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
		"Operations": []map[string]any{
			{"op": "add", "path": "members", "value": []map[string]any{{"value": oktaUserB}}},
			{"op": "remove", "path": `members[value eq "` + oktaUserA + `"]`},
		},
	})
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.NotContains(t, e.storedUser(oktaUserA).AutoGroups, group.ID, "A removed")
	assert.Contains(t, e.storedUser(oktaUserB).AutoGroups, group.ID, "B added")

	// Custom-app style PUT: rename and full member list.
	rec = e.do(http.MethodPut, "/Groups/"+group.ID, map[string]any{
		"schemas":     []string{schemaGroup},
		"id":          group.ID,
		"displayName": "Platform",
		"members":     []map[string]any{{"value": oktaUserA}, {"value": oktaUserB}},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	updated := decodeBody[groupResource](t, rec)
	assert.Equal(t, "Platform", updated.DisplayName)
	assert.Len(t, updated.Members, 2, "both members after PUT")

	rec = e.do(http.MethodGet, `/Groups?filter=displayName%20eq%20%22Platform%22&excludedAttributes=members`, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, 1, decodeBody[listResponse](t, rec).TotalResults, "group found by displayName")

	user := decodeBody[userResource](t, e.do(http.MethodGet, "/Users/"+oktaUserA, nil))
	assert.Equal(t, []reference{{Value: group.ID, Display: "Platform"}}, user.Groups, "user lists its SCIM groups")

	rec = e.do(http.MethodDelete, "/Groups/"+group.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	_, err = e.am.GetStore().GetGroupByID(context.Background(), store.LockingStrengthNone, testAccountID, group.ID)
	assert.Error(t, err, "group is deleted")
	assert.NotContains(t, e.storedUser(oktaUserA).AutoGroups, group.ID, "membership cleaned up")
	assert.NotContains(t, e.storedUser(oktaUserB).AutoGroups, group.ID, "membership cleaned up")
}

func TestGroupRules(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(oktaUserA, "a@okta.local")

	rec := e.do(http.MethodPost, "/Groups", map[string]any{"displayName": "testGroupName", "members": []any{}})
	assert.Equal(t, http.StatusConflict, rec.Code, "name of an existing dashboard group is refused")

	rec = e.do(http.MethodPost, "/Groups", map[string]any{
		"displayName": "Ghosts",
		"members":     []map[string]any{{"value": "00unotprovisioned0000"}},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, "unknown members are refused")

	rec = e.do(http.MethodGet, "/Groups/testGroupId", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, "dashboard groups are invisible to SCIM")

	rec = e.do(http.MethodDelete, "/Groups/testGroupId", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, "dashboard groups cannot be deleted through SCIM")
}

func TestGroupDeleteRefusedWhilePolicyUsesIt(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(oktaUserA, "a@okta.local")

	rec := e.do(http.MethodPost, "/Groups", map[string]any{
		"displayName": "Ops",
		"members":     []map[string]any{{"value": oktaUserA}},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	group := decodeBody[groupResource](t, rec)

	_, err := e.am.SavePolicy(context.Background(), testAccountID, "testOwnerId", &types.Policy{
		Name:    "ops policy",
		Enabled: true,
		Rules: []*types.PolicyRule{{
			Name:          "ops",
			Enabled:       true,
			Action:        types.PolicyTrafficActionAccept,
			Protocol:      types.PolicyRuleProtocolALL,
			Bidirectional: true,
			Sources:       []string{group.ID},
			Destinations:  []string{group.ID},
		}},
	}, true)
	require.NoError(t, err)

	rec = e.do(http.MethodDelete, "/Groups/"+group.ID, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	_, err = e.am.GetStore().GetGroupByID(context.Background(), store.LockingStrengthNone, testAccountID, group.ID)
	assert.NoError(t, err, "group still exists")
	assert.Contains(t, e.storedUser(oktaUserA).AutoGroups, group.ID, "membership is untouched")
}

func TestPagination(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(oktaUserA, "a@okta.local")
	e.createUser(oktaUserB, "b@okta.local")

	rec := e.do(http.MethodGet, "/Users?startIndex=2&count=1", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	assert.Equal(t, float64(2), raw["totalResults"], "totalResults is a number")
	assert.Equal(t, float64(2), raw["startIndex"])
	assert.Equal(t, float64(1), raw["itemsPerPage"])

	list := decodeBody[listResponse](t, rec)
	require.Len(t, list.Resources, 1)
	assert.Equal(t, oktaUserB, list.Resources[0].(map[string]any)["id"], "second page holds the second user by ID")
}

func TestParseFilter(t *testing.T) {
	tests := []struct {
		raw     string
		want    *eqFilter
		wantErr bool
	}{
		{raw: "", want: nil},
		{raw: `userName eq "a@b.c"`, want: &eqFilter{Attribute: "userName", Value: "a@b.c"}},
		{raw: `displayName EQ "Say \"hi\""`, want: &eqFilter{Attribute: "displayName", Value: `Say "hi"`}},
		{raw: `userName co "a"`, wantErr: true},
		{raw: `userName eq "a" and active eq true`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := parseFilter(tt.raw)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got, "parsed filter")
		})
	}
}
