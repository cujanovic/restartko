package main

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus-community/pro-bing"
)

func TestIncompletePingBatch(t *testing.T) {
	for _, sent := range []int{0, 1, 2} {
		result := pingBatchResult(&probing.Statistics{PacketsSent: sent}, 3)
		if !result.inconclusive() || result.reachable() {
			t.Errorf("partial send counted as evidence: %+v", result)
		}
	}
	for received, loss := range []int{100, 66, 33, 0} {
		result := pingBatchResult(&probing.Statistics{PacketsSent: 3, PacketsRecv: received}, 3)
		if result.inconclusive() || result.reachable() != (loss < 50) || result.PacketLoss != loss {
			t.Errorf("complete batch with %d replies: %+v", received, result)
		}
	}
}

func TestDNSUnusableAnswers(t *testing.T) {
	cache := NewDNSCache(time.Minute)
	answers := []net.IP{nil, net.IPv4zero, net.IPv6zero}
	cache.lookup = func(context.Context, string, string) ([]net.IP, error) {
		return answers, nil
	}
	const host = "probe.invalid"
	for _, address := range []string{host, "0.0.0.0", "::", "::ffff:0.0.0.0"} {
		_, _, err := cache.Resolve(address)
		if !(PingResult{Error: err}).inconclusive() || cache.GetCachedIP(address) != "" {
			t.Errorf("unusable address %s returned %v, cached %q", address, err, cache.GetCachedIP(address))
		}
	}
	answers = append(answers, net.ParseIP("2001:db8::1"))
	if ip, _, err := cache.Resolve(host); ip != "2001:db8::1" || err != nil {
		t.Fatalf("valid IPv6 ignored: %q, %v", ip, err)
	}
	cache.InvalidateCache(host)
	answers = append(answers, net.ParseIP("192.0.2.1"))
	if ip, _, err := cache.Resolve(host); ip != "192.0.2.1" || err != nil {
		t.Fatalf("valid IPv4 ignored: %q, %v", ip, err)
	}
	cache.InvalidateCache(host)
	answers = []net.IP{net.IPv4zero}
	if ip, _, err := cache.Resolve(host); ip != "192.0.2.1" || err != nil {
		t.Fatalf("lost last usable IP: %q, %v", ip, err)
	}
}

func TestDNSLateResult(t *testing.T) {
	cache := NewDNSCache(time.Minute)
	cache.lookup = func(ctx context.Context, _, _ string) ([]net.IP, error) {
		<-ctx.Done()
		return []net.IP{net.ParseIP("192.0.2.1")}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	if _, _, err := cache.resolve(ctx, "probe.invalid"); !errors.Is(err, context.DeadlineExceeded) || cache.GetCachedIP("probe.invalid") != "" {
		t.Fatalf("published a late DNS answer: %v", err)
	}
}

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
