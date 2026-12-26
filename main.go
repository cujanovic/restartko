// RestartKO - Network Connectivity Monitor & Router Restart Service
// GitHub: https://github.com/cujanovic/restartko
// License: MIT
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	// Parse command line flags
	configFile := flag.String("config", "config.json", "Path to configuration file")
	testPing := flag.String("test-ping", "", "Test ping a specific site address")
	checkConfig := flag.Bool("check-config", false, "Validate configuration offline and print the effective use_raw_sockets value")
	testRouter := flag.Bool("test-router", false, "Test router restart (dry-run)")
	showStatus := flag.Bool("status", false, "Show current status from state file")
	flag.Parse()
	if flag.NArg() != 0 {
		log.Fatal("Unexpected positional arguments. Use -h to list options.")
	}
	var pingRequested, configSpecified bool
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "test-ping":
			pingRequested = true
		case "config":
			configSpecified = true
		}
	})
	if pingRequested && !validTarget(*testPing) {
		log.Fatal("-test-ping requires an IP address or hostname")
	}

	// A validation-only invocation must never run a network operation.
	modes := 0
	for _, enabled := range []bool{*checkConfig, pingRequested, *testRouter, *showStatus} {
		if enabled {
			modes++
		}
	}
	if modes > 1 {
		log.Fatal("Choose only one of -check-config, -test-ping, -test-router or -status")
	}

	// Standalone ping must also work in a directory without a config file.
	if pingRequested && !configSpecified {
		handleTestPing(*testPing, Config{PingCount: 4, PingTimeoutSeconds: 10})
		return
	}

	if *showStatus {
		handleShowStatus(*configFile)
		return
	}

	// Normal service mode
	log.Printf("🚀 RestartKO - Network Connectivity Monitor & Router Restart Service")
	log.Printf("   GitHub: https://github.com/cujanovic/restartko")
	log.Printf("═══════════════════════════════════════════════════════════════════")

	// Load configuration
	config, err := loadConfig(*configFile)
	if err != nil {
		log.Fatalf("❌ Failed to load configuration: %v", err)
	}

	// Set log level
	SetLogLevel(config.LogLevel)

	// Validate configuration
	if err := ValidateConfig(config); err != nil {
		log.Fatalf("❌ %v", err)
	}

	if *checkConfig {
		fmt.Println(config.UseRawSockets)
		return
	}
	if pingRequested {
		handleTestPing(*testPing, config)
		return
	}

	LogInfo("✅ Configuration loaded and validated successfully")
	LogInfo("   Config file: %s", *configFile)
	LogInfo("   State file: %s", config.StateFilePath)

	// Test router connection if requested
	if *testRouter {
		handleTestRouter(config)
		return
	}

	// Load or initialize state
	state, err := LoadState(config.StateFilePath)
	if err != nil {
		log.Fatalf("Cannot load restart history safely: %v", err)
	}

	// Reconcile the saved state with the current configuration before starting workers.
	sites := make(map[string]*SiteState, len(config.Sites))
	for _, site := range config.Sites {
		saved := state.SiteStates[site.Address]
		if saved == nil {
			saved = &SiteState{}
		}
		saved.Name, saved.Address = site.Name, site.Address
		sites[site.Address] = saved
	}
	state.SiteStates = sites
	state.ServiceStartTime = time.Now()
	state.PowerLossSuspected = false
	state.PowerLossDetectedAt = time.Time{}

	// Create monitor
	monitor := NewMonitor(config, state)

	// Setup graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		<-sigChan
		LogInfo("📡 Shutdown signal received...")
		LogInfo("👋 Shutting down gracefully...")

		monitor.Stop()
	}()

	// Start the monitor
	if err := monitor.Start(); err != nil {
		log.Fatalf("❌ Failed to start monitor: %v", err)
	}
}

// handleTestPing tests pinging a specific site
func handleTestPing(address string, config Config) {
	fmt.Printf("🏓 Testing ping to: %s\n", address)
	fmt.Println("═══════════════════════════════════════")

	site := Site{
		Name:    address,
		Address: address,
	}

	result := PingSiteWithDNS(site, config.PingCount, config.PingTimeoutSeconds, nil, config.UseRawSockets)

	fmt.Printf("\nResults:\n")
	fmt.Printf("  Success: %v\n", result.reachable())
	fmt.Printf("  Latency: %.2f ms\n", result.Latency)
	fmt.Printf("  Packet Loss: %d%%\n", result.PacketLoss)

	if result.Error != nil {
		fmt.Printf("  Error: %v\n", result.Error)
	}

	if result.reachable() {
		fmt.Println("\n✅ Ping successful!")
	} else {
		fmt.Println("\n❌ Ping failed!")
		os.Exit(1)
	}
}

// handleTestRouter tests router restart connection
func handleTestRouter(config Config) {
	fmt.Printf("🔧 Testing router connection: %s (%s)\n", config.Router.Address, config.Router.Type)
	fmt.Println("═══════════════════════════════════════════")
	fmt.Println("\n⚠️  WARNING: This is a DRY-RUN test.")
	fmt.Println("   The router will NOT actually be restarted.")
	fmt.Println("   This only tests authentication and connectivity.")
	fmt.Println()

	// For HTTP routers, test login
	if config.Router.Type == "generic_http" {
		fmt.Println("Testing HTTP login...")

		client, err := newRouterHTTPClient(config.Router)
		if err != nil {
			log.Fatal(err)
		}
		defer client.CloseIdleConnections()

		if err := loginRouterHTTP(client, config.Router); err != nil {
			fmt.Printf("❌ Login test FAILED: %v\n", err)
			os.Exit(1)
		}

		fmt.Println("✅ Login test PASSED!")
		fmt.Println("\nRouter configuration appears to be correct.")
		fmt.Println("You can now run the service in normal mode.")
	} else if config.Router.Type == "ssh" {
		if err := connectRouterSSH(config.Router, nil); err != nil {
			fmt.Printf("❌ SSH login test FAILED: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("✅ SSH login test PASSED!")
	}
}

// handleShowStatus shows current status from state file
func handleShowStatus(configFile string) {
	config, err := loadConfig(configFile)
	if err != nil {
		log.Fatalf("❌ Failed to load configuration: %v", err)
	}

	state, err := readState(config.StateFilePath, false)
	if err != nil {
		log.Fatalf("❌ Failed to load state: %v", err)
	}

	fmt.Println("📊 RestartKO Status")
	fmt.Println("═══════════════════════════════════════════════")
	fmt.Printf("\nService:\n")
	if !state.ServiceStartTime.IsZero() {
		if state.LastShutdownTime.After(state.ServiceStartTime) {
			fmt.Printf("  Stopped at: %s\n", formatTimestamp(state.LastShutdownTime))
		} else if !state.LastSaveTime.Before(state.ServiceStartTime) {
			fmt.Printf("  Uptime at last save: %s\n", formatDuration(state.LastSaveTime.Sub(state.ServiceStartTime)))
		}
	}
	fmt.Printf("  Last save: %s\n", formatTimestamp(state.LastSaveTime))
	fmt.Printf("  Total Restarts: %d\n", state.TotalRestarts)
	fmt.Printf("  Last Restart: %s\n", formatTimestamp(state.LastSuccessfulRestart))
	fmt.Printf("  Consecutive Failures: %d\n", state.ConsecutiveRestartFails)

	if state.PendingRestart != nil {
		fmt.Printf("  Unverified attempt started at: %s\n", formatTimestamp(state.PendingRestart.Timestamp))
	} else if state.NextRetryAt.After(time.Now()) {
		fmt.Printf("  Earliest retry: %s\n", formatTimestamp(state.NextRetryAt))
	}

	if state.PowerLossSuspected {
		fmt.Printf("  Power Loss: SUSPECTED (at %s)\n", formatTimestamp(state.PowerLossDetectedAt))
	}

	if state.ClusterLock.active(time.Now()) {
		fmt.Printf("\nCluster Lock:\n")
		fmt.Printf("  Locked: YES\n")
		fmt.Printf("  Locked By: %s\n", state.ClusterLock.LockedBy)
		fmt.Printf("  Expires: %s\n", formatTimestamp(state.ClusterLock.ExpiresAt))
	}

	fmt.Printf("\nSites (%d):\n", len(state.SiteStates))
	for addr, siteState := range state.SiteStates {
		status := "UP"
		if siteState.LastCheckTime.IsZero() {
			status = "UNKNOWN"
		} else if siteState.IsDown {
			status = "DOWN"
		}

		fmt.Printf("  [%s] %s (%s)\n", status, siteState.Name, addr)

		if siteState.IsDown && !siteState.DownSince.IsZero() {
			fmt.Printf("      Down Since: %s (%s)\n",
				formatTimestamp(siteState.DownSince),
				formatDuration(time.Since(siteState.DownSince)))
		}
	}

	if len(state.RestartHistory) > 0 {
		fmt.Printf("\nRecent Restart History (last 5):\n")
		recentRestarts := GetRecentRestarts(state, 5)
		for i := len(recentRestarts) - 1; i >= 0; i-- {
			r := recentRestarts[i]
			status := "✓"
			if !r.Success || !r.VerificationOK {
				status = "✗"
			}
			fmt.Printf("  %s %s - %s (duration: %s, verified: %v)\n",
				status, formatTimestamp(r.Timestamp), r.Reason,
				formatDuration(r.Duration), r.VerificationOK)
			if r.Error != "" {
				fmt.Printf("     Error: %s\n", r.Error)
			}
		}
	}

	fmt.Println()
}
