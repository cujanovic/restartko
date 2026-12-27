package main

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestLoadConfigDefaults(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.json")
	data := `{"sites":[{"name":"one","address":"192.0.2.1"},{"name":"two","address":"192.0.2.2"}],
	"router":{"type":"ssh","address":"192.0.2.3","username":"user","password":"pass","restart_command":"reboot"},
	"log_successful_pings":false,"cluster_enabled":true,"node_id":"a","cluster_api_port":9090}`
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Router.Port != 22 || *cfg.LogSuccessfulPings || cfg.ClusterAPIListen != "0.0.0.0:9090" || cfg.PingIntervalSeconds != 30 {
		t.Error("did not apply missing settings or preserve explicit false")
	}
}

func TestValidateConfig(t *testing.T) {
	for name, modify := range map[string]func(*Config){
		"invalid method":       func(c *Config) { c.Router.RestartMethod = "DELETE" },
		"invalid login URL":    func(c *Config) { c.Router.LoginURL = "bad" },
		"invalid restart port": func(c *Config) { c.Router.RestartURL = "http://router:65536/reboot" },
		"missing uptime URL":   func(c *Config) { c.Router.UptimeCheckEnabled = true },
		"invalid token regex":  func(c *Config) { c.Router.CSRFEnabled = true; c.Router.CSRFTokenPattern = "(" },
		"GET login side effect": func(c *Config) {
			c.Router.LoginMethod, c.Router.RestartMethod = "GET", "GET"
			c.Router.LoginURL = c.Router.RestartURL
		},
		"GET token side effect": func(c *Config) { c.Router.CSRFEnabled = true; c.Router.RestartMethod = "GET" },
		"telnet stub":           func(c *Config) { c.Router.Type = "telnet" },
		"duplicate hostname":    func(c *Config) { c.Sites[0].Address = "GOOGLE.COM."; c.Sites[1].Address = "google.com" },
		"invalid port":          func(c *Config) { c.Router.Type = "ssh"; c.Router.Port = 65536 },
		"repeated peer": func(c *Config) {
			c.ClusterEnabled = true
			c.ClusterNodes = []string{"http://peer", "http://PEER:80/"}
		},
		"broken stagger": func(c *Config) {
			c.ClusterEnabled = true
			c.ClusterNodes = []string{"http://peer:8080"}
			c.ClusterStaggerSeconds = 15
			c.ClusterAllNodeIDs = []string{"a", "a"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadConfig("config.json")
			if err != nil {
				t.Fatal(err)
			}
			if err := ValidateConfig(cfg); err != nil {
				t.Fatal(err)
			}
			modify(&cfg)
			if ValidateConfig(cfg) == nil {
				t.Error("accepted invalid config")
			}
		})
	}
}

func TestLegacyOptionalDefaults(t *testing.T) {
	file := filepath.Join(t.TempDir(), "example.json")
	data := `{"state_file_path":"","state_save_interval_seconds":0,"log_successful_pings":null,
		"restart_grace_period_seconds":0,"restart_wait_seconds":0,"post_restart_ping_count":0,
		"power_loss_restart_delay_minutes":0,"cluster_lock_timeout_seconds":0,
		"cluster_health_check_seconds":0,"router":{"login_method":"","restart_method":"","timeout_seconds":0}}`
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if c.StateFilePath != "./state.json" || c.StateSaveIntervalSeconds != 30 || c.LogSuccessfulPings == nil || !*c.LogSuccessfulPings ||
		c.RestartGracePeriodSeconds != 60 || c.RestartWaitSeconds != 180 || c.PostRestartPingCount != 3 || c.PowerLossRestartDelayMinutes != 0 ||
		c.ClusterLockTimeoutSeconds != 300 || c.ClusterHealthCheckSeconds != 10 || c.Router.LoginMethod != "POST" || c.Router.RestartMethod != "POST" || c.Router.TimeoutSeconds != 30 {
		t.Error("legacy zero-valued options were not restored to their original defaults")
	}
}

func TestStatePathAliasingConfig(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "config.json")
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(base, alias); err != nil {
		t.Skip(err)
	}
	data, err := json.Marshal(Config{StateFilePath: filepath.Join(alias, "config.json")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Error("allowed a state path pointing at config.json")
	}
}

func TestStatePathThroughSymlinkParent(t *testing.T) {
	dir := t.TempDir()
	deep := filepath.Join(dir, "nested", "deep")
	if err := os.MkdirAll(deep, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(deep, filepath.Join(dir, "link")); err != nil {
		t.Skip(err)
	}
	filename := filepath.Join(dir, "nested", "config.json")
	// The OS resolves link before "..". filepath.Clean would drop both.
	alias := filepath.Join(dir, "link") + "/../config.json"
	data, err := json.Marshal(Config{StateFilePath: alias})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(filename); err == nil || !strings.Contains(err.Error(), "overwrite") {
		t.Fatalf("state could overwrite the configuration: %v", err)
	}
}

func TestOptionalClusterMembership(t *testing.T) {
	c, err := loadConfig("config.json")
	if err != nil {
		t.Fatal(err)
	}
	c.ClusterEnabled, c.NodeID = true, "one"
	c.ClusterAPIPort, c.ClusterAPIListen = 8080, ":8080"
	c.ClusterStaggerSeconds = 0
	c.ClusterNodes = []string{"http://peer:8080"}
	for _, ids := range [][]string{nil, {"two", "one"}} {
		c.ClusterAllNodeIDs = ids
		if err := ValidateConfig(c); err != nil {
			t.Errorf("valid membership %v rejected: %v", ids, err)
		}
	}
	for _, ids := range [][]string{{"one"}, {"one", "one"}, {"other", "two"}, {"one", " "}} {
		c.ClusterAllNodeIDs = ids
		if err := ValidateConfig(c); err == nil || !strings.Contains(err.Error(), "cluster_all_node_ids") {
			t.Errorf("invalid membership %v accepted", ids)
		}
	}
}

func TestDurationLimits(t *testing.T) {
	c, err := loadConfig("config.json")
	if err != nil {
		t.Fatal(err)
	}
	c.RestartCooldownMinutes = math.MaxInt
	if err := ValidateConfig(c); err == nil || !strings.Contains(err.Error(), "restart_cooldown_minutes") {
		t.Error("accepted a wrapped cooldown")
	}
	if strconv.IntSize == 64 {
		c.PingIntervalSeconds = math.MaxInt
		c.StateSaveIntervalSeconds = math.MaxInt
		c.Router.TimeoutSeconds = math.MaxInt
		c.PostRestartPingCount = math.MaxInt
		c.ClusterEnabled = true
		c.ClusterHealthCheckSeconds = math.MaxInt
		err := ValidateConfig(c)
		for _, key := range []string{"ping_interval_seconds", "state_save_interval_seconds", "cluster_health_check_seconds", "router.timeout_seconds", "post_restart_ping_count"} {
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("accepted a wrapped %s", key)
			}
		}
	}
}

func TestTargetAddresses(t *testing.T) {
	for _, addr := range []string{"127.0.0.1", "2001:db8::1", "router.local.", "alpha-beta", "xn--bcher-kva.example"} {
		if !validTarget(addr) {
			t.Errorf("rejected %q", addr)
		}
	}
	for _, addr := range []string{"0.0.0.0", "::", "::ffff:0.0.0.0", "999.0.0.1", "http://example.org", "host:8080", "host with spaces", "one..two", ".", "abc?x", "foo#bar"} {
		if validTarget(addr) {
			t.Errorf("accepted %q", addr)
		}
	}
}

func TestHTTPDestinations(t *testing.T) {
	for _, endpoint := range []string{"http://0.0.0.0/", "http://[::]/", "http://::1/", "http://2001:db8::1/"} {
		if validHTTPURL(endpoint) {
			t.Errorf("accepted invalid HTTP destination %s", endpoint)
		}
	}
	c := RouterConfig{RestartURL: "http://[::1]/restart", RestartMethod: "GET"}
	if !targetsGETRestart("http://[0:0:0:0:0:0:0:1]:080/restart", c) {
		t.Error("missed equivalent IPv6 restart URL")
	}
	c.RestartURL = "http://router.local/restart"
	if !targetsGETRestart("http://router.local.:080/restart", c) {
		t.Error("missed equivalent hostname restart URL")
	}
}

func TestGETRestartURLCannotBeUsedForProbes(t *testing.T) {
	c, err := loadConfig("config.json")
	if err != nil {
		t.Fatal(err)
	}
	c.Router.RestartURL = "http://router/reboot?mode=now&id=1"
	c.Router.RestartMethod = "GET"
	for _, endpoint := range []string{c.Router.RestartURL, "http://ROUTER:80/%72eboot?id=1&mode=now#section", "http://router/reboot?mode=now&id=1&extra=value"} {
		c.Router.CSRFEnabled = true
		c.Router.CSRFTokenURL = endpoint
		if err := ValidateConfig(c); err == nil || !strings.Contains(err.Error(), "csrf_token_url") {
			t.Error("allowed token fetch to reboot the router")
		}
		c.Router.CSRFEnabled = false
		c.Router.UptimeCheckEnabled = true
		c.Router.UptimeCheckURL = endpoint
		if err := ValidateConfig(c); err == nil || !strings.Contains(err.Error(), "uptime_check_url") {
			t.Error("allowed uptime check to reboot the router")
		}
	}
	c.Router.UptimeCheckURL = "http://router/reboot?mode=status&id=1"
	if err := ValidateConfig(c); err != nil {
		t.Error(err)
	}
}
