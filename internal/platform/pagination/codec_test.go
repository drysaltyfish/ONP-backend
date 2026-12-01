package pagination_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

// codecSecret is the fixed HMAC key of the codec tests.
var codecSecret = []byte("0123456789abcdef0123456789abcdef")

// wirePayload is a cursor body as the query slice builds it.
const wirePayload = `{"v":"v1","t":"01HX0000000000000000000001","s":42,"o":["created_at:asc","id:asc"],"k":["2025-05-01T09:00:00Z",null],"i":"01HX0000000000000000000002"}`

// wireToken is the token the pre-codec query encoder produced for wirePayload
// with codecSecret. It is a known-good literal: if the codec ever changes the
// wire format, every cursor a client is already holding stops working.
const wireToken = "v1.eyJ2IjoidjEiLCJ0IjoiMDFIWDAwMDAwMDAwMDAwMDAwMDAwMDAwMDEiLCJzIjo0MiwibyI6WyJjcmVhdGVkX2F0OmFzYyIsImlkOmFzYyJdLCJrIjpbIjIwMjUtMDUtMDFUMDk6MDA6MDBaIixudWxsXSwiaSI6IjAxSFgwMDAwMDAwMDAwMDAwMDAwMDAwMDAyIn0.ifLdBAWFxoz-b_f6hMOGAFgSAyH4azRZPiiKnL6qAAo"

// TestCodecMatchesTheExistingWireFormat pins the token layout to the format
// the query slice already issued: v1.<base64url(payload)>.<base64url(hmac)>.
func TestCodecMatchesTheExistingWireFormat(t *testing.T) {
	codec := pagination.NewCodec(codecSecret)
	token, err := codec.Encode(json.RawMessage(wirePayload))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if token != wireToken {
		t.Fatalf("token = %q, want %q", token, wireToken)
	}
	body, err := codec.Decode(wireToken)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if string(body) != wirePayload {
		t.Fatalf("payload = %q, want %q", body, wirePayload)
	}
}

// TestCodecRejectsTampering flips one byte of the signed body: the signature
// no longer covers it, so the token must fail as a client mistake.
func TestCodecRejectsTampering(t *testing.T) {
	codec := pagination.NewCodec(codecSecret)
	parts := strings.Split(wireToken, ".")
	flipped := []byte(parts[1])
	flipped[len(flipped)-1] ^= 0x01
	forged := parts[0] + "." + string(flipped) + "." + parts[2]
	assertInvalidCursor(t, codec, forged)

	// A body signed with another key is rejected as well.
	other := pagination.NewCodec([]byte("ffffffffffffffffffffffffffffffff"))
	foreign, err := other.Encode(json.RawMessage(wirePayload))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	assertInvalidCursor(t, codec, foreign)
}

// TestCodecRejectsMalformedTokens keeps an unusable token a 422, never a 500.
func TestCodecRejectsMalformedTokens(t *testing.T) {
	codec := pagination.NewCodec(codecSecret)
	for _, token := range []string{"", "v1", "v1.payload", "v2.a.b", "not-base64.at.all"} {
		assertInvalidCursor(t, codec, token)
	}
}

// TestCodecDecodeReturnsTheSignedBody keeps the codec payload opaque: it hands
// back the bytes it was given and never interprets them.
func TestCodecDecodeReturnsTheSignedBody(t *testing.T) {
	codec := pagination.NewCodec(codecSecret)
	token, err := codec.Encode(json.RawMessage(`{"k":"v"}`))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	body, err := codec.Decode(token)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if string(body) != `{"k":"v"}` {
		t.Fatalf("payload = %q", body)
	}
}

// TestCodecEncodeAcceptsAnyPayload pins the single marshal point: callers hand
// their payload value over and the codec owns the JSON encoding, so an
// unencodable payload is one internal error and every resource shares it.
func TestCodecEncodeAcceptsAnyPayload(t *testing.T) {
	codec := pagination.NewCodec(codecSecret)
	token, err := codec.Encode(map[string]any{"i": "01HX0000000000000000000002"})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	body, err := codec.Decode(token)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	if payload["i"] != "01HX0000000000000000000002" {
		t.Fatalf("payload = %v", payload)
	}

	_, err = codec.Encode(make(chan int))
	typed, ok := errs.As(err)
	if !ok || typed.Code != "internal.error" || typed.Status != http.StatusInternalServerError {
		t.Fatalf("unencodable payload error = %v, want 500 internal.error", err)
	}
}

func assertInvalidCursor(t *testing.T, codec pagination.Codec, token string) {
	t.Helper()
	body, err := codec.Decode(token)
	if err == nil {
		t.Fatalf("cursor %q must be rejected, decoded to %q", token, body)
	}
	typed, ok := errs.As(err)
	if !ok || typed.Code != "validation.invalid" || typed.Status != 422 {
		t.Fatalf("cursor %q error = %v, want 422 validation.invalid", token, err)
	}
}
