package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Only the configured peer endpoint may receive a lease or cast a vote.
var clusterHTTPClient = &http.Client{
	Timeout: 5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// ClusterManager manages cluster coordination
type ClusterManager struct {
	config        Config
	state         *ServiceState
	clusterStatus *ClusterStatus
	httpServer    *http.Server
	ctx           context.Context
	cancel        context.CancelFunc
	workers       sync.WaitGroup

	// Serialize outgoing lock transactions independently of incoming requests.
	mu          sync.Mutex
	lockedPeers []string
	leaseStop   chan struct{}
	// A persisted reservation is not authority for a new process to send a
	// command. Written under both mu and state.mu, read under either.
	localLease      string
	authorizedUntil time.Time // protected by state.mu, set only after saving the vote
}

// NewClusterManager creates a new cluster manager
func NewClusterManager(config Config, state *ServiceState) *ClusterManager {
	ctx, cancel := context.WithCancel(context.Background())
	cm := &ClusterManager{
		ctx:    ctx,
		cancel: cancel,
		config: config,
		state:  state,
		clusterStatus: &ClusterStatus{
			LocalNode: config.NodeID,
			Nodes:     make(map[string]*ClusterNode),
		},
	}

	// Initialize cluster nodes
	for _, nodeURL := range config.ClusterNodes {
		nodeID := nodeURL
		cm.clusterStatus.Nodes[nodeID] = &ClusterNode{
			NodeID:    nodeID,
			URL:       nodeURL,
			IsHealthy: false,
			IsActive:  false,
		}
	}

	return cm
}

// Start starts the cluster manager
func (cm *ClusterManager) Start() error {
	if !cm.config.ClusterEnabled {
		LogInfo("Cluster mode is disabled")
		return nil
	}

	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.ctx.Err() != nil {
		return cm.ctx.Err()
	}
	if cm.httpServer != nil {
		return fmt.Errorf("cluster manager already started")
	}

	LogInfo("🌐 Starting cluster manager (Node ID: %s)", cm.config.NodeID)

	// Start HTTP API server
	if err := cm.startAPIServer(); err != nil {
		return fmt.Errorf("failed to start API server: %v", err)
	}

	// Start health check routine
	cm.workers.Go(cm.healthCheckLoop)

	LogInfo("✅ Cluster manager started on %s", cm.config.ClusterAPIListen)
	return nil
}

// startAPIServer starts the cluster API HTTP server
func (cm *ClusterManager) startAPIServer() error {
	mux := http.NewServeMux()

	// API endpoints
	mux.HandleFunc("/health", cm.handleHealth)
	mux.HandleFunc("/status", cm.handleStatus)
	mux.HandleFunc("/lock/acquire", cm.handleLockAcquire)
	mux.HandleFunc("/lock/release", cm.handleLockRelease)
	mux.HandleFunc("/lock/status", cm.handleLockStatus)

	server := &http.Server{
		Addr:         cm.config.ClusterAPIListen,
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	// Refuse to start monitoring if peers cannot reach our lock API.
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	cm.httpServer = server
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			LogError("Cluster API server error: %v", err)
		}
	}()

	return nil
}

// healthCheckLoop periodically checks health of other nodes
func (cm *ClusterManager) healthCheckLoop() {
	ticker := time.NewTicker(time.Duration(cm.config.ClusterHealthCheckSeconds) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			cm.checkClusterHealth()
		case <-cm.ctx.Done():
			return
		}
	}
}

// checkClusterHealth checks health of all cluster nodes
func (cm *ClusterManager) checkClusterHealth() {
	// Collect node URLs without holding lock during HTTP calls
	cm.clusterStatus.mu.RLock()
	nodeChecks := make(map[string]string, len(cm.clusterStatus.Nodes))
	for nodeID, node := range cm.clusterStatus.Nodes {
		nodeChecks[nodeID] = node.URL
	}
	cm.clusterStatus.mu.RUnlock()

	// Perform health checks without lock (HTTP calls can be slow)
	healthResults := make(map[string]bool, len(nodeChecks))
	for nodeID, nodeURL := range nodeChecks {
		healthy := cm.checkNodeHealth(nodeURL)
		healthResults[nodeID] = healthy

		if !healthy {
			LogDebug("Node %s is unhealthy", nodeID)
		}
	}

	// Update results under lock
	cm.clusterStatus.mu.Lock()
	now := time.Now()
	for nodeID, healthy := range healthResults {
		if node, exists := cm.clusterStatus.Nodes[nodeID]; exists {
			node.IsHealthy = healthy
			node.IsActive = healthy
			node.LastHealthCheck = now
		}
	}
	cm.clusterStatus.LastUpdated = now
	cm.clusterStatus.mu.Unlock()
}

func (cm *ClusterManager) validPeerID(id string) bool {
	ids := cm.config.ClusterAllNodeIDs
	return strings.TrimSpace(id) != "" && id != cm.config.NodeID && (len(ids) == 0 || contains(ids, id))
}

// checkNodeHealth checks if a node is healthy
func (cm *ClusterManager) checkNodeHealth(nodeURL string) bool {
	req, err := http.NewRequestWithContext(cm.ctx, http.MethodGet, nodeURL+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := clusterHTTPClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return false
	}

	var healthResp HealthCheckResponse
	if err := json.NewDecoder(resp.Body).Decode(&healthResp); err != nil {
		return false
	}

	return healthResp.Healthy && cm.validPeerID(healthResp.NodeID)
}

func (lock *ClusterLock) active(now time.Time) bool {
	return lock != nil && lock.IsLocked && now.Before(lock.ExpiresAt)
}

// The caller holds state.mu. Pending attempts are checked separately because
// they have no deadline until the router operation finishes.
func (state *ServiceState) restartBlockedUntilLocked(cooldownMinutes int) time.Time {
	until := state.PeerCooldownUntil
	if state.NextRetryAt.After(until) {
		until = state.NextRetryAt
	}
	if !state.LastRestartAttempt.IsZero() {
		end := state.LastRestartAttempt.Add(time.Duration(cooldownMinutes) * time.Minute)
		if end.After(until) {
			until = end
		}
	}
	return until
}

func (cm *ClusterManager) restartBlockedLocked(now time.Time) bool {
	return cm.state.PendingRestart != nil || now.Before(cm.state.restartBlockedUntilLocked(cm.config.RestartCooldownMinutes))
}

// TryAcquireLock requires a majority of the fixed membership, including this
// node. A health check may exclude a peer from contact, never from the quorum.
func (cm *ClusterManager) TryAcquireLock(reason string, downSites []string) (bool, error) {
	if !cm.config.ClusterEnabled {
		return true, nil
	}
	cm.mu.Lock()
	defer cm.mu.Unlock()

	if err := cm.ctx.Err(); err != nil {
		return false, err
	}
	if cm.leaseStop != nil && !cm.isLockHeld() {
		cm.releaseLocks()
	}
	if !cm.reserveLocalLock(reason) {
		return false, fmt.Errorf("local lock held or restart delayed")
	}
	request := LockRequest{
		NodeID: cm.config.NodeID, LeaseID: cm.localLease, Reason: reason,
		DownSites: append([]string(nil), downSites...), Timestamp: time.Now(),
	}
	peers := cm.snapshotNodes()
	for _, address := range cm.config.ClusterNodes {
		node := peers[address]
		if !node.IsHealthy && !node.LastHealthCheck.IsZero() && !cm.checkNodeHealth(address) {
			continue
		}
		cm.lockedPeers = append(cm.lockedPeers, address)
	}
	if err := cm.confirmLease(request); err != nil {
		cm.releaseLocks()
		return false, err
	}
	stop := make(chan struct{})
	cm.leaseStop = stop
	cm.workers.Go(func() { cm.renewLease(request, stop) })
	LogInfo("✅ Cluster lock acquired successfully")
	return true, nil
}

// The caller holds cm.mu. Require a distinct vote from each contacted peer,
// and cap local authority at the earliest conservative peer deadline.
func (cm *ClusterManager) confirmLease(request LockRequest) error {
	required := (len(cm.config.ClusterNodes)+1)/2 + 1
	if len(cm.lockedPeers)+1 < required {
		cm.lockedPeers = nil
		return fmt.Errorf("cluster quorum unavailable: need %d nodes", required)
	}
	deadline := request.Timestamp.Add(time.Duration(cm.config.ClusterLockTimeoutSeconds) * time.Second)
	voters := map[string]bool{cm.config.NodeID: true}
	for i, address := range cm.lockedPeers {
		node, until, err := cm.requestLockFromNode(address, request)
		if err != nil || voters[node] {
			if !request.Renewal {
				// Include the failed request, which may have lost its response.
				cm.lockedPeers = cm.lockedPeers[:i+1]
			}
			if err != nil {
				return fmt.Errorf("requesting lock from %s: %w", address, err)
			}
			return fmt.Errorf("duplicate cluster voter %q", node)
		}
		voters[node] = true
		if until.Before(deadline) {
			deadline = until
		}
	}

	cm.state.mu.Lock()
	lock := cm.state.ClusterLock
	now := time.Now()
	if !lock.active(now) || lock.LeaseID != request.LeaseID || lock.LockedBy != cm.config.NodeID || !now.Before(deadline) {
		cm.state.mu.Unlock()
		return fmt.Errorf("local reservation expired or lost while requesting peer locks")
	}
	lock.RestartInProgress = true
	lock.ExpiresAt = deadline
	cm.state.mu.Unlock()
	if err := cm.saveVote(); err != nil {
		return err
	}
	cm.state.mu.Lock()
	defer cm.state.mu.Unlock()
	if cm.ctx.Err() != nil || cm.state.ClusterLock != lock || !lock.active(time.Now()) {
		return fmt.Errorf("lease no longer valid")
	}
	cm.authorizedUntil = deadline
	return nil
}

// A voter must remember its grant across a service restart.
func (cm *ClusterManager) saveVote() error {
	if cm.config.StateFilePath == "" {
		return nil
	}
	return SaveState(cm.state, cm.config.StateFilePath)
}

// Keep short leases alive during power-loss delays and post-restart verification.
// A peer that stops hearing from the owner still expires the lock independently.
func (cm *ClusterManager) renewLease(request LockRequest, stop <-chan struct{}) {
	interval := time.Duration(cm.config.ClusterLockTimeoutSeconds) * time.Second / 3
	// Peers may use the minimum configured timeout of 30 seconds.
	if interval <= 0 || interval > 10*time.Second {
		interval = 10 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-cm.ctx.Done():
			return
		case <-ticker.C:
			if !cm.refreshLease(request, stop) {
				return
			}
		}
	}
}

func (cm *ClusterManager) refreshLease(request LockRequest, stop <-chan struct{}) bool {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if cm.leaseStop != stop || !cm.isLockHeld() {
		return false
	}
	request.Timestamp = time.Now()
	request.Renewal = true
	if err := cm.confirmLease(request); err != nil {
		LogWarn("Cluster lock renewal failed: %v", err)
		// Stop authorizing commands without allowing another restart while
		// an already issued command is still being verified.
		cm.revokeAuthority()
		return false
	}
	return true
}

// ReleaseLock releases the cluster lock, including peers whose health has changed.
func (cm *ClusterManager) ReleaseLock() error {
	if !cm.config.ClusterEnabled {
		return nil
	}
	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.releaseLocks()
	return nil
}

// The caller holds cm.mu. Also used for rolling back partial acquisitions.
func (cm *ClusterManager) releaseLocks() {
	cm.revokeAuthority()
	var cooldownEnd time.Time
	if cm.leaseStop != nil {
		// Propagate only an actual attempt under this lease. An acquisition
		// rollback or a canceled restart must not start a cooldown.
		cm.state.mu.RLock()
		lock, attempt := cm.state.ClusterLock, cm.state.LastRestartAttempt
		if lock != nil && lock.LeaseID == cm.localLease && lock.LockedBy == cm.config.NodeID &&
			cm.state.PendingRestart == nil && !attempt.IsZero() && !attempt.Before(lock.LockedAt) {
			cooldownEnd = attempt.Add(time.Duration(cm.config.RestartCooldownMinutes) * time.Minute)
		}
		cm.state.mu.RUnlock()
		close(cm.leaseStop)
		cm.leaseStop = nil
	}
	// Stop cancels cm.ctx before cleanup. Give all peers one shared timeout
	// so a slow release cannot delay another peer's cooldown past its lease.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(cm.ctx), clusterHTTPClient.Timeout)
	var releases sync.WaitGroup
	for _, address := range cm.lockedPeers {
		releases.Go(func() {
			if err := cm.releaseLockOnNode(ctx, address, cooldownEnd); err != nil {
				LogWarn("Failed to release lock on node %s: %v", address, err)
			}
		})
	}
	releases.Wait()
	cancel()
	cm.lockedPeers = nil
	cm.releaseLocalLock()
}

// Start with a provisional local reservation. A concurrent contender with a
// smaller ID can win the tie until we have collected our peer votes.
func (cm *ClusterManager) reserveLocalLock(reason string) bool {
	cm.state.mu.Lock()
	defer cm.state.mu.Unlock()
	now := time.Now()
	if cm.state.ClusterLock.active(now) || cm.restartBlockedLocked(now) {
		return false
	}
	cm.localLease = rand.Text()
	cm.state.ClusterLock = &ClusterLock{
		LeaseID: cm.localLease, IsLocked: true, LockedBy: cm.config.NodeID,
		LockedAt: now, ExpiresAt: now.Add(time.Duration(cm.config.ClusterLockTimeoutSeconds) * time.Second),
		LockReason: reason,
	}
	return true
}

func (cm *ClusterManager) revokeAuthority() {
	cm.state.mu.Lock()
	cm.authorizedUntil = time.Time{}
	cm.state.mu.Unlock()
}

func (cm *ClusterManager) releaseLocalLock() {
	cm.state.mu.Lock()
	lock := cm.state.ClusterLock
	released := lock != nil && cm.localLease != "" && lock.LeaseID == cm.localLease && lock.LockedBy == cm.config.NodeID
	if released {
		cm.state.ClusterLock = nil
	}
	cm.state.mu.Unlock()
	if released {
		if err := cm.saveVote(); err != nil {
			LogWarn("Failed to save cluster lock release: %v", err)
		}
	}
}

// Measure the timeout from before the request to avoid clock skew and ensure
// time spent waiting on the network cannot extend a grant.
func (cm *ClusterManager) requestLockFromNode(nodeURL string, request LockRequest) (string, time.Time, error) {
	data, err := json.Marshal(request)
	if err != nil {
		return "", time.Time{}, err
	}
	req, err := http.NewRequestWithContext(cm.ctx, http.MethodPost, nodeURL+"/lock/acquire", bytes.NewReader(data))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	sent := time.Now()
	resp, err := clusterHTTPClient.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("acquire failed with status: %d", resp.StatusCode)
	}
	var reply LockResponse
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to decode response: %w", err)
	}
	if !reply.Success || !reply.Locked || reply.LockedBy != request.NodeID ||
		reply.LeaseID != request.LeaseID || !cm.validPeerID(reply.NodeID) || reply.LeaseSeconds <= 0 ||
		int64(reply.LeaseSeconds) > (1<<63-1)/int64(time.Second) {
		return "", time.Time{}, fmt.Errorf("peer did not confirm lock ownership")
	}
	return reply.NodeID, sent.Add(time.Duration(reply.LeaseSeconds) * time.Second), nil
}

type lockRelease struct {
	NodeID          string `json:"node_id"`
	LeaseID         string `json:"lease_id"`
	CooldownSeconds int64  `json:"cooldown_seconds,omitempty"`
}

// releaseLockOnNode reports a relative delay to avoid comparing clocks.
func (cm *ClusterManager) releaseLockOnNode(ctx context.Context, nodeURL string, cooldownEnd time.Time) error {
	request := lockRelease{NodeID: cm.config.NodeID, LeaseID: cm.localLease}
	if remaining := time.Until(cooldownEnd); remaining > 0 {
		request.CooldownSeconds = int64((remaining-1)/time.Second) + 1
	}

	data, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("failed to marshal request: %v", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, nodeURL+"/lock/release", bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("creating release request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := clusterHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("release failed with status: %d", resp.StatusCode)
	}
	var reply APIResponse
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return fmt.Errorf("failed to decode release response: %w", err)
	}
	if !reply.Success {
		return fmt.Errorf("peer did not confirm lock release")
	}

	return nil
}

// HTTP Handlers

func (cm *ClusterManager) handleHealth(w http.ResponseWriter, r *http.Request) {
	response := HealthCheckResponse{
		NodeID:        cm.config.NodeID,
		Healthy:       true,
		Uptime:        time.Since(cm.state.ServiceStartTime).Seconds(),
		RestartActive: cm.isRestartActive(),
		LockHeld:      cm.isLockHeld(),
		Timestamp:     time.Now(),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func (cm *ClusterManager) handleStatus(w http.ResponseWriter, r *http.Request) {
	var nodes map[string]*ClusterNode
	if cm.config.ClusterEnabled {
		nodes = cm.snapshotNodes()
	}

	cm.state.mu.RLock()
	response := StatusResponse{
		NodeID:             cm.config.NodeID,
		ServiceUptime:      time.Since(cm.state.ServiceStartTime).Seconds(),
		TotalRestarts:      cm.state.TotalRestarts,
		LastRestartTime:    cm.state.LastSuccessfulRestart,
		PowerLossSuspected: cm.state.PowerLossSuspected,
		Sites:              cm.state.SiteStates,
		ClusterEnabled:     cm.config.ClusterEnabled,
		ClusterNodes:       nodes,
		RestartHistory:     cm.state.recentRestartsLocked(10),
	}
	if cm.state.ClusterLock.active(time.Now()) {
		response.ClusterLock = cm.state.ClusterLock
	}
	data, err := json.Marshal(response)
	cm.state.mu.RUnlock()
	if err != nil {
		http.Error(w, "Failed to encode status", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (cm *ClusterManager) handleLockAcquire(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var request LockRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	if !cm.validPeerID(request.NodeID) {
		http.Error(w, "Invalid peer node ID", http.StatusBadRequest)
		return
	}

	if cm.ctx.Err() != nil {
		http.Error(w, "Cluster stopping", http.StatusServiceUnavailable)
		return
	}
	cm.state.mu.Lock()
	now := time.Now()
	if !request.Renewal && cm.restartBlockedLocked(now) {
		cm.state.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(LockResponse{NodeID: cm.config.NodeID, Message: "Restart pending or delayed"})
		return
	}
	lock := cm.state.ClusterLock
	// Never resurrect an expired lease or let a stale request from the same
	// node take over a newer lease. Resolve only provisional local ties.
	active := lock.active(now)
	if request.Renewal && !active {
		cm.state.mu.Unlock()
		http.Error(w, "Lease expired", http.StatusConflict)
		return
	}
	canAcquire := !active
	if active && request.Renewal {
		canAcquire = request.LeaseID != "" && lock.LeaseID == request.LeaseID && lock.LockedBy == request.NodeID
	} else if active {
		canAcquire = !lock.RestartInProgress && lock.LockedBy == cm.config.NodeID && request.NodeID < cm.config.NodeID
	}
	previous := lock
	if canAcquire {
		started := now
		if request.Renewal {
			started = lock.LockedAt
		}
		lock = &ClusterLock{
			LeaseID: request.LeaseID, IsLocked: true, LockedBy: request.NodeID, LockedAt: started,
			ExpiresAt:  now.Add(time.Duration(cm.config.ClusterLockTimeoutSeconds) * time.Second),
			LockReason: request.Reason, RestartInProgress: true,
		}
		cm.state.ClusterLock = lock
	}
	response := LockResponse{
		Success: canAcquire, Locked: true, LockedBy: lock.LockedBy, ExpiresAt: lock.ExpiresAt,
		NodeID: cm.config.NodeID, LeaseID: request.LeaseID, LeaseSeconds: cm.config.ClusterLockTimeoutSeconds,
	}
	cm.state.mu.Unlock()
	if canAcquire {
		if err := cm.saveVote(); err != nil {
			cm.state.mu.Lock()
			if cm.state.ClusterLock == lock {
				cm.state.ClusterLock = previous
			}
			cm.state.mu.Unlock()
			LogError("Failed to persist peer lock: %v", err)
			http.Error(w, "Unable to persist lock", http.StatusServiceUnavailable)
			return
		}
	}
	if canAcquire {
		response.Message = "Lock granted"
	} else {
		response.Message = fmt.Sprintf("Lock held by %s until %s", response.LockedBy, formatTimestamp(response.ExpiresAt))
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func (cm *ClusterManager) handleLockRelease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var request lockRelease
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	nodeID := request.NodeID
	if !cm.validPeerID(nodeID) {
		http.Error(w, "Invalid peer node ID", http.StatusBadRequest)
		return
	}

	// Release lock if held by requesting node
	cm.state.mu.Lock()
	now, lock := time.Now(), cm.state.ClusterLock
	if lock.active(now) && (lock.LockedBy != nodeID || lock.LeaseID != request.LeaseID) {
		cm.state.mu.Unlock()
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "Lock held by another node", Timestamp: time.Now()})
		return
	}
	// A repeated, expired, or legacy release cannot extend the delay.
	if lock.active(now) && request.LeaseID != "" && request.CooldownSeconds > 0 {
		seconds := request.CooldownSeconds
		if limit := int64(cm.config.RestartCooldownMinutes) * 60; seconds > limit {
			seconds = limit
		}
		until := now.Add(time.Duration(seconds) * time.Second)
		if seconds > 0 && until.After(cm.state.PeerCooldownUntil) {
			cm.state.PeerCooldownUntil = until
		}
	}
	cm.state.ClusterLock = nil
	cm.state.mu.Unlock()
	if err := cm.saveVote(); err != nil {
		http.Error(w, "Unable to persist lock release", http.StatusServiceUnavailable)
		return
	}

	response := APIResponse{
		Success:   true,
		Message:   "Lock released",
		Timestamp: time.Now(),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func (cm *ClusterManager) handleLockStatus(w http.ResponseWriter, r *http.Request) {
	cm.state.mu.RLock()

	var response LockResponse
	if cm.state.ClusterLock.active(time.Now()) {
		response.Locked = true
		response.LockedBy = cm.state.ClusterLock.LockedBy
		response.ExpiresAt = cm.state.ClusterLock.ExpiresAt
		response.Message = fmt.Sprintf("Locked by %s", cm.state.ClusterLock.LockedBy)
	} else {
		response.Locked = false
		response.Message = "Lock available"
	}

	cm.state.mu.RUnlock()
	response.Success = true

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// Helper methods

func (cm *ClusterManager) isRestartActive() bool {
	cm.state.mu.RLock()
	defer cm.state.mu.RUnlock()

	lock := cm.state.ClusterLock
	return lock.active(time.Now()) && lock.RestartInProgress
}

func (cm *ClusterManager) isLockHeld() bool {
	cm.state.mu.RLock()
	defer cm.state.mu.RUnlock()
	lock := cm.state.ClusterLock
	now := time.Now()
	return cm.ctx.Err() == nil && now.Before(cm.authorizedUntil) && lock.active(now) && lock.RestartInProgress &&
		lock.LockedBy == cm.config.NodeID && cm.localLease != "" && lock.LeaseID == cm.localLease
}

func (cm *ClusterManager) snapshotNodes() map[string]*ClusterNode {
	cm.clusterStatus.mu.RLock()
	defer cm.clusterStatus.mu.RUnlock()
	nodes := make(map[string]*ClusterNode, len(cm.clusterStatus.Nodes))
	for id, node := range cm.clusterStatus.Nodes {
		nodeCopy := *node
		nodes[id] = &nodeCopy
	}
	return nodes
}

// GetClusterStatus returns current cluster status
func (cm *ClusterManager) GetClusterStatus() *ClusterStatus {
	if !cm.config.ClusterEnabled {
		return nil
	}
	status := &ClusterStatus{LocalNode: cm.config.NodeID, Nodes: cm.snapshotNodes()}
	cm.clusterStatus.mu.RLock()
	status.LastUpdated = cm.clusterStatus.LastUpdated
	cm.clusterStatus.mu.RUnlock()

	cm.state.mu.RLock()
	if cm.state.ClusterLock.active(time.Now()) {
		lockCopy := *cm.state.ClusterLock
		status.Lock = &lockCopy
	}
	cm.state.mu.RUnlock()

	return status
}

// Stop stops the cluster manager
func (cm *ClusterManager) Stop() error {
	cm.cancel()
	cm.ReleaseLock()
	cm.workers.Wait()
	if cm.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return cm.httpServer.Shutdown(ctx)
	}
	return nil
}
