package main

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestFailedVerificationCountsTowardRetryLimit(t *testing.T) {
	state := NewServiceState()
	start := time.Now().Add(-time.Hour)
	RecordRestartAttempt(state, RestartRecord{Timestamp: start, Success: true, VerificationOK: true})
	RecordRestartAttempt(state, RestartRecord{Timestamp: start.Add(time.Minute), Error: "login failed"})
	RecordRestartAttempt(state, RestartRecord{Timestamp: start.Add(2 * time.Minute), Success: true})
	if state.ConsecutiveRestartFails != 2 || !state.LastSuccessfulRestart.Equal(start) {
		t.Errorf("failures = %d, last verified restart = %v", state.ConsecutiveRestartFails, state.LastSuccessfulRestart)
	}
	if ok, _ := CanAttemptRestart(state, 1, 2); ok {
		t.Error("allowed a restart after the retry limit")
	}
	RecordRestartAttempt(state, RestartRecord{Timestamp: time.Now(), Success: true, VerificationOK: true})
	if state.ConsecutiveRestartFails != 0 || state.TotalRestarts != 4 {
		t.Error("verified restart did not reset the failure count")
	}
}

func TestSiteStatusMatchesPacketLossThreshold(t *testing.T) {
	state := NewServiceState()
	site := Site{Address: "test"}
	for _, loss := range []int{100, 50, 49} {
		UpdateSiteState(state, site, PingResult{Success: loss < 100, PacketLoss: loss}, false)
		s := state.SiteStates[site.Address]
		if s.IsDown != (loss >= 50) || s.DownSince.IsZero() == s.IsDown {
			t.Errorf("at %d%% loss, got %+v", loss, s)
		}
	}
}

func TestLoadPartialState(t *testing.T) {
	for _, raw := range []string{`{}`, `{"site_states":null}`, `{"site_states":{"bad":null}}`} {
		path := filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		state, err := LoadState(path)
		if err != nil {
			t.Fatal(err)
		}
		if state.SiteStates == nil || len(state.SiteStates) != 0 {
			t.Errorf("unsafe site map after loading %s", raw)
		}
	}
}

func TestConcurrentStateSaves(t *testing.T) {
	state := NewServiceState()
	path := filepath.Join(t.TempDir(), "state.json")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Go(func() {
			RecordRestartAttempt(state, RestartRecord{Timestamp: time.Now()})
			if err := SaveState(state, path); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalRestarts != 16 || len(got.RestartHistory) != 16 || got.LastSaveTime.IsZero() {
		t.Errorf("lost persisted data, got %d attempts, %d records", got.TotalRestarts, len(got.RestartHistory))
	}
}

func TestFailedSaveDoesNotChangeTimestamp(t *testing.T) {
	state := NewServiceState()
	if err := SaveState(state, filepath.Join(t.TempDir(), "missing", "state.json")); err == nil || !state.LastSaveTime.IsZero() {
		t.Fatal("unsuccessful write was reported as a save")
	}
}

func TestRecentRestartsAreIndependent(t *testing.T) {
	state := NewServiceState()
	sites := []string{"primary"}
	for i := 0; i < 25; i++ {
		RecordRestartAttempt(state, RestartRecord{Timestamp: time.Now(), DownSites: sites})
	}
	sites[0] = "changed"
	records := GetRecentRestarts(state, 30)
	if len(records) != 20 || records[0].DownSites[0] != "primary" || len(GetRecentRestarts(state, -1)) != 0 {
		t.Fatal("incorrect persisted history or count limit")
	}
	records[0].DownSites[0] = "changed"
	if state.RestartHistory[0].DownSites[0] != "primary" {
		t.Error("caller mutated stored record")
	}
}

func TestStatusReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if _, err := readState(path, false); err == nil {
		t.Error("missing state reported as running")
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readState(path, false); err == nil {
		t.Error("corrupted state reported as running")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("status query removed damaged state")
	}
	if _, err := LoadState(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".corrupted"); err != nil {
		t.Fatal("startup did not preserve damaged state")
	}
}

func TestCorruptStateKeepsPreviousBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	for _, raw := range []string{"{", "null"} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadState(path); err != nil {
			t.Fatal(err)
		}
	}
	backups, err := filepath.Glob(path + ".corrupted*")
	if err != nil || len(backups) != 2 {
		t.Fatalf("expected two backups, got %v", backups)
	}
	first, err := os.ReadFile(path + ".corrupted")
	if err != nil || string(first) != "{" {
		t.Fatal("overwrote prior backup")
	}
}
