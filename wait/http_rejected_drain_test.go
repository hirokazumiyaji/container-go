package wait

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestForHTTPRetriesAfterSlowRejectedResponse ensures a rejected response
// whose body stalls cannot hold the poll loop until the request or startup
// timeout. The first request streams a 503 body indefinitely; the second
// request answers 200.
func TestForHTTPRetriesAfterSlowRejectedResponse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		apply func(*HTTPStrategy) *HTTPStrategy
	}{
		{name: "default client", apply: func(s *HTTPStrategy) *HTTPStrategy { return s }},
		{name: "custom client without timeout", apply: func(s *HTTPStrategy) *HTTPStrategy {
			return s.WithHTTPClient(&http.Client{})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := hits.Add(1)
				if n >= 2 {
					w.WriteHeader(http.StatusOK)
					fmt.Fprintln(w, "ok")
					return
				}
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprintln(w, "not ready yet")
				flusher, ok := w.(http.Flusher)
				if !ok {
					t.Error("test server does not support flushing")
					return
				}
				flusher.Flush()
				chunk := make([]byte, 1024)
				for i := range chunk {
					chunk[i] = 'x'
				}
				for {
					if _, err := w.Write(chunk); err != nil {
						return
					}
					flusher.Flush()
					select {
					case <-r.Context().Done():
						return
					case <-time.After(10 * time.Millisecond):
					}
				}
			}))
			defer srv.Close()

			target := newFakeTarget()
			target.endpoint = srv.Listener.Addr().String()
			strategy := tc.apply(
				ForHTTP("/health").
					WithPollInterval(5 * time.Millisecond).
					WithStartupTimeout(2 * time.Second),
			)
			start := time.Now()
			if err := strategy.WaitUntilReady(context.Background(), target); err != nil {
				t.Fatalf("WaitUntilReady: %v (hits=%d, elapsed=%v)", err, hits.Load(), time.Since(start))
			}
			if got := hits.Load(); got < 2 {
				t.Fatalf("server hits = %d, want a retry after the rejected streaming body", got)
			}
		})
	}
}
