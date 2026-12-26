package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/prometheus-community/pro-bing"
)

// All monitoring, verification and status paths use the same loss threshold.
func (r PingResult) reachable() bool {
	return r.Error == nil && r.Success && r.PacketLoss >= 0 && r.PacketLoss < 50
}

var errInvalidProbe = errors.New("invalid ping count or timeout")

// The pinger's Timeout covers the entire batch. Allow the last packet the full
// configured reply window even when count exceeds timeoutSeconds.
func pingBatchTimeout(count, timeoutSeconds int) (time.Duration, error) {
	const maxSeconds = int64((1<<63 - 1) / time.Second)
	if count < 1 || timeoutSeconds < 1 || int64(count-1) > maxSeconds-int64(timeoutSeconds) {
		return 0, errInvalidProbe
	}
	return (time.Duration(count-1) + time.Duration(timeoutSeconds)) * time.Second, nil
}

// A local probe failure is not independent evidence of an outage.
func (r PingResult) inconclusive() bool {
	if r.Error == nil {
		return false
	}
	for _, err := range []error{errInvalidProbe, context.Canceled, os.ErrPermission, syscall.EMFILE, syscall.ENFILE,
		syscall.EAFNOSUPPORT, syscall.EPROTONOSUPPORT, syscall.EADDRNOTAVAIL, syscall.ENOBUFS} {
		if errors.Is(r.Error, err) {
			return true
		}
	}
	var op *net.OpError
	return errors.As(r.Error, &op) && (op.Op == "listen" || op.Op == "bind")
}

// PingSite performs a ping check on a site
func PingSite(site Site, count int, timeoutSeconds int) PingResult {
	return PingSiteWithDNS(site, count, timeoutSeconds, nil, false)
}

// PingSiteWithDNS performs a ping check on a site with DNS cache support
func PingSiteWithDNS(site Site, count int, timeoutSeconds int, dnsCache *DNSCache, useRawSockets bool) PingResult {
	return pingSiteContext(context.Background(), site, count, timeoutSeconds, dnsCache, useRawSockets)
}

func pingSiteContext(ctx context.Context, site Site, count, timeoutSeconds int, dnsCache *DNSCache, useRawSockets bool) PingResult {
	if ctx.Err() != nil {
		return PingResult{Error: ctx.Err()}
	}
	timeout, err := pingBatchTimeout(count, timeoutSeconds)
	if err != nil {
		return PingResult{PacketLoss: 100, Error: err}
	}
	if dnsCache == nil {
		dnsCache = NewDNSCache(0)
	}
	lookupCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
	targetAddress, _, err := dnsCache.resolve(lookupCtx, site.Address)
	cancel()
	if ctx.Err() != nil {
		return PingResult{Error: ctx.Err()}
	}
	if err != nil {
		return PingResult{PacketLoss: 100, Error: fmt.Errorf("DNS lookup failed: %w", err)}
	}

	// Create pinger
	pinger, err := probing.NewPinger(targetAddress)
	if err != nil {
		return PingResult{
			PacketLoss: 100,
			Error:      fmt.Errorf("failed to create pinger: %w", err),
		}
	}

	pinger.Count = count
	pinger.Interval = time.Second
	pinger.Timeout = timeout
	pinger.RecordRtts = false // Only aggregate latency and loss are used.
	pinger.RecordTTLs = false
	pinger.SetPrivileged(useRawSockets) // Use raw sockets if enabled (requires CAP_NET_RAW on Linux)

	// Run the ping
	err = pinger.RunWithContext(ctx)
	if ctx.Err() != nil {
		return PingResult{Error: ctx.Err()}
	}
	if err != nil {
		return PingResult{
			Success:    false,
			PacketLoss: 100,
			Error:      fmt.Errorf("ping failed: %w", err),
		}
	}

	// Get statistics
	stats := pinger.Statistics()
	packetsRecv := stats.PacketsRecv
	packetsSent := stats.PacketsSent

	// Calculate packet loss (use float to preserve precision before converting to int)
	var packetLossPercent int
	if packetsSent > 0 {
		packetLossPercent = int(100 * float64(packetsSent-packetsRecv) / float64(packetsSent))
	} else {
		packetLossPercent = 100
	}

	success := packetsRecv > 0
	avgRttMs := float64(stats.AvgRtt) / float64(time.Millisecond)

	return PingResult{
		Success:    success,
		Latency:    avgRttMs,
		PacketLoss: packetLossPercent,
		Error:      nil,
	}
}

// QuickPing performs a fast single ping to check if a site is reachable
func QuickPing(address string, timeoutSeconds int) bool {
	site := Site{Address: address}
	result := PingSite(site, 1, timeoutSeconds)
	return result.reachable()
}

// VerifyConnectivity checks multiple sites to verify internet connectivity
func VerifyConnectivity(sites []Site, count int, config Config) VerificationResult {
	return VerifyConnectivityWithDNS(sites, count, config, nil)
}

// VerifyConnectivityWithDNS checks multiple sites with DNS cache support
func VerifyConnectivityWithDNS(sites []Site, count int, config Config, dnsCache *DNSCache) VerificationResult {
	return verifyConnectivity(sites, count, func(site Site) PingResult {
		return PingSiteWithDNS(site, config.PingCount, config.PingTimeoutSeconds, dnsCache, config.UseRawSockets)
	})
}

func verifyConnectivity(sites []Site, count int, probe func(Site) PingResult) VerificationResult {
	result := VerificationResult{
		TotalSites:   len(sites),
		SitesChecked: 0,
		SitesDown:    0,
		SitesUp:      0,
		DownSites:    make([]string, 0),
	}

	if len(sites) == 0 || count < 1 {
		result.Error = fmt.Errorf("verification requires at least one site")
		return result
	}

	// Check the specified number of sites or all if count is more
	checkCount := min(count, len(sites))

	LogInfo("Verifying connectivity with %d sites...", checkCount)

	for i := 0; i < checkCount; i++ {
		site := sites[i]
		result.SitesChecked++

		LogDebug("Checking site %s (%s)...", site.Name, site.Address)
		pingResult := probe(site)

		if pingResult.inconclusive() {
			result.Error = pingResult.Error
			return result
		}
		if pingResult.reachable() {
			result.SitesUp++
			LogDebug("Site %s is UP (latency: %.2f ms, loss: %d%%)",
				getSiteDisplayName(site), pingResult.Latency, pingResult.PacketLoss)
		} else {
			result.SitesDown++
			result.DownSites = append(result.DownSites, site.Address)
			LogDebug("Site %s is DOWN (loss: %d%%)", getSiteDisplayName(site), pingResult.PacketLoss)
		}
	}

	result.AllDown = (result.SitesUp == 0)

	LogInfo("Verification complete: %d up, %d down out of %d checked",
		result.SitesUp, result.SitesDown, result.SitesChecked)

	return result
}
