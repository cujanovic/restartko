package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config represents the configuration structure
type Config struct {
	// Monitoring settings
	PingIntervalSeconds   int `json:"ping_interval_seconds"`
	PingCount             int `json:"ping_count"`
	PingTimeoutSeconds    int `json:"ping_timeout_seconds"`
	VerificationSiteCount int `json:"verification_site_count"` // Number of other sites to check when one is down

	// Restart settings
	RestartCooldownMinutes    int `json:"restart_cooldown_minutes"`     // Minimum time between restart attempts
	RestartGracePeriodSeconds int `json:"restart_grace_period_seconds"` // Wait time before restart to allow router self-recovery
	RestartWaitSeconds        int `json:"restart_wait_seconds"`         // Wait time after restart before verification
	RestartMaxRetries         int `json:"restart_max_retries"`          // Max consecutive restart attempts
	RestartRetryDelayMinutes  int `json:"restart_retry_delay_minutes"`  // Delay between retry attempts
	PostRestartPingCount      int `json:"post_restart_ping_count"`      // Number of verification pings after restart

	// Cluster settings
	ClusterEnabled            bool     `json:"cluster_enabled"`
	NodeID                    string   `json:"node_id"`              // Unique identifier for this node
	ClusterNodes              []string `json:"cluster_nodes"`        // List of other node URLs (http://ip:port)
	ClusterAllNodeIDs         []string `json:"cluster_all_node_ids"` // Optional peer validation, required for staggering with peers
	ClusterAPIPort            int      `json:"cluster_api_port"`
	ClusterAPIListen          string   `json:"cluster_api_listen"`
	ClusterLockTimeoutSeconds int      `json:"cluster_lock_timeout_seconds"` // How long a lock is valid
	ClusterHealthCheckSeconds int      `json:"cluster_health_check_seconds"` // How often to check other nodes
	ClusterStaggerSeconds     int      `json:"cluster_stagger_seconds"`      // Stagger ping checks across cluster nodes (0=disabled)

	// State persistence
	StateFilePath            string `json:"state_file_path"`
	StateSaveIntervalSeconds int    `json:"state_save_interval_seconds"`

	// Power loss handling
	PowerLossGracePeriodMinutes  int `json:"power_loss_grace_period_minutes"`  // Time to wait after startup before assuming power loss
	PowerLossRestartDelayMinutes int `json:"power_loss_restart_delay_minutes"` // Extra delay after detected power loss

	// DNS caching
	DNSCacheTTLMinutes int `json:"dns_cache_ttl_minutes"` // How long to cache DNS resolutions

	// Raw sockets
	UseRawSockets bool `json:"use_raw_sockets"` // Use raw sockets for ICMP (requires privileges)

	// Logging
	LogLevel           string `json:"log_level"`                      // debug, info, warn, error
	LogSuccessfulPings *bool  `json:"log_successful_pings,omitempty"` // Log successful ping results (default: true)

	// Sites to monitor
	Sites []Site `json:"sites"`

	// Router configuration
	Router RouterConfig `json:"router"`
}

// Site represents a site to monitor
type Site struct {
	Name             string `json:"name"`
	Address          string `json:"address"`           // IP or hostname
	Priority         int    `json:"priority"`          // Higher priority sites are checked first for verification
	VerificationOnly bool   `json:"verification_only"` // If true, only used for verification, not primary monitoring
}

// RouterConfig represents router configuration
type RouterConfig struct {
	Type     string `json:"type"`    // "generic_http", "ssh"
	Address  string `json:"address"` // Router IP or hostname
	Username string `json:"username"`
	Password string `json:"password"`

	// HTTP-based router settings
	LoginURL          string            `json:"login_url"`
	RestartURL        string            `json:"restart_url"`
	LoginMethod       string            `json:"login_method"`      // POST, GET
	LoginFormFields   map[string]string `json:"login_form_fields"` // Field name -> value mapping
	RestartMethod     string            `json:"restart_method"`    // POST, GET
	RestartFormFields map[string]string `json:"restart_form_fields"`
	SessionCookieName string            `json:"session_cookie_name"` // Optional: cookie name for session
	VerifySSL         bool              `json:"verify_ssl"`

	// CSRF token support
	CSRFEnabled        bool   `json:"csrf_enabled"`          // Enable CSRF token handling
	CSRFTokenURL       string `json:"csrf_token_url"`        // URL to fetch CSRF token from (if different from restart URL)
	CSRFTokenField     string `json:"csrf_token_field"`      // Form field name for CSRF token (default: "csrftoken")
	CSRFTokenPattern   string `json:"csrf_token_pattern"`    // Regex pattern to extract token from HTML
	CSRFTokenInputName string `json:"csrf_token_input_name"` // HTML input name attribute to extract token from

	// Router uptime check (for power loss detection)
	UptimeCheckEnabled bool   `json:"uptime_check_enabled"` // Enable router uptime checking
	UptimeCheckURL     string `json:"uptime_check_url"`     // URL to fetch router uptime from
	UptimePattern      string `json:"uptime_pattern"`       // Regex pattern to extract uptime (default: auto-detect)

	// SSH settings
	Port           int    `json:"port"`
	RestartCommand string `json:"restart_command"`   // Command to execute
	SSHHostKeyFile string `json:"ssh_host_key_file"` // Optional: Path to SSH host public key file (e.g., "router_hostkey.pub")

	// Generic settings
	TimeoutSeconds int               `json:"timeout_seconds"`
	CustomHeaders  map[string]string `json:"custom_headers"`
}

// loadConfig loads configuration from a JSON file
func loadConfig(filename string) (Config, error) {
	config := Config{
		PingIntervalSeconds: 30, PingCount: 3, PingTimeoutSeconds: 10, VerificationSiteCount: 3,
		RestartCooldownMinutes: 15, RestartMaxRetries: 3, RestartRetryDelayMinutes: 10,
		PowerLossGracePeriodMinutes: 5, PowerLossRestartDelayMinutes: 2,
		LogLevel: LogLevelInfo,
	}

	data, err := os.ReadFile(filename)
	if err != nil {
		return config, fmt.Errorf("failed to read config file: %v", err)
	}

	if err := json.Unmarshal(data, &config); err != nil {
		return config, fmt.Errorf("failed to parse config file: %v", err)
	}

	// Older configurations use explicit zero values for these optional settings.
	// Keep false for log_successful_pings and zero for the power-loss delay.
	config.StateFilePath = cmp.Or(config.StateFilePath, "./state.json")
	config.StateSaveIntervalSeconds = cmp.Or(config.StateSaveIntervalSeconds, 30)
	config.RestartGracePeriodSeconds = cmp.Or(config.RestartGracePeriodSeconds, 60)
	config.RestartWaitSeconds = cmp.Or(config.RestartWaitSeconds, 180)
	config.PostRestartPingCount = cmp.Or(config.PostRestartPingCount, 3)
	config.LogSuccessfulPings = cmp.Or(config.LogSuccessfulPings, new(true))
	config.DNSCacheTTLMinutes = cmp.Or(config.DNSCacheTTLMinutes, 5)
	config.Router.TimeoutSeconds = cmp.Or(config.Router.TimeoutSeconds, 30)
	config.Router.LoginMethod = cmp.Or(config.Router.LoginMethod, "POST")
	config.Router.RestartMethod = cmp.Or(config.Router.RestartMethod, "POST")
	config.ClusterLockTimeoutSeconds = cmp.Or(config.ClusterLockTimeoutSeconds, 300)
	config.ClusterHealthCheckSeconds = cmp.Or(config.ClusterHealthCheckSeconds, 10)

	if config.Router.Type == "ssh" && config.Router.Port == 0 {
		config.Router.Port = 22
	}
	if config.ClusterEnabled {
		if config.ClusterAPIPort == 0 {
			config.ClusterAPIPort = 8080
			if _, port, err := net.SplitHostPort(config.ClusterAPIListen); err == nil {
				config.ClusterAPIPort, _ = strconv.Atoi(port)
			}
		}
		if config.ClusterAPIListen == "" {
			config.ClusterAPIListen = net.JoinHostPort("0.0.0.0", strconv.Itoa(config.ClusterAPIPort))
		}
		for i, peer := range config.ClusterNodes {
			config.ClusterNodes[i] = strings.TrimRight(peer, "/")
		}
	}

	// Stat the same paths used by ReadFile and Rename. Cleaning ".." before
	// resolving a symlink can point at an entirely different directory.
	configInfo, err := os.Stat(filename)
	if err != nil {
		return config, err
	}
	stateInfo, err := os.Stat(config.StateFilePath)
	if err != nil && !os.IsNotExist(err) {
		return config, err
	}
	if err == nil && os.SameFile(configInfo, stateInfo) {
		return config, fmt.Errorf("state_file_path would overwrite the configuration")
	}
	return config, nil
}

func validHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsUnspecified() {
		return false
	}
	if strings.Contains(u.Hostname(), ":") && !strings.HasPrefix(u.Host, "[") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		return err == nil && n > 0 && n <= 65535
	}
	return true
}

func httpPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return strings.TrimLeft(port, "0")
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func sameOrigin(first, second *url.URL) bool {
	return first.Scheme == second.Scheme && strings.EqualFold(first.Hostname(), second.Hostname()) &&
		httpPort(first) == httpPort(second)
}

// Use equivalent addresses when detecting duplicates or blocking restarts.
// Redirect authorization still uses the original hostname.
func canonicalTarget(address string) string {
	if ip := net.ParseIP(address); ip != nil {
		return ip.String()
	}
	return strings.ToLower(strings.TrimSuffix(address, "."))
}

// Fragments are not sent to routers. Equivalent request URLs can also have
// different explicit default ports, path escapes, and query parameter order.
func sameHTTPEndpoint(first, second string) bool {
	a, errA := url.Parse(first)
	b, errB := url.Parse(second)
	if errA != nil || errB != nil || a.Scheme != b.Scheme || httpPort(a) != httpPort(b) ||
		canonicalTarget(a.Hostname()) != canonicalTarget(b.Hostname()) {
		return false
	}
	if path.Clean("/"+a.Path) != path.Clean("/"+b.Path) {
		return false
	}
	return a.RawQuery == b.RawQuery || a.Query().Encode() == b.Query().Encode()
}

func targetsGETRestart(raw string, router RouterConfig) bool {
	if !strings.EqualFold(router.RestartMethod, "GET") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && restartEndpoint(u, router)
}

// Reject malformed targets before bad addresses can look like an outage.
func validTarget(address string) bool {
	if ip := net.ParseIP(address); ip != nil {
		return !ip.IsUnspecified()
	}
	host := strings.TrimSuffix(address, ".")
	if len(host) > 253 || strings.Trim(host, "0123456789.") == "" {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return false
			}
		}
	}
	return true
}

// ValidateConfig validates the configuration
func ValidateConfig(config Config) error {
	errors := make([]string, 0)

	// Check before multiplication. A wrapped time.Duration can panic in NewTicker
	// or silently turn a positive cooldown into an immediate retry.
	checkDuration := func(name string, value int, unit time.Duration) {
		if int64(value) > (1<<63-1)/int64(unit) {
			errors = append(errors, name+" exceeds the maximum supported duration")
		}
	}
	checkDuration("ping_interval_seconds", config.PingIntervalSeconds, time.Second)
	checkDuration("state_save_interval_seconds", config.StateSaveIntervalSeconds, time.Second)
	checkDuration("restart_grace_period_seconds", config.RestartGracePeriodSeconds, time.Second)
	checkDuration("restart_wait_seconds", config.RestartWaitSeconds, time.Second)
	checkDuration("restart_cooldown_minutes", config.RestartCooldownMinutes, time.Minute)
	checkDuration("restart_retry_delay_minutes", config.RestartRetryDelayMinutes, time.Minute)
	checkDuration("power_loss_grace_period_minutes", config.PowerLossGracePeriodMinutes, time.Minute)
	checkDuration("power_loss_restart_delay_minutes", config.PowerLossRestartDelayMinutes, time.Minute)
	checkDuration("router.timeout_seconds", config.Router.TimeoutSeconds, time.Second)

	// Validate monitoring settings
	if config.PingIntervalSeconds < 10 {
		errors = append(errors, "ping_interval_seconds should be at least 10 seconds for stability")
	}
	if config.PingCount < 1 {
		errors = append(errors, "ping_count must be at least 1")
	}
	if config.PingCount > 10 {
		errors = append(errors, "ping_count should not exceed 10")
	}
	if config.PingTimeoutSeconds < 1 || config.PingTimeoutSeconds > 60 {
		errors = append(errors, "ping_timeout_seconds must be between 1 and 60")
	}
	if config.VerificationSiteCount < 1 {
		errors = append(errors, "verification_site_count must be at least 1")
	}

	// Validate restart settings
	if config.RestartGracePeriodSeconds < 0 {
		errors = append(errors, "restart_grace_period_seconds cannot be negative")
	}
	if config.RestartCooldownMinutes < 1 {
		errors = append(errors, "restart_cooldown_minutes must be at least 1")
	}
	if config.RestartWaitSeconds < 10 {
		errors = append(errors, "restart_wait_seconds should be at least 10 seconds")
	}
	if config.RestartMaxRetries < 1 {
		errors = append(errors, "restart_max_retries must be at least 1")
	}
	if config.RestartMaxRetries > 10 {
		errors = append(errors, "restart_max_retries should not exceed 10 to prevent loops")
	}
	if config.RestartRetryDelayMinutes < 1 {
		errors = append(errors, "restart_retry_delay_minutes must be at least 1")
	}
	if config.PostRestartPingCount < 1 {
		errors = append(errors, "post_restart_ping_count must be at least 1")
	} else if _, err := pingBatchTimeout(config.PostRestartPingCount, config.PingTimeoutSeconds); err != nil && config.PingTimeoutSeconds > 0 {
		errors = append(errors, "post_restart_ping_count exceeds the maximum supported ping duration")
	}

	// Validate cluster settings
	if config.ClusterEnabled {
		checkDuration("cluster_stagger_seconds", config.ClusterStaggerSeconds, time.Second)
		checkDuration("cluster_lock_timeout_seconds", config.ClusterLockTimeoutSeconds, time.Second)
		checkDuration("cluster_health_check_seconds", config.ClusterHealthCheckSeconds, time.Second)
		if strings.TrimSpace(config.NodeID) == "" {
			errors = append(errors, "node_id cannot be empty when cluster_enabled is true")
		}
		if config.ClusterAPIPort < 1 || config.ClusterAPIPort > 65535 {
			errors = append(errors, "cluster_api_port must be between 1 and 65535")
		}
		if _, port, err := net.SplitHostPort(config.ClusterAPIListen); err != nil || port != strconv.Itoa(config.ClusterAPIPort) {
			errors = append(errors, "cluster_api_listen must include the configured cluster_api_port")
		}
		for i, peer := range config.ClusterNodes {
			duplicate := false
			for _, prior := range config.ClusterNodes[:i] {
				if sameHTTPEndpoint(prior, peer) {
					duplicate = true
					break
				}
			}
			if !validHTTPURL(peer) || strings.ContainsAny(peer, "?#") || duplicate {
				errors = append(errors, fmt.Sprintf("cluster_nodes[%d] must be a unique HTTP(S) base URL", i))
			}
		}
		if config.ClusterStaggerSeconds < 0 {
			errors = append(errors, "cluster_stagger_seconds cannot be negative")
		}
		ids := config.ClusterAllNodeIDs
		if len(ids) > 0 || (config.ClusterStaggerSeconds > 0 && len(config.ClusterNodes) > 0) {
			if len(ids) != len(config.ClusterNodes)+1 || !contains(ids, config.NodeID) {
				errors = append(errors, "cluster_all_node_ids must include this node and all peers")
			}
			for i, id := range ids {
				if strings.TrimSpace(id) == "" || contains(ids[:i], id) {
					errors = append(errors, "cluster_all_node_ids must contain unique nonempty IDs")
				}
			}
		}
		if config.ClusterLockTimeoutSeconds < 30 {
			errors = append(errors, "cluster_lock_timeout_seconds should be at least 30 seconds")
		}
		if config.ClusterHealthCheckSeconds < 5 {
			errors = append(errors, "cluster_health_check_seconds should be at least 5 seconds")
		}
	}

	// Validate state persistence
	if config.StateFilePath == "" {
		errors = append(errors, "state_file_path cannot be empty (required for power loss handling)")
	}
	if config.StateSaveIntervalSeconds < 1 {
		errors = append(errors, "state_save_interval_seconds must be at least 1")
	}

	// Validate power loss handling
	if config.PowerLossGracePeriodMinutes < 1 {
		errors = append(errors, "power_loss_grace_period_minutes must be at least 1")
	}
	if config.PowerLossRestartDelayMinutes < 0 {
		errors = append(errors, "power_loss_restart_delay_minutes cannot be negative")
	}

	// Validate DNS cache TTL
	if config.DNSCacheTTLMinutes < 0 {
		errors = append(errors, "dns_cache_ttl_minutes cannot be negative")
	}
	if config.DNSCacheTTLMinutes > 1440 {
		errors = append(errors, "dns_cache_ttl_minutes should not exceed 1440 (24 hours)")
	}

	// Validate log level
	validLogLevels := map[string]bool{"debug": true, "info": true, "warn": true, "error": true}
	if !validLogLevels[strings.ToLower(config.LogLevel)] {
		errors = append(errors, "log_level must be one of: debug, info, warn, error")
	}

	// Validate sites
	if len(config.Sites) < 2 {
		errors = append(errors, "at least 2 sites must be configured (one for monitoring, one for verification)")
	}

	siteNames := make(map[string]bool)
	siteAddrs := make(map[string]bool)
	primarySiteCount := 0

	for i, site := range config.Sites {
		if strings.TrimSpace(site.Name) == "" {
			errors = append(errors, fmt.Sprintf("sites[%d].name cannot be empty", i))
		}
		if siteNames[site.Name] {
			errors = append(errors, fmt.Sprintf("duplicate site name: %s", site.Name))
		}
		siteNames[site.Name] = true

		if !validTarget(site.Address) {
			errors = append(errors, fmt.Sprintf("sites[%d].address must be an IP address or hostname", i))
		}
		addr := canonicalTarget(site.Address)
		if siteAddrs[addr] {
			errors = append(errors, fmt.Sprintf("duplicate site address: %s", site.Address))
		}
		siteAddrs[addr] = true

		if !site.VerificationOnly {
			primarySiteCount++
		}
	}

	if primarySiteCount < 1 {
		errors = append(errors, "at least one site must not be verification_only")
	}

	// Validate router configuration
	if config.Router.Type != "generic_http" && config.Router.Type != "ssh" {
		errors = append(errors, "router.type must be generic_http or ssh (telnet is not implemented)")
	}

	if !validTarget(config.Router.Address) {
		errors = append(errors, "router.address must be an IP address or hostname")
	}
	if config.Router.Username == "" {
		errors = append(errors, "router.username cannot be empty")
	}
	if config.Router.Password == "" {
		errors = append(errors, "router.password cannot be empty")
	}

	// Type-specific validation
	switch config.Router.Type {
	case "generic_http":
		r := config.Router
		if !validHTTPURL(r.LoginURL) || !validHTTPURL(r.RestartURL) {
			errors = append(errors, "router.login_url and router.restart_url must be absolute HTTP(S) URLs")
		}
		for _, method := range []string{r.LoginMethod, r.RestartMethod} {
			if !strings.EqualFold(method, "POST") && !strings.EqualFold(method, "GET") {
				errors = append(errors, "router.login_method and router.restart_method must be POST or GET")
				break
			}
		}
		if strings.EqualFold(r.LoginMethod, "GET") && targetsGETRestart(r.LoginURL, r) {
			errors = append(errors, "GET login must use a separate login_url to avoid issuing the restart during authentication")
		}
		if r.CSRFEnabled {
			if r.CSRFTokenURL != "" && !validHTTPURL(r.CSRFTokenURL) {
				errors = append(errors, "router.csrf_token_url must be an absolute HTTP(S) URL")
			}
			if targetsGETRestart(cmp.Or(r.CSRFTokenURL, r.RestartURL), r) {
				errors = append(errors, "GET restarts require a separate csrf_token_url to avoid issuing the restart while fetching the token")
			}
			if r.CSRFTokenPattern != "" {
				if re, err := regexp.Compile(r.CSRFTokenPattern); err != nil || re.NumSubexp() == 0 {
					errors = append(errors, "router.csrf_token_pattern must be a regular expression with a capture group")
				}
			}
		}
		if r.UptimeCheckEnabled && targetsGETRestart(r.UptimeCheckURL, r) {
			errors = append(errors, "GET restarts require a separate uptime_check_url to avoid issuing the restart during uptime checks")
		}
	case "ssh":
		if config.Router.Port < 1 || config.Router.Port > 65535 {
			errors = append(errors, "router.port must be between 1 and 65535 for SSH")
		}
		if config.Router.RestartCommand == "" {
			errors = append(errors, "router.restart_command cannot be empty for SSH")
		}
	}

	if config.Router.UptimeCheckEnabled {
		if !validHTTPURL(config.Router.UptimeCheckURL) {
			errors = append(errors, "router.uptime_check_url must be an absolute HTTP(S) URL")
		}
		if _, err := regexp.Compile(config.Router.UptimePattern); err != nil {
			errors = append(errors, "router.uptime_pattern must be a valid pattern")
		}
	}
	if config.Router.TimeoutSeconds <= 0 {
		errors = append(errors, "router.timeout_seconds must be greater than 0")
	}

	if len(errors) > 0 {
		return fmt.Errorf("configuration validation failed:\n  - %s", strings.Join(errors, "\n  - "))
	}

	return nil
}
