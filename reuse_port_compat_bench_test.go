package container

import (
	"fmt"
	"testing"
)

// BenchmarkCheckReusePortCompat measures allocations for one successful
// compatibility check against a fixed inspect snapshot. The declared exposed
// ports and inspected bindings are equal in count so the old per-port copy of
// the binding table allocated P×B elements.
func BenchmarkCheckReusePortCompat(b *testing.B) {
	for _, n := range []int{16, 64, 256} {
		b.Run(fmt.Sprintf("ports=%d", n), func(b *testing.B) {
			cfg, info := reusePortCompatFixture(n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := checkReusePortCompat(info, cfg); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func reusePortCompatFixture(n int) (*config, *engineInfo) {
	cfg := newConfig()
	cfg.eng = dockerEngine{}
	cfg.name = "bench"
	exposed := make([]portSpec, n)
	bound := make([]boundPort, n)
	for i := 0; i < n; i++ {
		port := 10000 + i
		exposed[i] = portSpec{Port: port, Proto: "tcp"}
		bound[i] = boundPort{
			containerPort: port,
			proto:         "tcp",
			hostAddr:      "0.0.0.0",
			hostPort:      20000 + i,
		}
	}
	cfg.exposed = exposed
	return cfg, &engineInfo{bound: bound}
}
