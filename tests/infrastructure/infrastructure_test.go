package infrastructure_test

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"clinic-health-monitor/internal"
)

const healthy = `{"postgres":{"status":"up","in_use":true},"sqlite":{"status":"up","in_use":false},"redis":{"status":"up","in_use":true},"rustfs":{"status":"up","in_use":true},"database_ready":true}`

func change(body, name, field string, value any) string {
	var report map[string]any
	if err := json.Unmarshal([]byte(body), &report); err != nil {
		panic(err)
	}
	if field == "" {
		report[name] = value
	} else {
		report[name].(map[string]any)[field] = value
	}
	out, err := json.Marshal(report)
	if err != nil {
		panic(err)
	}
	return string(out)
}

func fallback() string {
	return change(change(change(healthy, "postgres", "status", "down"), "postgres", "in_use", false), "sqlite", "in_use", true)
}

func TestInfrastructureClassification(t *testing.T) {
	for _, tc := range []struct {
		name, body                 string
		healthy, degraded, invalid bool
	}{
		{"healthy", healthy, true, false, false},
		{"fallback", fallback(), false, true, false},
		{"recovering", change(fallback(), "postgres", "status", "up"), false, true, false},
		{"backup unavailable", change(healthy, "sqlite", "status", "down"), false, true, false},
		{"redis down", change(healthy, "redis", "status", "down"), false, false, false},
		{"rustfs down", change(healthy, "rustfs", "status", "down"), false, false, false},
		{"database blocked", change(healthy, "database_ready", "", false), false, false, false},
		{"active down", change(healthy, "postgres", "status", "down"), false, false, false},
		{"single postgres", change(healthy, "sqlite", "status", "not_configured"), true, false, false},
		{"single sqlite", change(fallback(), "postgres", "status", "not_configured"), true, false, false},
		{"required dependency absent", change(change(healthy, "rustfs", "status", "not_configured"), "rustfs", "in_use", false), false, false, false},
		{"ordinary health response", `{"status":"ok"}`, false, false, true},
		{"null readiness", change(healthy, "database_ready", "", nil), false, false, true},
		{"missing component", change(healthy, "sqlite", "", nil), false, false, true},
		{"missing selection", change(healthy, "sqlite", "in_use", nil), false, false, true},
		{"unknown status", change(healthy, "sqlite", "status", "secret-token"), false, false, true},
		{"two masters", change(healthy, "sqlite", "in_use", true), false, false, true},
		{"absent selected component", change(healthy, "postgres", "status", "not_configured"), false, false, true},
		{"invalid json", `{`, false, false, true},
		{"oversized json", `{"padding":"` + strings.Repeat("x", 5000) + `"}`, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer secret-token" {
					t.Error("missing machine token")
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			result := internal.NewInfrastructureChecker(server.URL, "secret-token", time.Second).Check(context.Background())
			if result.Healthy != tc.healthy || result.Degraded != tc.degraded || (result.Err != nil) != tc.invalid {
				t.Fatalf("result=%+v", result)
			}
			if tc.invalid && result.Body != "" {
				t.Fatalf("unvalidated body leaked: %s", result.Body)
			}
		})
	}
}

func TestInfrastructureAuthenticationAndRedaction(t *testing.T) {
	var requests atomic.Int32
	var withToken atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "" {
			withToken.Add(1)
		}
		switch r.URL.Path {
		case "/unauthorized":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "secret-token")
		case "/redirect":
			w.Header().Set("Location", "/unexpected")
			w.WriteHeader(http.StatusFound)
		default:
			_, _ = io.WriteString(w, change(healthy, "private_token", "", "secret-token"))
		}
	}))
	defer server.Close()
	for _, path := range []string{"/unauthorized", "/redirect", "/ok"} {
		result := internal.NewInfrastructureChecker(server.URL+path, "secret-token", time.Second).Check(context.Background())
		if strings.Contains(result.Body, "secret-token") {
			t.Fatal("credential exposed in diagnostics")
		}
		if result.Healthy != (path == "/ok") {
			t.Fatal(result)
		}
	}
	if requests.Load() != 3 || withToken.Load() != 3 {
		t.Fatal("redirect followed or token missing")
	}
	result := internal.NewHTTPChecker(server.URL, time.Second).Check(context.Background())
	if !result.Healthy || withToken.Load() != 3 {
		t.Fatal("machine token reached an ordinary target")
	}
	if got := internal.NewInfrastructureChecker(server.URL, "bad\ntoken", time.Second).Check(context.Background()); got.Err == nil || requests.Load() != 4 {
		t.Fatal("invalid token was sent")
	}
}

func TestInfrastructureTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	result := internal.NewInfrastructureChecker(server.URL, "secret-token", 20*time.Millisecond).Check(context.Background())
	if result.Healthy || result.Err == nil || result.Body != "" {
		t.Fatal(result)
	}
}

func TestInfrastructureConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, url, token string
		valid            bool
	}{
		{"disabled", "", "", true},
		{"enabled", "http://backend:8080/internal/infrastructure", "test-token", true},
		{"missing token", "http://backend/internal/infrastructure", "", false},
		{"missing url", "", "test-token", false},
		{"query credentials", "http://backend/internal/infrastructure?token=secret", "test-token", false},
		{"url credentials", "http://user:secret@backend/internal/infrastructure", "test-token", false},
		{"invalid scheme", "file:///tmp/report", "test-token", false},
		{"invalid token", "http://backend/internal/infrastructure", "bad\ntoken", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"MONITOR_TARGET_URL": "http://backend/healthz", "MESSAGE_GATEWAY_ACCOUNT_TOKEN": "gateway-test-token", "MAINTAINER_QQ_IDS": "10001", "MONITOR_INFRASTRUCTURE_URL": tc.url, "CLINIC_MONITOR_TOKEN": tc.token}
			cfg, err := internal.Load(func(k string) string { return env[k] })
			if (err == nil) != tc.valid {
				t.Fatalf("load: %v", err)
			}
			if err == nil {
				want := 1
				if tc.url != "" {
					want = 2
				}
				if len(cfg.Targets) != want {
					t.Fatal(cfg.Targets)
				}
				if want == 2 && (!cfg.Targets[1].Infrastructure || cfg.MonitorToken != tc.token) {
					t.Fatal("missing infrastructure configuration")
				}
			}
			if err != nil && (strings.Contains(err.Error(), "bad\ntoken") || strings.Contains(err.Error(), "user:secret")) {
				t.Fatal("secret in error")
			}
		})
	}
}

type notifier struct{ messages []string }

func (n *notifier) Send(_ context.Context, text string) (internal.SendResult, error) {
	n.messages = append(n.messages, text)
	return internal.SendResult{Attempted: 1, Succeeded: 1}, nil
}

func TestInfrastructureAlertLifecycle(t *testing.T) {
	bodies := []string{healthy, fallback(), change(fallback(), "redis", "status", "down"), healthy}
	var index atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, bodies[index.Load()]) }))
	defer server.Close()
	n := &notifier{}
	m := internal.NewMonitor(internal.MonitorConfig{TargetName: "clinic-infrastructure", TargetURL: server.URL, FailureThreshold: 1, RecoveryThreshold: 1, NotifyRecovery: true}, internal.NewInfrastructureChecker(server.URL, "test-token", time.Second), n, log.New(io.Discard, "", 0))
	for i := range bodies {
		index.Store(int32(i))
		m.CheckOnce(context.Background())
	}
	if len(n.messages) != 3 {
		t.Fatal(n.messages)
	}
	for i, expected := range []string{"DEGRADED", "DOWN", "RECOVERED"} {
		if !strings.Contains(n.messages[i], expected) {
			t.Fatal(n.messages[i])
		}
	}
}
