package internal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

type infrastructureComponent struct {
	Status string `json:"status"`
	InUse  *bool  `json:"in_use"`
}

type infrastructureReport struct {
	Postgres      *infrastructureComponent `json:"postgres"`
	SQLite        *infrastructureComponent `json:"sqlite"`
	Redis         *infrastructureComponent `json:"redis"`
	RustFS        *infrastructureComponent `json:"rustfs"`
	DatabaseReady *bool                    `json:"database_ready"`
}

// InfrastructureChecker checks the backend's authenticated component report.
// It shares the ordinary checker's timeouts, body limit, and redirect policy.
type InfrastructureChecker struct {
	http  *HTTPChecker
	token string
}

type monitorAuthTransport struct {
	base  http.RoundTripper
	token string
}

func (t monitorAuthTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(request)
}

// NewInfrastructureChecker creates a JSON-aware checker. The token is sent only
// to this target; redirects are never followed and proxy settings are ignored.
func NewInfrastructureChecker(target, token string, timeout time.Duration) *InfrastructureChecker {
	checker := NewHTTPChecker(target, timeout)
	checker.client.Transport = monitorAuthTransport{base: checker.client.Transport, token: token}
	return &InfrastructureChecker{http: checker, token: token}
}

// Check fails closed on missing fields, invalid JSON, or unsuccessful HTTP.
// Only validated component fields may enter alert messages, never raw bodies.
func (c *InfrastructureChecker) Check(ctx context.Context) Result {
	if !validMonitorToken(c.token) {
		return Result{CheckedAt: time.Now(), Err: errors.New("infrastructure token is not configured correctly")}
	}
	result := c.http.Check(ctx)
	if !result.Healthy {
		result.Body = ""
		if result.Err != nil {
			result.Err = errors.New("infrastructure request failed")
		}
		return result
	}
	var report infrastructureReport
	if err := json.Unmarshal([]byte(result.Body), &report); err != nil || !report.valid() {
		result.Healthy = false
		result.Body = ""
		result.Err = errors.New("invalid infrastructure response")
		return result
	}
	// Re-encode the typed report so unexpected server fields cannot disclose a
	// credential in the message gateway or logs.
	body, err := json.Marshal(report)
	if err != nil {
		result.Healthy = false
		result.Body = ""
		result.Err = errors.New("encode infrastructure report")
		return result
	}
	result.Body = string(body)
	activeUp := (*report.Postgres.InUse && report.Postgres.Status == "up") ||
		(*report.SQLite.InUse && report.SQLite.Status == "up")
	if !*report.DatabaseReady || !activeUp || report.Redis.Status != "up" || !*report.Redis.InUse ||
		report.RustFS.Status != "up" || !*report.RustFS.InUse {
		result.Healthy = false
		return result
	}
	result.Degraded = (report.Postgres.Status == "down" || report.SQLite.Status == "down") ||
		(*report.SQLite.InUse && report.Postgres.Status != "not_configured")
	result.Healthy = !result.Degraded
	return result
}

func (r infrastructureReport) valid() bool {
	if r.DatabaseReady == nil {
		return false
	}
	for _, c := range []*infrastructureComponent{r.Postgres, r.SQLite, r.Redis, r.RustFS} {
		if c == nil || c.InUse == nil {
			return false
		}
		switch c.Status {
		case "up", "down":
		case "not_configured":
			if *c.InUse {
				return false
			}
		default:
			return false
		}
	}
	return !(*r.Postgres.InUse && *r.SQLite.InUse)
}

func validMonitorToken(token string) bool {
	if strings.TrimSpace(token) == "" {
		return false
	}
	for _, c := range token {
		if c <= ' ' || c >= 127 {
			return false
		}
	}
	return true
}
