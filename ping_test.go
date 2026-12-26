package main

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestDNSFallbackIsUsable(t *testing.T) {
	cache := NewDNSCache(time.Minute)
	// An empty name fails locally without querying an external resolver.
	cache.entries[""] = &DNSCacheEntry{ResolvedIP: "192.0.2.1", ExpiresAt: time.Now().Add(-time.Minute)}
	ip, changed, err := cache.Resolve("")
	if err != nil || changed || ip != "192.0.2.1" {
		t.Fatalf("failed to use cached IP %q, changed=%v, err=%v", ip, changed, err)
	}
}

func TestEmptyVerificationIsInconclusive(t *testing.T) {
	if res := VerifyConnectivity([]Site{{Address: "test"}}, 0, Config{}); res.AllDown || res.Error == nil {
		t.Fatalf("invalid verification result: %+v", res)
	}
	if VerifyRestartSuccess(nil, Config{}, nil) {
		t.Fatal("verified a restart without checking any sites")
	}
}

func TestBatchIncludesLastPing(t *testing.T) {
	timeout, err := pingBatchTimeout(5, 1)
	if err != nil || timeout != 5*time.Second {
		t.Fatalf("timeout %v, err %v", timeout, err)
	}
	for _, tc := range [][2]int{{0, 1}, {1, 0}, {-1, 5}} {
		r := PingSite(Site{Address: "127.0.0.1"}, tc[0], tc[1])
		if !r.inconclusive() {
			t.Error("invalid probe treated as a failed site")
		}
	}
}

func TestDNSRefreshOrder(t *testing.T) {
	c := NewDNSCache(time.Minute)
	started, finish := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	c.lookup = func(context.Context, string, string) ([]net.IP, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-finish
			return []net.IP{net.ParseIP("192.0.2.1")}, nil
		}
		return []net.IP{net.ParseIP("192.0.2.2")}, nil
	}
	first := make(chan string, 1)
	go func() { ip, _, _ := c.Resolve("test.invalid"); first <- ip }()
	<-started
	second, _, err := c.Resolve("test.invalid")
	close(finish)
	if ip := <-first; err != nil || ip != second || second != "192.0.2.2" || c.GetCachedIP("test.invalid") != second {
		t.Errorf("stale DNS result won: first %s second %s error %v", ip, second, err)
	}
}

func TestStopInterruptsLookup(t *testing.T) {
	m := NewMonitor(Config{PingTimeoutSeconds: 60}, NewServiceState())
	started := make(chan struct{})
	m.dnsCache.lookup = func(ctx context.Context, _ string, _ string) ([]net.IP, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	done := make(chan PingResult, 1)
	go func() { done <- m.probe(Site{Address: "test.invalid"}, 1) }()
	<-started
	m.Stop()
	select {
	case r := <-done:
		if !r.inconclusive() || len(m.state.SiteStates) != 0 {
			t.Fatal("canceled DNS lookup changed site status")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lookup outlived shutdown")
	}
}
