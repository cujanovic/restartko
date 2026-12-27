package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestHTTPRouterFormsAndSession(t *testing.T) {
	var logs bytes.Buffer
	oldLog, oldLevel := log.Writer(), logLevel
	log.SetOutput(&logs)
	SetLogLevel(LogLevelDebug)
	defer func() { log.SetOutput(oldLog); SetLogLevel(oldLevel) }()

	mux := http.NewServeMux()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.FormValue("page") != "login" || r.FormValue("password") != "secretPassword" {
			t.Error("GET login dropped existing query parameters or credentials")
		}
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "secretCookie", Path: "/"})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<input name="_csrf" value="fallback"><input value='secretToken&amp;2' type='hidden' name='router_token'>`)
	})
	mux.HandleFunc("/restart", func(w http.ResponseWriter, r *http.Request) {
		if cookie, err := r.Cookie("sid"); err != nil || cookie.Value != "secretCookie" {
			t.Error("session lost")
		}
		if r.Method != "GET" || r.FormValue("page") != "reboot" || r.FormValue("token") != "secretToken&2" {
			t.Error("GET restart dropped query or CSRF token")
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	cfg := RouterConfig{LoginURL: server.URL + "/login?page=login", LoginMethod: "GET",
		RestartURL: server.URL + "/restart?page=reboot", RestartMethod: "GET", TimeoutSeconds: 3,
		Username: "admin", Password: "secretPassword", SessionCookieName: "sid",
		CSRFEnabled: true, CSRFTokenURL: server.URL + "/token", CSRFTokenField: "token",
		CSRFTokenInputName: "router_token", RestartFormFields: map[string]string{"token": "placeholder"}}
	if err := restartRouterHTTP(cfg); err != nil {
		t.Error(err)
	}
	for _, secret := range []string{"secretPassword", "secretCookie", "secretToken"} {
		if strings.Contains(logs.String(), secret) {
			t.Error("logged sensitive router data")
		}
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("simulated network failure")
}

func TestLoginFailureHidesQuery(t *testing.T) {
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Transport: failingTransport{}, Jar: jar}
	err := loginRouterHTTP(client, RouterConfig{LoginMethod: "GET", LoginURL: "http://router/login", Password: "secretPassword"})
	if err == nil || strings.Contains(err.Error(), "secretPassword") {
		t.Fatal("login error missing or exposed credentials")
	}
}

func testPublicKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestRouterHostKeyFormats(t *testing.T) {
	key, wrong := testPublicKey(t), testPublicKey(t)
	for format, data := range map[string][]byte{
		"wire":    key.Marshal(),
		"public":  ssh.MarshalAuthorizedKey(key),
		"keyscan": append([]byte("192.0.2.1 "), ssh.MarshalAuthorizedKey(key)...),
	} {
		t.Run(format, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "router.pub")
			if err := os.WriteFile(file, data, 0600); err != nil {
				t.Fatal(err)
			}
			check, err := routerHostKeyCallback(file)
			if err != nil {
				t.Fatal(err)
			}
			addr := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 22}
			if err := check(addr.String(), addr, key); err != nil {
				t.Fatal(err)
			}
			if check(addr.String(), addr, wrong) == nil {
				t.Error("accepted wrong key")
			}
			other := &net.TCPAddr{IP: net.ParseIP("192.0.2.2"), Port: 22}
			if format == "keyscan" && check(other.String(), other, key) == nil {
				t.Error("accepted key for different host")
			}
		})
	}
}

func TestRestartCanceledAfterLogin(t *testing.T) {
	m := NewMonitor(Config{}, NewServiceState())
	mux := http.NewServeMux()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) { m.Stop() })
	mux.HandleFunc("/restart", func(w http.ResponseWriter, r *http.Request) { t.Error("issued restart during shutdown") })
	server := httptest.NewServer(mux)
	defer server.Close()
	result := m.restart(RouterConfig{Type: "generic_http", LoginURL: server.URL + "/login", RestartURL: server.URL + "/restart", TimeoutSeconds: 3})
	if result.Success || result.Error == nil || !m.stopped() {
		t.Fatal("expected cancellation after login")
	}
}

func TestUptimeExtraction(t *testing.T) {
	for _, tc := range []struct {
		html, pattern string
		want          time.Duration
	}{
		{`<table><tr><td>Lease</td><td>1h:00m:00s</td></tr><tr><td>System Uptime</td><td>2 days 3h:02m:10s</td></tr></table>`, "", 51*time.Hour + 2*time.Minute + 10*time.Second},
		{`<table><tr><th data-i18n="atg_system_uptime"></th><td>0h:00m:00s</td></tr></table>`, "atg_system_uptime", 0},
		{`<script>var system_uptime = "1 day 2h:20m:00s"</script>`, "", 26*time.Hour + 20*time.Minute},
		{`up=24 days`, `up=(\d+ days)`, 24 * 24 * time.Hour},
		{`<table><tr><th>System uptime</th><td>2h 30m 15s</td></tr></table>`, "", 2*time.Hour + 30*time.Minute + 15*time.Second},
	} {
		got, err := parseRouterUptime(tc.html, tc.pattern)
		if err != nil || got != tc.want {
			t.Errorf("want %v, got %v, err %v", tc.want, got, err)
		}
	}
	for _, s := range []string{"", "no uptime here", "999999999999999999999999 days", "1 month", "-1h"} {
		if _, err := parseUptimeString(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestPowerLossWithRouterUptime(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "<table><tr><th>System Uptime</th><td>"+r.URL.Query().Get("up")+"</td></tr></table>")
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	state := NewServiceState()
	state.LastShutdownTime = time.Now().Add(-time.Hour)
	state.LastSaveTime = time.Now().Add(-10 * time.Minute)
	cfg := Config{PowerLossGracePeriodMinutes: 5, Router: RouterConfig{UptimeCheckEnabled: true, TimeoutSeconds: 3}}
	for value, want := range map[string]bool{"0h:00m:00s": true, "0h:04m:00s": true, "0h:20m:00s": false} {
		cfg.Router.UptimeCheckURL = server.URL + "/status?up=" + value
		if got := DetectPowerLoss(state, &cfg); got != want {
			t.Errorf("uptime %s, expected power loss %v, got %v", value, want, got)
		}
	}
	state.LastSaveTime = time.Now().Add(-time.Second)
	cfg.Router.UptimeCheckURL = server.URL + "/status?up=0h:00m:00s"
	if DetectPowerLoss(state, &cfg) {
		t.Error("short restart treated as power loss")
	}
}

func TestSSHDryRun(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "router.pub")
	if err := os.WriteFile(path, ssh.MarshalAuthorizedKey(signer.PublicKey()), 0600); err != nil {
		t.Fatal(err)
	}
	server := &ssh.ServerConfig{PasswordCallback: func(c ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
		if c.User() != "tester" || string(password) != "test-password" {
			return nil, errors.New("bad credentials")
		}
		return nil, nil
	}}
	// A second key with higher default negotiation priority must not mask
	// the configured Ed25519 host key.
	extra, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ssh.NewSignerFromKey(extra)
	if err != nil {
		t.Fatal(err)
	}
	server.AddHostKey(second)
	server.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		client, chans, requests, err := ssh.NewServerConn(conn, server)
		if err != nil {
			done <- err
			return
		}
		defer client.Close()
		go ssh.DiscardRequests(requests)
		if _, ok := <-chans; ok {
			done <- errors.New("dry run opened an SSH session")
			return
		}
		done <- nil
	}()
	cfg := RouterConfig{Address: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, TimeoutSeconds: 3,
		Username: "tester", Password: "test-password", SSHHostKeyFile: path, RestartCommand: "unused"}
	if err := connectRouterSSH(cfg, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRouterRedirectBoundaries(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("followed a credential-bearing cross-origin redirect")
	}))
	defer other.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/forward", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/route", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/restart?token=abc", http.StatusFound)
	})
	mux.HandleFunc("/restart", func(w http.ResponseWriter, r *http.Request) {
		t.Error("restart invoked during login or CSRF fetch")
	})
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/home", http.StatusFound)
	})
	mux.HandleFunc("/home", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Referer(), "password") {
			t.Error("redirect leaked GET credentials")
		}
		io.WriteString(w, "ok")
	})
	mux.HandleFunc("/needs-auth", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/login?error=expired", http.StatusFound)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := server.Client()
	cfg := RouterConfig{LoginURL: server.URL + "/forward", LoginMethod: "POST", Password: "secret", RestartURL: server.URL + "/restart", RestartMethod: "GET"}
	if err := loginRouterHTTP(client, cfg); !errors.Is(err, errUnsafeRedirect) {
		t.Fatalf("cross-origin login redirect: %v", err)
	}
	cfg.LoginURL = server.URL + "/route"
	if err := loginRouterHTTP(client, cfg); !errors.Is(err, errUnsafeRedirect) {
		t.Fatalf("restart redirect during login: %v", err)
	}
	cfg.LoginURL = server.URL + "/login"
	cfg.LoginMethod = "GET"
	cfg.CSRFTokenURL = server.URL + "/route"
	if err := loginRouterHTTP(client, cfg); err != nil {
		t.Fatalf("normal login redirect: %v", err)
	}
	if _, err := getCSRFToken(client, cfg); !errors.Is(err, errUnsafeRedirect) {
		t.Fatalf("restart redirect during CSRF fetch: %v", err)
	}
	cfg.RestartURL = server.URL + "/needs-auth"
	if err := sendRestartCommandHTTP(client, cfg, ""); !errors.Is(err, errRequestRejected) {
		t.Fatalf("restart redirected to login: %v", err)
	}
}

func TestRestartPostNeverReplayed(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/restart" {
			http.Redirect(w, r, "/new-target", http.StatusTemporaryRedirect)
		}
	}))
	defer server.Close()
	cfg := RouterConfig{RestartURL: server.URL + "/restart", RestartMethod: "POST", RestartFormFields: map[string]string{"action": "reboot"}}
	err := sendRestartCommandHTTP(server.Client(), cfg, "")
	if !errors.Is(err, errUnsafeRedirect) || calls.Load() != 1 {
		t.Errorf("calls=%d, err=%v", calls.Load(), err)
	}
}

func TestRouterShutdownCancelsLogin(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body)
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			t.Error("login not canceled")
		}
	}))
	defer server.Close()
	result := restartRouterContext(ctx, RouterConfig{Type: "generic_http", LoginURL: server.URL + "/login", RestartURL: server.URL + "/restart", TimeoutSeconds: 10}, func() bool { return true })
	if !errors.Is(result.Error, context.Canceled) || !errors.Is(result.Error, errRestartNotSent) || calls.Load() != 1 {
		t.Fatalf("calls=%d, result=%+v", calls.Load(), result)
	}
}

func TestLoginDoesNotRetryRejectedCredentials(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		// Even a truncated 401 response is a definitive rejection.
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	err := retryRouterRequest(context.Background(), func() bool { return true }, 2, func() error {
		return loginRouterHTTP(server.Client(), RouterConfig{LoginURL: server.URL + "/login"})
	})
	if !errors.Is(err, errRequestRejected) || calls.Load() != 1 {
		t.Errorf("err=%v, login attempts=%d", err, calls.Load())
	}
}

func TestUptimeHonorsExplicitSource(t *testing.T) {
	html := `<table><tr><th>WAN Uptime</th><td>32 days 00h:00m:00s</td></tr><tr><td data-i18n="device">1 day&nbsp;02:03:04</td><td>5h:00m:00s</td></tr></table><script>var system_uptime="0h:01m:00s"</script>`
	if got, err := parseRouterUptime(html, "device"); err != nil || got != 26*time.Hour+3*time.Minute+4*time.Second {
		t.Errorf("value in configured field: %v, %v", got, err)
	}
	if got, err := parseRouterUptime(html, ""); err != nil || got != time.Minute {
		t.Errorf("automatic system uptime: %v, %v", got, err)
	}
	for _, pattern := range []string{"missing_field", `other=(\d+ days)`} {
		if _, err := parseRouterUptime(html, pattern); err == nil {
			t.Errorf("configured pattern %q fell back to an unrelated duration", pattern)
		}
	}
}

func TestRouterCancellationAfterDispatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/restart", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			t.Error("command request not canceled")
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	cfg := RouterConfig{Type: "generic_http", LoginURL: server.URL + "/login", RestartURL: server.URL + "/restart", TimeoutSeconds: 10}
	if result := restartRouterContext(ctx, cfg, func() bool { return false }); !errors.Is(result.Error, errRestartNotSent) {
		t.Fatalf("lost eligibility treated as attempted command: %v", result.Error)
	}
	result := restartRouterContext(ctx, cfg, func() bool { return true })
	if !errors.Is(result.Error, context.Canceled) || errors.Is(result.Error, errRestartNotSent) {
		t.Fatalf("cancellation after dispatch misclassified: %v", result.Error)
	}
}

func TestRestartPostDisconnectWithIdempotencyHeader(t *testing.T) {
	var commands atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.URL.Path != "/restart" || commands.Add(1) > 1 {
			return
		}
		// The router accepted the command and disconnected without replying.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	}))
	defer server.Close()
	cfg := RouterConfig{LoginURL: server.URL + "/login", RestartURL: server.URL + "/restart", RestartMethod: "POST",
		RestartFormFields: map[string]string{"action": "reboot"}, CustomHeaders: map[string]string{"Idempotency-Key": "example"}}
	client := server.Client()
	if err := loginRouterHTTP(client, cfg); err != nil {
		t.Fatal(err)
	}
	if err := sendRestartCommandHTTP(client, cfg, ""); err == nil || commands.Load() != 1 {
		t.Fatalf("got %d commands after disconnect, err=%v", commands.Load(), err)
	}
}

func TestRestartRedirectWithDuplicateRoutingKey(t *testing.T) {
	var commands atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if commands.Add(1) == 1 {
			http.Redirect(w, r, "/action?op=reboot&op=x", http.StatusFound)
		}
	}))
	defer server.Close()
	cfg := RouterConfig{RestartURL: server.URL + "/action?op=reboot", RestartMethod: "GET"}
	err := sendRestartCommandHTTP(server.Client(), cfg, "")
	if !errors.Is(err, errUnsafeRedirect) || commands.Load() != 1 {
		t.Fatalf("got %d commands, err=%v", commands.Load(), err)
	}
}

func TestRouterEndpointAfterHTTPSUpgrade(t *testing.T) {
	cfg := RouterConfig{RestartURL: "http://router:80/action?op=reboot", RestartMethod: "GET"}
	for endpoint, want := range map[string]bool{
		"https://router/action?op=reboot":               true,
		"https://router:443/action?op=status&op=reboot": true,
		"https://router/action?op=status":               false,
		"https://router:8443/action?op=reboot":          false,
		"https://other/action?op=reboot":                false,
	} {
		if got := targetsGETRestart(endpoint, cfg); got != want {
			t.Errorf("endpoint %s: got %t, want %t", endpoint, got, want)
		}
	}
}

func TestGETRestartWithOverriddenQuery(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Redirect(w, r, r.URL.RequestURI(), http.StatusFound)
		}
	}))
	defer server.Close()
	cfg := RouterConfig{
		RestartMethod: "GET", RestartURL: server.URL + "/action?op=placeholder&token=old",
		RestartFormFields: map[string]string{"op": "reboot"}, CSRFEnabled: true, CSRFTokenField: "token",
	}
	if !targetsGETRestart(server.URL+"/action?op=reboot&token=new", cfg) || targetsGETRestart(server.URL+"/action?op=status", cfg) {
		t.Error("did not distinguish the effective reboot and status actions")
	}
	err := sendRestartCommandHTTP(server.Client(), cfg, "new")
	if !errors.Is(err, errUnsafeRedirect) || calls.Load() != 1 {
		t.Fatalf("got %d commands with a refreshed token, err=%v", calls.Load(), err)
	}
}
