package app_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/app"
	"github.com/bitnp/onp-backend/internal/testutil"
)

const testSecret = "01234567890123456789012345678901"

// Build is the single service composition root: it wires the whole service
// graph from a pool and the signing secrets, leaving Clock/IDs/Log at their
// per-service defaults.
func TestBuildAssemblesServicesFromPoolOnly(t *testing.T) {
	pool := testutil.Pool(t)
	rt, err := app.Build(context.Background(), app.Deps{
		Pool: pool, JWTSecret: testSecret, CursorSecret: []byte(testSecret),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if rt.Audit == nil || rt.Config == nil || rt.Policy == nil || rt.Data == nil ||
		rt.Records == nil || rt.Query == nil || rt.Views == nil || rt.Collab == nil ||
		rt.Identity == nil || rt.Bus == nil {
		t.Fatalf("Build left a service unset: %+v", rt)
	}
	if rt.Authenticator == nil {
		t.Fatal("Build must expose the identity authenticator")
	}
	if rt.Mount == nil {
		t.Fatal("Build must expose the route mount")
	}
}

// TestBuildPropagatesAConstructionError: the composition root returns the
// constructor's error unchanged, so a seam the graph is missing is a start-up
// failure that names it instead of a request-time 500 (ticket 39). The cursor
// secret is the reachable trigger: query.New refuses a key shorter than its
// documented minimum.
func TestBuildPropagatesAConstructionError(t *testing.T) {
	pool := testutil.Pool(t)
	_, err := app.Build(context.Background(), app.Deps{
		Pool: pool, JWTSecret: testSecret, CursorSecret: []byte("too-short"),
	})
	if err == nil {
		t.Fatal("Build with a too-short cursor secret must fail")
	}
	if !strings.Contains(err.Error(), "CURSOR_SECRET") {
		t.Fatalf("Build error = %v, want it to name the missing CursorSecret", err)
	}
}

func TestBuildRequiresPool(t *testing.T) {
	if _, err := app.Build(context.Background(), app.Deps{JWTSecret: testSecret}); err == nil {
		t.Fatal("Build with a nil pool must fail")
	}
}

// TestBuildRefusesCancelledContext: Build is the assembly entry point, so an
// already-cancelled context stops it before it constructs anything. The check
// comes first, which is why a nil pool is not the reported failure here.
func TestBuildRefusesCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := app.Build(ctx, app.Deps{JWTSecret: testSecret})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Build with a cancelled context = %v, want context.Canceled", err)
	}
}

// Close releases what Build created (bus, config cache) but never the pool:
// the caller owns the pool lifetime.
func TestRuntimeCloseKeepsPoolOpen(t *testing.T) {
	pool := testutil.Pool(t)
	rt, err := app.Build(context.Background(), app.Deps{
		Pool: pool, JWTSecret: testSecret, CursorSecret: []byte(testSecret),
	})
	if err != nil {
		t.Fatal(err)
	}
	rt.Close()

	if err := pool.Ping(context.Background()); err != nil {
		t.Fatalf("Close closed the caller-owned pool: %v", err)
	}
}
