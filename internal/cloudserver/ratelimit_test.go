package cloudserver

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestIPRateLimiterTokenBucketAndBounds(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	lim := newIPRateLimiter(60, 2) // 1/sec, burst 2
	lim.maxEntries = 3
	lim.now = func() time.Time { return now }

	if !lim.allow("1.2.3.4") || !lim.allow("1.2.3.4") {
		t.Fatal("expected initial burst of 2 to pass")
	}
	if lim.allow("1.2.3.4") {
		t.Fatal("expected 3rd immediate call to be rate-limited")
	}
	now = now.Add(time.Second)
	if !lim.allow("1.2.3.4") {
		t.Fatal("expected 1 token refilled after 1s")
	}

	// Inserting past maxEntries bounds map size.
	for _, ip := range []string{"2.2.2.2", "3.3.3.3", "4.4.4.4"} {
		lim.allow(ip)
	}
	if len(lim.buckets) > 3 {
		t.Fatalf("bucket map exceeded maxEntries: %d", len(lim.buckets))
	}
}

func TestRequestClientIPTrustsRightmostXFFOnlyFromLoopback(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:43210"
	r.Header.Set("X-Forwarded-For", "9.9.9.9, 198.51.100.7")
	if got := requestClientIP(r); got != "198.51.100.7" {
		t.Fatalf("loopback XFF IP = %q, want 198.51.100.7", got)
	}

	r2 := httptest.NewRequest("GET", "/", nil)
	r2.RemoteAddr = "203.0.113.5:12345"
	r2.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := requestClientIP(r2); got != "203.0.113.5" {
		t.Fatalf("non-loopback IP = %q, want 203.0.113.5", got)
	}
}
