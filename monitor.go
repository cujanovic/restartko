package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"
)

// Monitor handles the main monitoring and restart logic
type Monitor struct {
	config             Config
	state              *ServiceState
	clusterManager     *ClusterManager
	dnsCache           *DNSCache
	ctx                context.Context
	cancel             context.CancelFunc
	workers            sync.WaitGroup
	restartCoordinator *RestartCoordinator
	ping               func(Site, int) PingResult
	restart            func(RouterConfig) RestartResult
}

// NewMonitor creates a new monitor instance
func NewMonitor(config Config, state *ServiceState) *Monitor {
	// Set default DNS cache TTL
	dnsCacheTTL := time.Duration(config.DNSCacheTTLMinutes) * time.Minute
	if dnsCacheTTL == 0 {
		dnsCacheTTL = 5 * time.Minute
	}

	ctx, cancel := context.WithCancel(context.Background())
	monitor := &Monitor{
		config:             config,
		state:              state,
		dnsCache:           NewDNSCache(dnsCacheTTL),
		ctx:                ctx,
		cancel:             cancel,
		restartCoordinator: &RestartCoordinator{},
	}
	monitor.restart = func(router RouterConfig) RestartResult {
		return restartRouterContext(ctx, router, monitor.canSendRestart)
	}
	monitor.ping = func(site Site, count int) PingResult {
		return pingSiteContext(ctx, site, count, config.PingTimeoutSeconds, monitor.dnsCache, config.UseRawSockets)
	}

	// Initialize cluster manager if enabled
	if config.ClusterEnabled {
		monitor.clusterManager = NewClusterManager(config, state)
	}

	return monitor
}

// Start starts the monitoring service
func (m *Monitor) Start() error {
	LogInfo("🎯 Starting RestartKO Monitor Service")
	LogInfo("   • Monitoring Interval: %d seconds", m.config.PingIntervalSeconds)
	LogInfo("   • Monitored Sites: %d", len(m.config.Sites))
	LogInfo("   • Router: %s (%s)", m.config.Router.Address, m.config.Router.Type)

	if m.config.ClusterEnabled {
		LogInfo("   • Cluster Mode: ENABLED (Node: %s)", m.config.NodeID)
	} else {
		LogInfo("   • Cluster Mode: DISABLED")
	}

	// Read the previous shutdown interval before peer lock requests can save state.
	powerLoss := detectPowerLoss(m.ctx, m.state, &m.config)
	if m.stopped() {
		return nil
	}

	// Start cluster manager if enabled
	if m.clusterManager != nil {
		if err := m.clusterManager.Start(); err != nil {
			if errors.Is(err, context.Canceled) && m.stopped() {
				return nil
			}
			return fmt.Errorf("failed to start cluster manager: %v", err)
		}
	}

	defer func() {
		m.Stop()
		m.workers.Wait()
		if m.clusterManager != nil {
			if err := m.clusterManager.Stop(); err != nil {
				LogError("Failed to stop cluster: %v", err)
			}
		}
		m.state.mu.Lock()
		m.state.LastShutdownTime = time.Now()
		m.state.mu.Unlock()
		if err := SaveState(m.state, m.config.StateFilePath); err != nil {
			LogError("Failed to save final state: %v", err)
		}
	}()

	// Check for power loss
	if powerLoss {
		LogWarn("⚡ Power loss detected! Waiting %d minutes before resuming normal operations...",
			m.config.PowerLossRestartDelayMinutes)

		m.state.mu.Lock()
		m.state.PowerLossSuspected = true
		m.state.PowerLossDetectedAt = time.Now()
		m.state.mu.Unlock()

		// Wait for power loss delay
		if m.config.PowerLossRestartDelayMinutes > 0 && !waitOrStop(m.ctx.Done(), time.Duration(m.config.PowerLossRestartDelayMinutes)*time.Minute) {
			return nil
		}

		LogInfo("Power loss grace period completed, resuming normal operations")
	}

	// Start state saver goroutine
	m.workers.Go(m.stateSaverLoop)

	// Get primary monitoring sites (non-verification-only)
	primarySites := m.getPrimarySites()
	if len(primarySites) == 0 {
		return fmt.Errorf("no primary monitoring sites configured")
	}

	// Get verification sites (sorted by priority)
	verificationSites := m.getVerificationSites()

	// Entries are bounded by the fixed set of configured sites. Retain the
	// last IP for each as fallback while expired entries are re-resolved.
	m.preResolveDNS()

	LogInfo("✅ Monitor service started successfully")
	LogInfo("   • Primary monitoring sites: %d", len(primarySites))
	LogInfo("   • Verification sites: %d", len(verificationSites))
	LogInfo("   • DNS Cache TTL: %d minutes", m.config.DNSCacheTTLMinutes)

	m.restoreRetry()

	// Start monitoring loops for each primary site
	for _, site := range primarySites {
		m.workers.Go(func() { m.monitorSiteLoop(site, verificationSites) })
	}

	// Wait for stop signal
	<-m.ctx.Done()

	return nil
}

// Stop signals the workers. Start waits for them and persists the final state.
func (m *Monitor) Stop() error {
	m.cancel()
	if m.clusterManager != nil {
		m.clusterManager.cancel()
	}
	return nil
}

func (m *Monitor) stopped() bool {
	return m.ctx.Err() != nil
}

func waitOrStop(stop <-chan struct{}, delay time.Duration) bool {
	select {
	case <-stop:
		return false
	case <-time.After(delay):
		return true
	}
}

// monitorSiteLoop monitors a single site continuously
func (m *Monitor) monitorSiteLoop(site Site, verificationSites []Site) {
	// Apply cluster stagger delay if configured
	staggerDelay := m.calculateClusterStagger()
	if staggerDelay > 0 {
		LogInfo("Applying cluster stagger delay of %d seconds for site: %s", staggerDelay, getSiteDisplayName(site))
		if !waitOrStop(m.ctx.Done(), time.Duration(staggerDelay)*time.Second) {
			return
		}
	}

	ticker := time.NewTicker(time.Duration(m.config.PingIntervalSeconds) * time.Second)
	defer ticker.Stop()

	LogInfo("Started monitoring loop for site: %s", getSiteDisplayName(site))

	// Perform initial check immediately after stagger delay
	m.checkSite(site, verificationSites)

	for {
		select {
		case <-ticker.C:
			m.checkSite(site, verificationSites)
		case <-m.ctx.Done():
			return
		}
	}
}

// calculateClusterStagger calculates the stagger delay for this node
// Returns the number of seconds to delay before starting monitoring
func (m *Monitor) calculateClusterStagger() int {
	// If stagger is disabled or not in cluster mode, return 0
	if m.config.ClusterStaggerSeconds <= 0 || !m.config.ClusterEnabled {
		return 0
	}

	// If no other nodes configured, no need to stagger
	if len(m.config.ClusterNodes) == 0 {
		return 0
	}

	// Config validation ensures this list includes all peers and this node.
	allNodeIDs := append([]string(nil), m.config.ClusterAllNodeIDs...)
	if len(allNodeIDs) == 0 {
		return 0
	}

	// Sort to ensure consistent ordering across all nodes
	sort.Strings(allNodeIDs)

	// Find this node's position
	nodePosition := -1
	for i, nodeID := range allNodeIDs {
		if nodeID == m.config.NodeID {
			nodePosition = i
			break
		}
	}

	// If node not found (shouldn't happen), default to position 0
	if nodePosition < 0 {
		LogWarn("Node ID '%s' not found in cluster list, using position 0", m.config.NodeID)
		nodePosition = 0
	}

	// Calculate stagger: distribute evenly across the stagger window
	totalNodes := len(allNodeIDs)
	offset := int(int64(nodePosition) * int64(m.config.ClusterStaggerSeconds) / int64(totalNodes))

	LogInfo("Cluster stagger: node='%s' position=%d/%d offset=%ds (all nodes: %v)",
		m.config.NodeID, nodePosition+1, totalNodes, offset, allNodeIDs)

	return offset
}

// Record primary and verification probes alike, including verification-only sites.
func (m *Monitor) probe(site Site, count int) PingResult {
	if m.stopped() {
		return PingResult{Error: context.Canceled}
	}
	// A verification and a regular check may probe the same site concurrently.
	m.state.mu.RLock()
	attempts := m.state.TotalRestarts
	var successes uint64
	if s := m.state.SiteStates[site.Address]; s != nil {
		successes = s.successes
	}
	m.state.mu.RUnlock()

	result := m.ping(site, count)
	if result.inconclusive() {
		if !m.stopped() {
			LogError("Local ping failure for %s: %v", site.Address, result.Error)
		}
		return result
	}
	m.state.mu.Lock()
	s := m.state.SiteStates[site.Address]
	// Never use a slow failure to undo an overlapping success, or a result
	// from before a completed restart to change the new attempt's outcome.
	if attempts != m.state.TotalRestarts || (!result.reachable() && s != nil && s.successes != successes) {
		m.state.mu.Unlock()
		return PingResult{Error: errSupersededProbe}
	}
	m.state.updateSiteStateLocked(site, result, m.config.LogSuccessfulPings == nil || *m.config.LogSuccessfulPings)
	recovered := result.reachable() && m.checkRecoveryLocked(site)
	m.state.mu.Unlock()
	if recovered {
		LogInfo("✅ Connectivity restored, canceling restart")
		m.saveRestartState()
	}
	return result
}

func (m *Monitor) checkConnectivity(sites []Site, count int) VerificationResult {
	return verifyConnectivity(sites, count, func(site Site) PingResult {
		return m.probe(site, m.config.PingCount)
	})
}

// checkSite checks a single site and handles failures
func (m *Monitor) checkSite(site Site, verificationSites []Site) {
	// Early check: skip if restart is in progress
	if m.stopped() || m.isRestartInProgress() {
		LogDebug("Skipping site check - restart in progress")
		return
	}

	LogDebug("Checking site: %s", getSiteDisplayName(site))

	result := m.probe(site, m.config.PingCount)
	if result.inconclusive() || result.reachable() {
		return
	}

	// Site is down - check again if restart started while we were pinging
	if m.stopped() || m.isRestartInProgress() {
		LogDebug("Skipping verification - restart started during ping")
		return
	}

	// Site is down - verify with other sites
	LogWarn("⚠️  Site %s appears to be DOWN, verifying with other sites...", getSiteDisplayName(site))

	// Use mutex to prevent parallel verifications
	// Only one goroutine should run verification at a time
	if !m.restartCoordinator.verificationMu.TryLock() {
		LogDebug("Another verification is already running, skipping")
		return
	}
	defer m.restartCoordinator.verificationMu.Unlock()

	// Double-check restart status after acquiring lock
	if m.stopped() || m.isRestartInProgress() {
		LogDebug("Skipping verification - restart started while waiting for lock")
		return
	}

	m.state.mu.RLock()
	retryPending := m.restartCoordinator.retryCancel != nil
	m.state.mu.RUnlock()
	if retryPending {
		return
	}

	// A second ping of the failing site is not independent confirmation.
	others := otherSites(verificationSites, site.Address)
	verifyResult := m.checkConnectivity(others, m.config.VerificationSiteCount)
	if verifyResult.Error != nil {
		LogError("Connectivity verification failed: %v", verifyResult.Error)
		return
	}
	if !verifyResult.AllDown {
		LogInfo("Other sites are reachable - issue is with %s specifically, not internet", getSiteDisplayName(site))
		return
	}

	verifyResult.DownSites = append(verifyResult.DownSites, site.Address)
	LogError("🔴 Multiple sites are down: %v", verifyResult.DownSites)

	// verificationMu serializes handling. Cooldown, pending retries and the
	// attempt limit govern subsequent checks, including after process restart.
	m.handleConnectivityFailure(verifyResult.DownSites)
}

func otherSites(sites []Site, failed string) []Site {
	others := make([]Site, 0, len(sites))
	for _, site := range sites {
		if site.Address != failed {
			others = append(others, site)
		}
	}
	return others
}

// Recheck the same outage, including the original site, after each delay.
func (m *Monitor) stillDown(downSites []string, delay time.Duration) bool {
	if m.stopped() || (delay > 0 && !waitOrStop(m.ctx.Done(), delay)) {
		return false
	}
	var sites []Site
	for _, site := range m.getVerificationSites() {
		if contains(downSites, site.Address) {
			sites = append(sites, site)
		}
	}
	result := m.checkConnectivity(sites, len(sites))
	if result.Error != nil {
		LogError("Connectivity verification failed: %v", result.Error)
		return false
	}
	return result.AllDown && !m.stopped()
}

func (m *Monitor) hasAffectedPrimary(affected []string) bool {
	for _, site := range m.config.Sites {
		if !site.VerificationOnly && contains(affected, site.Address) {
			return true
		}
	}
	return false
}

// A successful check outside the verification sample is also evidence that
// connectivity is available. Ignore stale results and previous service runs.
func (m *Monitor) healthyPrimary() bool {
	m.state.mu.RLock()
	defer m.state.mu.RUnlock()
	cutoff := time.Now().Add(-time.Duration(m.config.PingIntervalSeconds) * time.Second)
	for _, site := range m.config.Sites {
		s := m.state.SiteStates[site.Address]
		if !site.VerificationOnly && s != nil && !s.lastSuccess.Before(m.state.ServiceStartTime) && s.lastSuccess.After(cutoff) {
			return true
		}
	}
	return false
}

// The caller holds state.mu. Process a recovery with the probe result even
// when another worker holds verificationMu. Post-restart verification has
// its own success threshold, so a single reply cannot reset a pending attempt.
func (m *Monitor) checkRecoveryLocked(site Site) bool {
	if m.state.ConsecutiveRestartFails == 0 || m.state.PendingRestart != nil {
		return false
	}
	// Older records may only list verification targets, or the configured
	// primaries may have changed since the outage.
	var affected []string
	if history := m.state.RestartHistory; len(history) > 0 {
		affected = history[len(history)-1].DownSites
	}
	if !contains(affected, site.Address) && (site.VerificationOnly || m.hasAffectedPrimary(affected)) {
		return false
	}

	if cancel := m.restartCoordinator.retryCancel; cancel != nil {
		close(cancel)
		m.restartCoordinator.retryCancel = nil
	}
	m.state.ConsecutiveRestartFails = 0
	m.state.NextRetryAt = time.Time{}
	return true
}

// handleConnectivityFailure handles a detected connectivity failure
// Uses mutex to ensure only one goroutine handles a failure at a time
func (m *Monitor) handleConnectivityFailure(downSites []string) {
	// Acquire handler mutex to prevent concurrent execution
	// Use TryLock to avoid blocking - if another handler is running, skip
	if !m.restartCoordinator.handlerMu.TryLock() {
		LogDebug("Another connectivity failure handler is already running, skipping")
		return
	}
	defer m.restartCoordinator.handlerMu.Unlock()

	// Check if a restart is already in progress
	if m.stopped() || m.isRestartInProgress() {
		LogDebug("Restart already in progress, skipping connectivity failure handling")
		return
	}

	LogInfo("🔧 Handling connectivity failure...")

	canRestart, reason := CanAttemptRestart(m.state, m.config.RestartCooldownMinutes, m.config.RestartMaxRetries)
	if !canRestart {
		LogWarn("Cannot attempt restart: %s", reason)
		return
	}

	if grace := time.Duration(m.config.RestartGracePeriodSeconds) * time.Second; grace > 0 {
		LogInfo("Waiting %s for router self-recovery", formatDuration(grace))
		if !m.stillDown(downSites, grace) {
			return
		}
	}
	if backoff := m.calculateBackoffDelay(); backoff > 0 {
		LogInfo("Applying backoff of %s before restart", formatDuration(backoff))
		if !m.stillDown(downSites, backoff) {
			return
		}
	}

	if m.healthyPrimary() {
		LogInfo("A primary site is reachable, skipping restart")
		return
	}

	// Try to acquire cluster lock BEFORE hitting the router
	// This prevents multiple nodes from hammering the router with uptime checks
	if m.clusterManager != nil {
		acquired, err := m.clusterManager.TryAcquireLock("sites_down", downSites)
		if err != nil {
			LogError("Failed to acquire cluster lock: %v", err)
			return
		}
		if !acquired {
			LogWarn("Could not acquire cluster lock - another node is handling the restart")
			return
		}
		defer func() {
			m.clusterManager.ReleaseLock()
			m.saveRestartState()
		}()
	}

	// Mark restart as in progress
	m.setRestartInProgress(true)
	defer m.setRestartInProgress(false)

	// Check router uptime for power outage detection
	// Done AFTER acquiring the lock so only the winning node hits the router
	if m.config.Router.UptimeCheckEnabled {
		routerUptime, powerOutageSuspected, err := getRouterUptimeContext(m.ctx, m.config.Router)
		if err != nil {
			LogWarn("Failed to check router uptime: %v", err)
		} else if powerOutageSuspected {
			LogWarn("⚡ Power outage detected! Router uptime: %s", formatDuration(routerUptime))
			LogWarn("Applying power loss delay (%d minutes) before attempting restart",
				m.config.PowerLossRestartDelayMinutes)

			if !m.stillDown(downSites, time.Duration(m.config.PowerLossRestartDelayMinutes)*time.Minute) {
				return
			}
		}
	}

	if !m.canSendRestart() {
		return
	}
	// Perform restart
	m.performRestart("sites_down", downSites)
}

// Check again after login or token retrieval, which may outlast a lease.
func (m *Monitor) canSendRestart() bool {
	return !m.stopped() && !m.healthyPrimary() && (m.clusterManager == nil || m.clusterManager.isLockHeld())
}

// performRestart performs the router restart and verification
func (m *Monitor) performRestart(reason string, downSites []string) {
	LogInfo("🔄 Initiating router restart (reason: %s)", reason)

	// Create restart record
	record := RestartRecord{
		Timestamp: time.Now(),
		Reason:    reason,
		DownSites: downSites,
		NodeID:    m.config.NodeID,
	}

	// Fail closed if a crash would otherwise bypass the restart limits.
	undo, err := reserveRestart(m.state, m.config.StateFilePath, record, m.retryDeadline(record.Timestamp))
	if err != nil {
		LogError("Cannot persist restart attempt, skipping router command: %v", err)
		return
	}
	RecordEvent(m.state, EventRecord{
		Timestamp: record.Timestamp, EventType: EventRestartStarted,
		Message: fmt.Sprintf("Router restart initiated: %s", reason),
	})

	result := m.restart(m.config.Router)
	if errors.Is(result.Error, errRestartNotSent) {
		undo()
		m.saveRestartState()
		LogInfo("Restart canceled before dispatch, restored previous retry budget")
		return
	}
	record.Success = result.Success
	record.Duration = result.Duration
	if result.Success {
		record.VerificationOK = verifyRestartSuccess(m.getVerificationSites(), m.config, m.ctx.Done(), func(site Site) PingResult {
			return m.probe(site, m.config.PostRestartPingCount)
		})
		if !record.VerificationOK {
			record.Error = "connectivity verification failed"
			if m.stopped() {
				record.Error = "verification interrupted by shutdown"
			}
		}
	} else if result.Error != nil {
		record.Error = result.Error.Error()
	} else {
		record.Error = "router command failed"
	}

	m.state.mu.Lock()
	m.state.recordRestartLocked(record)
	if failed := m.state.ConsecutiveRestartFails; failed > 0 && failed < m.config.RestartMaxRetries {
		m.state.NextRetryAt = m.retryDeadline(record.Timestamp)
	}
	m.state.mu.Unlock()
	m.saveRestartState()

	if record.Success && record.VerificationOK {
		RecordEvent(m.state, EventRecord{
			Timestamp: time.Now(), EventType: EventRestartCompleted,
			Message: "Router restart completed and verified successfully", Duration: result.Duration,
		})
		return
	}
	RecordEvent(m.state, EventRecord{
		Timestamp: time.Now(), EventType: EventRestartFailed,
		Message: fmt.Sprintf("Router restart failed: %s", record.Error),
	})
	m.scheduleRetryIfNeeded(downSites)
}

func (m *Monitor) retryDeadline(started time.Time) time.Time {
	retryAt := time.Now().Add(time.Duration(m.config.RestartRetryDelayMinutes) * time.Minute)
	cooldownEnd := started.Add(time.Duration(m.config.RestartCooldownMinutes) * time.Minute)
	if cooldownEnd.After(retryAt) {
		return cooldownEnd
	}
	return retryAt
}

func (m *Monitor) saveRestartState() {
	if err := SaveState(m.state, m.config.StateFilePath); err != nil {
		LogError("Failed to persist restart state: %v", err)
	}
}

// Restore the timer only for an outage that still matches this configuration.
// Otherwise normal monitoring must confirm the new set of affected sites.
func (m *Monitor) restoreRetry() {
	m.restartCoordinator.verificationMu.Lock()
	defer m.restartCoordinator.verificationMu.Unlock()
	recent := GetRecentRestarts(m.state, 1)
	if len(recent) == 0 {
		return
	}
	affected := recent[0].DownSites
	if !m.hasAffectedPrimary(affected) || len(affected) < 2 || len(affected)-1 != min(len(m.config.Sites)-1, m.config.VerificationSiteCount) {
		return
	}
	// A priority change can put a different site into the verification sample.
	// Retry only if the saved set is still valid for a current primary.
	sites := m.getVerificationSites()
	for _, primary := range m.getPrimarySites() {
		if !contains(affected, primary.Address) {
			continue
		}
		matches := true
		for _, other := range otherSites(sites, primary.Address)[:len(affected)-1] {
			if !contains(affected, other.Address) {
				matches = false
				break
			}
		}
		if matches {
			m.scheduleRetryIfNeeded(affected)
			return
		}
	}
}

// Publish the timer under the same lock as its retry deadline and cancellation.
func (m *Monitor) scheduleRetryIfNeeded(downSites []string) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	consecutiveFails := m.state.ConsecutiveRestartFails
	retryAt := m.state.NextRetryAt

	if consecutiveFails >= m.config.RestartMaxRetries {
		LogError("Maximum restart attempts reached (%d). Waiting for connectivity to recover.", m.config.RestartMaxRetries)
		return
	}
	if consecutiveFails == 0 || retryAt.IsZero() || m.stopped() || m.restartCoordinator.retryCancel != nil {
		return
	}

	LogInfo("Scheduling restart retry at %s (attempt %d/%d)", formatTimestamp(retryAt), consecutiveFails+1, m.config.RestartMaxRetries)

	cancel := make(chan struct{})
	m.restartCoordinator.retryCancel = cancel
	m.workers.Go(func() {
		select {
		case <-m.ctx.Done():
			return
		case <-cancel:
			return
		case <-time.After(time.Until(retryAt)):
		}
		m.restartCoordinator.verificationMu.Lock()
		defer m.restartCoordinator.verificationMu.Unlock()
		m.state.mu.Lock()
		if m.restartCoordinator.retryCancel != cancel {
			m.state.mu.Unlock()
			return
		}
		m.restartCoordinator.retryCancel = nil
		m.state.mu.Unlock()
		if !m.isRestartInProgress() && m.stillDown(downSites, 0) {
			m.handleConnectivityFailure(downSites)
		}
	})
}

// stateSaverLoop periodically saves state
func (m *Monitor) stateSaverLoop() {
	ticker := time.NewTicker(time.Duration(m.config.StateSaveIntervalSeconds) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if err := SaveState(m.state, m.config.StateFilePath); err != nil {
				LogError("Failed to save state: %v", err)
			} else {
				LogDebug("State saved successfully")
			}
		case <-m.ctx.Done():
			return
		}
	}
}

// Helper methods

func (m *Monitor) getPrimarySites() []Site {
	primary := make([]Site, 0)
	for _, site := range m.config.Sites {
		if !site.VerificationOnly {
			primary = append(primary, site)
		}
	}
	return primary
}

func (m *Monitor) getVerificationSites() []Site {
	sites := make([]Site, len(m.config.Sites))
	copy(sites, m.config.Sites)

	// Sort by priority (higher priority first)
	sort.SliceStable(sites, func(i, j int) bool {
		return sites[i].Priority > sites[j].Priority
	})

	return sites
}

// preResolveDNS pre-resolves DNS for all sites on startup
func (m *Monitor) preResolveDNS() {
	dnsHosts := make([]string, 0)

	// Collect all hostnames (not IPs)
	for _, site := range m.config.Sites {
		if net.ParseIP(site.Address) == nil {
			dnsHosts = append(dnsHosts, site.Address)
		}
	}

	if len(dnsHosts) == 0 {
		return
	}

	LogInfo("🔍 Pre-resolving %d DNS hostnames...", len(dnsHosts))
	startTime := time.Now()

	for _, hostname := range dnsHosts {
		if m.stopped() {
			return
		}
		lookupCtx, cancel := context.WithTimeout(m.ctx, time.Duration(m.config.PingTimeoutSeconds)*time.Second)
		resolvedIP, _, err := m.dnsCache.resolve(lookupCtx, hostname)
		cancel()
		if err != nil {
			LogWarn("⚠️  Pre-resolution failed for %s: %v", hostname, err)
		} else {
			LogDebug("✓ Pre-resolved %s → %s", hostname, resolvedIP)
		}
	}

	duration := time.Since(startTime)
	LogInfo("✅ Pre-resolved %d DNS hostnames in %v", len(dnsHosts), duration)
}

// isRestartInProgress checks if a restart is currently in progress
func (m *Monitor) isRestartInProgress() bool {
	m.restartCoordinator.restartMu.RLock()
	defer m.restartCoordinator.restartMu.RUnlock()

	return m.restartCoordinator.restartActive || (m.clusterManager != nil && m.clusterManager.isRestartActive())
}

func (m *Monitor) setRestartInProgress(active bool) {
	m.restartCoordinator.restartMu.Lock()
	defer m.restartCoordinator.restartMu.Unlock()
	m.restartCoordinator.restartActive = active
}

// calculateBackoffDelay calculates exponential backoff delay based on consecutive failures
// Uses the state's ConsecutiveRestartFails counter for persistence across restarts
func (m *Monitor) calculateBackoffDelay() time.Duration {
	m.state.mu.RLock()
	consecutiveFailures := m.state.ConsecutiveRestartFails
	m.state.mu.RUnlock()

	// No backoff on first attempt
	if consecutiveFailures <= 0 {
		return 0
	}

	// Exponential backoff: 30s, 60s, 120s, 240s, max 5 minutes
	if consecutiveFailures >= 5 {
		return 5 * time.Minute
	}
	baseDelay := 30 * time.Second
	multiplier := 1 << (consecutiveFailures - 1) // 2^(n-1)
	return baseDelay * time.Duration(multiplier)
}
