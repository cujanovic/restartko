package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func testMonitor(t *testing.T) *Monitor {
	t.Helper()
	m := NewMonitor(Config{
		Sites: []Site{
			{Address: "backup", Priority: 10, VerificationOnly: true},
			{Address: "primary", Priority: 100},
			{Address: "alternate", Priority: 80, VerificationOnly: true},
		},
		PingCount: 1, PostRestartPingCount: 5, VerificationSiteCount: 1,
		RestartWaitSeconds: 10, RestartGracePeriodSeconds: 1,
		RestartCooldownMinutes: 2, RestartMaxRetries: 2, RestartRetryDelayMinutes: 1,
		StateFilePath: filepath.Join(t.TempDir(), "state.json"),
	}, NewServiceState())
	m.ping = func(Site, int) PingResult { return PingResult{PacketLoss: 100} }
	m.restart = func(RouterConfig) RestartResult { return RestartResult{Success: true} }
	return m
}

func TestIndependentVerification(t *testing.T) {
	for _, outcome := range []PingResult{{Success: true}, {Error: os.ErrPermission}} {
		m := testMonitor(t)
		var checked []string
		m.ping = func(s Site, count int) PingResult {
			checked = append(checked, s.Address)
			if s.Address == "primary" {
				return PingResult{PacketLoss: 100}
			}
			return outcome
		}
		m.checkSite(m.config.Sites[1], m.getVerificationSites())
		if m.state.TotalRestarts != 0 || !slices.Equal(checked, []string{"primary", "alternate"}) {
			t.Fatalf("unexpected restart or wrong sites checked: %v", checked)
		}
	}
}

func TestOutageRetryLimitAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := testMonitor(t)
		primary := m.config.Sites[1]
		sites := m.getVerificationSites()
		attempts := make(chan time.Time, 10)
		m.restart = func(RouterConfig) RestartResult {
			attempts <- time.Now()
			return RestartResult{Success: true}
		}
		m.checkSite(primary, sites)
		synctest.Wait()
		if len(attempts) != 1 || m.state.ConsecutiveRestartFails != 1 {
			t.Fatal("expected a single unverified attempt")
		}
		if !m.state.SiteStates["alternate"].IsDown {
			t.Fatal("verification-only site status not recorded")
		}
		time.Sleep(time.Minute)
		m.checkSite(primary, sites)
		if len(attempts) != 1 {
			t.Fatal("ordinary check bypassed cooldown")
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if len(attempts) != 2 || m.state.ConsecutiveRestartFails != 2 {
			t.Fatalf("unexpected retry count: %d", len(attempts))
		}
		time.Sleep(10 * time.Minute)
		m.checkSite(primary, sites)
		if len(attempts) != 2 {
			t.Fatal("exceeded retry limit")
		}
		first, second := <-attempts, <-attempts
		if second.Sub(first) < 2*time.Minute {
			t.Fatal("scheduled retry bypassed cooldown")
		}
		m.ping = func(Site, int) PingResult { return PingResult{Success: true} }
		m.checkSite(primary, sites)
		if m.state.ConsecutiveRestartFails != 0 {
			t.Fatal("recovery left subsequent outages locked out")
		}
		m.Stop()
		m.workers.Wait()
	})
}

func TestRecoveryCancelsRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := testMonitor(t)
		m.config.RestartRetryDelayMinutes = 10
		m.restart = func(RouterConfig) RestartResult { return RestartResult{Error: os.ErrPermission} }
		primary := m.config.Sites[1]
		m.checkSite(primary, m.getVerificationSites())
		synctest.Wait()
		time.Sleep(3 * time.Minute)
		saved, err := LoadState(m.config.StateFilePath)
		if err != nil {
			t.Fatal(err)
		}
		if allowed, _ := CanAttemptRestart(saved, 2, 2); allowed || saved.TotalRestarts != 1 {
			t.Fatal("retry delay or failed attempt lost across service restart")
		}
		m.checkSite(primary, m.getVerificationSites())
		if m.state.TotalRestarts != 1 {
			t.Fatal("ordinary check bypassed pending retry")
		}
		m.ping = func(Site, int) PingResult { return PingResult{Success: true} }
		m.checkSite(primary, m.getVerificationSites())
		m.ping = func(Site, int) PingResult { return PingResult{PacketLoss: 100} }
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		if m.state.TotalRestarts != 1 || !m.state.NextRetryAt.IsZero() {
			t.Fatal("stale timer restarted router after recovery")
		}
		m.Stop()
		m.workers.Wait()
	})
}

func TestGracePeriodAndShutdown(t *testing.T) {
	for _, stop := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			m := testMonitor(t)
			m.config.RestartGracePeriodSeconds = 60
			start := time.Now()
			m.ping = func(site Site, _ int) PingResult {
				return PingResult{Success: site.Address == "primary" && time.Since(start) >= time.Minute}
			}
			m.workers.Go(func() { m.checkSite(m.config.Sites[1], m.getVerificationSites()) })
			synctest.Wait()
			if stop {
				m.Stop()
				m.Stop()
			}
			m.workers.Wait()
			if m.state.TotalRestarts != 0 || (stop && time.Since(start) > 0) {
				t.Fatal("did not cancel during grace period")
			}
		})
	}
}

func TestRestartVerificationThreshold(t *testing.T) {
	for _, tc := range []struct {
		count, up int
		success   bool
	}{{2, 1, true}, {3, 1, false}, {3, 2, true}} {
		seen := 0
		result := verifyRestartSuccess(make([]Site, tc.count), Config{VerificationSiteCount: tc.count}, nil, func(Site) PingResult {
			seen++
			return PingResult{Success: seen <= tc.up}
		})
		if result != tc.success {
			t.Errorf("%d/%d reachable: got %v", tc.up, tc.count, result)
		}
	}
}

func TestMonitorDrainsWorkersBeforeFinalSave(t *testing.T) {
	m := testMonitor(t)
	m.config.Sites = []Site{{Address: "192.0.2.1"}, {Address: "192.0.2.2", VerificationOnly: true}}
	m.config.PingIntervalSeconds = 30
	m.config.StateSaveIntervalSeconds = 30
	started, finish := make(chan struct{}), make(chan struct{})
	m.ping = func(site Site, _ int) PingResult {
		close(started)
		<-finish
		return PingResult{PacketLoss: 100}
	}
	done := make(chan error, 1)
	go func() { done <- m.Start() }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("monitor did not start")
	}
	m.Stop()
	close(finish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	saved, err := LoadState(m.config.StateFilePath)
	if err != nil {
		t.Fatal(err)
	}
	site := saved.SiteStates["192.0.2.1"]
	if site == nil || !site.IsDown || saved.LastShutdownTime.Before(site.LastCheckTime) || saved.TotalRestarts != 0 {
		t.Error("final state missed the last probe or restarted during shutdown")
	}
}

func TestClusterStagger(t *testing.T) {
	m := NewMonitor(Config{ClusterEnabled: true, ClusterNodes: []string{"http://a", "http://b"},
		ClusterAllNodeIDs: []string{"c", "a", "b"}, NodeID: "c", ClusterStaggerSeconds: 20}, NewServiceState())
	if offset := m.calculateClusterStagger(); offset != 13 {
		t.Fatalf("offset = %d, want 13", offset)
	}
}

func TestLostStateWriteBlocksRestart(t *testing.T) {
	m := testMonitor(t)
	m.config.StateFilePath = filepath.Join(t.TempDir(), "missing", "state.json")
	m.restart = func(RouterConfig) RestartResult {
		t.Fatal("sent a command without persisting the attempt")
		return RestartResult{}
	}
	m.performRestart("sites_down", []string{"primary", "alternate"})
	if m.state.PendingRestart != nil || m.state.TotalRestarts != 0 || !m.state.LastRestartAttempt.IsZero() {
		t.Fatal("failed reservation incorrectly consumed an attempt")
	}
}

func TestCrashDuringRestartRetainsRetryLimit(t *testing.T) {
	m := testMonitor(t)
	m.config.RestartMaxRetries = 1
	m.restart = func(RouterConfig) RestartResult {
		saved, err := LoadState(m.config.StateFilePath)
		if err != nil {
			t.Fatal(err)
		}
		if saved.TotalRestarts != 1 || saved.ConsecutiveRestartFails != 1 || saved.PendingRestart != nil ||
			len(saved.RestartHistory) != 1 || saved.RestartHistory[0].Error == "" {
			t.Fatal("an interrupted restart was lost")
		}
		if allowed, _ := CanAttemptRestart(saved, 0, 1); allowed {
			t.Fatal("crash bypassed attempt limit")
		}
		if err := SaveState(saved, m.config.StateFilePath); err != nil {
			t.Fatal(err)
		}
		again, err := LoadState(m.config.StateFilePath)
		if err != nil || again.TotalRestarts != 1 {
			t.Fatal("counted an interrupted attempt twice")
		}
		return RestartResult{Error: os.ErrPermission}
	}
	m.performRestart("sites_down", []string{"primary", "alternate"})
	final, err := LoadState(m.config.StateFilePath)
	if err != nil || final.TotalRestarts != 1 || final.RestartHistory[0].Error != os.ErrPermission.Error() {
		t.Fatal("final result did not replace pending restart")
	}
}

func TestCanceledRestartAccounting(t *testing.T) {
	for _, dispatched := range []bool{false, true} {
		m := testMonitor(t)
		previous := time.Now().Add(-time.Hour)
		RecordRestartAttempt(m.state, RestartRecord{Timestamp: previous})
		retry := previous.Add(time.Minute)
		m.state.NextRetryAt = retry
		m.restart = func(RouterConfig) RestartResult {
			m.Stop()
			err := context.Canceled
			if !dispatched {
				err = errors.Join(err, errRestartNotSent)
			}
			return RestartResult{Error: err}
		}
		m.performRestart("sites_down", []string{"primary", "alternate"})
		saved, err := LoadState(m.config.StateFilePath)
		if err != nil {
			t.Fatal(err)
		}
		if dispatched {
			if saved.TotalRestarts != 2 || saved.ConsecutiveRestartFails != 2 || !saved.LastRestartAttempt.After(previous) {
				t.Fatal("cancellation after dispatch lost the attempt")
			}
		} else if saved.TotalRestarts != 1 || saved.ConsecutiveRestartFails != 1 ||
			!saved.LastRestartAttempt.Equal(previous) || !saved.NextRetryAt.Equal(retry) {
			t.Fatal("cancellation before dispatch changed retry state")
		}
	}
}

func TestChangedPriorityInvalidatesPendingRetry(t *testing.T) {
	m := testMonitor(t)
	defer m.Stop()
	RecordRestartAttempt(m.state, RestartRecord{Timestamp: time.Now(), DownSites: []string{"alternate", "primary"}})
	m.state.NextRetryAt = time.Now().Add(time.Minute)
	m.config.Sites[0].Priority = 110
	m.restoreRetry()
	if m.restartCoordinator.retryCancel != nil {
		t.Fatal("restored a retry that would bypass the new priority order")
	}
}

func TestRestorePendingRetryAndStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := testMonitor(t)
		record := RestartRecord{Timestamp: time.Now(), DownSites: []string{"primary", "alternate"}}
		RecordRestartAttempt(m.state, record)
		m.state.NextRetryAt = time.Now().Add(4 * time.Minute)
		if err := SaveState(m.state, m.config.StateFilePath); err != nil {
			t.Fatal(err)
		}
		saved, err := LoadState(m.config.StateFilePath)
		if err != nil {
			t.Fatal(err)
		}
		m.state = saved
		m.restoreRetry()
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if len(GetRecentRestarts(m.state, 5)) != 1 {
			t.Fatal("retried early")
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if len(GetRecentRestarts(m.state, 5)) != 2 {
			t.Fatal("missed persisted retry deadline")
		}
		m.Stop()
		m.workers.Wait()
	})
}

func TestNoRestartWithHealthyPrimaryOutsideSample(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := testMonitor(t)
		m.config.Sites[0].VerificationOnly = false
		m.config.PingIntervalSeconds = 30
		primary := m.config.Sites[1]
		m.workers.Go(func() { m.checkSite(primary, m.getVerificationSites()) })
		synctest.Wait()
		UpdateSiteState(m.state, m.config.Sites[0], PingResult{Success: true}, false)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(GetRecentRestarts(m.state, 5)) != 0 {
			t.Fatal("ignored evidence of connectivity during grace period")
		}
		time.Sleep(time.Minute)
		m.checkSite(primary, m.getVerificationSites())
		if len(GetRecentRestarts(m.state, 5)) != 1 {
			t.Fatal("stale success suppressed a confirmed outage")
		}
		m.Stop()
		m.workers.Wait()
	})
}

func TestStaleFailureHistoryCanRecover(t *testing.T) {
	m := testMonitor(t)
	for range m.config.RestartMaxRetries {
		RecordRestartAttempt(m.state, RestartRecord{Timestamp: time.Now(), DownSites: []string{"removed-from-config"}})
	}
	m.ping = func(Site, int) PingResult { return PingResult{Success: true} }
	m.checkSite(m.config.Sites[1], m.getVerificationSites())
	if m.state.ConsecutiveRestartFails != 0 {
		t.Fatal("removed sites caused permanent lockout")
	}
}

func TestLocalProbeFailureDoesNotRestart(t *testing.T) {
	m := testMonitor(t)
	m.ping = func(s Site, _ int) PingResult {
		if s.Address == "primary" {
			return PingResult{PacketLoss: 100}
		}
		return PingResult{Error: &net.OpError{Op: "listen", Err: syscall.EMFILE}}
	}
	m.checkSite(m.config.Sites[1], m.getVerificationSites())
	if m.state.TotalRestarts != 0 || m.state.SiteStates["alternate"] != nil {
		t.Fatal("local socket failure treated as a confirmed outage")
	}
}

func TestPrimaryRecoveryDuringGraceRecheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := testMonitor(t)
		defer m.Stop()
		m.config.PingIntervalSeconds = 30
		m.config.Sites[2].VerificationOnly = false
		primary, alternate := m.config.Sites[1], m.config.Sites[2]
		sites := m.getVerificationSites()
		// Hold the second check of the alternate while its primary loop
		// gets a reply. The older failure must lose to this recovery.
		checking, resume := make(chan struct{}), make(chan struct{})
		calls := 0
		m.ping = func(site Site, _ int) PingResult {
			if site.Address == alternate.Address {
				calls++
				switch calls {
				case 2:
					close(checking)
					<-resume
				case 3:
					return PingResult{Success: true}
				}
			}
			return PingResult{PacketLoss: 100}
		}
		m.workers.Go(func() { m.checkSite(primary, sites) })
		<-checking
		m.checkSite(alternate, sites)
		close(resume)
		synctest.Wait()
		if m.state.SiteStates[alternate.Address].IsDown || m.state.TotalRestarts != 0 || m.state.PendingRestart != nil {
			t.Fatal("late failure overrode a successful primary probe")
		}

		// A subsequent failure can change status, but the recent success
		// still rules out a restart for one monitoring interval.
		m.probe(alternate, 1)
		if !m.state.SiteStates[alternate.Address].IsDown || !m.healthyPrimary() {
			t.Fatal("lost fresh proof of connectivity")
		}
		time.Sleep(30 * time.Second)
		if m.healthyPrimary() {
			t.Fatal("stale success still blocking restart")
		}
	})
}

func TestRecoveryDespiteConcurrentVerificationOrLocalError(t *testing.T) {
	for _, address := range []string{"primary", "alternate"} {
		t.Run(address, func(t *testing.T) {
			m := testMonitor(t)
			defer m.Stop()
			m.config.VerificationSiteCount = 2
			for range m.config.RestartMaxRetries {
				RecordRestartAttempt(m.state, RestartRecord{
					Timestamp: time.Now().Add(-time.Hour), DownSites: []string{"primary", "alternate", "backup"},
				})
			}
			m.ping = func(site Site, _ int) PingResult {
				if site.Address == "backup" {
					return PingResult{Error: os.ErrPermission}
				}
				return PingResult{Success: site.Address == address}
			}
			if address == "primary" {
				// A verification of another primary already owns the mutex.
				m.restartCoordinator.verificationMu.Lock()
				defer m.restartCoordinator.verificationMu.Unlock()
			}
			m.checkSite(m.config.Sites[1], m.getVerificationSites())
			if m.state.ConsecutiveRestartFails != 0 {
				t.Fatal("confirmed recovery did not release the retry limit")
			}
		})
	}
}

func TestPreRestartSuccessCannotClearLaterFailure(t *testing.T) {
	m := testMonitor(t)
	defer m.Stop()
	started, finish := make(chan struct{}), make(chan struct{})
	m.ping = func(Site, int) PingResult {
		close(started)
		<-finish
		return PingResult{Success: true}
	}
	done := make(chan PingResult, 1)
	go func() { done <- m.probe(m.config.Sites[1], 1) }()
	<-started
	RecordRestartAttempt(m.state, RestartRecord{Timestamp: time.Now(), DownSites: []string{"primary", "alternate"}})
	close(finish)
	if result := <-done; !result.inconclusive() || m.state.ConsecutiveRestartFails != 1 || len(m.state.SiteStates) != 0 {
		t.Fatal("late pre-restart reply changed the new outage")
	}
}
