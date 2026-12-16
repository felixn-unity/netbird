// Package scim serves a SCIM 2.0 endpoint that lets Okta provision NetBird users
// and push groups. Users are those of one Okta connector of the embedded IdP.
package scim

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
)

const (
	// EnvTokenSHA256 holds the hex SHA-256 of the SCIM bearer token. SCIM is
	// disabled when it is unset.
	EnvTokenSHA256 = "NB_SCIM_TOKEN_SHA256" //nolint:gosec // an environment variable name, not a credential
	// EnvAccountID optionally pins the account SCIM provisions into. When unset,
	// the installation must have exactly one account.
	EnvAccountID = "NB_SCIM_ACCOUNT_ID"
	// EnvConnectorID optionally pins the Okta connector of the embedded IdP whose
	// users SCIM manages. When unset, the account must have exactly one.
	EnvConnectorID = "NB_SCIM_CONNECTOR_ID"
)

// Config holds the SCIM endpoint settings.
type Config struct {
	TokenHash   [sha256.Size]byte
	AccountID   string
	ConnectorID string
}

// ConfigFromEnv reads the SCIM settings from the environment. It returns nil and
// no error when SCIM is not enabled.
func ConfigFromEnv() (*Config, error) {
	raw := strings.TrimSpace(os.Getenv(EnvTokenSHA256))
	if raw == "" {
		return nil, nil //nolint:nilnil
	}

	hash, err := parseTokenHash(raw)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", EnvTokenSHA256, err)
	}

	return &Config{
		TokenHash:   hash,
		AccountID:   strings.TrimSpace(os.Getenv(EnvAccountID)),
		ConnectorID: strings.TrimSpace(os.Getenv(EnvConnectorID)),
	}, nil
}

func parseTokenHash(raw string) ([sha256.Size]byte, error) {
	var hash [sha256.Size]byte
	decoded, err := hex.DecodeString(raw)
	if err != nil {
		return hash, fmt.Errorf("not hex: %w", err)
	}
	if len(decoded) != sha256.Size {
		return hash, fmt.Errorf("want %d bytes, got %d", sha256.Size, len(decoded))
	}
	copy(hash[:], decoded)
	return hash, nil
}
