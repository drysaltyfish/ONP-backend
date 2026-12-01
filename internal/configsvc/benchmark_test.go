package configsvc_test

import (
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// BenchmarkConfigRead measures the lock-free snapshot read target (<= 1 ms).
func BenchmarkConfigRead(b *testing.B) {
	pool := testutil.Pool(b)
	// seam: benchmark 构造期注入：*testing.B 无 Stack 入口
	svc := configsvc.New(configsvc.Deps{Pool: pool, Log: testLogger()})
	b.Cleanup(svc.Close)
	_ = svc.Snapshot("benchmark-tenant")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := svc.Snapshot("benchmark-tenant").Int(configsvc.KeyAppCount); got == 0 {
			b.Fatal("unexpected zero limit")
		}
	}
}

// BenchmarkLimitCheck measures one limit evaluation on the request path.
func BenchmarkLimitCheck(b *testing.B) {
	pool := testutil.Pool(b)
	// seam: benchmark 构造期注入：*testing.B 无 Stack 入口
	svc := configsvc.New(configsvc.Deps{Pool: pool, Log: testLogger()})
	b.Cleanup(svc.Close)
	limits := svc.Limits()
	_ = svc.Snapshot("benchmark-tenant")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := limits.Check("benchmark-tenant", configsvc.KindApps, 199); err != nil {
			b.Fatalf("unexpected limit error: %v", err)
		}
	}
}
