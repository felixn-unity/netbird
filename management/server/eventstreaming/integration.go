package eventstreaming

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	log "github.com/sirupsen/logrus"
)

// Platform is a log platform the dashboard can connect.
type Platform string

const (
	PlatformDatadog     Platform = "datadog"
	PlatformS3          Platform = "s3"
	PlatformFirehose    Platform = "firehose"
	PlatformGenericHTTP Platform = "generic_http"
)

// Config keys, as the dashboard sends them.
const (
	keyAPIKey       = "api_key"
	keyAPIURL       = "api_url"
	keyAccessKey    = "access_key"
	keySecretKey    = "secret_key"
	keyBucketName   = "bucket_name"
	keyPrefix       = "prefix"
	keyStreamName   = "stream_name"
	keyRegion       = "region"
	keyURL          = "url"
	keyHeaders      = "headers"
	keyBodyTemplate = "body_template"
)

const (
	// EnvAllowHTTP lets generic HTTP integrations use plain http, for labs.
	EnvAllowHTTP = "NB_EVENT_STREAMING_ALLOW_HTTP"

	maskMarker        = "****"
	maxTemplateLength = 16 << 10
	maxConfigValue    = 64 << 10
)

// datadogIntakeURLs are the logs intake endpoints of the Datadog sites the
// dashboard offers. Only these are accepted, so the API key cannot be sent
// anywhere else.
var datadogIntakeURLs = []string{
	"https://http-intake.logs.datadoghq.com/api/v2/logs",
	"https://http-intake.logs.us3.datadoghq.com/api/v2/logs",
	"https://http-intake.logs.us5.datadoghq.com/api/v2/logs",
	"https://http-intake.logs.datadoghq.eu/api/v2/logs",
	"https://http-intake.logs.ap1.datadoghq.com/api/v2/logs",
	"https://http-intake.logs.ddog-gov.com/api/v2/logs",
}

var (
	awsRegionPattern  = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)
	s3BucketPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	streamNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,64}$`)
	headerNamePattern = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
)

// platformSpec lists a platform's config keys and which of them are secret.
type platformSpec struct {
	required []string
	optional []string
	secret   []string
	validate func(cfg map[string]string) error
}

var platforms = map[Platform]platformSpec{
	PlatformDatadog: {
		required: []string{keyAPIKey},
		optional: []string{keyAPIURL},
		secret:   []string{keyAPIKey},
		validate: validateDatadog,
	},
	PlatformS3: {
		required: []string{keyAccessKey, keySecretKey, keyBucketName, keyRegion},
		optional: []string{keyPrefix},
		secret:   []string{keyAccessKey, keySecretKey},
		validate: validateS3,
	},
	PlatformFirehose: {
		required: []string{keyAccessKey, keySecretKey, keyStreamName, keyRegion},
		secret:   []string{keyAccessKey, keySecretKey},
		validate: validateFirehose,
	},
	PlatformGenericHTTP: {
		required: []string{keyURL},
		optional: []string{keyHeaders, keyBodyTemplate},
		validate: validateGenericHTTP,
	},
}

// integration is a stored event streaming integration. Config holds the
// encrypted JSON of the platform settings.
type integration struct {
	ID        int64    `gorm:"primaryKey;autoIncrement"`
	AccountID string   `gorm:"index;not null"`
	Platform  Platform `gorm:"not null"`
	Enabled   bool
	Config    string `gorm:"type:text"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (integration) TableName() string { return "event_streaming_integrations" }

// cursorRow is how far an integration has shipped one source.
type cursorRow struct {
	IntegrationID int64   `gorm:"primaryKey"`
	LogType       LogType `gorm:"primaryKey"`
	Position      uint64
	UpdatedAt     time.Time
}

func (cursorRow) TableName() string { return "event_streaming_cursors" }

// validationError is a config problem the caller can fix.
type validationError struct{ msg string }

func (e *validationError) Error() string { return e.msg }

func invalidf(format string, args ...any) error {
	return &validationError{msg: fmt.Sprintf(format, args...)}
}

// validateConfig checks a complete config for its platform.
func validateConfig(p Platform, cfg map[string]string) error {
	spec, ok := platforms[p]
	if !ok {
		return invalidf("unsupported platform %q", p)
	}
	for k, v := range cfg {
		if !slices.Contains(spec.required, k) && !slices.Contains(spec.optional, k) {
			return invalidf("unknown config key %q for %s", k, p)
		}
		if len(v) > maxConfigValue {
			return invalidf("config value %q is too long", k)
		}
		if strings.Contains(v, maskMarker) && k != keyHeaders && k != keyBodyTemplate {
			return invalidf("config value %q is masked; send the real value", k)
		}
	}
	for _, k := range spec.required {
		if strings.TrimSpace(cfg[k]) == "" {
			return invalidf("config value %q is required for %s", k, p)
		}
	}
	return spec.validate(cfg)
}

func validateDatadog(cfg map[string]string) error {
	if cfg[keyAPIURL] == "" {
		return nil
	}
	if !slices.Contains(datadogIntakeURLs, cfg[keyAPIURL]) {
		return invalidf("api_url must be a Datadog logs intake URL")
	}
	return nil
}

func validateS3(cfg map[string]string) error {
	if !awsRegionPattern.MatchString(cfg[keyRegion]) {
		return invalidf("region %q is not an AWS region", cfg[keyRegion])
	}
	if !s3BucketPattern.MatchString(cfg[keyBucketName]) {
		return invalidf("bucket_name %q is not a valid bucket name", cfg[keyBucketName])
	}
	return nil
}

func validateFirehose(cfg map[string]string) error {
	if !awsRegionPattern.MatchString(cfg[keyRegion]) {
		return invalidf("region %q is not an AWS region", cfg[keyRegion])
	}
	if !streamNamePattern.MatchString(cfg[keyStreamName]) {
		return invalidf("stream_name %q is not a valid stream name", cfg[keyStreamName])
	}
	return nil
}

func validateGenericHTTP(cfg map[string]string) error {
	u, err := url.Parse(cfg[keyURL])
	if err != nil || u.Host == "" {
		return invalidf("url must be an absolute URL")
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && allowHTTP():
	default:
		return invalidf("url must use https")
	}
	if u.User != nil {
		return invalidf("url must not carry credentials; use an Authorization header")
	}
	headers, err := parseHeaders(cfg[keyHeaders])
	if err != nil {
		return err
	}
	for name, value := range headers {
		if strings.Contains(value, maskMarker) {
			return invalidf("header %q is masked; send the real value", name)
		}
	}
	return validateTemplate(cfg[keyBodyTemplate])
}

func validateTemplate(body string) error {
	if body == "" {
		return nil
	}
	if len(body) > maxTemplateLength {
		return invalidf("body_template is longer than %d bytes", maxTemplateLength)
	}
	tmpl, err := parseTemplate(body)
	if err != nil {
		return invalidf("body_template: %v", err)
	}
	// Fields are checked only on execution, so render a sample record: a typo
	// would otherwise fail every batch after the integration was saved.
	sample := Record{Timestamp: time.Now().UTC(), Meta: []byte("{}"), Body: []byte("{}")}
	if err := tmpl.Execute(io.Discard, newTemplateData(&sample)); err != nil {
		return invalidf("body_template: %v", err)
	}
	return nil
}

func parseTemplate(body string) (*template.Template, error) {
	return template.New("body").Option("missingkey=error").Parse(body)
}

// parseHeaders reads the headers value, a JSON object of strings.
func parseHeaders(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]string{}, nil
	}
	var headers map[string]string
	if err := json.Unmarshal([]byte(raw), &headers); err != nil {
		return nil, invalidf("headers must be a JSON object of strings")
	}
	for name, value := range headers {
		if !headerNamePattern.MatchString(name) {
			return nil, invalidf("header name %q is invalid", name)
		}
		if strings.ContainsAny(value, "\r\n") {
			return nil, invalidf("header %q contains a line break", name)
		}
		switch http.CanonicalHeaderKey(name) {
		case "Host", "Content-Length", "Content-Encoding", "Transfer-Encoding", "Connection":
			return nil, invalidf("header %q cannot be set", name)
		}
	}
	return headers, nil
}

// maskConfig returns cfg with secrets replaced, as the API shows it.
func maskConfig(p Platform, cfg map[string]string) map[string]string {
	out := make(map[string]string, len(cfg))
	for k, v := range cfg {
		out[k] = v
	}
	for _, k := range platforms[p].secret {
		if out[k] != "" {
			out[k] = maskMarker
		}
	}
	if raw := out[keyHeaders]; raw != "" {
		out[keyHeaders] = maskHeaders(raw)
	}
	return out
}

// maskHeaders masks every header value, keeping an auth scheme so the
// dashboard still recognises Basic and Bearer authentication.
func maskHeaders(raw string) string {
	headers, err := parseHeaders(raw)
	if err != nil {
		return ""
	}
	for name, value := range headers {
		headers[name] = maskHeaderValue(value)
	}
	encoded, err := json.Marshal(headers)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func maskHeaderValue(value string) string {
	for _, scheme := range []string{"Basic ", "Bearer "} {
		if len(value) > len(scheme) && strings.EqualFold(value[:len(scheme)], scheme) {
			return value[:len(scheme)] + maskMarker
		}
	}
	return maskMarker
}

// mergeConfig applies an update to a stored config. Keys left out keep their
// value, and masked values, which the dashboard sends back unchanged, keep the
// stored secret.
func mergeConfig(stored, update map[string]string) (map[string]string, error) {
	merged := make(map[string]string, len(stored)+len(update))
	for k, v := range stored {
		merged[k] = v
	}
	for k, v := range update {
		switch {
		case k == keyHeaders:
			headers, err := mergeHeaders(stored[keyHeaders], v)
			if err != nil {
				return nil, err
			}
			merged[k] = headers
		case strings.Contains(v, maskMarker) && k != keyBodyTemplate:
			if _, ok := stored[k]; !ok {
				return nil, invalidf("config value %q is masked but nothing is stored", k)
			}
		default:
			merged[k] = v
		}
	}
	return merged, nil
}

func mergeHeaders(storedRaw, updateRaw string) (string, error) {
	update, err := parseHeaders(updateRaw)
	if err != nil {
		return "", err
	}
	stored, err := parseHeaders(storedRaw)
	if err != nil {
		stored = map[string]string{}
	}
	for name, value := range update {
		if !strings.Contains(value, maskMarker) {
			continue
		}
		prev, ok := lookupHeader(stored, name)
		if !ok {
			return "", invalidf("header %q is masked but nothing is stored", name)
		}
		update[name] = prev
	}
	if len(update) == 0 {
		return "", nil
	}
	encoded, err := json.Marshal(update)
	if err != nil {
		return "", fmt.Errorf("encode headers: %w", err)
	}
	return string(encoded), nil
}

func lookupHeader(headers map[string]string, name string) (string, bool) {
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return "", false
}

func allowHTTP() bool {
	val := os.Getenv(EnvAllowHTTP)
	if val == "" {
		return false
	}
	allowed, err := strconv.ParseBool(val)
	if err != nil {
		log.Warnf("failed to parse %s: %v", EnvAllowHTTP, err)
		return false
	}
	return allowed
}
