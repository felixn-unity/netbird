package eventstreaming

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netbirdio/netbird/management/server/activity"
	activitystore "github.com/netbirdio/netbird/management/server/activity/store"
	"github.com/netbirdio/netbird/management/server/store"
	"github.com/netbirdio/netbird/management/server/types"
	"github.com/netbirdio/netbird/util/crypt"
)

func muxRouter(m *Manager) *mux.Router {
	r := mux.NewRouter()
	m.RegisterRoutes(r)
	return r
}

func gunzip(t *testing.T, data []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	out, err := io.ReadAll(zr)
	require.NoError(t, err)
	return out
}

func TestDatadogSinkSendsGzippedEntriesWithReservedAttributes(t *testing.T) {
	var got struct {
		apiKey, encoding string
		body             []byte
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.apiKey, got.encoding = r.Header.Get("DD-API-KEY"), r.Header.Get("Content-Encoding")
		got.body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)

	s := newDatadogSink(map[string]string{keyAPIKey: "dd-key"}, http.DefaultClient)
	s.url = srv.URL
	require.NoError(t, s.send(context.Background(), LogTypeTraffic, []Record{testRecord(LogTypeTraffic, 1), testRecord(LogTypeTraffic, 2)}))

	assert.Equal(t, "dd-key", got.apiKey)
	assert.Equal(t, "gzip", got.encoding)
	var entries []map[string]any
	require.NoError(t, json.Unmarshal(gunzip(t, got.body), &entries))
	require.Len(t, entries, 2)
	assert.Equal(t, "netbird", entries[0]["ddsource"])
	assert.Equal(t, "log_type:traffic", entries[0]["ddtags"])
	assert.Equal(t, float64(1), entries[0]["n"], "the record's own fields are kept")
}

func TestDatadogSinkReportsRejection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad key", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	s := newDatadogSink(map[string]string{keyAPIKey: "dd-key"}, http.DefaultClient)
	s.url = srv.URL
	err := s.send(context.Background(), LogTypeAudit, []Record{testRecord(LogTypeAudit, 1)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "403")
}

func TestS3SinkWritesOneGzippedObjectPerBatch(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPut, r.Method)
		assert.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256"), "requests are signed")
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		objects[r.URL.Path] = body
		mu.Unlock()
		w.Header().Set("ETag", `"x"`)
	}))
	t.Cleanup(srv.Close)

	cfg := map[string]string{keyAccessKey: "AKIA", keySecretKey: "secret", keyBucketName: "logs", keyRegion: "eu-west-1", keyPrefix: "nb/"}
	s := newS3Sink(7, cfg, http.DefaultClient, srv.URL)
	recs := []Record{testRecord(LogTypeTraffic, 4), testRecord(LogTypeTraffic, 9)}
	require.NoError(t, s.send(context.Background(), LogTypeTraffic, recs))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, objects, 1)
	for path, body := range objects {
		assert.Equal(t, "/logs/nb/netbird/traffic/2026/12/17/10/7-00000000000000000004-00000000000000000009.ndjson.gz", path,
			"the key is stable for a batch, so a resend overwrites it")
		lines := strings.Split(strings.TrimSpace(string(gunzip(t, body))), "\n")
		assert.Len(t, lines, 2)
	}
}

func TestFirehoseSinkRetriesOnlyFailedRecords(t *testing.T) {
	var mu sync.Mutex
	var calls [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, firehoseTarget, r.Header.Get("X-Amz-Target"))
		assert.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256"), "requests are signed")
		var req firehoseRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "netbird-logs", req.DeliveryStreamName)
		var data []string
		for _, rec := range req.Records {
			raw, err := base64.StdEncoding.DecodeString(rec.Data)
			require.NoError(t, err)
			data = append(data, string(raw))
		}
		mu.Lock()
		calls = append(calls, data)
		first := len(calls) == 1
		mu.Unlock()
		if first {
			// The second of three records fails on the first attempt.
			_, _ = w.Write([]byte(`{"FailedPutCount":1,"RequestResponses":[{"RecordId":"a"},{"ErrorCode":"ServiceUnavailableException"},{"RecordId":"c"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"FailedPutCount":0,"RequestResponses":[{"RecordId":"b"}]}`))
	}))
	t.Cleanup(srv.Close)

	cfg := map[string]string{keyAccessKey: "AKIA", keySecretKey: "secret", keyStreamName: "netbird-logs", keyRegion: "eu-west-1"}
	s := newFirehoseSink(cfg, http.DefaultClient, srv.URL)
	recs := []Record{testRecord(LogTypeAudit, 1), testRecord(LogTypeAudit, 2), testRecord(LogTypeAudit, 3)}
	require.NoError(t, s.send(context.Background(), LogTypeAudit, recs))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, calls, 2)
	assert.Len(t, calls[0], 3)
	require.Len(t, calls[1], 1, "only the failed record is resent")
	assert.Equal(t, string(recs[1].Body)+"\n", calls[1][0], "records are newline-terminated for downstream S3")
}

type fakeUsers []*types.User

func (f fakeUsers) GetAccountUsers(context.Context, store.LockingStrength, string) ([]*types.User, error) {
	return f, nil
}

func TestAuditSourceReadsEventsAfterCursorWithInitiator(t *testing.T) {
	key, err := crypt.GenerateKey()
	require.NoError(t, err)
	events, err := activitystore.NewSqlStore(context.Background(), t.TempDir(), key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = events.Close(context.Background()) })

	old := time.Now().UTC().Add(-48 * time.Hour)
	for i, ts := range []time.Time{old, time.Now().UTC(), time.Now().UTC()} {
		_, err := events.Save(context.Background(), &activity.Event{
			Timestamp: ts, Activity: activity.PeerAddedByUser, InitiatorID: "user-1",
			TargetID: "peer-" + string(rune('a'+i)), AccountID: testAccount, Meta: map[string]any{"name": "laptop"},
		})
		require.NoError(t, err)
	}
	_, err = events.Save(context.Background(), &activity.Event{Timestamp: time.Now().UTC(), Activity: activity.PeerAddedByUser, AccountID: "other"})
	require.NoError(t, err)

	src := NewAuditSource(events, fakeUsers{{Id: "user-1", Name: "Felix", Email: "felix@example.com"}}, 24*time.Hour)
	start, err := src.StartPosition(context.Background(), testAccount)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), start, "backfill starts after events older than the window")

	recs, err := src.After(context.Background(), testAccount, start, 10)
	require.NoError(t, err)
	require.Len(t, recs, 2, "only the account's events after the cursor")
	assert.Equal(t, uint64(2), recs[0].Position)

	var line map[string]any
	require.NoError(t, json.Unmarshal(recs[0].Body, &line))
	assert.Equal(t, "audit", line["log_type"])
	assert.Equal(t, "felix@example.com", line["initiator_email"], "the initiator is resolved")
	assert.Equal(t, activity.PeerAddedByUser.Message(), line["message"])
	assert.Equal(t, "laptop", line["meta"].(map[string]any)["name"])
}
