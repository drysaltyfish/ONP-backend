package identity

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/golang-jwt/jwt/v5"
)

// Token lifetimes fixed by the identity specification.
const (
	AccessTokenTTL  = 15 * time.Minute
	RefreshTokenTTL = 7 * 24 * time.Hour
	refreshTokenLen = 32
	issuer          = "onp"
)

// AccessClaims is the HS256 access token payload.
type AccessClaims struct {
	TenantID  *string  `json:"tid,omitempty"`
	Scopes    []string `json:"scp"`
	AuthEpoch int64    `json:"epoch"`
	jwt.RegisteredClaims
}

// Signer issues and validates access tokens.
type Signer struct {
	secret    []byte
	accessTTL time.Duration
	now       func() time.Time
}

// NewSigner validates the shared secret length.
func NewSigner(secret []byte) (*Signer, error) {
	if len(secret) < 32 {
		return nil, errors.New("jwt secret must be at least 32 bytes")
	}
	return &Signer{secret: append([]byte(nil), secret...), accessTTL: AccessTokenTTL,
		now: func() time.Time { return time.Now().UTC() }}, nil
}

// SetClock makes token expiry follow an injected clock.
func (s *Signer) SetClock(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// AccessTTL reports the access token lifetime.
func (s *Signer) AccessTTL() time.Duration { return s.accessTTL }

// Sign issues a token for the given user snapshot.
func (s *Signer) Sign(userID string, tenantID *string, scopes []string, epoch int64, now time.Time) (string, time.Time, error) {
	expires := now.Add(s.accessTTL)
	var tid *string
	if tenantID != nil && *tenantID != "" {
		v := *tenantID
		tid = &v
	}
	jti, err := newJTI()
	if err != nil {
		return "", time.Time{}, err
	}
	claims := AccessClaims{
		TenantID:  tid,
		Scopes:    nonNilStrings(scopes),
		AuthEpoch: epoch,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			Subject:   userID,
			ID:        jti,
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expires),
		},
	}
	raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.secret)
	if err != nil {
		return "", time.Time{}, err
	}
	return raw, expires, nil
}

// Parse validates signature, algorithms, issuer and expiry.
func (s *Signer) Parse(raw string) (*AccessClaims, error) {
	claims := &AccessClaims{}
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(issuer),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(s.now),
	)
	if _, err := parser.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) {
		return s.secret, nil
	}); err != nil {
		if errors.Is(err, jwt.ErrTokenExpired) {
			return nil, errTokenExpired()
		}
		return nil, errTokenInvalid()
	}
	if claims.Subject == "" {
		return nil, errTokenInvalid()
	}
	return claims, nil
}

// NewRefreshToken returns the opaque token and its database hash.
func NewRefreshToken() (string, string, error) {
	raw, err := idgen.RandomToken(refreshTokenLen)
	if err != nil {
		return "", "", err
	}
	return raw, HashRefresh(raw), nil
}

// HashRefresh is the SHA-256 digest stored instead of the token itself.
func HashRefresh(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func newJTI() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// hashUserAgent digests a User-Agent header for the attempt log.
func hashUserAgent(ua string) string {
	sum := sha256.Sum256([]byte(ua))
	return hex.EncodeToString(sum[:8])
}

func fmtSeconds(d time.Duration) int {
	sec := int(d.Round(time.Second).Seconds())
	if sec < 1 {
		sec = 1
	}
	return sec
}
