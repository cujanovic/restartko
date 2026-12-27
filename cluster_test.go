package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func testCluster(id string, peers ...string) *ClusterManager {
	return NewClusterManager(Config{ClusterEnabled: true, NodeID: id, ClusterNodes: peers,
		ClusterHealthCheckSeconds: 5, ClusterLockTimeoutSeconds: 60}, NewServiceState())
}

func lockRequest(t *testing.T, handler http.HandlerFunc, node string) LockResponse {
	t.Helper()
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"node_id":"`+node+`"}`)))
	var response LockResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response
}

func TestPeerLockExclusionAndRelease(t *testing.T) {
	cm := testCluster("local")
	defer cm.Stop()
	grant := lockRequest(t, cm.handleLockAcquire, "owner")
	if !grant.Success || !grant.Locked || grant.LockedBy != "owner" || !grant.ExpiresAt.After(time.Now()) {
		t.Errorf("incomplete lock grant: %+v", grant)
	}
	lockRequest(t, cm.handleLockRelease, "other")
	if lockRequest(t, cm.handleLockAcquire, "other").Success {
		t.Fatal("gave a second peer the same lock")
	}
	if ok, _ := cm.TryAcquireLock("local outage", nil); ok {
		t.Fatal("local restart allowed while peer holds lock")
	}
	lockRequest(t, cm.handleLockRelease, "owner")
	if ok, err := cm.TryAcquireLock("local outage", nil); !ok || err != nil {
		t.Fatalf("lock unavailable after release: %v", err)
	}
}

func TestExpiredLockNotReported(t *testing.T) {
	cm := testCluster("local")
	cm.state.ClusterLock = &ClusterLock{IsLocked: true, LockedBy: "old", ExpiresAt: time.Now().Add(-time.Minute)}
	if lockRequest(t, cm.handleLockStatus, "").Locked {
		t.Error("expired lock reported as held")
	}
}

func TestClusterRollback(t *testing.T) {
	first := testCluster("first")
	second := testCluster("second")
	defer second.Stop()
	if ok, err := second.TryAcquireLock("already restarting", nil); !ok || err != nil {
		t.Fatalf("setting up denial: %v", err)
	}
	local := testCluster("local", mockClusterPeer(t, first), mockClusterPeer(t, second))
	if ok, _ := local.TryAcquireLock("test", nil); ok {
		t.Fatal("ignored a denial before first health check")
	}
	if local.isRestartActive() || first.isRestartActive() || !second.isRestartActive() {
		t.Fatal("failed to roll back partial lock acquisition")
	}
}

func TestLeaseRenewalAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cm := testCluster("local")
		if ok, err := cm.TryAcquireLock("test", nil); err != nil || !ok {
			t.Fatalf("lock failed: %v", err)
		}
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if !cm.isLockHeld() {
			t.Error("lock expired during active restart")
		}
		if err := cm.Stop(); err != nil {
			t.Fatal(err)
		}
		if cm.isLockHeld() {
			t.Error("shutdown leaked a lock")
		}
	})
}

func TestReleaseAfterPeerHealthChange(t *testing.T) {
	peer := testCluster("peer")
	address := mockClusterPeer(t, peer)
	local := testCluster("local", address)
	defer local.Stop()
	local.checkClusterHealth()
	if ok, err := local.TryAcquireLock("test", nil); err != nil || !ok {
		t.Fatalf("lock failed: %v", err)
	}
	if !peer.isRestartActive() {
		t.Fatal("peer unaware of restart")
	}
	local.clusterStatus.mu.Lock()
	local.clusterStatus.Nodes[address].IsHealthy = false
	local.clusterStatus.mu.Unlock()
	if err := local.ReleaseLock(); err != nil {
		t.Fatal(err)
	}
	if peer.isRestartActive() {
		t.Fatal("peer retained lock")
	}
}

func TestStatusDuringUpdates(t *testing.T) {
	cm := testCluster("local", "http://peer")
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; i < 100; i++ {
			RecordRestartAttempt(cm.state, RestartRecord{Timestamp: time.Now()})
			cm.clusterStatus.mu.Lock()
			cm.clusterStatus.Nodes["http://peer"].IsHealthy = i%2 == 0
			cm.clusterStatus.mu.Unlock()
		}
	})
	for i := 0; i < 100; i++ {
		w := httptest.NewRecorder()
		cm.handleStatus(w, httptest.NewRequest(http.MethodGet, "/status", nil))
		var status StatusResponse
		if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		if len(status.RestartHistory) > 10 || status.ClusterNodes["http://peer"] == nil {
			t.Fatal("invalid snapshot")
		}
	}
	wg.Wait()
}

func TestClusterListenFailure(t *testing.T) {
	cm := testCluster("local")
	cm.config.ClusterAPIListen = "invalid-address"
	if err := cm.Start(); err == nil {
		cm.Stop()
		t.Fatal("ignored a failed API listener")
	}
}

func mockClusterPeer(t *testing.T, peer *ClusterManager) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/lock/acquire", peer.handleLockAcquire)
	mux.HandleFunc("/lock/release", peer.handleLockRelease)
	mux.HandleFunc("/health", peer.handleHealth)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server.URL
}

func TestClusterRejectsRedirects(t *testing.T) {
	var redirected atomic.Int32
	other := testCluster("other")
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		switch r.URL.Path {
		case "/health":
			other.handleHealth(w, r)
		case "/lock/acquire":
			other.handleLockAcquire(w, r)
		case "/lock/release":
			other.handleLockRelease(w, r)
		}
	}))
	defer destination.Close()
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer peer.Close()
	local := testCluster("local", peer.URL)
	defer local.Stop()
	if local.checkNodeHealth(peer.URL) {
		t.Error("redirected health check succeeded")
	}
	if ok, _ := local.TryAcquireLock("test", nil); ok || local.isLockHeld() {
		t.Error("redirected vote authorized a restart")
	}
	if err := local.releaseLockOnNode(t.Context(), peer.URL, time.Time{}); err == nil {
		t.Error("redirected release succeeded")
	}
	if n := redirected.Load(); n != 0 {
		t.Fatalf("sent %d requests to an unconfigured endpoint", n)
	}
}

func TestClusterPeerMembership(t *testing.T) {
	peer := testCluster("peer")
	address := mockClusterPeer(t, peer)
	local := testCluster("local", address)
	defer local.Stop()
	local.config.ClusterAllNodeIDs = []string{"local", "expected"}
	if local.checkNodeHealth(address) {
		t.Fatal("unlisted peer reported as healthy")
	}
	if ok, _ := local.TryAcquireLock("test", nil); ok || local.isLockHeld() || peer.isRestartActive() {
		t.Fatal("vote from an unlisted peer was accepted or not rolled back")
	}
	for _, id := range []string{"local", "unknown", " "} {
		for _, handler := range []http.HandlerFunc{local.handleLockAcquire, local.handleLockRelease} {
			w := httptest.NewRecorder()
			handler(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"node_id":"`+id+`"}`)))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("accepted invalid peer ID %q", id)
			}
		}
	}
	local.config.ClusterAllNodeIDs = []string{"local", "peer"}
	if !local.checkNodeHealth(address) {
		t.Fatal("listed peer reported as unhealthy")
	}
	if ok, err := local.TryAcquireLock("test", nil); !ok || err != nil {
		t.Fatalf("listed peer vote rejected: %v", err)
	}
}

func TestClusterRequiresReleaseConfirmation(t *testing.T) {
	local := testCluster("local")
	defer local.Stop()
	for _, body := range []string{`<html>login</html>`, `{"success":false}`, `{}`} {
		peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(body))
		}))
		err := local.releaseLockOnNode(t.Context(), peer.URL, time.Time{})
		peer.Close()
		if err == nil {
			t.Errorf("accepted invalid release reply %q", body)
		}
	}
}

func TestClusterStopReleasesPeersConcurrently(t *testing.T) {
	// Each peer waits for the other to receive its release before replying.
	var received atomic.Int32
	both := make(chan struct{})
	serve := func(peer *ClusterManager) string {
		peer.config.RestartCooldownMinutes = 2
		mux := http.NewServeMux()
		mux.HandleFunc("/lock/acquire", peer.handleLockAcquire)
		mux.HandleFunc("/lock/release", func(w http.ResponseWriter, r *http.Request) {
			if received.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-time.After(2 * time.Second):
				t.Error("one peer's release blocked the other")
			}
			peer.handleLockRelease(w, r)
		})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		return server.URL
	}
	a, b := testCluster("a"), testCluster("b")
	owner := testCluster("owner", serve(a), serve(b))
	owner.config.RestartCooldownMinutes = 2
	if ok, err := owner.TryAcquireLock("test", nil); !ok || err != nil {
		t.Fatalf("lock failed: %v", err)
	}
	RecordRestartAttempt(owner.state, RestartRecord{Timestamp: time.Now(), Success: true, VerificationOK: true})
	if err := owner.Stop(); err != nil {
		t.Fatal(err)
	}
	for _, peer := range []*ClusterManager{a, b} {
		peer.state.mu.RLock()
		released := peer.state.ClusterLock == nil && time.Now().Before(peer.state.PeerCooldownUntil)
		peer.state.mu.RUnlock()
		if !released {
			t.Errorf("shutdown failed to release %s with cooldown", peer.config.NodeID)
		}
	}
}

func TestClusterQuorum(t *testing.T) {
	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer unhealthy.Close()

	isolated := testCluster("isolated", unhealthy.URL)
	defer isolated.Stop()
	isolated.checkClusterHealth()
	if ok, _ := isolated.TryAcquireLock("test", nil); ok || isolated.isRestartActive() {
		t.Fatal("single voter in a two-node cluster should not be authorized")
	}

	peer := testCluster("peer")
	local := testCluster("local", mockClusterPeer(t, peer), unhealthy.URL)
	defer local.Stop()
	local.checkClusterHealth()
	if ok, err := local.TryAcquireLock("test", nil); !ok || err != nil {
		t.Fatalf("healthy majority denied: %v", err)
	}
	if !local.isLockHeld() || !peer.isRestartActive() {
		t.Fatal("missing reservation")
	}
}

func TestSimultaneousClusterAttempts(t *testing.T) {
	// Gate inbound acquisitions until both nodes have reserved their local vote.
	var ready sync.WaitGroup
	ready.Add(2)
	wait := func(cm *ClusterManager) string {
		mux := http.NewServeMux()
		mux.HandleFunc("/lock/acquire", func(w http.ResponseWriter, r *http.Request) {
			ready.Done()
			ready.Wait()
			cm.handleLockAcquire(w, r)
		})
		mux.HandleFunc("/lock/release", cm.handleLockRelease)
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		return server.URL
	}
	a, b := testCluster("a"), testCluster("b")
	defer a.Stop()
	defer b.Stop()
	connect := func(from, to *ClusterManager) {
		address := wait(to)
		from.config.ClusterNodes = []string{address}
		from.clusterStatus.Nodes[address] = &ClusterNode{URL: address}
	}
	connect(a, b)
	connect(b, a)
	var wg sync.WaitGroup
	for _, cm := range []*ClusterManager{a, b} {
		wg.Go(func() { cm.TryAcquireLock("test", nil) })
	}
	wg.Wait()
	if !a.isLockHeld() || b.isLockHeld() || !b.isRestartActive() {
		t.Fatal("simultaneous attempts must elect only one owner")
	}
}

func TestPeerLeaseBoundToAttempt(t *testing.T) {
	peer := testCluster("peer")
	call := func(handler http.HandlerFunc, body string) bool {
		t.Helper()
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		var result LockResponse
		return w.Code == http.StatusOK && json.Unmarshal(w.Body.Bytes(), &result) == nil && result.Success
	}
	first := `{"node_id":"owner","lease_id":"1"}`
	next := `{"node_id":"owner","lease_id":"2"}`
	renew := `{"node_id":"owner","lease_id":"1","renewal":true}`
	if !call(peer.handleLockAcquire, first) || !call(peer.handleLockAcquire, renew) {
		t.Fatal("initial lease or renewal failed")
	}
	if call(peer.handleLockAcquire, next) {
		t.Fatal("new request incorrectly renewed an existing lease")
	}
	if !call(peer.handleLockRelease, first) {
		t.Fatal("valid release denied")
	}
	if call(peer.handleLockAcquire, renew) {
		t.Fatal("expired lease resurrected")
	}
	if !call(peer.handleLockAcquire, next) {
		t.Fatal("second lease denied")
	}
	if call(peer.handleLockRelease, first) || call(peer.handleLockAcquire, renew) || !peer.isRestartActive() {
		t.Fatal("stale request modified a later lease")
	}
}

func TestPeerVoteSurvivesProcessRestart(t *testing.T) {
	peer := testCluster("peer")
	peer.config.StateFilePath = filepath.Join(t.TempDir(), "state.json")
	if !lockRequest(t, peer.handleLockAcquire, "owner").Success {
		t.Fatal("peer denied initial vote")
	}
	saved, err := LoadState(peer.config.StateFilePath)
	if err != nil {
		t.Fatal(err)
	}
	restarted := NewClusterManager(peer.config, saved)
	defer restarted.Stop()
	if !restarted.isRestartActive() || lockRequest(t, restarted.handleLockAcquire, "other").Success {
		t.Fatal("peer forgot an active grant after reloading")
	}
	lockRequest(t, restarted.handleLockRelease, "owner")
	saved, err = LoadState(peer.config.StateFilePath)
	if err != nil || saved.ClusterLock != nil {
		t.Fatalf("persisted stale lock after release: %v", err)
	}
}

func TestLeaseRenewalFailureRevokesAuthority(t *testing.T) {
	peer := testCluster("peer")
	local := testCluster("local", mockClusterPeer(t, peer))
	defer local.Stop()
	if ok, err := local.TryAcquireLock("test", nil); !ok || err != nil {
		t.Fatal(err)
	}
	peer.state.mu.Lock()
	peer.state.ClusterLock = nil
	peer.state.mu.Unlock()
	req := LockRequest{NodeID: local.config.NodeID, LeaseID: local.localLease}
	if local.refreshLease(req, local.leaseStop) || local.isLockHeld() || peer.isRestartActive() {
		t.Fatal("owner kept authority after peer lost the lease")
	}
}

func TestClusterPeerUnavailableDuringRenewal(t *testing.T) {
	peer := testCluster("peer")
	var unavailable atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/lock/acquire", func(w http.ResponseWriter, r *http.Request) {
		if unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		peer.handleLockAcquire(w, r)
	})
	mux.HandleFunc("/lock/release", peer.handleLockRelease)
	mux.HandleFunc("/health", peer.handleHealth)
	server := httptest.NewServer(mux)
	defer server.Close()
	local := testCluster("local", server.URL)
	defer local.Stop()
	local.clusterStatus.Nodes[server.URL].LastHealthCheck = time.Now()
	if ok, err := local.TryAcquireLock("test", nil); !ok || err != nil {
		t.Fatalf("recovered peer should participate: %v", err)
	}
	req := LockRequest{NodeID: local.config.NodeID, LeaseID: local.localLease}
	if !local.refreshLease(req, local.leaseStop) {
		t.Fatal("healthy renewal failed")
	}
	unavailable.Store(true)
	if local.refreshLease(req, local.leaseStop) || local.isLockHeld() {
		t.Fatal("renewal without a quorum kept command authority")
	}
	if !local.isRestartActive() || !peer.isRestartActive() {
		t.Fatal("dropped reservation during restart verification")
	}
	unavailable.Store(false)
	local.ReleaseLock()
	if local.isRestartActive() || peer.isRestartActive() {
		t.Fatal("lost lease leaked reservations after release")
	}
}

func TestClusterUnsavedVoteDenied(t *testing.T) {
	peer := testCluster("peer")
	peer.config.StateFilePath = filepath.Join(t.TempDir(), "missing", "state.json")
	w := httptest.NewRecorder()
	peer.handleLockAcquire(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"node_id":"owner","lease_id":"1"}`)))
	if w.Code != http.StatusServiceUnavailable || peer.isRestartActive() {
		t.Fatal("failed persistence should deny and roll back the vote")
	}
}

func TestClusterCooldownGuardsAllNewReservations(t *testing.T) {
	for name, block := range map[string]func(*ServiceState){
		"pending":  func(s *ServiceState) { s.PendingRestart = &RestartRecord{} },
		"cooldown": func(s *ServiceState) { s.LastRestartAttempt = time.Now() },
		"retry":    func(s *ServiceState) { s.NextRetryAt = time.Now().Add(time.Minute) },
		"peer":     func(s *ServiceState) { s.PeerCooldownUntil = time.Now().Add(time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			cm := testCluster("local")
			cm.config.RestartCooldownMinutes = 5
			defer cm.Stop()
			block(cm.state)
			if ok, _ := cm.TryAcquireLock("test", nil); ok {
				t.Fatal("local restart allowed")
			}
			if lockRequest(t, cm.handleLockAcquire, "other").Success {
				t.Fatal("peer restart allowed")
			}
		})
	}
}

func TestClusterReleasesShareCooldown(t *testing.T) {
	peer := testCluster("peer")
	peer.config.RestartCooldownMinutes = 2
	peer.config.StateFilePath = filepath.Join(t.TempDir(), "state.json")
	owner := testCluster("owner", mockClusterPeer(t, peer))
	owner.config.RestartCooldownMinutes = 5
	defer owner.Stop()
	acquire := func() {
		t.Helper()
		if ok, err := owner.TryAcquireLock("test", nil); !ok || err != nil {
			t.Fatalf("lock failed: %v", err)
		}
	}
	acquire()
	owner.ReleaseLock()
	if !peer.state.PeerCooldownUntil.IsZero() {
		t.Fatal("canceled restart imposed a cooldown")
	}
	acquire()
	RecordRestartAttempt(owner.state, RestartRecord{Timestamp: time.Now(), Success: true, VerificationOK: true})
	// Renewing the same lease must remain possible during the owner's cooldown.
	request := LockRequest{NodeID: owner.config.NodeID, LeaseID: owner.localLease}
	if !owner.refreshLease(request, owner.leaseStop) {
		t.Fatal("could not renew during cooldown")
	}
	owner.ReleaseLock()
	saved, err := LoadState(peer.config.StateFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(saved.PeerCooldownUntil); left <= time.Minute || left > 2*time.Minute {
		t.Fatalf("peer cooldown = %v", left)
	}
	if ok, _ := CanAttemptRestart(saved, 2, 3); ok {
		t.Fatal("peer could immediately take over")
	}
	if lockRequest(t, peer.handleLockAcquire, "other").Success {
		t.Fatal("peer cast another vote during cooldown")
	}
}

func TestPeerCooldownIgnoresStaleRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := testCluster("peer")
		peer.config.RestartCooldownMinutes = 2
		send := func(handler http.HandlerFunc, body string) {
			handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		}
		send(peer.handleLockAcquire, `{"node_id":"owner","lease_id":"fresh"}`)
		peer.state.PendingRestart = &RestartRecord{}
		initial := peer.state.ClusterLock
		send(peer.handleLockAcquire, `{"node_id":"owner","lease_id":"fresh","renewal":true}`)
		if peer.state.ClusterLock == initial {
			t.Fatal("pending flag prevented active lease renewal")
		}
		peer.state.PendingRestart = nil
		send(peer.handleLockRelease, `{"node_id":"owner","lease_id":"stale","cooldown_seconds":60}`)
		if !peer.state.PeerCooldownUntil.IsZero() || !peer.isRestartActive() {
			t.Fatal("stale release modified lease")
		}
		release := `{"node_id":"owner","lease_id":"fresh","cooldown_seconds":10}`
		send(peer.handleLockRelease, release)
		time.Sleep(5 * time.Second)
		send(peer.handleLockRelease, release)
		if left := time.Until(peer.state.PeerCooldownUntil); left != 5*time.Second {
			t.Fatalf("remaining delay %v", left)
		}
		time.Sleep(5 * time.Second)
		if !lockRequest(t, peer.handleLockAcquire, "other").Success {
			t.Fatal("cooldown did not expire")
		}
	})
}
