package search

import (
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestNewRequiresTheJobFramework covers the construction contract of ticket 39:
// the rebuild runs as a job, so the framework is required input with no
// dependency cycle. A graph that forgets it fails while it is assembled,
// naming the seam, instead of answering 500 on the first reindex request.
func TestNewRequiresTheJobFramework(t *testing.T) {
	_, err := New(Deps{Pool: &pgxpool.Pool{}, Tokenizer: &Tokenizer{}, Config: &configsvc.Service{}})
	if err == nil || !strings.Contains(err.Error(), "job framework") {
		t.Fatalf("search.New without the job framework = %v, want an error naming it", err)
	}
}
