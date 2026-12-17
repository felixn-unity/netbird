// Package trafficevents receives the flow events NetBird agents report, stores
// them in a local spool database, serves them on /api/events/network-traffic,
// and exports them as NDJSON for a log shipper.
package trafficevents

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	// EnvURL is the receiver URL peers dial. The feature is off while it is unset.
	EnvURL = "NB_TRAFFIC_EVENTS_URL"
	// EnvSecret is the HMAC key for flow tokens. The feature is off while it is unset.
	EnvSecret = "NB_TRAFFIC_EVENTS_SECRET" //nolint:gosec // an environment variable name, not a credential
	// EnvInterval is the client aggregation window.
	EnvInterval = "NB_TRAFFIC_EVENTS_INTERVAL"
	// EnvDNSCollection makes peers also report DNS traffic to the NetBird resolver.
	EnvDNSCollection = "NB_TRAFFIC_EVENTS_DNS_COLLECTION"
	// EnvExitNodeCollection makes peers also report traffic through exit nodes.
	EnvExitNodeCollection = "NB_TRAFFIC_EVENTS_EXIT_NODE_COLLECTION"
	// EnvStoreEngine selects the spool database engine. Unset follows the main store.
	EnvStoreEngine = "NB_TRAFFIC_EVENTS_STORE_ENGINE"
	// EnvSqliteFile is the SQLite spool file, relative to the data directory unless absolute.
	EnvSqliteFile = "NB_TRAFFIC_EVENTS_SQLITE_FILE"
	// EnvPostgresDSN is the Postgres spool DSN. Unset reuses the main store DSN.
	EnvPostgresDSN = "NB_TRAFFIC_EVENTS_POSTGRES_DSN"
	// EnvRetention is how long rows are kept locally, shipped or not.
	EnvRetention = "NB_TRAFFIC_EVENTS_RETENTION"
	// EnvLocalMaxEvents caps the rows kept locally, shipped or not.
	EnvLocalMaxEvents = "NB_TRAFFIC_EVENTS_LOCAL_MAX_EVENTS"
	// envMaxRetention is no longer read; it is only reported when still set.
	envMaxRetention = "NB_TRAFFIC_EVENTS_MAX_RETENTION"
	// EnvExportDir is the NDJSON export directory. Export is off while it is unset.
	EnvExportDir = "NB_TRAFFIC_EVENTS_EXPORT_DIR"
	// EnvExportFileMaxMB is the size at which an export file is rotated.
	EnvExportFileMaxMB = "NB_TRAFFIC_EVENTS_EXPORT_FILE_MAX_MB"
	// EnvExportRetention is how long rotated export files are kept.
	EnvExportRetention = "NB_TRAFFIC_EVENTS_EXPORT_RETENTION"

	defaultSqliteFile      = "traffic_events.db"
	defaultInterval        = time.Minute
	defaultRetention       = 24 * time.Hour
	defaultLocalMaxEvents  = 500000
	defaultExportRetention = 7 * 24 * time.Hour
	defaultExportFileMaxMB = 100
	minSecretLength        = 32
	minInterval            = 10 * time.Second
)

// Config is the server-side traffic events configuration.
type Config struct {
	URL                string
	Secret             []byte
	Interval           time.Duration
	DNSCollection      bool
	ExitNodeCollection bool

	StoreEngine string
	SqliteFile  string
	PostgresDSN string

	Retention      time.Duration
	LocalMaxEvents int

	ExportDir       string
	ExportFileMaxMB int
	ExportRetention time.Duration
}

// ConfigFromEnv reads the configuration. It returns nil when the feature is not
// configured, and an error when a value is present but malformed, so a typo
// stops the server instead of silently disabling the feature.
func ConfigFromEnv() (*Config, error) {
	rawURL, secret := os.Getenv(EnvURL), os.Getenv(EnvSecret)
	if rawURL == "" && secret == "" {
		return nil, nil //nolint:nilnil
	}
	if rawURL == "" || secret == "" {
		return nil, fmt.Errorf("%s and %s must be set together", EnvURL, EnvSecret)
	}
	if len(secret) < minSecretLength {
		return nil, fmt.Errorf("%s must be at least %d characters", EnvSecret, minSecretLength)
	}
	if err := validateURL(rawURL); err != nil {
		return nil, err
	}

	cfg := &Config{
		URL:         rawURL,
		Secret:      []byte(secret),
		StoreEngine: os.Getenv(EnvStoreEngine),
		SqliteFile:  envOr(EnvSqliteFile, defaultSqliteFile),
		PostgresDSN: os.Getenv(EnvPostgresDSN),
		ExportDir:   os.Getenv(EnvExportDir),
	}

	var err error
	if cfg.Interval, err = envDuration(EnvInterval, defaultInterval); err != nil {
		return nil, err
	}
	if cfg.Interval < minInterval {
		return nil, fmt.Errorf("%s must be at least %s", EnvInterval, minInterval)
	}
	if cfg.DNSCollection, err = envBool(EnvDNSCollection); err != nil {
		return nil, err
	}
	if cfg.ExitNodeCollection, err = envBool(EnvExitNodeCollection); err != nil {
		return nil, err
	}
	if err := cfg.readRetention(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) readRetention() error {
	var err error
	if c.Retention, err = envDuration(EnvRetention, defaultRetention); err != nil {
		return err
	}
	if c.Retention <= 0 {
		return fmt.Errorf("%s must be positive", EnvRetention)
	}
	if c.LocalMaxEvents, err = envInt(EnvLocalMaxEvents, defaultLocalMaxEvents); err != nil {
		return err
	}
	if c.LocalMaxEvents <= 0 {
		return fmt.Errorf("%s must be positive", EnvLocalMaxEvents)
	}
	if os.Getenv(envMaxRetention) != "" {
		log.Warnf("%s is no longer used; the local store keeps %s and %s", envMaxRetention, EnvRetention, EnvLocalMaxEvents)
	}
	if c.ExportRetention, err = envDuration(EnvExportRetention, defaultExportRetention); err != nil {
		return err
	}
	if c.ExportFileMaxMB, err = envInt(EnvExportFileMaxMB, defaultExportFileMaxMB); err != nil {
		return err
	}
	if c.ExportFileMaxMB <= 0 {
		return fmt.Errorf("%s must be positive", EnvExportFileMaxMB)
	}
	return nil
}

func validateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse %s: %w", EnvURL, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s must be an http or https URL with a host", EnvURL)
	}
	return nil
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func envDuration(name string, fallback time.Duration) (time.Duration, error) {
	v := os.Getenv(name)
	if v == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration such as 48h", name)
	}
	return d, nil
}

func envBool(name string) (bool, error) {
	v := os.Getenv(name)
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("parse %s: %w", name, err)
	}
	return b, nil
}

func envInt(name string, fallback int) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", name, err)
	}
	return n, nil
}
