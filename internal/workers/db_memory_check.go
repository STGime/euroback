package workers

// Memory of the managed PostgreSQL instances.
//
// A single statement can take most of an instance's memory before it is
// stopped: query rewriting and planning (deep row-level-security chains,
// large views) aren't bounded by work_mem, and statement_timeout only
// acts where the server checks for interrupts. On the shared cluster that
// stalls every project. The provider's preconfigured alerts don't cover
// memory, so this check reads the instances' memory metrics from the
// provider's metrics data source every 30 s and alerts ops:
//
//   - available memory at or below 20 % (warning) or 10 % (critical);
//   - no fresh sample for an instance for 120 s (samples arrive about
//     once a minute; the provider's own agent stops reporting when the
//     instance is starved), also when its series is gone altogether
//     (once: a series gone for 50 min is forgotten, as for a deleted
//     instance);
//   - once, when an instance that alerted is back to normal (above 25 %
//     available, so memory hovering around a threshold doesn't flap).
//
// It needs COCKPIT_METRICS_URL (the metrics data source URL) and
// COCKPIT_METRICS_TOKEN (a read-only metrics token); without them it
// isn't started. Alerts are kept in memory (one per instance and level,
// repeated hourly while the level holds); a worker restart may repeat one.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	memCheckInterval    = 30 * time.Second
	memWarnPercent      = 20 // available memory, % of total
	memCriticalPercent  = 10
	memRecoverPercent   = 25 // an instance that alerted is normal again above this
	memStaleAfter       = 120 * time.Second
	memForgetAfter      = 50 * time.Minute // a series gone this long is dropped: one alert for a deleted instance
	memRealertAfter     = time.Hour
	memQueryTimeout     = 10 * time.Second
	memFailureAlertN    = 10 // consecutive failed checks (5 min) before alerting
	memMetricAvailable  = "rdb_instance_postgresql_node_memory_MemAvailable_bytes"
	memMetricTotal      = "rdb_instance_postgresql_node_memory_MemTotal_bytes"
	memResponseMaxBytes = 4 << 20
)

type memLevel int

const (
	memOK memLevel = iota
	memWarn
	memStale
	memCritical
)

func (l memLevel) String() string {
	switch l {
	case memWarn:
		return "warning"
	case memStale:
		return "no data"
	case memCritical:
		return "critical"
	default:
		return "ok"
	}
}

// memSample is one instance's latest reading.
type memSample struct {
	Name, ID   string
	Available  float64 // bytes
	Total      float64 // bytes
	SampleAge  time.Duration
	HasReading bool // an available-memory sample exists
}

func (s memSample) percent() float64 {
	if s.Total <= 0 {
		return 100
	}
	return s.Available * 100 / s.Total
}

func memLevelFor(s memSample) memLevel {
	if !s.HasReading || s.SampleAge > memStaleAfter {
		return memStale
	}
	if s.Total <= 0 {
		return memOK // unknown total: never alert on the value
	}
	switch pct := s.percent(); {
	case pct <= memCriticalPercent:
		return memCritical
	case pct <= memWarnPercent:
		return memWarn
	default:
		return memOK
	}
}

// memAlerter decides what to send: an alert when the level rises or an
// hour after the last one while it holds, and one recovery notice when an
// instance that alerted is back above memRecoverPercent.
type memAlerter struct {
	mu   sync.Mutex
	last map[string]memAlertRecord // by instance id
	now  func() time.Time
}

type memAlertRecord struct {
	level memLevel
	at    time.Time
}

func newMemAlerter() *memAlerter {
	return &memAlerter{last: map[string]memAlertRecord{}, now: time.Now}
}

func (a *memAlerter) decide(instanceID string, level memLevel, percent float64) (alert, recovered bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	prev, ok := a.last[instanceID]
	if level == memOK {
		// Hysteresis: after an alert, normal means clearly above the
		// warning threshold, not just back over it.
		if ok && percent > memRecoverPercent {
			delete(a.last, instanceID)
			return false, true
		}
		return false, false
	}
	now := a.now()
	if ok && level <= prev.level && now.Sub(prev.at) < memRealertAfter {
		return false, false
	}
	a.last[instanceID] = memAlertRecord{level: level, at: now}
	return true, false
}

// memMetrics reads the samples from a Prometheus-compatible API.
type memMetrics struct {
	baseURL string
	token   string
	client  *http.Client
	now     func() time.Time

	mu   sync.Mutex
	seen map[string]memSeen // instances seen before, by id
}

type memSeen struct {
	name       string
	lastSample time.Time
}

func newMemMetrics(baseURL, token string) *memMetrics {
	return &memMetrics{
		baseURL: baseURL,
		token:   token,
		client: &http.Client{
			Timeout: memQueryTimeout,
			// The token travels in a header; never follow a redirect with it.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now:  time.Now,
		seen: map[string]memSeen{},
	}
}

// promVector is the part of an instant query's answer we use.
type promVector struct {
	Status string `json:"status"`
	Data   struct {
		Result []struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"`
		} `json:"result"`
	} `json:"data"`
	Error string `json:"error"`
}

type promPoint struct {
	name, id string
	value    float64
}

func (m *memMetrics) query(ctx context.Context, q string) ([]promPoint, error) {
	ctx, cancel := context.WithTimeout(ctx, memQueryTimeout)
	defer cancel()
	u := strings.TrimRight(m.baseURL, "/") + "/prometheus/api/v1/query?" + url.Values{"query": {q}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Token", m.token)
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, memResponseMaxBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		// The body is the API's error message; never the token.
		return nil, fmt.Errorf("metrics query: HTTP %d: %.200s", resp.StatusCode, body)
	}
	var v promVector
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, fmt.Errorf("metrics query: %w", err)
	}
	if v.Status != "success" {
		return nil, fmt.Errorf("metrics query: %s", v.Error)
	}
	out := make([]promPoint, 0, len(v.Data.Result))
	for _, r := range v.Data.Result {
		s, ok := r.Value[1].(string)
		if !ok {
			continue
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			continue
		}
		out = append(out, promPoint{name: r.Metric["resource_name"], id: r.Metric["resource_id"], value: f})
	}
	return out, nil
}

// Queries aggregate per instance, so several series of one instance (a
// standby, a rename) never hide a starved one: the lowest available, the
// highest total, the oldest latest sample.
const (
	memQueryAvailable = "min by (resource_id, resource_name) (" + memMetricAvailable + ")"
	memQueryTotal     = "max by (resource_id, resource_name) (" + memMetricTotal + ")"
	memQueryAge       = "max by (resource_id, resource_name) (time() - timestamp(" + memMetricAvailable + "))"
)

// samples returns every instance's latest available / total memory and
// how old its latest sample is. An instance seen before whose series is
// gone (instant queries only look back five minutes) is returned without
// a reading, aged from its last sample, until memForgetAfter.
func (m *memMetrics) samples(ctx context.Context) ([]memSample, error) {
	avail, err := m.query(ctx, memQueryAvailable)
	if err != nil {
		return nil, err
	}
	total, err := m.query(ctx, memQueryTotal)
	if err != nil {
		return nil, err
	}
	age, err := m.query(ctx, memQueryAge)
	if err != nil {
		return nil, err
	}
	now := m.now()
	byID := map[string]*memSample{}
	get := func(p promPoint) *memSample {
		s := byID[p.id]
		if s == nil {
			s = &memSample{Name: p.name, ID: p.id, Available: -1}
			byID[p.id] = s
		}
		return s
	}
	for _, p := range avail {
		s := get(p)
		if !s.HasReading || p.value < s.Available {
			s.Available = p.value
		}
		s.HasReading = true
	}
	for _, p := range total {
		if s := get(p); p.value > s.Total {
			s.Total = p.value
		}
	}
	for _, p := range age {
		if s, d := get(p), time.Duration(p.value*float64(time.Second)); d > s.SampleAge {
			s.SampleAge = d
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]memSample, 0, len(byID)+len(m.seen))
	for id, s := range byID {
		if id == "" {
			continue
		}
		if !s.HasReading {
			s.Available = 0
		}
		if s.HasReading {
			m.seen[id] = memSeen{name: s.Name, lastSample: now.Add(-s.SampleAge)}
		}
		out = append(out, *s)
	}
	for id, seen := range m.seen {
		if _, ok := byID[id]; ok {
			continue
		}
		gone := now.Sub(seen.lastSample)
		if gone > memForgetAfter {
			delete(m.seen, id)
			continue
		}
		out = append(out, memSample{Name: seen.name, ID: id, SampleAge: gone})
	}
	return out, nil
}

// StartDBMemoryCheck launches the check. alert posts an ops alert (title,
// description, level: "warning", "critical" or "ok"); nil means log only.
func StartDBMemoryCheck(ctx context.Context, metricsURL, token string, alert func(title, description, level string)) {
	if metricsURL == "" || token == "" {
		slog.Warn("database memory check not started: COCKPIT_METRICS_URL / COCKPIT_METRICS_TOKEN not set")
		return
	}
	if u, err := url.Parse(metricsURL); err != nil || u.Scheme != "https" || u.Host == "" {
		slog.Error("database memory check not started: COCKPIT_METRICS_URL must be an https URL")
		return
	}
	m := newMemMetrics(metricsURL, token)
	alerter := newMemAlerter()
	go func() {
		t := time.NewTicker(memCheckInterval)
		defer t.Stop()
		failures := 0
		for {
			err := runMemCheck(ctx, m.samples, alerter, alert)
			failures = trackMemFailures(failures, err, alert)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	slog.Info("database memory check started", "interval", memCheckInterval,
		"warn_percent", memWarnPercent, "critical_percent", memCriticalPercent)
}

// trackMemFailures counts consecutive failed checks: it alerts after five
// minutes of failures and again every hour while they last, and posts
// once when the metrics can be read again.
func trackMemFailures(failures int, err error, alert func(title, description, level string)) int {
	if err == nil {
		if failures >= memFailureAlertN {
			slog.Info("database memory check: metrics readable again", "after_failures", failures)
			if alert != nil {
				alert("Database memory check reads metrics again", "The worker can read the database memory metrics again.", "ok")
			}
		}
		return 0
	}
	failures++
	slog.Error("database memory check: failed", "error", err, "consecutive", failures)
	perHour := int(time.Hour / memCheckInterval)
	if alert != nil && failures >= memFailureAlertN && (failures-memFailureAlertN)%perHour == 0 {
		alert("Database memory check can't read metrics",
			fmt.Sprintf("The worker hasn't been able to read the database memory metrics for %s: %v",
				(time.Duration(failures)*memCheckInterval).Round(time.Minute), err), "warning")
	}
	return failures
}

var errNoSamples = errors.New("no memory samples for any instance")

func runMemCheck(
	ctx context.Context,
	samples func(context.Context) ([]memSample, error),
	alerter *memAlerter,
	alert func(title, description, level string),
) error {
	ss, err := samples(ctx)
	if err != nil {
		return err
	}
	if len(ss) == 0 {
		return errNoSamples
	}
	for _, s := range ss {
		level := memLevelFor(s)
		send, recovered := alerter.decide(s.ID, level, s.percent())
		switch {
		case recovered:
			slog.Info("database memory check: back to normal", "instance", s.Name, "instance_id", s.ID,
				"available_mb", int64(s.Available/1e6))
			if alert != nil {
				alert(fmt.Sprintf("Database memory back to normal: %s", s.Name),
					fmt.Sprintf("**%s** (`%s`): %s available of %s.", s.Name, s.ID, formatMB(s.Available), formatMB(s.Total)), "ok")
			}
		case send && level == memStale:
			age := s.SampleAge.Round(time.Second)
			slog.Warn("database memory check: no fresh sample", "instance", s.Name, "instance_id", s.ID, "sample_age", age)
			if alert != nil {
				alert(fmt.Sprintf("No metrics from database %s for %s", s.Name, age),
					fmt.Sprintf("**%s** (`%s`): the provider's monitoring hasn't reported for %s. A starved instance stops reporting; check that the database answers. (A deleted instance also stops reporting.)",
						s.Name, s.ID, age), "critical")
			}
		case send:
			pct := s.percent()
			slog.Warn("database memory check: memory low", "instance", s.Name, "instance_id", s.ID,
				"available_mb", int64(s.Available/1e6), "percent", fmt.Sprintf("%.1f", pct), "level", level.String())
			if alert != nil {
				alert(fmt.Sprintf("Database memory low: %s %.0f%% available", s.Name, pct),
					fmt.Sprintf("**%s** (`%s`): %s available of %s. A single statement can use most of it (rewriting and planning aren't limited by work_mem); look for long-running statements.",
						s.Name, s.ID, formatMB(s.Available), formatMB(s.Total)), level.String())
			}
		}
	}
	return nil
}

func formatMB(b float64) string {
	return fmt.Sprintf("%.0f MB", b/1e6)
}
