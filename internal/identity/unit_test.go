package identity

import (
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/golang-jwt/jwt/v5"
)

func errorCode(t *testing.T, err error) string {
	t.Helper()
	e, ok := errs.As(err)
	if !ok {
		t.Fatalf("error %v is not a typed API error", err)
	}
	return e.Code
}

func TestNewSignerRejectsShortSecret(t *testing.T) {
	if _, err := NewSigner([]byte(strings.Repeat("s", 31))); err == nil {
		t.Fatal("31-byte secret must be rejected")
	}
	if _, err := NewSigner([]byte(strings.Repeat("s", 32))); err != nil {
		t.Fatalf("32-byte secret rejected: %v", err)
	}
}

func TestSignerRoundTripAndValidation(t *testing.T) {
	now := time.Date(2025, 5, 1, 12, 0, 0, 0, time.UTC)
	clk := &clock.Fixed{T: now}
	signer, err := NewSigner([]byte(strings.Repeat("s", 40)))
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	signer.SetClock(func() time.Time { return clk.Now() })

	tenant := "01HTENANT000000000000000001"
	raw, expires, err := signer.Sign("01HUSER00000000000000000001", &tenant, []string{ScopeMember}, 3, now)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if !expires.Equal(now.Add(AccessTokenTTL)) {
		t.Fatalf("expires = %v, want %v", expires, now.Add(AccessTokenTTL))
	}
	claims, err := signer.Parse(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if claims.Subject != "01HUSER00000000000000000001" || claims.AuthEpoch != 3 || claims.ID == "" {
		t.Fatalf("claims = %+v", claims)
	}
	if claims.TenantID == nil || *claims.TenantID != tenant {
		t.Fatalf("claims tenant = %v", claims.TenantID)
	}
	if len(claims.Scopes) != 1 || claims.Scopes[0] != ScopeMember {
		t.Fatalf("claims scopes = %v", claims.Scopes)
	}

	// A platform administrator token carries no tenant.
	system, _, err := signer.Sign("01HUSER00000000000000000002", nil, []string{ScopePlatformAdmin}, 0, now)
	if err != nil {
		t.Fatalf("sign platform: %v", err)
	}
	systemClaims, err := signer.Parse(system)
	if err != nil {
		t.Fatalf("parse platform: %v", err)
	}
	if systemClaims.TenantID != nil {
		t.Fatalf("platform tenant = %v, want nil", systemClaims.TenantID)
	}

	// Tampering and unsigned tokens are rejected.
	tampered := raw[:len(raw)-4] + "AAAA"
	if _, err := signer.Parse(tampered); err == nil || errorCode(t, err) != "auth.token_invalid" {
		t.Fatalf("tampered token error = %v", err)
	}
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, AccessClaims{
		RegisteredClaims: jwt.RegisteredClaims{Issuer: issuer, Subject: "u",
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour))},
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatalf("build unsigned token: %v", err)
	}
	if _, err := signer.Parse(unsigned); err == nil || errorCode(t, err) != "auth.token_invalid" {
		t.Fatalf("alg=none token error = %v", err)
	}

	clk.Set(now.Add(AccessTokenTTL + time.Second))
	if _, err := signer.Parse(raw); err == nil || errorCode(t, err) != "auth.token_expired" {
		t.Fatalf("expired token error = %v", err)
	}
}

func TestPasswordHasherRoundTrip(t *testing.T) {
	hasher := FastPasswordHasher()
	encoded, err := hasher.Hash("correct horse battery")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if !strings.HasPrefix(encoded, "$argon2id$") {
		t.Fatalf("hash = %q", encoded)
	}
	if !hasher.Verify(encoded, "correct horse battery") {
		t.Fatal("valid password did not verify")
	}
	if hasher.Verify(encoded, "wrong horse battery") {
		t.Fatal("wrong password verified")
	}
	if hasher.Verify("not-a-hash", "x") {
		t.Fatal("malformed hash verified")
	}
	if hasher.Verify("$argon2id$v=19$m=1,t=1,p=1$bad$bad", "x") {
		t.Fatal("malformed base64 verified")
	}
	hasher.DummyVerify("anything")
}

func TestPasswordPolicy(t *testing.T) {
	if err := ValidatePassword(strings.Repeat("p", 12)); err != nil {
		t.Fatalf("12 characters rejected: %v", err)
	}
	err := ValidatePassword(strings.Repeat("p", 11))
	if err == nil {
		t.Fatal("11 characters accepted")
	}
	e, ok := errs.As(err)
	if !ok || e.Code != "validation.invalid" || e.Status != 422 {
		t.Fatalf("error = %v", err)
	}
	fields, _ := e.Details["fields"].([]map[string]any)
	if len(fields) != 1 || fields[0]["field"] != "password" {
		t.Fatalf("details = %v", e.Details)
	}
}

func TestGrantableScopes(t *testing.T) {
	if err := validateGrantableScopes([]string{ScopeTenantAdmin, ScopeMember}); err != nil {
		t.Fatalf("tenant scopes rejected: %v", err)
	}
	err := validateGrantableScopes([]string{ScopePlatformAdmin})
	if err == nil || errorCode(t, err) != "scope.insufficient" {
		t.Fatalf("platform scope error = %v", err)
	}
	err = validateGrantableScopes([]string{"owner"})
	if err == nil || errorCode(t, err) != "validation.invalid" {
		t.Fatalf("unknown scope error = %v", err)
	}
}

func TestSetHelpers(t *testing.T) {
	got := dedupe([]string{"a", "b", "a", " ", "c"})
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("dedupe = %v", got)
	}
	if !sameStrings([]string{"a", "b"}, []string{"b", "a"}) {
		t.Fatal("order-insensitive comparison failed")
	}
	if sameStrings([]string{"a"}, []string{"a", "b"}) {
		t.Fatal("different sets compared equal")
	}
	if sameStrings([]string{"a", "a"}, []string{"a", "b"}) {
		t.Fatal("duplicate-sensitive comparison failed")
	}
}

func TestIdentityValidation(t *testing.T) {
	if err := ValidateUsername("alice"); err != nil {
		t.Fatalf("valid username rejected: %v", err)
	}
	for _, bad := range []string{"", "  ", "a b", strings.Repeat("x", 65)} {
		if err := ValidateUsername(bad); err == nil {
			t.Fatalf("username %q accepted", bad)
		}
	}
	if err := ValidateEmail("alice@example.com"); err != nil {
		t.Fatalf("valid email rejected: %v", err)
	}
	for _, bad := range []string{"", "not-an-email", "a@"} {
		if err := ValidateEmail(bad); err == nil {
			t.Fatalf("email %q accepted", bad)
		}
	}
	if err := ValidateTenantName(strings.Repeat("n", 101)); err == nil {
		t.Fatal("over-long tenant name accepted")
	}
	if err := ValidateGroupName(""); err == nil {
		t.Fatal("empty group name accepted")
	}
	if !validStatus(UserActive, UserActive, UserDisabled) || validStatus("bogus", UserActive) {
		t.Fatal("status validation is wrong")
	}
	if NormalizeEmail(" Alice@Example.COM ") != "alice@example.com" {
		t.Fatalf("email normalization = %q", NormalizeEmail(" Alice@Example.COM "))
	}
}
