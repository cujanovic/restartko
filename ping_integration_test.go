//go:build integration

package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestLoopbackPingAndCancellation(t *testing.T) {
	site := Site{Address: "127.0.0.1"}
	probe := PingSite(site, 1, 2)
	if errors.Is(probe.Error, os.ErrPermission) {
		t.Skip("unprivileged ICMP is unavailable")
	}
	if !probe.reachable() || probe.PacketLoss != 0 {
		t.Fatalf("loopback probe failed: %+v", probe)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan PingResult, 1)
	go func() { done <- pingSiteContext(ctx, site, 10, 2, nil, false) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case r := <-done:
		if !errors.Is(r.Error, context.Canceled) || !r.inconclusive() {
			t.Fatalf("canceled batch affected reachability: %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled ping batch did not stop")
	}
}
