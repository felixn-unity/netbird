package trafficevents

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	nbcontext "github.com/netbirdio/netbird/management/server/context"
	"github.com/netbirdio/netbird/management/server/permissions/modules"
	"github.com/netbirdio/netbird/management/server/permissions/operations"
	"github.com/netbirdio/netbird/management/server/types"
	"github.com/netbirdio/netbird/shared/auth"
)

// seedRows stores events the way the receiver would, received at the given times.
func seedRows(t *testing.T, s *eventStore, received ...time.Time) []*eventRow {
	t.Helper()
	snap := newEnricher(testAccountData(), "netbird.selfhosted")
	acc, err := snap.account(context.Background(), testAccount)
	require.NoError(t, err)

	rows := make([]*eventRow, len(received))
	for i, at := range received {
		rows[i] = acc.toRow(testAccount, acc.peers[laptopID], laptopToResource(uuid.New()), at)
	}
	require.NoError(t, s.insert(context.Background(), rows))
	return rows
}

type allowAll struct{ allowed bool }

func (a allowAll) ValidateUserPermissions(ctx context.Context, _, _ string, _ modules.Module, _ operations.Operation) (bool, context.Context, error) {
	return a.allowed, ctx, nil
}

func getTraffic(t *testing.T, s *eventStore, allowed bool, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/events/network-traffic"+query, nil)
	req = nbcontext.SetUserAuthInRequest(req, auth.UserAuth{AccountId: testAccount, UserId: "user-felix"})
	rec := httptest.NewRecorder()
	(&apiHandler{store: s, permissions: allowAll{allowed}}).list(rec, req)
	return rec
}

func TestAPIListsEventsInDashboardShape(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	now := time.Now().UTC()
	seedRows(t, s, now, now, now)

	rec := getTraffic(t, s, true, "?page=1&page_size=2&search=ORDERS")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp struct {
		Data                                     []map[string]any `json:"data"`
		Page, PageSize, TotalRecords, TotalPages int
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Len(t, resp.Data, 2, "page_size should limit the page")

	var raw map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	assert.EqualValues(t, 3, raw["total_records"])
	assert.EqualValues(t, 2, raw["total_pages"])

	ev := resp.Data[0]
	for _, field := range []string{"id", "receive_timestamp", "flow_id", "reporter_id", "source", "destination", "user", "policy", "events", "window_start", "window_end"} {
		assert.Contains(t, ev, field, "the dashboard reads %s", field)
	}
	src := ev["source"].(map[string]any)
	assert.Equal(t, "100.72.0.10:52313", src["address"], "address should be ip:port")
	assert.Equal(t, "PEER", src["type"])
	events := ev["events"].([]any)
	assert.Len(t, events, 2, "one start and one end")
}

func TestAPIFilters(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	now := time.Now().UTC()
	seedRows(t, s, now)

	cases := map[string]int{
		"?reporter_id=" + laptopID:                               1,
		"?reporter_id=" + routerID:                               0,
		"?destination_id=" + resourceID:                          1,
		"?connection_type=P2P":                                   0,
		"?connection_type=ROUTED":                                1,
		"?type=TYPE_DROP":                                        0,
		"?type=TYPE_START":                                       1,
		"?protocol=17":                                           0,
		"?search=nothing-like-this":                              0,
		"?search=felix%40example.com":                            1,
		"?start_date=" + now.Add(time.Hour).Format(time.RFC3339): 0,
	}
	for query, want := range cases {
		rec := getTraffic(t, s, true, query)
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", query, rec.Body.String())
		var resp struct {
			Data []json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Len(t, resp.Data, want, "filter %s", query)
	}
}

func TestAPIRejectsBadInputAndMissingPermission(t *testing.T) {
	s := openTestStore(t, t.TempDir())

	assert.Equal(t, http.StatusForbidden, getTraffic(t, s, false, "").Code, "users without events read are refused")
	for _, q := range []string{"?page_size=50001", "?page=0", "?type=TYPE_BOGUS", "?start_date=yesterday"} {
		assert.Equal(t, http.StatusUnprocessableEntity, getTraffic(t, s, true, q).Code, "query %s should be refused", q)
	}
}

func TestExporterWritesNDJSONAndAdvancesCursor(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	seeded := seedRows(t, s, time.Now().UTC(), time.Now().UTC())

	sink, err := newFileSink(filepath.Join(dir, "export"), 1)
	require.NoError(t, err)
	n, cursor, err := exportOnce(context.Background(), s, sink, 0)
	require.NoError(t, err)
	require.NoError(t, sink.close())

	assert.Equal(t, 2, n)
	stored, err := s.cursor(context.Background(), fileSinkName)
	require.NoError(t, err)
	assert.Equal(t, cursor, stored, "the cursor should be persisted")

	files, err := filepath.Glob(filepath.Join(dir, "export", "traffic-*.ndjson"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	f, err := os.Open(files[0])
	require.NoError(t, err)
	defer f.Close()

	var lines []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var line map[string]any
		require.NoError(t, json.Unmarshal(sc.Bytes(), &line))
		lines = append(lines, line)
	}
	require.Len(t, lines, 2)
	assert.Equal(t, "traffic", lines[0]["log_type"])
	assert.Equal(t, testAccount, lines[0]["account_id"])
	assert.Equal(t, seeded[0].EventID, lines[0]["id"])
	assert.Contains(t, lines[0], "@timestamp")

	n, _, err = exportOnce(context.Background(), s, sink, cursor)
	require.NoError(t, err)
	assert.Zero(t, n, "nothing new to export")
}

func TestRetentionDeletesExpiredRowsEvenWhenUnshipped(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	now := time.Now().UTC()
	// Received 3 days ago (past retention) and now.
	seeded := seedRows(t, s, now.Add(-72*time.Hour), now)

	sink, err := newFileSink(filepath.Join(dir, "export"), 1)
	require.NoError(t, err)
	svc := &Service{
		cfg:   &Config{Retention: 24 * time.Hour, LocalMaxEvents: 1000, ExportRetention: 168 * time.Hour},
		store: s,
		sink:  sink,
	}

	// Nothing was exported, but the local store is a bounded buffer: the old
	// row goes anyway.
	svc.applyRetention(context.Background())
	assert.ElementsMatch(t, []string{seeded[1].EventID}, eventIDs(t, s), "rows past retention are dropped, shipped or not")
}

func TestRetentionCapsLocalRows(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	now := time.Now().UTC()
	seeded := seedRows(t, s, now, now, now, now, now)

	svc := &Service{cfg: &Config{Retention: 24 * time.Hour, LocalMaxEvents: 2}, store: s}
	svc.applyRetention(context.Background())
	assert.ElementsMatch(t, []string{seeded[3].EventID, seeded[4].EventID}, eventIDs(t, s), "only the newest rows within the cap stay")
}

func TestRetentionCountsRowsAStreamHasNotShipped(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	now := time.Now().UTC()
	seeded := seedRows(t, s, now, now, now, now)

	capSeq, err := s.capSeq(context.Background(), 1)
	require.NoError(t, err)
	cutoff := now.Add(-time.Hour)
	// A stream that shipped the first row loses the next two to the cap.
	n, err := s.countExpiredAfter(context.Background(), cutoff, capSeq, seeded[0].Seq, testAccount)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n, "rows past the cap that the stream has not shipped")
	n, err = s.countExpiredAfter(context.Background(), cutoff, capSeq, seeded[0].Seq, "other-account")
	require.NoError(t, err)
	assert.Zero(t, n, "another account's cursor is unaffected")
}

func TestStreamSourceReadsAccountRowsInOrder(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	now := time.Now().UTC()
	seeded := seedRows(t, s, now, now, now)
	src := &streamSource{store: s}

	recs, err := src.After(context.Background(), testAccount, seeded[0].Seq, 10)
	require.NoError(t, err)
	require.Len(t, recs, 2)
	assert.Equal(t, seeded[1].Seq, recs[0].Position)
	assert.Equal(t, seeded[1].EventID, recs[0].ID)
	assert.Equal(t, "TCP felix-laptop 100.72.0.10:52313 -> orders-db 10.10.0.5:5432 (start, end)", recs[0].Message)

	var line map[string]any
	require.NoError(t, json.Unmarshal(recs[0].Body, &line))
	assert.Equal(t, "traffic", line["log_type"], "the body carries the log type")
	assert.Equal(t, testAccount, line["account_id"])

	other, err := src.After(context.Background(), "other-account", 0, 10)
	require.NoError(t, err)
	assert.Empty(t, other, "rows of other accounts are not returned")
}

func eventIDs(t *testing.T, s *eventStore) []string {
	t.Helper()
	var ids []string
	for _, r := range storedRows(t, s) {
		ids = append(ids, r.EventID)
	}
	return ids
}

func TestFlowConfigFollowsSettingsAndGroups(t *testing.T) {
	cfg := &Config{URL: "https://netbird.example.com", Secret: []byte(testSecret), Interval: time.Minute}
	b := &FlowConfigBuilder{cfg: cfg, tokens: newTokenSigner(cfg.Secret)}

	off := b.FlowConfig(laptopID, []string{"grp-laptops"}, &types.ExtraSettings{})
	assert.False(t, off.Enabled)
	assert.Empty(t, off.TokenPayload, "a disabled peer gets no token")
	assert.NotNil(t, off.Interval, "the client rejects a config without interval")

	all := b.FlowConfig(laptopID, []string{"grp-laptops"}, &types.ExtraSettings{FlowEnabled: true, FlowPacketCounterEnabled: true})
	assert.True(t, all.Enabled, "no groups selected means all peers")
	assert.True(t, all.Counters)
	assert.Equal(t, cfg.URL, all.Url)

	claims, err := b.tokens.verify(all.TokenSignature + "." + all.TokenPayload)
	require.NoError(t, err)
	assert.Equal(t, laptopID, claims.PeerID)

	scoped := &types.ExtraSettings{FlowEnabled: true, FlowGroups: []string{"grp-routers"}}
	assert.False(t, b.FlowConfig(laptopID, []string{"grp-laptops"}, scoped).Enabled, "laptop is outside the groups")
	assert.True(t, b.FlowConfig(routerID, []string{"grp-routers"}, scoped).Enabled, "router is inside the groups")

	again := b.FlowConfig(laptopID, []string{"grp-laptops"}, &types.ExtraSettings{FlowEnabled: true})
	assert.Equal(t, all.TokenPayload, again.TokenPayload, "the token must be stable so peers do not reconnect on every sync")
}

func TestSettingsManagerPersistsAndReportsChanges(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	changed, err := h.settings.UpdateExtraSettings(ctx, testAccount, "", &types.ExtraSettings{FlowEnabled: true})
	require.NoError(t, err)
	assert.False(t, changed, "same values are not a change")

	changed, err = h.settings.UpdateExtraSettings(ctx, testAccount, "", &types.ExtraSettings{
		FlowEnabled: true, FlowGroups: []string{"b", "a"}, FlowPacketCounterEnabled: true,
	})
	require.NoError(t, err)
	assert.True(t, changed, "a change must push config to peers")

	fresh, err := NewSettingsManager(h.settings.db, h.settings.cfg)
	require.NoError(t, err)
	got, err := fresh.GetExtraSettings(ctx, testAccount)
	require.NoError(t, err)
	assert.True(t, got.FlowEnabled)
	assert.True(t, got.FlowPacketCounterEnabled)
	assert.Equal(t, []string{"a", "b"}, got.FlowGroups, "settings should survive a restart")

	other, err := fresh.GetExtraSettings(ctx, "acc-other")
	require.NoError(t, err)
	assert.False(t, other.FlowEnabled, "accounts default to off")
}

func TestConfigFromEnv(t *testing.T) {
	t.Setenv(EnvURL, "")
	t.Setenv(EnvSecret, "")
	cfg, err := ConfigFromEnv()
	require.NoError(t, err)
	assert.Nil(t, cfg, "unset means off")

	t.Setenv(EnvURL, "https://netbird.example.com")
	_, err = ConfigFromEnv()
	assert.Error(t, err, "URL without secret is a mistake")

	t.Setenv(EnvSecret, "short")
	_, err = ConfigFromEnv()
	assert.Error(t, err, "short secrets are refused")

	t.Setenv(EnvSecret, testSecret)
	t.Setenv(EnvLocalMaxEvents, "0")
	_, err = ConfigFromEnv()
	assert.Error(t, err, "a zero local cap is refused")

	t.Setenv(EnvLocalMaxEvents, "")
	cfg, err = ConfigFromEnv()
	require.NoError(t, err)
	assert.Equal(t, time.Minute, cfg.Interval)
	assert.Equal(t, 24*time.Hour, cfg.Retention)
	assert.Equal(t, defaultLocalMaxEvents, cfg.LocalMaxEvents)
	assert.Equal(t, fmt.Sprint(defaultExportFileMaxMB), fmt.Sprint(cfg.ExportFileMaxMB))
}

func TestSettingsManagerNotifiesOnChangeOnly(t *testing.T) {
	h := newHarness(t)
	changed := make(chan string, 4)
	h.settings.OnChange(func(accountID string) { changed <- accountID })

	_, err := h.settings.UpdateExtraSettings(context.Background(), testAccount, "", &types.ExtraSettings{FlowEnabled: true})
	require.NoError(t, err)
	select {
	case <-changed:
		t.Fatal("an unchanged save must not push config to peers")
	case <-time.After(100 * time.Millisecond):
	}

	_, err = h.settings.UpdateExtraSettings(context.Background(), testAccount, "", &types.ExtraSettings{FlowEnabled: false})
	require.NoError(t, err)
	select {
	case id := <-changed:
		assert.Equal(t, testAccount, id)
	case <-time.After(2 * time.Second):
		t.Fatal("a change must notify")
	}
}
