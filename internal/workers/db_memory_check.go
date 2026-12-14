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
//   - no fresh sample for an instance (the provider's own agent stops
//     reporting when the instance is starved);
//   - once, when an instance that alerted is back to normal.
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
	memStaleAfter       = 150 * time.Second // samples arrive about once a minute
	memRealertAfter     = time.Hour
	memQueryTimeout     = 10 * time.Second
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
	HasReading bool // false: only the age is known
}

func memLevelFor(s memSample) memLevel {
	if s.SampleAge > memStaleAfter {
		return memStale
	}
	if !s.HasReading || s.Total <= 0 {
		return memOK
	}
	pct := s.Available * 100 / s.Total
	switch {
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
// instance that alerted is back to normal.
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

func (a *memAlerter) decide(instanceID string, level memLevel) (alert, recovered bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	prev, ok := a.last[instanceID]
	if level == memOK {
		if ok {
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
}

// promVector is the part of an instant query's answer we use.
type promVector struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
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

// samples returns every instance's latest available / total memory and
// how old its latest sample is. Instances without any sample in the last
// five minutes (the query's lookback) don't appear.
func (m *memMetrics) samples(ctx context.Context) ([]memSample, error) {
	avail, err := m.query(ctx, memMetricAvailable)
	if err != nil {
		return nil, err
	}
	total, err := m.query(ctx, memMetricTotal)
	if err != nil {
		return nil, err
	}
	age, err := m.query(ctx, "time() - timestamp("+memMetricAvailable+")")
	if err != nil {
		return nil, err
	}
	byID := map[string]*memSample{}
	get := func(p promPoint) *memSample {
		s := byID[p.id]
		if s == nil {
			s = &memSample{Name: p.name, ID: p.id}
			byID[p.id] = s
		}
		return s
	}
	for _, p := range avail {
		s := get(p)
		s.Available = p.value
		s.HasReading = true
	}
	for _, p := range total {
		get(p).Total = p.value
	}
	for _, p := range age {
		get(p).SampleAge = time.Duration(p.value * float64(time.Second))
	}
	out := make([]memSample, 0, len(byID))
	for id, s := range byID {
		if id == "" {
			continue
		}
		out = append(out, *s)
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
	m := &memMetrics{baseURL: metricsURL, token: token, client: &http.Client{Timeout: memQueryTimeout}}
	alerter := newMemAlerter()
	go func() {
		t := time.NewTicker(memCheckInterval)
		defer t.Stop()
		failures := 0
		for {
			if err := runMemCheck(ctx, m.samples, alerter, alert); err != nil {
				failures++
				// Log every failure; alert once after 10 in a row (5 min),
				// so ops know the check itself is blind.
				slog.Error("database memory check: failed", "error", err, "consecutive", failures)
				if failures == 10 && alert != nil {
					alert("Database memory check can't read metrics",
						fmt.Sprintf("The worker couldn't read the database memory metrics for 5 minutes: %v", err), "warning")
				}
			} else {
				failures = 0
			}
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
		send, recovered := alerter.decide(s.ID, level)
		switch {
		case recovered:
			slog.Info("database memory check: back to normal", "instance", s.Name, "instance_id", s.ID,
				"available_mb", int64(s.Available/1e6))
			if alert != nil {
				alert(fmt.Sprintf("Database memory back to normal: %s", s.Name),
					fmt.Sprintf("**%s** (`%s`): %s available of %s.", s.Name, s.ID, formatMB(s.Available), formatMB(s.Total)), "ok")
			}
		case send && level == memStale:
			slog.Warn("database memory check: no fresh sample", "instance", s.Name, "instance_id", s.ID,
				"sample_age", s.SampleAge.Round(time.Second))
			if alert != nil {
				alert(fmt.Sprintf("No metrics from database %s for %s", s.Name, s.SampleAge.Round(time.Second)),
					fmt.Sprintf("**%s** (`%s`): the provider's monitoring hasn't reported for %s. A starved instance stops reporting; check that the database answers.",
						s.Name, s.ID, s.SampleAge.Round(time.Second)), "critical")
			}
		case send:
			pct := s.Available * 100 / s.Total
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
