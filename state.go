package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// NewServiceState creates a new service state
func NewServiceState() *ServiceState {
	return &ServiceState{
		ServiceStartTime:        time.Now(),
		SiteStates:              make(map[string]*SiteState),
		RestartHistory:          make([]RestartRecord, 0),
		ClusterLock:             nil,
		ConsecutiveRestartFails: 0,
	}
}

// SaveState saves the service state to disk
func SaveState(state *ServiceState, path string) error {
	if path == "" {
		return fmt.Errorf("state file path is empty")
	}

	// Serialize snapshots through rename so an older save cannot overwrite a newer one.
	state.saveMu.Lock()
	defer state.saveMu.Unlock()
	return saveStateLocked(state, path)
}

// Reserve an attempt before contacting the router. A concurrent periodic save
// must see either the complete reservation or the previous state on failure.
func reserveRestart(state *ServiceState, path string, record RestartRecord, retryAt time.Time) (undo func(), err error) {
	state.saveMu.Lock()
	defer state.saveMu.Unlock()

	state.mu.Lock()
	if state.PendingRestart != nil {
		state.mu.Unlock()
		return nil, fmt.Errorf("restart already pending")
	}
	previousAttempt, previousRetry := state.LastRestartAttempt, state.NextRetryAt
	state.PendingRestart = &record
	state.LastRestartAttempt = record.Timestamp
	state.NextRetryAt = retryAt
	state.mu.Unlock()

	undo = func() {
		state.mu.Lock()
		if state.PendingRestart == &record {
			state.PendingRestart = nil
			state.LastRestartAttempt, state.NextRetryAt = previousAttempt, previousRetry
		}
		state.mu.Unlock()
	}
	if err := saveStateLocked(state, path); err != nil {
		undo()
		return nil, err
	}
	return undo, nil
}

// The caller holds saveMu through the atomic rename.
func saveStateLocked(state *ServiceState, path string) error {
	state.mu.RLock()
	snapshot := struct {
		*ServiceState
		LastSaveTime time.Time `json:"last_save_time"`
	}{state, time.Now()}
	data, err := json.MarshalIndent(snapshot, "", "  ")
	state.mu.RUnlock()
	if err != nil {
		return fmt.Errorf("failed to marshal state: %w", err)
	}

	// Keep symlink/.. components intact so the rename stays on the same filesystem.
	dir, name := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, name+".tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temp state file: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	if writeErr == nil {
		writeErr = tmp.Sync()
	}
	closeErr := tmp.Close()
	if writeErr != nil {
		return fmt.Errorf("failed to write temp state file: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("failed to close temp state file: %w", closeErr)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("failed to rename state file: %w", err)
	}
	state.mu.Lock()
	state.LastSaveTime = snapshot.LastSaveTime
	state.mu.Unlock()
	LogDebug("State saved to %s", path)
	return nil
}

// LoadState loads the service state from disk
func LoadState(filepath string) (*ServiceState, error) {
	return readState(filepath, true)
}

// A status query must never rename a damaged file or invent a fresh service.
func readState(filepath string, recoverState bool) (*ServiceState, error) {
	if filepath == "" {
		return nil, fmt.Errorf("state file path is empty")
	}

	data, err := os.ReadFile(filepath)
	if err != nil {
		if recoverState && os.IsNotExist(err) {
			LogInfo("No previous state file found, starting fresh")
			return NewServiceState(), nil
		}
		return nil, fmt.Errorf("failed to read state file: %w", err)
	}

	// Check if file is empty
	if recoverState && len(data) == 0 {
		LogWarn("State file is empty, starting fresh")
		return NewServiceState(), nil
	}

	var state *ServiceState
	err = json.Unmarshal(data, &state)
	if err == nil && state == nil {
		err = errors.New("state must be a JSON object")
	}
	if err != nil {
		if !recoverState {
			return nil, fmt.Errorf("invalid state file: %w", err)
		}
		// Preserve earlier backups and never overwrite a file we could not back up.
		backupPath := filepath + ".corrupted"
		if _, err := os.Lstat(backupPath); err == nil {
			backupPath += fmt.Sprintf(".%d", time.Now().UnixNano())
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("checking state backup: %w", err)
		}
		if err := os.Rename(filepath, backupPath); err != nil {
			return nil, fmt.Errorf("backing up damaged state: %w", err)
		}
		LogWarn("Corrupted state file backed up to: %s", backupPath)
		return NewServiceState(), nil
	}

	if state.SiteStates == nil {
		state.SiteStates = make(map[string]*SiteState)
	}
	for addr, site := range state.SiteStates {
		if site == nil {
			delete(state.SiteStates, addr)
		}
	}
	if !state.ClusterLock.active(time.Now()) {
		state.ClusterLock = nil
	}

	if recoverState && state.PendingRestart != nil {
		// The process may have died after sending the command. Count it once
		// and keep its retry deadline even when no verification was recorded.
		record := *state.PendingRestart
		record.Error = "service stopped before restart verification completed"
		record.Success, record.VerificationOK = false, false
		retryAt := state.NextRetryAt
		RecordRestartAttempt(state, record)
		state.NextRetryAt = retryAt
		LogWarn("Unfinished restart attempt counted toward the retry limit")
	}
	LogInfo("State loaded from %s (last save: %s)", filepath, formatTimestamp(state.LastSaveTime))
	return state, nil
}

// DetectPowerLoss checks if there was a power loss based on state
func DetectPowerLoss(state *ServiceState, config *Config) bool {
	return detectPowerLoss(context.Background(), state, config)
}

func detectPowerLoss(ctx context.Context, state *ServiceState, config *Config) bool {
	state.mu.RLock()
	started := state.ServiceStartTime
	lastSeen := state.LastShutdownTime
	// An abrupt shutdown leaves only the last periodic save.
	if state.LastSaveTime.After(lastSeen) {
		lastSeen = state.LastSaveTime
	}
	state.mu.RUnlock()

	grace := time.Duration(config.PowerLossGracePeriodMinutes) * time.Minute
	timeSinceShutdown := started.Sub(lastSeen)
	if lastSeen.IsZero() || time.Since(started) > grace || timeSinceShutdown < grace {
		return false
	}

	// Check router uptime to distinguish between power loss and manual service restart
	// If router has been up longer than the service downtime, it's just a service restart
	routerUptime, _, err := getRouterUptimeContext(ctx, config.Router)
	LogInfo("Power loss check: service downtime=%v, router uptime=%v, err=%v",
		timeSinceShutdown, routerUptime, err)

	if err == nil {
		// Router uptime is available
		if routerUptime > timeSinceShutdown {
			// Router has been up longer than service was down
			// This means only the service was restarted, not the router/power
			LogInfo("✅ Router uptime (%v) > service downtime (%v) - NOT a power loss (manual service restart)",
				routerUptime, timeSinceShutdown)
			return false
		}
		// Router uptime is less than service downtime - likely a power loss
		LogWarn("⚠️ Router uptime (%v) < service downtime (%v) - likely power loss",
			routerUptime, timeSinceShutdown)
		return true
	}

	// Could not get router uptime - skip power loss detection to avoid false positives
	// This happens when:
	// 1. uptime_check_enabled is false
	// 2. Router doesn't support uptime checking
	// 3. HTML parsing failed
	LogInfo("⚠️ Router uptime unavailable (err=%v) - skipping power loss detection to avoid false positives", err)
	LogInfo("✅ Manual service restarts will proceed without delay (enable uptime_check for power loss detection)")
	return false
}

// RecordEvent logs a monitoring event to systemd journal (like ping-monitor)
func RecordEvent(state *ServiceState, event EventRecord) {
	// Events are logged to systemd journal, not saved in state (like ping-monitor)
	switch event.EventType {
	case EventSiteDown:
		LogWarn("Event: %s - %s", event.EventType, event.Message)
	case EventSiteUp:
		LogInfo("Event: %s - %s (duration: %s)", event.EventType, event.Message, formatDuration(event.Duration))
	case EventRestartStarted, EventRestartCompleted:
		LogInfo("Event: %s - %s", event.EventType, event.Message)
	case EventRestartFailed:
		LogError("Event: %s - %s", event.EventType, event.Message)
	default:
		LogDebug("Event: %s - %s", event.EventType, event.Message)
	}
}

// UpdateSiteState updates the minimal persistent state for a site (like ping-monitor)
func UpdateSiteState(state *ServiceState, site Site, pingResult PingResult, logSuccessfulPings bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.updateSiteStateLocked(site, pingResult, logSuccessfulPings)
}

func (state *ServiceState) updateSiteStateLocked(site Site, pingResult PingResult, logSuccessfulPings bool) {
	if state.SiteStates == nil {
		state.SiteStates = make(map[string]*SiteState)
	}
	siteState := state.SiteStates[site.Address]
	if siteState == nil {
		siteState = &SiteState{
			Name:    site.Name,
			Address: site.Address,
		}
		state.SiteStates[site.Address] = siteState
	}

	now := time.Now()
	siteState.LastCheckTime = now

	if pingResult.reachable() {
		siteState.lastSuccess = now
		siteState.successes++
		// Log successful pings only if enabled in config
		if logSuccessfulPings {
			if pingResult.Latency > 0 {
				LogInfo("✓ %s - latency: %.2fms, packet loss: %d%%",
					getSiteDisplayName(site), pingResult.Latency, pingResult.PacketLoss)
			} else {
				// Edge case: successful ping but no latency data
				LogInfo("✓ %s - up (no latency data)", getSiteDisplayName(site))
			}
		}

		// If site was down, record recovery
		if siteState.IsDown {
			downtime := time.Since(siteState.DownSince)
			siteState.IsDown = false
			siteState.DownSince = time.Time{}

			// Log recovery to systemd journal
			LogInfo("🟢 RECOVERY: %s is now UP (was down for %s, latency: %.2fms)",
				getSiteDisplayName(site), formatDuration(downtime), pingResult.Latency)
		}
	} else {
		// Log failed ping to systemd journal
		LogWarn("✗ %s - ping failed (packet loss: %d%%)",
			getSiteDisplayName(site), pingResult.PacketLoss)

		// If site just went down, record it
		if !siteState.IsDown {
			siteState.IsDown = true
			siteState.DownSince = now

			// Log down alert to systemd journal (use same severity as ping failures)
			LogWarn("🔴 DOWN: %s is now DOWN (packet loss: %d%%)",
				getSiteDisplayName(site), pingResult.PacketLoss)
		}
	}
}

// CanAttemptRestart checks if we can attempt a restart based on state
func CanAttemptRestart(state *ServiceState, cooldownMinutes int, maxRetries int) (bool, string) {
	state.mu.RLock()
	defer state.mu.RUnlock()

	if state.PendingRestart != nil {
		return false, "restart already pending"
	}
	// Check if we've exceeded max consecutive failures
	if state.ConsecutiveRestartFails >= maxRetries {
		return false, fmt.Sprintf("max consecutive restart failures reached (%d/%d)",
			state.ConsecutiveRestartFails, maxRetries)
	}

	if until := state.restartBlockedUntilLocked(cooldownMinutes); time.Now().Before(until) {
		return false, fmt.Sprintf("restart delayed until %s", formatTimestamp(until))
	}

	return true, "restart allowed"
}

// RecordRestartAttempt records a restart attempt in the state
func RecordRestartAttempt(state *ServiceState, record RestartRecord) {
	state.mu.Lock()
	defer state.mu.Unlock()

	state.recordRestartLocked(record)
}

// The caller holds state.mu through updating the retry deadline.
func (state *ServiceState) recordRestartLocked(record RestartRecord) {
	state.LastRestartAttempt = record.Timestamp
	state.PendingRestart = nil
	state.TotalRestarts++
	state.NextRetryAt = time.Time{}

	if record.Success && record.VerificationOK {
		state.LastSuccessfulRestart = record.Timestamp
		state.ConsecutiveRestartFails = 0 // Reset on success
	} else {
		state.ConsecutiveRestartFails++
	}

	// Add to history
	record.DownSites = append([]string(nil), record.DownSites...)
	state.RestartHistory = append(state.RestartHistory, record)

	// Keep only last 20 restart records
	if len(state.RestartHistory) > 20 {
		state.RestartHistory = state.RestartHistory[len(state.RestartHistory)-20:]
	}
}

// GetRecentRestarts returns the most recent restart records
func GetRecentRestarts(state *ServiceState, count int) []RestartRecord {
	state.mu.RLock()
	defer state.mu.RUnlock()

	return state.recentRestartsLocked(count)
}

// The caller holds state.mu for reading.
func (state *ServiceState) recentRestartsLocked(count int) []RestartRecord {
	if count <= 0 || len(state.RestartHistory) == 0 {
		return []RestartRecord{}
	}

	if count > len(state.RestartHistory) {
		count = len(state.RestartHistory)
	}

	// Return last N records
	start := len(state.RestartHistory) - count
	records := make([]RestartRecord, count)
	copy(records, state.RestartHistory[start:])
	for i := range records {
		records[i].DownSites = append([]string(nil), records[i].DownSites...)
	}

	return records
}
