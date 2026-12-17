package eventstreaming

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	nbcontext "github.com/netbirdio/netbird/management/server/context"
	"github.com/netbirdio/netbird/management/server/permissions/modules"
	"github.com/netbirdio/netbird/management/server/permissions/operations"
	"github.com/netbirdio/netbird/shared/auth"
	"github.com/netbirdio/netbird/shared/management/http/api"
	"github.com/netbirdio/netbird/util/crypt"
)

const testAccount = "acc-1"

// fakeSource serves records from memory, like the traffic store would.
type fakeSource struct {
	mu    sync.Mutex
	lt    LogType
	start uint64
	recs  []Record
}

func (f *fakeSource) LogType() LogType { return f.lt }

func (f *fakeSource) StartPosition(context.Context, string) (uint64, error) { return f.start, nil }

func (f *fakeSource) After(_ context.Context, accountID string, after uint64, limit int) ([]Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Record
	for _, r := range f.recs {
		if r.AccountID == accountID && r.Position > after && len(out) < limit {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeSource) add(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < n; i++ {
		pos := uint64(len(f.recs) + 1)
		f.recs = append(f.recs, testRecord(f.lt, pos))
	}
}

func testRecord(lt LogType, pos uint64) Record {
	body := fmt.Sprintf(`{"log_type":%q,"account_id":%q,"n":%d}`, lt, testAccount, pos)
	return Record{
		Position:  pos,
		ID:        fmt.Sprintf("%s-%d", lt, pos),
		Timestamp: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC),
		LogType:   lt,
		AccountID: testAccount,
		Message:   `peer "a" connected`,
		Meta:      json.RawMessage(`{"k":"v"}`),
		Body:      json.RawMessage(body),
	}
}

type allowAll struct{ allowed bool }

func (a allowAll) ValidateUserPermissions(ctx context.Context, _, _ string, _ modules.Module, _ operations.Operation) (bool, context.Context, error) {
	return a.allowed, ctx, nil
}

func newTestManager(t *testing.T, allowed bool) (*Manager, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "store.db")), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	key, err := crypt.GenerateKey()
	require.NoError(t, err)
	m, err := NewManager(db, key, allowAll{allowed})
	require.NoError(t, err)
	m.opts.httpClient = http.DefaultClient
	t.Cleanup(m.Stop)
	return m, db
}

func call(t *testing.T, m *Manager, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	router := muxRouter(m)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = nbcontext.SetUserAuthInRequest(req, auth.UserAuth{AccountId: testAccount, UserId: "user-1"})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func decodeIntegration(t *testing.T, rec *httptest.ResponseRecorder) api.IntegrationResponse {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out api.IntegrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

func TestAPIMasksSecretsAndKeepsThemOnToggle(t *testing.T) {
	m, db := newTestManager(t, true)

	headers := `{"Authorization":"Basic dXNlcjpzM2NyZXQ=","X-Tenant":"blue"}`
	created := decodeIntegration(t, call(t, m, http.MethodPost, "/integrations/event-streaming",
		fmt.Sprintf(`{"platform":"generic_http","enabled":false,"config":{"url":"https://logs.example.com/in","headers":%q}}`, headers)))
	require.NotNil(t, created.Id)
	cfg := *created.Config
	assert.Equal(t, "https://logs.example.com/in", cfg["url"])
	assert.JSONEq(t, `{"Authorization":"Basic ****","X-Tenant":"****"}`, cfg["headers"], "header values are masked, the auth scheme kept")

	var stored integration
	require.NoError(t, db.First(&stored, *created.Id).Error)
	assert.NotContains(t, stored.Config, "dXNlcjpzM2NyZXQ=", "the config is encrypted at rest")

	// The dashboard toggle sends back the masked config it was given.
	toggle, err := json.Marshal(map[string]any{"enabled": true, "config": cfg})
	require.NoError(t, err)
	updated := decodeIntegration(t, call(t, m, http.MethodPut, fmt.Sprintf("/integrations/event-streaming/%d", *created.Id), string(toggle)))
	assert.True(t, *updated.Enabled)

	d, err := m.store.get(context.Background(), testAccount, *created.Id)
	require.NoError(t, err)
	assert.JSONEq(t, headers, d.config["headers"], "masked values keep the stored secrets")

	list := call(t, m, http.MethodGet, "/integrations/event-streaming", "")
	require.Equal(t, http.StatusOK, list.Code)
	assert.NotContains(t, list.Body.String(), "dXNlcjpzM2NyZXQ=", "secrets never leave the API")

	del := call(t, m, http.MethodDelete, fmt.Sprintf("/integrations/event-streaming/%d", *created.Id), "")
	assert.Equal(t, http.StatusOK, del.Code)
	assert.Equal(t, http.StatusNotFound, call(t, m, http.MethodGet, fmt.Sprintf("/integrations/event-streaming/%d", *created.Id), "").Code)
}

func TestAPIValidatesConfigs(t *testing.T) {
	m, _ := newTestManager(t, true)
	cases := map[string]string{
		"datadog elsewhere":   `{"platform":"datadog","enabled":true,"config":{"api_key":"k","api_url":"https://evil.example.com/api/v2/logs"}}`,
		"plain http":          `{"platform":"generic_http","enabled":true,"config":{"url":"http://logs.example.com"}}`,
		"broken template":     `{"platform":"generic_http","enabled":true,"config":{"url":"https://logs.example.com","body_template":"{{.Message"}}`,
		"unknown field":       `{"platform":"generic_http","enabled":true,"config":{"url":"https://logs.example.com","body_template":"{{.Severity}}"}}`,
		"bad region":          `{"platform":"s3","enabled":true,"config":{"access_key":"a","secret_key":"s","bucket_name":"logs","region":"evil.com/x"}}`,
		"missing stream":      `{"platform":"firehose","enabled":true,"config":{"access_key":"a","secret_key":"s","region":"eu-west-1"}}`,
		"unknown key":         `{"platform":"datadog","enabled":true,"config":{"api_key":"k","site":"x"}}`,
		"unknown platform":    `{"platform":"splunk","enabled":true,"config":{}}`,
		"masked secret":       `{"platform":"datadog","enabled":true,"config":{"api_key":"****"}}`,
		"header line break":   `{"platform":"generic_http","enabled":true,"config":{"url":"https://l.example.com","headers":"{\"X\":\"a\\r\\nB: c\"}"}}`,
		"host header":         `{"platform":"generic_http","enabled":true,"config":{"url":"https://l.example.com","headers":"{\"Host\":\"x\"}"}}`,
		"credentials in url":  `{"platform":"generic_http","enabled":true,"config":{"url":"https://u:p@l.example.com"}}`,
		"headers not strings": `{"platform":"generic_http","enabled":true,"config":{"url":"https://l.example.com","headers":"{\"X\":1}"}}`,
	}
	for name, body := range cases {
		rec := call(t, m, http.MethodPost, "/integrations/event-streaming", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", name, rec.Body.String())
	}

	t.Setenv(EnvAllowHTTP, "true")
	rec := call(t, m, http.MethodPost, "/integrations/event-streaming", cases["plain http"])
	assert.Equal(t, http.StatusOK, rec.Code, "plain http is allowed when opted in")
}

func TestAPIRefusesWithoutPermission(t *testing.T) {
	m, _ := newTestManager(t, false)
	assert.Equal(t, http.StatusForbidden, call(t, m, http.MethodGet, "/integrations/event-streaming", "").Code)
	assert.Equal(t, http.StatusForbidden, call(t, m, http.MethodPost, "/event-streaming",
		`{"platform":"datadog","enabled":true,"config":{"api_key":"k"}}`).Code)
}

func TestAPIRefusesToStoreWithoutEncryptionKey(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "store.db")), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	m, err := NewManager(db, "", allowAll{true})
	require.NoError(t, err)
	rec := call(t, m, http.MethodPost, "/integrations/event-streaming", `{"platform":"datadog","enabled":true,"config":{"api_key":"k"}}`)
	assert.Equal(t, http.StatusPreconditionFailed, rec.Code, "credentials are never stored in plaintext")
}

// catcher is a fake HTTP collector that fails the first failures requests.
type catcher struct {
	mu       sync.Mutex
	failures int
	bodies   []string
	headers  []http.Header
}

func (c *catcher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failures > 0 {
		c.failures--
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	c.bodies = append(c.bodies, string(body))
	c.headers = append(c.headers, r.Header.Clone())
}

func (c *catcher) lines() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, b := range c.bodies {
		out = append(out, strings.Split(strings.TrimSpace(b), "\n")...)
	}
	return out
}

func TestShipperDeliversEveryRecordOnceAfterAFailure(t *testing.T) {
	m, _ := newTestManager(t, true)
	traffic := &fakeSource{lt: LogTypeTraffic}
	audit := &fakeSource{lt: LogTypeAudit}
	traffic.add(3)
	audit.add(2)
	m.AddSource(traffic)
	m.AddSource(audit)

	c := &catcher{failures: 1}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	t.Setenv(EnvAllowHTTP, "true")

	_, err := m.Start(context.Background())
	require.NoError(t, err)
	d, err := m.create(context.Background(), testAccount, PlatformGenericHTTP,
		map[string]string{keyURL: srv.URL, keyHeaders: `{"Authorization":"Bearer t0ken"}`}, true)
	require.NoError(t, err)

	// The first POST fails; the shipper backs off and resends the same batch.
	require.Eventually(t, func() bool { return len(c.lines()) == 5 }, 10*time.Second, 50*time.Millisecond, "all records arrive")
	traffic.add(2)
	require.Eventually(t, func() bool { return len(c.lines()) == 7 }, 10*time.Second, 50*time.Millisecond, "new records follow")

	seen := map[string]int{}
	for _, l := range c.lines() {
		seen[l]++
	}
	for l, n := range seen {
		assert.Equal(t, 1, n, "record %s delivered once", l)
	}
	c.mu.Lock()
	assert.Equal(t, "Bearer t0ken", c.headers[0].Get("Authorization"), "configured headers are sent")
	assert.Equal(t, contentTypeNDJSON, c.headers[0].Get("Content-Type"))
	c.mu.Unlock()

	pos, ok, err := m.store.cursor(context.Background(), d.ID, LogTypeTraffic)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, uint64(5), pos, "the cursor follows what was accepted")

	cursors, err := m.Cursors(context.Background(), LogTypeTraffic)
	require.NoError(t, err)
	assert.Equal(t, []Cursor{{IntegrationID: d.ID, AccountID: testAccount, Position: 5}}, cursors)
}

func TestShipperStopsWhenDisabled(t *testing.T) {
	m, _ := newTestManager(t, true)
	src := &fakeSource{lt: LogTypeTraffic}
	m.AddSource(src)
	c := &catcher{}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	t.Setenv(EnvAllowHTTP, "true")
	_, err := m.Start(context.Background())
	require.NoError(t, err)

	d, err := m.create(context.Background(), testAccount, PlatformGenericHTTP, map[string]string{keyURL: srv.URL}, true)
	require.NoError(t, err)
	_, err = m.update(context.Background(), testAccount, d.ID, map[string]string{}, false)
	require.NoError(t, err)

	src.add(3)
	time.Sleep(3 * httpInterval)
	assert.Empty(t, c.lines(), "a disabled integration ships nothing")
}

func TestDefaultDashboardTemplateRendersValidJSON(t *testing.T) {
	tmpl := `{
  "id": "{{.ID}}",
  "timestamp": "{{.Timestamp.Format "2006-01-02T15:04:05.999Z07:00"}}",
  "message": "{{.Message}}",
  "initiator_id": "{{.InitiatorID}}",
  "target_id": "{{.TargetID}}",
  "meta": "{{.Meta}}"
}`
	s, err := newGenericHTTPSink(map[string]string{keyURL: "https://x", keyBodyTemplate: tmpl}, http.DefaultClient)
	require.NoError(t, err)
	r := testRecord(LogTypeAudit, 1)
	out, err := s.render(&r)
	require.NoError(t, err)

	var parsed map[string]string
	require.NoError(t, json.Unmarshal(out, &parsed), "rendered body must be JSON: %s", out)
	assert.Equal(t, `peer "a" connected`, parsed["message"], "quotes in the message survive")
	assert.Equal(t, `{"k":"v"}`, parsed["meta"])
	assert.Equal(t, "2026-12-17T10:00:00Z", parsed["timestamp"])
}

func TestRefuseInternalAddress(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "169.254.169.254:80", "[fe80::1]:443", "0.0.0.0:80", "[::ffff:127.0.0.1]:443"} {
		assert.Error(t, refuseInternalAddress("tcp", addr, nil), addr)
	}
	for _, addr := range []string{"10.0.0.5:443", "172.22.0.9:8080", "52.1.2.3:443"} {
		assert.NoError(t, refuseInternalAddress("tcp", addr, nil), addr)
	}
}

func TestMergeConfigRejectsMaskedValueWithoutStoredSecret(t *testing.T) {
	_, err := mergeConfig(map[string]string{}, map[string]string{keyHeaders: `{"Authorization":"Bearer ****"}`})
	assert.Error(t, err)
	merged, err := mergeConfig(map[string]string{keyAPIKey: "real"}, map[string]string{keyAPIKey: "****"})
	require.NoError(t, err)
	assert.Equal(t, "real", merged[keyAPIKey])
}

func TestChunkBySize(t *testing.T) {
	items := [][]byte{bytes.Repeat([]byte("a"), 4), bytes.Repeat([]byte("b"), 4), bytes.Repeat([]byte("c"), 10), []byte("d")}
	chunks := chunkBySize(items, 10, 8)
	require.Len(t, chunks, 3)
	assert.Len(t, chunks[0], 2, "two small items share a chunk")
	assert.Len(t, chunks[1], 1, "an oversized item gets its own chunk")
	assert.Len(t, chunks[2], 1)
}
