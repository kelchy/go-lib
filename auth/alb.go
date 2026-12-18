package auth

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// ALBConfig configures the RS256 JWTs validated by an AWS ALB listener.
type ALBConfig struct {
	Issuer        string
	KeyID         string
	PrivateKeyPEM []byte
	TTL           time.Duration
}

// ALBClaims contains the JWT identity, timing, scope, and API key ID claims.
type ALBClaims struct {
	Scope     string `json:"scope,omitempty"`
	APIKeyID  string `json:"key_id,omitempty"`
	SessionID string `json:"sid,omitempty"`
	jwt.RegisteredClaims
}

// ALB signs and validates tokens and exposes the corresponding JWKS document.
// Create one per key configuration and reuse it for requests.
type ALB struct {
	issuer string
	keyID  string
	ttl    time.Duration
	key    *rsa.PrivateKey
	keys   map[string]*rsa.PublicKey
}

var signJWT = func(token *jwt.Token, key *rsa.PrivateKey) (string, error) {
	return token.SignedString(key)
}

// NewALB validates the signing configuration and creates a reusable ALB token handler.
func NewALB(cfg ALBConfig) (*ALB, error) {
	if cfg.Issuer == "" || cfg.KeyID == "" {
		return nil, errors.New("issuer and key ID are required")
	}
	block, _ := pem.Decode(cfg.PrivateKeyPEM)
	if block == nil {
		return nil, errors.New("private key must be PEM encoded")
	}
	var key *rsa.PrivateKey
	if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		key, _ = parsed.(*rsa.PrivateKey)
	} else {
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("invalid RSA private key")
		}
	}
	if key == nil || key.N.BitLen() < 2048 {
		return nil, errors.New("private key must be RSA with at least 2048 bits")
	}
	if cfg.TTL == 0 {
		cfg.TTL = 24 * time.Hour
	}
	if cfg.TTL < time.Minute || cfg.TTL > 24*time.Hour {
		return nil, errors.New("token TTL must be between one minute and 24 hours")
	}
	return &ALB{
		issuer: cfg.Issuer, keyID: cfg.KeyID, ttl: cfg.TTL, key: key,
		keys: map[string]*rsa.PublicKey{cfg.KeyID: &key.PublicKey},
	}, nil
}

// Generate signs a token for subject with the supplied space-separated scopes.
func (a *ALB) Generate(subject string, scopes []string) (string, ALBClaims, error) {
	if subject == "" {
		return "", ALBClaims{}, errors.New("subject is required")
	}
	id, err := randomID()
	if err != nil {
		return "", ALBClaims{}, err
	}
	now := time.Now().UTC()
	claims := ALBClaims{Scope: strings.Join(scopes, " "), RegisteredClaims: jwt.RegisteredClaims{
		Issuer: a.issuer, Subject: subject, ID: id, IssuedAt: jwt.NewNumericDate(now),
		NotBefore: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(a.ttl)),
	}}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = a.keyID
	encoded, err := signJWT(token, a.key)
	return encoded, claims, err
}

// GenerateFor signs a session token for a single audience. Its expiry is
// limited by both the configured TTL and the absolute session deadline.
// After signature validation, callers must check the expected audience and
// enforce the session and scope requirements of the receiving application.
func (a *ALB) GenerateFor(subject string, scopes []string, audience, sessionID string, notAfter time.Time) (string, ALBClaims, error) {
	if strings.TrimSpace(subject) == "" || strings.TrimSpace(audience) == "" || strings.TrimSpace(sessionID) == "" {
		return "", ALBClaims{}, errors.New("subject, audience and session ID are required")
	}
	now := time.Now().UTC()
	expiry := now.Add(a.ttl)
	if notAfter.Before(expiry) {
		expiry = notAfter
	}
	expiresAt := jwt.NewNumericDate(expiry.UTC())
	if !expiresAt.After(now) {
		return "", ALBClaims{}, errors.New("session token expiry must be in the future")
	}
	id, err := randomID()
	if err != nil {
		return "", ALBClaims{}, err
	}
	claims := ALBClaims{Scope: strings.Join(scopes, " "), SessionID: sessionID, RegisteredClaims: jwt.RegisteredClaims{
		Issuer: a.issuer, Subject: subject, Audience: jwt.ClaimStrings{audience}, ID: id,
		IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now), ExpiresAt: expiresAt,
	}}
	// Encode aud as a string without changing jwt's process-wide array setting.
	wire := struct {
		ALBClaims
		Audience string `json:"aud"`
	}{claims, audience}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, wire)
	token.Header["kid"] = a.keyID
	encoded, err := signJWT(token, a.key)
	return encoded, claims, err
}

// GenerateWithKeyID signs like Generate and adds the key_id claim.
// keyID identifies the API key, not the signing key in the kid header.
func (a *ALB) GenerateWithKeyID(subject string, scopes []string, keyID string) (string, ALBClaims, error) {
	if subject == "" {
		return "", ALBClaims{}, errors.New("subject is required")
	}
	if keyID == "" {
		return "", ALBClaims{}, errors.New("API key ID is required")
	}
	id, err := randomID()
	if err != nil {
		return "", ALBClaims{}, err
	}

	now := time.Now().UTC()
	claims := ALBClaims{Scope: strings.Join(scopes, " "), APIKeyID: keyID, RegisteredClaims: jwt.RegisteredClaims{
		Issuer: a.issuer, Subject: subject, ID: id, IssuedAt: jwt.NewNumericDate(now),
		NotBefore: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(a.ttl)),
	}}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = a.keyID
	encoded, err := signJWT(token, a.key)
	return encoded, claims, err
}

// Validate verifies the signature, key ID, issuer, and registered time claims.
func (a *ALB) Validate(encoded string) (ALBClaims, error) {
	return validateALB(encoded, a.issuer, a.keys)
}

// JWKS returns the JSON Web Key Set containing this signer's public key.
func (a *ALB) JWKS() ([]byte, error) {
	pub := &a.key.PublicKey
	e := big.NewInt(int64(pub.E)).Bytes()
	return json.Marshal(map[string]any{"keys": []any{map[string]string{
		"kty": "RSA", "use": "sig", "alg": "RS256", "kid": a.keyID,
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(e),
	}}})
}
