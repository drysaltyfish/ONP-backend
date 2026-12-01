package errs_test

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

func TestWriteAppliesErrorHeader(t *testing.T) {
	cases := []struct {
		name   string
		header http.Header
		want   map[string][]string
	}{
		{
			name:   "no header",
			header: nil,
		},
		{
			name:   "retry-after is written before the status code",
			header: http.Header{"Retry-After": {"30"}},
			want:   map[string][]string{"Retry-After": {"30"}},
		},
		{
			name:   "repeated header values are preserved",
			header: http.Header{"WWW-Authenticate": {"Bearer", "DPoP"}},
			want:   map[string][]string{"WWW-Authenticate": {"Bearer", "DPoP"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := errs.New("auth.account_locked", http.StatusTooManyRequests, "account locked")
			e.Header = tc.header
			rec := httptest.NewRecorder()
			errs.Write(rec, httptest.NewRequest(http.MethodGet, "/", nil), e)

			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d", rec.Code)
			}
			for key, want := range tc.want {
				if got := rec.Header().Values(key); !slices.Equal(got, want) {
					t.Fatalf("header %s = %v, want %v", key, got, want)
				}
			}
			if len(tc.want) == 0 && len(rec.Header()) != 1 {
				t.Fatalf("headers = %v, want only Content-Type", rec.Header())
			}
		})
	}
}
