package pagination_test

import (
	"net/http/httptest"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

type provider int

func (p provider) PageLimit(string) int { return int(p) }

func TestParseMutualExclusion(t *testing.T) {
	r := httptest.NewRequest("GET", "/?offset=1&cursor=x", nil)
	if _, err := pagination.Parse(r, nil, ""); err == nil {
		t.Fatal("expected error")
	}
}

func TestParseEffectiveLimit(t *testing.T) {
	r := httptest.NewRequest("GET", "/?limit=600", nil)
	if _, err := pagination.Parse(r, provider(500), ""); err == nil {
		t.Fatal("expected page limit error")
	}
	r = httptest.NewRequest("GET", "/?limit=600", nil)
	if _, err := pagination.Parse(r, nil, ""); err != nil {
		t.Fatalf("protocol max should allow 600: %v", err)
	}
}
