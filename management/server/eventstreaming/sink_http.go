package eventstreaming

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"text/template"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	httpMaxRecords      = 1000
	httpMaxBody         = 4 << 20
	httpInterval        = 2 * time.Second
	maxRenderedRecord   = 1 << 20
	datadogMaxEntries   = 1000
	datadogMaxBody      = 4 << 20
	datadogMaxEntrySize = 1 << 20
	datadogDefaultURL   = "https://http-intake.logs.datadoghq.com/api/v2/logs"
	contentTypeNDJSON   = "application/x-ndjson"
)

// genericHTTPSink posts newline-delimited records: the record JSON, or the
// account's body template rendered once per record.
type genericHTTPSink struct {
	client   *http.Client
	url      string
	headers  map[string]string
	template *template.Template
}

func newGenericHTTPSink(cfg map[string]string, client *http.Client) (*genericHTTPSink, error) {
	headers, err := parseHeaders(cfg[keyHeaders])
	if err != nil {
		return nil, err
	}
	if _, ok := lookupHeader(headers, "Content-Type"); !ok {
		headers["Content-Type"] = contentTypeNDJSON
	}
	s := &genericHTTPSink{client: client, url: cfg[keyURL], headers: headers}
	if body := cfg[keyBodyTemplate]; body != "" {
		if s.template, err = parseTemplate(body); err != nil {
			return nil, fmt.Errorf("parse body template: %w", err)
		}
	}
	return s, nil
}

func (s *genericHTTPSink) limits() batchLimits {
	return batchLimits{maxRecords: httpMaxRecords, interval: httpInterval}
}

func (s *genericHTTPSink) send(ctx context.Context, _ LogType, recs []Record) error {
	lines := make([][]byte, 0, len(recs))
	for i := range recs {
		line, err := s.render(&recs[i])
		if err != nil {
			return err
		}
		lines = append(lines, line)
	}
	for _, chunk := range chunkBySize(lines, httpMaxRecords, httpMaxBody) {
		if err := post(ctx, s.client, s.url, s.headers, joinLines(chunk)); err != nil {
			return err
		}
	}
	return nil
}

func (s *genericHTTPSink) render(r *Record) ([]byte, error) {
	if s.template == nil {
		return r.Body, nil
	}
	var buf bytes.Buffer
	w := &limitedWriter{w: &buf, left: maxRenderedRecord}
	if err := s.template.Execute(w, newTemplateData(r)); err != nil {
		return nil, fmt.Errorf("render body template: %w", err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// templateData is what a body template sees. The default dashboard template
// places fields inside JSON strings, so the text fields arrive JSON-escaped
// and the output stays valid JSON. Event is the raw record object.
type templateData struct {
	ID          string
	Timestamp   time.Time
	Message     string
	InitiatorID string
	TargetID    string
	Meta        string
	AccountID   string
	LogType     string
	Event       string
}

func newTemplateData(r *Record) templateData {
	return templateData{
		ID:          jsonEscape(r.ID),
		Timestamp:   r.Timestamp,
		Message:     jsonEscape(r.Message),
		InitiatorID: jsonEscape(r.InitiatorID),
		TargetID:    jsonEscape(r.TargetID),
		Meta:        jsonEscape(string(r.Meta)),
		AccountID:   jsonEscape(r.AccountID),
		LogType:     string(r.LogType),
		Event:       string(r.Body),
	}
}

func jsonEscape(s string) string {
	b, err := json.Marshal(s)
	if err != nil || len(b) < 2 {
		return ""
	}
	return string(b[1 : len(b)-1])
}

func joinLines(lines [][]byte) []byte {
	return append(bytes.Join(lines, []byte{'\n'}), '\n')
}

var errRenderTooLarge = errors.New("rendered record exceeds 1 MiB")

type limitedWriter struct {
	w    *bytes.Buffer
	left int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > l.left {
		return 0, errRenderTooLarge
	}
	l.left -= len(p)
	return l.w.Write(p)
}

// datadogSink posts to the Datadog logs intake. Each entry is the record object
// with Datadog's reserved attributes added.
type datadogSink struct {
	client *http.Client
	url    string
	apiKey string
}

func newDatadogSink(cfg map[string]string, client *http.Client) *datadogSink {
	url := cfg[keyAPIURL]
	if url == "" {
		url = datadogDefaultURL
	}
	return &datadogSink{client: client, url: url, apiKey: cfg[keyAPIKey]}
}

func (s *datadogSink) limits() batchLimits {
	return batchLimits{maxRecords: datadogMaxEntries, interval: httpInterval}
}

func (s *datadogSink) send(ctx context.Context, lt LogType, recs []Record) error {
	prefix := []byte(fmt.Sprintf(`{"ddsource":"netbird","service":"netbird","ddtags":"log_type:%s",`, lt))
	entries := make([][]byte, 0, len(recs))
	for i := range recs {
		body := recs[i].Body
		if len(body) < 2 || body[0] != '{' {
			continue
		}
		entry := append(append([]byte{}, prefix...), body[1:]...)
		if len(entry) > datadogMaxEntrySize {
			log.Warnf("event streaming: dropping %s record %s larger than Datadog's entry limit", lt, recs[i].ID)
			continue
		}
		entries = append(entries, entry)
	}
	headers := map[string]string{
		"Content-Type":     "application/json",
		"Content-Encoding": "gzip",
		"DD-API-KEY":       s.apiKey,
	}
	for _, chunk := range chunkBySize(entries, datadogMaxEntries, datadogMaxBody) {
		body, err := gzipBytes(jsonArray(chunk))
		if err != nil {
			return err
		}
		if err := post(ctx, s.client, s.url, headers, body); err != nil {
			return err
		}
	}
	return nil
}

func jsonArray(items [][]byte) []byte {
	var b strings.Builder
	b.WriteByte('[')
	for i, it := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(it)
	}
	b.WriteByte(']')
	return []byte(b.String())
}
