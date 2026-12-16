package trafficevents

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// tokenLifetime is how long a token stays valid after its bucket starts.
	tokenLifetime = 7 * 24 * time.Hour
	// tokenBucket rounds the expiry so the token, and with it the peer's flow
	// connection, changes once a day rather than on every network-map update.
	tokenBucket = 24 * time.Hour
)

var errInvalidToken = errors.New("invalid flow token")

// tokenClaims identify the peer a flow stream belongs to. The account is looked
// up from the peer when the stream opens, so a deleted peer cannot report.
type tokenClaims struct {
	PeerID  string `json:"p"`
	Expires int64  `json:"e"`
}

// tokenSigner issues and checks flow tokens.
type tokenSigner struct {
	secret []byte
	now    func() time.Time
}

func newTokenSigner(secret []byte) *tokenSigner {
	return &tokenSigner{secret: secret, now: time.Now}
}

// issue returns the payload and signature the client sends back as
// "Bearer <signature>.<payload>".
func (s *tokenSigner) issue(peerID string) (payload, signature string) {
	expires := s.now().UTC().Truncate(tokenBucket).Add(tokenLifetime)
	raw, _ := json.Marshal(tokenClaims{PeerID: peerID, Expires: expires.Unix()})
	payload = base64.RawURLEncoding.EncodeToString(raw)
	return payload, s.sign(payload)
}

func (s *tokenSigner) sign(payload string) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// verify checks a "<signature>.<payload>" token and returns its claims.
func (s *tokenSigner) verify(token string) (*tokenClaims, error) {
	signature, payload, ok := cutToken(token)
	if !ok {
		return nil, errInvalidToken
	}
	if !hmac.Equal([]byte(signature), []byte(s.sign(payload))) {
		return nil, errInvalidToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, errInvalidToken
	}
	var claims tokenClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, errInvalidToken
	}
	if claims.PeerID == "" {
		return nil, errInvalidToken
	}
	if s.now().Unix() >= claims.Expires {
		return nil, fmt.Errorf("%w: expired", errInvalidToken)
	}
	return &claims, nil
}

// cutToken splits at the first dot. Base64url never contains one.
func cutToken(token string) (signature, payload string, ok bool) {
	signature, payload, ok = strings.Cut(token, ".")
	return signature, payload, ok && signature != "" && payload != ""
}
