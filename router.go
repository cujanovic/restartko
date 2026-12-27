package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// A broken optional status page must not block restart requests.
var routerCircuitBreaker = NewCircuitBreaker()
var uptimeCircuitBreaker = NewCircuitBreaker()

// NewCircuitBreaker creates a new circuit breaker with default settings
func NewCircuitBreaker() *CircuitBreaker {
	return &CircuitBreaker{
		state:             CircuitClosed,
		maxFailures:       3,
		resetTimeout:      30 * time.Second,
		halfOpenSuccesses: 2,
	}
}

// CanExecute checks if the circuit breaker allows execution
func (cb *CircuitBreaker) CanExecute() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	switch cb.state {
	case CircuitClosed:
		return true
	case CircuitOpen:
		// Check if we should transition to half-open
		if time.Since(cb.lastStateChange) > cb.resetTimeout {
			cb.state = CircuitHalfOpen
			cb.successes = 0
			cb.lastStateChange = time.Now()
			LogInfo("🔌 Circuit breaker: transitioning to half-open state")
			return true
		}
		return false
	case CircuitHalfOpen:
		return true
	}
	return true
}

// RecordSuccess records a successful operation
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	switch cb.state {
	case CircuitHalfOpen:
		cb.successes++
		if cb.successes >= cb.halfOpenSuccesses {
			cb.state = CircuitClosed
			cb.failures = 0
			cb.lastStateChange = time.Now()
			LogInfo("🔌 Circuit breaker: closed (service recovered)")
		}
	case CircuitClosed:
		// Reset failure count on success
		cb.failures = 0
	}
}

// RecordFailure records a failed operation
func (cb *CircuitBreaker) RecordFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.failures++
	cb.lastFailure = time.Now()

	switch cb.state {
	case CircuitClosed:
		if cb.failures >= cb.maxFailures {
			cb.state = CircuitOpen
			cb.lastStateChange = time.Now()
			LogWarn("🔌 Circuit breaker: opened (too many failures)")
		}
	case CircuitHalfOpen:
		// Any failure in half-open state reopens the circuit
		cb.state = CircuitOpen
		cb.lastStateChange = time.Now()
		LogWarn("🔌 Circuit breaker: reopened (failure during recovery)")
	}
}

// GetState returns the current circuit breaker state as a string
func (cb *CircuitBreaker) GetState() string {
	cb.mu.RLock()
	defer cb.mu.RUnlock()

	switch cb.state {
	case CircuitClosed:
		return "closed"
	case CircuitOpen:
		return "open"
	case CircuitHalfOpen:
		return "half-open"
	}
	return "unknown"
}

// Only cancellations before command dispatch can safely undo a reserved
// attempt. A disconnect after dispatch may mean the reboot actually started.
var errRestartNotSent = errors.New("router restart canceled before dispatch")

// RestartRouter restarts the router based on configuration
func RestartRouter(config RouterConfig) RestartResult {
	return restartRouter(config, func() bool { return true })
}

func restartRouter(config RouterConfig, canSend func() bool) RestartResult {
	return restartRouterContext(context.Background(), config, canSend)
}

func restartRouterContext(ctx context.Context, config RouterConfig, canSend func() bool) RestartResult {
	startTime := time.Now()
	result := RestartResult{
		Started: startTime,
	}

	LogInfo("🔄 Starting router restart (type: %s, address: %s)", config.Type, config.Address)

	dispatched := false
	startCommand := func() bool {
		dispatched = ctx.Err() == nil && canSend()
		return dispatched
	}
	var err error
	switch config.Type {
	case "generic_http":
		err = runHTTPRestart(ctx, config, canSend, startCommand)
	case "ssh":
		err = connectRouterSSHContext(ctx, config, startCommand)
	case "telnet":
		err = restartRouterTelnet(config)
	default:
		err = fmt.Errorf("unsupported router type: %s", config.Type)
	}

	result.Completed = time.Now()
	result.Duration = result.Completed.Sub(result.Started)

	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
			if !dispatched {
				err = fmt.Errorf("%w: %w", errRestartNotSent, err)
			}
		}
		result.Success = false
		result.Error = err
		result.Message = fmt.Sprintf("Failed to restart router: %v", err)
		LogError("❌ Router restart failed: %v", err)
	} else {
		result.Success = true
		result.Message = "Router restart command sent successfully"
		LogInfo("✅ Router restart completed in %s", formatDuration(result.Duration))
	}

	return result
}

func newRouterHTTPClient(config RouterConfig) (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create cookie jar: %w", err)
	}
	return &http.Client{
		Jar:     jar,
		Timeout: time.Duration(config.TimeoutSeconds) * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: !config.VerifySSL},
		},
	}, nil
}

// restartRouterHTTP restarts router via HTTP interface
func restartRouterHTTP(config RouterConfig) error {
	allow := func() bool { return true }
	return runHTTPRestart(context.Background(), config, allow, allow)
}

func runHTTPRestart(ctx context.Context, config RouterConfig, canSend, startCommand func() bool) error {
	// Check circuit breaker before attempting
	if !routerCircuitBreaker.CanExecute() {
		return fmt.Errorf("circuit breaker open - router HTTP calls temporarily disabled (state: %s)",
			routerCircuitBreaker.GetState())
	}

	client, err := newRouterHTTPClient(config)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()

	// Retry authentication and token retrieval, never the restart command.
	err = retryRouterRequest(ctx, canSend, 2, func() error {
		// A cookie returned by a failed login must not satisfy the next attempt.
		jar, err := cookiejar.New(nil)
		if err != nil {
			return err
		}
		client.Jar = jar
		return loginRouterHTTPContext(ctx, client, config)
	})
	if err != nil {
		return routerFailure(ctx, "login", err)
	}

	var csrfToken string
	if config.CSRFEnabled {
		err = retryRouterRequest(ctx, canSend, 3, func() error {
			token, err := getCSRFTokenContext(ctx, client, config)
			csrfToken = token
			return err
		})
		if err != nil {
			return routerFailure(ctx, "CSRF token retrieval", err)
		}
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !startCommand() {
		return errRestartNotSent
	}
	if err := sendRestartCommandHTTPContext(ctx, client, config, csrfToken); err != nil {
		return routerFailure(ctx, "restart command", err)
	}
	routerCircuitBreaker.RecordSuccess()
	return nil
}

// Cancellation and lost leases are local decisions, not router failures.
func routerFailure(ctx context.Context, operation string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !errors.Is(err, context.Canceled) && !errors.Is(err, errRestartNotSent) {
		routerCircuitBreaker.RecordFailure()
	}
	return fmt.Errorf("%s failed: %w", operation, err)
}

var errUnsafeRedirect = errors.New("unsafe router redirect")
var errRequestRejected = errors.New("router rejected the request")

func retryRouterRequest(ctx context.Context, canSend func() bool, attempts int, send func() error) error {
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !canSend() {
			return errRestartNotSent
		}
		err := send()
		if err == nil || attempt >= attempts || errors.Is(err, errRequestRejected) || errors.Is(err, errUnsafeRedirect) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
		}
	}
}

// routerRequest merges form fields with existing query parameters for GET.
func routerRequest(method, endpoint string, fields url.Values, headers map[string]string) (*http.Request, error) {
	var req *http.Request
	var err error
	switch strings.ToUpper(method) {
	case http.MethodGet:
		req, err = http.NewRequest(http.MethodGet, endpoint, nil)
		if err == nil && len(fields) > 0 {
			query := req.URL.Query()
			for key, values := range fields {
				query[key] = values
			}
			req.URL.RawQuery = query.Encode()
		}
	case http.MethodPost, "":
		req, err = http.NewRequest(http.MethodPost, endpoint, strings.NewReader(fields.Encode()))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	default:
		return nil, fmt.Errorf("unsupported router HTTP method %q", method)
	}
	if err != nil {
		return nil, routerRequestError(err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	return req, nil
}

func routerHTTPSUpgrade(from, to *url.URL) bool {
	return from.Scheme == "http" && to.Scheme == "https" &&
		strings.EqualFold(from.Hostname(), to.Hostname()) &&
		httpPort(from) == "80" && httpPort(to) == "443"
}

// GET form fields can replace routing parameters already in restart_url.
// Guard both the configured action and the one actually sent. A refreshed
// CSRF token is not part of the action's identity.
func restartEndpoint(destination *url.URL, config RouterConfig) bool {
	if routerEndpoint(destination, config.RestartURL) {
		return true
	}
	if !strings.EqualFold(config.RestartMethod, http.MethodGet) || (len(config.RestartFormFields) == 0 && !config.CSRFEnabled) {
		return false
	}
	target, err := url.Parse(config.RestartURL)
	if err != nil {
		return false
	}
	query := target.Query()
	for key, value := range config.RestartFormFields {
		if query.Has(key) {
			query.Set(key, value)
		}
	}
	if config.CSRFEnabled {
		query.Del(cmp.Or(config.CSRFTokenField, "csrftoken"))
	}
	target.RawQuery = query.Encode()
	return routerEndpoint(destination, target.String())
}

// A destination may include extra query fields such as a CSRF token or
// a login error. Match the routing parameters configured for the endpoint.
func routerEndpoint(destination *url.URL, endpoint string) bool {
	if endpoint == "" {
		return false
	}
	target, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	query := destination.Query()
	for key, values := range target.Query() {
		// Different routers use the first or last duplicate value. Extra
		// values must not disguise a redirect back to the same action.
		if !slices.ContainsFunc(values, func(v string) bool { return slices.Contains(query[key], v) }) {
			return false
		}
	}
	base := *destination
	if routerHTTPSUpgrade(target, destination) {
		base.Scheme, base.Host = target.Scheme, target.Host
	}
	base.RawQuery = target.RawQuery
	return sameHTTPEndpoint(base.String(), endpoint)
}

// Restrict implicit redirects without restricting explicitly configured URLs.
// Login, uptime and token requests must never issue a restart via redirect.
func doRouterRequest(ctx context.Context, client *http.Client, req *http.Request, config RouterConfig, operation string) (*http.Response, error) {
	if operation != "restart" && req.Method == http.MethodGet && strings.EqualFold(config.RestartMethod, http.MethodGet) &&
		restartEndpoint(req.URL, config) {
		return nil, fmt.Errorf("%w: %s targets restart URL", errRequestRejected, operation)
	}
	safe := *client
	safe.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		previous := via[len(via)-1].URL
		if len(via) >= 10 || next.URL.User != nil || (!sameOrigin(previous, next.URL) && !routerHTTPSUpgrade(previous, next.URL)) {
			return errUnsafeRedirect
		}
		if operation == "restart" && next.Method != http.MethodGet {
			return fmt.Errorf("%w: refusing to replay restart", errUnsafeRedirect)
		}
		if (next.Method == http.MethodPost || strings.EqualFold(config.RestartMethod, http.MethodGet)) && restartEndpoint(next.URL, config) {
			return fmt.Errorf("%w: redirect to restart endpoint", errUnsafeRedirect)
		}
		if operation != "login" && routerEndpoint(next.URL, config.LoginURL) {
			return fmt.Errorf("%w: %s redirected to login", errRequestRejected, operation)
		}
		// net/http otherwise includes credentials and tokens from GET URLs.
		if previous.RawQuery != "" {
			next.Header.Del("Referer")
		}
		if client.CheckRedirect != nil {
			return client.CheckRedirect(next, via)
		}
		return nil
	}
	if operation == "restart" {
		// On reused connections net/http may replay a GET, or even a POST
		// carrying a custom Idempotency-Key or X-Idempotency-Key header.
		safe.CloseIdleConnections()
	}
	return safe.Do(req.WithContext(ctx))
}

// net/http includes the full URL in request errors. GET queries can contain
// passwords or CSRF tokens, and these errors are logged and saved in history.
func routerRequestError(err error) error {
	if e, ok := err.(*url.Error); ok {
		return e.Err
	}
	return err
}

// loginRouterHTTP performs HTTP login
func loginRouterHTTP(client *http.Client, config RouterConfig) error {
	return loginRouterHTTPContext(context.Background(), client, config)
}

func loginRouterHTTPContext(ctx context.Context, client *http.Client, config RouterConfig) error {
	// Prepare login data
	formData := url.Values{}

	replacer := strings.NewReplacer("{username}", config.Username, "{password}", config.Password)
	for key, value := range config.LoginFormFields {
		formData.Set(key, replacer.Replace(value))
	}

	// If no form fields configured, use defaults
	if len(config.LoginFormFields) == 0 {
		formData.Set("username", config.Username)
		formData.Set("password", config.Password)
	}

	req, err := routerRequest(config.LoginMethod, config.LoginURL, formData, config.CustomHeaders)
	if err != nil {
		return fmt.Errorf("failed to create login request: %w", err)
	}

	// Send request
	resp, err := doRouterRequest(ctx, client, req, config, "login")
	if err != nil {
		return fmt.Errorf("login request failed: %w", routerRequestError(err))
	}
	defer resp.Body.Close()

	// A truncated error body must not turn a definitive rejection into a
	// retryable read error and risk an account lockout.
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("%w: HTTP %d", errRequestRejected, resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return fmt.Errorf("failed to read login response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("login failed with status code: %d", resp.StatusCode)
	}

	if config.SessionCookieName != "" {
		if client.Jar == nil {
			return fmt.Errorf("session cookie requires a cookie jar")
		}
		// Login may set a cookie scoped only to the protected endpoint.
		target := req.URL
		if config.RestartURL != "" {
			target, err = url.Parse(config.RestartURL)
			if err != nil {
				return fmt.Errorf("invalid restart URL")
			}
		}
		for _, cookie := range client.Jar.Cookies(target) {
			if cookie.Name == config.SessionCookieName && cookie.Value != "" {
				return nil
			}
		}
		return fmt.Errorf("session cookie not found: %s", config.SessionCookieName)
	}

	return nil
}

// getCSRFToken extracts CSRF token from the router page
func getCSRFToken(client *http.Client, config RouterConfig) (string, error) {
	return getCSRFTokenContext(context.Background(), client, config)
}

func getCSRFTokenContext(ctx context.Context, client *http.Client, config RouterConfig) (string, error) {
	// Determine which URL to fetch the token from
	tokenURL := config.CSRFTokenURL
	if tokenURL == "" {
		tokenURL = config.RestartURL
	}

	req, err := routerRequest(http.MethodGet, tokenURL, nil, config.CustomHeaders)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	// Send request
	resp, err := doRouterRequest(ctx, client, req, config, "token")
	if err != nil {
		return "", fmt.Errorf("request failed: %w", routerRequestError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return "", fmt.Errorf("%w: HTTP %d", errRequestRejected, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	// Read response body with size limit
	body, err := readResponseBody(resp)
	if err != nil {
		return "", fmt.Errorf("failed to read response: %v", err)
	}

	if len(body) == 0 {
		return "", fmt.Errorf("empty response body")
	}

	bodyStr := string(body)

	// Extract CSRF token
	var token string

	// Method 1: Use custom regex pattern if provided
	if config.CSRFTokenPattern != "" {
		re, err := regexp.Compile(config.CSRFTokenPattern)
		if err != nil {
			return "", fmt.Errorf("invalid CSRF token pattern: %v", err)
		}
		matches := re.FindStringSubmatch(bodyStr)
		if len(matches) > 1 {
			token = matches[1]
		}
	}

	// Parse inputs as HTML so attribute order, quotes and entities work.
	if token == "" {
		doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
		if err != nil {
			return "", fmt.Errorf("failed to parse token page: %w", err)
		}
		inputs := doc.Find("input[name][value]")
		for _, name := range []string{config.CSRFTokenInputName, "csrftoken", "csrf_token", "_csrf"} {
			if name == "" {
				continue
			}
			inputs.EachWithBreak(func(_ int, input *goquery.Selection) bool {
				if input.AttrOr("name", "") == name {
					token = input.AttrOr("value", "")
				}
				return token == ""
			})
			if token != "" {
				break
			}
		}
	}

	if token == "" {
		return "", fmt.Errorf("CSRF token not found in response")
	}

	return token, nil
}

// sendRestartCommandHTTP sends restart command via HTTP
func sendRestartCommandHTTP(client *http.Client, config RouterConfig, csrfToken string) error {
	return sendRestartCommandHTTPContext(context.Background(), client, config, csrfToken)
}

func sendRestartCommandHTTPContext(ctx context.Context, client *http.Client, config RouterConfig, csrfToken string) error {
	// Prepare restart data
	formData := url.Values{}

	for key, value := range config.RestartFormFields {
		formData.Set(key, value)
	}

	// A fresh token takes precedence over static form fields.
	if csrfToken != "" {
		formData.Set(cmp.Or(config.CSRFTokenField, "csrftoken"), csrfToken)
	}

	req, err := routerRequest(config.RestartMethod, config.RestartURL, formData, config.CustomHeaders)
	if err != nil {
		return fmt.Errorf("failed to create restart request: %w", err)
	}

	// Send request
	resp, err := doRouterRequest(ctx, client, req, config, "restart")
	if err != nil {
		return fmt.Errorf("restart request failed: %w", routerRequestError(err))
	}
	defer resp.Body.Close()

	// Read response body
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		LogDebug("Failed to read restart response body: %v", err)
	}

	// Check response status (be lenient - some routers disconnect before responding)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("restart command failed with status code: %d", resp.StatusCode)
	}

	return nil
}

// routerHostKeyCallback supports raw public keys, OpenSSH .pub files and
// ssh-keyscan output. Preserve hostname checks for known_hosts entries.
func routerHostKeyCallback(path string) (ssh.HostKeyCallback, error) {
	check, _, err := routerSSHHostKeys(path)
	return check, err
}

// A router can offer several keys. Negotiate the type of the configured key
// instead of letting an unrelated key win the default SSH preference order.
func routerSSHHostKeys(path string) (ssh.HostKeyCallback, []string, error) {
	if path == "" {
		LogWarn("⚠️  SSH host key validation disabled (no host key file configured)")
		return ssh.InsecureIgnoreHostKey(), nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read SSH host key file: %w", err)
	}
	if key, err := ssh.ParsePublicKey(data); err == nil {
		return ssh.FixedHostKey(key), pinnedHostKeyAlgorithms(key), nil
	}
	if marker, _, key, _, rest, err := ssh.ParseKnownHosts(data); err == nil {
		check, err := knownhosts.New(path)
		if marker == "" && len(bytes.TrimSpace(rest)) == 0 {
			return check, pinnedHostKeyAlgorithms(key), err
		}
		return check, nil, err
	}
	key, _, options, rest, err := ssh.ParseAuthorizedKey(data)
	if err != nil || len(options) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil, nil, fmt.Errorf("expected a single SSH public key or known_hosts file in %s", path)
	}
	return ssh.FixedHostKey(key), pinnedHostKeyAlgorithms(key), nil
}

func pinnedHostKeyAlgorithms(key ssh.PublicKey) []string {
	if key.Type() == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512}
	}
	return []string{key.Type()}
}

// restartRouterSSH restarts router via SSH
func restartRouterSSH(config RouterConfig) error {
	return connectRouterSSH(config, func() bool { return true })
}

func connectRouterSSH(config RouterConfig, canSend func() bool) error {
	return connectRouterSSHContext(context.Background(), config, canSend)
}

func connectRouterSSHContext(ctx context.Context, config RouterConfig, canSend func() bool) error {
	hostKeyCallback, hostKeyAlgorithms, err := routerSSHHostKeys(config.SSHHostKeyFile)
	if err != nil {
		return err
	}

	// SSH client configuration
	sshConfig := &ssh.ClientConfig{
		User: config.Username,
		Auth: []ssh.AuthMethod{
			ssh.Password(config.Password),
		},
		HostKeyCallback:   hostKeyCallback,
		HostKeyAlgorithms: hostKeyAlgorithms,
		Timeout:           time.Duration(config.TimeoutSeconds) * time.Second,
	}

	// Connect to router
	address := net.JoinHostPort(config.Address, strconv.Itoa(config.Port))
	LogInfo("🔐 Connecting to router via SSH at %s", address)

	// ssh.Dial only bounds TCP setup. Bound the handshake and command too.
	deadline := time.Now().Add(sshConfig.Timeout)
	dialer := net.Dialer{Deadline: deadline}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return fmt.Errorf("SSH connection failed: %w", err)
	}
	defer conn.Close()
	stopCancel := context.AfterFunc(ctx, func() { conn.Close() })
	defer stopCancel()
	if err := conn.SetDeadline(deadline); err != nil {
		return fmt.Errorf("setting SSH deadline: %w", err)
	}
	sshConn, channels, requests, err := ssh.NewClientConn(conn, address, sshConfig)
	if err != nil {
		return fmt.Errorf("SSH handshake failed: %w", err)
	}
	client := ssh.NewClient(sshConn, channels, requests)
	defer client.Close()
	if canSend == nil {
		return nil
	}

	// Create session
	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("failed to create SSH session: %v", err)
	}
	defer session.Close()

	if ctx.Err() != nil || !canSend() {
		return errRestartNotSent
	}
	// Execute restart command
	LogInfo("📤 Executing SSH restart command")
	if err := session.Run(config.RestartCommand); err != nil {
		// A router may disconnect after accepting the command, before exit status.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, disconnected := err.(*ssh.ExitMissingError); disconnected && time.Now().Before(deadline) {
			LogInfo("SSH session closed during restart, verifying connectivity")
			return nil
		}
		return fmt.Errorf("restart command failed: %w", err)
	}

	return nil
}

// restartRouterTelnet restarts router via Telnet
func restartRouterTelnet(config RouterConfig) error {
	// Note: Telnet implementation requires additional package
	// For now, return not implemented error
	// In a full implementation, use a telnet library like github.com/ziutek/telnet

	return fmt.Errorf("telnet support not yet implemented - please use SSH or HTTP")
}

// VerifyRestartSuccess verifies that the restart was successful by pinging sites
func VerifyRestartSuccess(sites []Site, config Config, dnsCache *DNSCache) bool {
	return verifyRestartSuccess(sites, config, nil, func(site Site) PingResult {
		return PingSiteWithDNS(site, config.PostRestartPingCount, config.PingTimeoutSeconds, dnsCache, config.UseRawSockets)
	})
}

func verifyRestartSuccess(sites []Site, config Config, stop <-chan struct{}, probe func(Site) PingResult) bool {
	if len(sites) == 0 || config.VerificationSiteCount < 1 {
		return false
	}
	LogInfo("Waiting %d seconds for router to come online", config.RestartWaitSeconds)
	if !waitOrStop(stop, time.Duration(config.RestartWaitSeconds)*time.Second) {
		return false
	}

	result := verifyConnectivity(sites, config.VerificationSiteCount, probe)
	if result.Error != nil {
		LogWarn("Restart verification failed: %v", result.Error)
		return false
	}
	return result.SitesChecked > 0 && result.SitesUp*2 >= result.SitesChecked
}

// maxResponseSize is the maximum size of HTTP response body to read (10MB)
const maxResponseSize = 10 * 1024 * 1024

// readResponseBody reads the response body with a size limit
func readResponseBody(resp *http.Response) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if len(data) > maxResponseSize {
		return nil, fmt.Errorf("router response exceeds %d bytes", maxResponseSize)
	}
	return data, err
}

// GetRouterUptime fetches and parses the router uptime from the configured URL
// Returns uptime duration and whether a power outage is suspected
func GetRouterUptime(config RouterConfig) (time.Duration, bool, error) {
	return getRouterUptimeContext(context.Background(), config)
}

func getRouterUptimeContext(ctx context.Context, config RouterConfig) (time.Duration, bool, error) {
	if !config.UptimeCheckEnabled || config.UptimeCheckURL == "" {
		return 0, false, fmt.Errorf("uptime check not enabled or URL not configured")
	}

	// Check circuit breaker
	if !uptimeCircuitBreaker.CanExecute() {
		return 0, false, fmt.Errorf("circuit breaker open - router HTTP calls temporarily disabled")
	}

	LogInfo("📊 Checking router uptime")

	client, err := newRouterHTTPClient(config)
	if err != nil {
		return 0, false, err
	}
	defer client.CloseIdleConnections()

	// Login first if we need authentication
	if config.LoginURL != "" && config.Username != "" {
		LogInfo("🔐 Logging into router for uptime check...")
		if err := loginRouterHTTPContext(ctx, client, config); err != nil {
			if ctx.Err() != nil {
				return 0, false, ctx.Err()
			}
			LogWarn("⚠️  Login failed for uptime check, trying without auth: %v", err)
			// Continue anyway - the page might be accessible without login
		} else {
			LogInfo("✅ Login successful")
		}
	}

	req, err := routerRequest(http.MethodGet, config.UptimeCheckURL, nil, config.CustomHeaders)
	if err != nil {
		return 0, false, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := doRouterRequest(ctx, client, req, config, "uptime")
	if err != nil {
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		uptimeCircuitBreaker.RecordFailure()
		return 0, false, fmt.Errorf("failed to fetch uptime page: %w", routerRequestError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		uptimeCircuitBreaker.RecordFailure()
		return 0, false, fmt.Errorf("uptime page returned status %d", resp.StatusCode)
	}

	body, err := readResponseBody(resp)
	if err != nil {
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		uptimeCircuitBreaker.RecordFailure()
		return 0, false, fmt.Errorf("failed to read response body: %v", err)
	}

	LogDebug("Uptime page response: status=%d, body_length=%d bytes", resp.StatusCode, len(body))

	if len(body) == 0 {
		uptimeCircuitBreaker.RecordFailure()
		return 0, false, fmt.Errorf("uptime page returned empty response")
	}

	bodyStr := string(body)

	// Parse uptime from HTML
	uptime, err := parseRouterUptime(bodyStr, config.UptimePattern)
	if err != nil {
		uptimeCircuitBreaker.RecordFailure()
		return 0, false, fmt.Errorf("failed to parse uptime: %w", err)
	}

	LogInfo("📊 Router uptime: %s", formatDuration(uptime))

	// Record success with circuit breaker
	uptimeCircuitBreaker.RecordSuccess()

	// Consider it a power outage if uptime is less than 10 minutes
	powerOutageSuspected := uptime < 10*time.Minute

	if powerOutageSuspected {
		LogWarn("⚡ Power outage suspected! Router uptime (%s) is less than 10 minutes", formatDuration(uptime))
	} else {
		LogInfo("✅ Router uptime is normal (no recent power loss detected)")
	}

	return uptime, powerOutageSuspected, nil
}

// Prefer an explicitly configured or labelled uptime over unrelated times
// (such as a WAN lease or a session timer) elsewhere on the page.
func parseRouterUptime(html, customPattern string) (time.Duration, error) {
	if customPattern != "" && strings.ContainsAny(customPattern, ".*+?[](){}^$|\\") {
		re, err := regexp.Compile(customPattern)
		if err != nil {
			return 0, fmt.Errorf("invalid uptime pattern: %w", err)
		}
		if re.NumSubexp() > 0 {
			match := re.FindStringSubmatch(html)
			if len(match) < 2 || match[1] == "" {
				return 0, fmt.Errorf("configured uptime pattern did not match")
			}
			return parseUptimeString(match[1])
		}
	}

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return 0, fmt.Errorf("failed to parse HTML: %w", err)
	}
	var best time.Duration
	bestRank := 0
	labelled := false
	doc.Find("th, td, [data-i18n]").Each(func(_ int, label *goquery.Selection) {
		attr := label.AttrOr("data-i18n", "")
		name := strings.ToLower(attr + " " + label.Text())
		rank := 0
		switch {
		case customPattern != "" && attr == customPattern:
			rank = 4
		case customPattern != "" && strings.Contains(attr, customPattern):
			rank = 3
		case customPattern != "":
			return
		case strings.Contains(name, "uptime") && strings.Contains(name, "system"):
			rank = 2
		case strings.Contains(name, "uptime"):
			rank = 1
		}
		if rank <= bestRank {
			return
		}
		labelled = true
		for _, raw := range []string{label.Text(), label.Next().Text()} {
			if d, err := parseUptimeString(raw); err == nil {
				best, bestRank = d, rank
				break
			}
		}
	})
	if bestRank >= 2 {
		return best, nil
	}
	if customPattern != "" {
		return 0, fmt.Errorf("configured uptime field missing or invalid")
	}

	// An explicit system uptime in JavaScript takes precedence over a
	// connection or session uptime shown elsewhere on the page.
	if match := jsSystemUptime.FindStringSubmatch(html); len(match) > 1 {
		return parseUptimeString(match[1])
	}
	if bestRank > 0 {
		return best, nil
	}
	if match := jsUptime.FindStringSubmatch(html); len(match) > 1 {
		return parseUptimeString(match[1])
	}
	if labelled {
		return 0, fmt.Errorf("invalid labelled uptime")
	}
	for _, source := range []string{doc.Find("body").Text(), html} {
		if value := embeddedUptime.FindString(source); value != "" {
			return parseUptimeString(value)
		}
	}
	return 0, fmt.Errorf("uptime not found in HTML")
}

var (
	jsSystemUptime = regexp.MustCompile(`(?i)\bsystem_?uptime\s*=\s*["']([^"']+)["']`)
	jsUptime       = regexp.MustCompile(`(?i)\buptime\s*=\s*["']([^"']+)["']`)
	embeddedUptime = regexp.MustCompile(`(?i)(?:\d+\s+days?\s+)?\d+h[:\s]+\d+m[:\s]+\d+s`)
	uptimeClock    = regexp.MustCompile(`(?i)^(?:(\d+)\s+days?\s+)?(\d+):([0-5]\d):([0-5]\d)$`)
	uptimeUnits    = regexp.MustCompile(`(?i)^(?:(\d+)\s*d(?:ays?)?\s*)?(?:(\d+)\s*h(?:rs?|ours?)?\s*)?(?:(\d+)\s*m(?:ins?|inutes?)?\s*)?(?:(\d+)\s*s(?:ecs?|econds?)?)?$`)
)

// Accept a genuine zero uptime, but reject malformed or overflowing values.
func parseUptimeString(raw string) (time.Duration, error) {
	raw = strings.Join(strings.Fields(raw), " ")
	parts := uptimeClock.FindStringSubmatch(raw)
	if parts == nil {
		parts = uptimeUnits.FindStringSubmatch(strings.ReplaceAll(raw, ":", " "))
	}
	if raw == "" || parts == nil {
		return 0, fmt.Errorf("unrecognized uptime format")
	}
	var total time.Duration
	const maxDuration = time.Duration(1<<63 - 1)
	for i, unit := range []time.Duration{24 * time.Hour, time.Hour, time.Minute, time.Second} {
		if parts[i+1] == "" {
			continue
		}
		n, err := strconv.ParseInt(parts[i+1], 10, 64)
		if err != nil || n > int64((maxDuration-total)/unit) {
			return 0, fmt.Errorf("uptime out of range")
		}
		total += time.Duration(n) * unit
	}
	return total, nil
}
