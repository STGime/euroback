package workers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMemLevelFor(t *testing.T) {
	const gb = 1e9
	cases := []struct {
		s    memSample
		want memLevel
	}{
		{memSample{Available: 2.4 * gb, Total: 4 * gb, HasReading: true, SampleAge: 56 * time.Second}, memOK},
		{memSample{Available: 0.8 * gb, Total: 4 * gb, HasReading: true}, memWarn},
		{memSample{Available: 0.4 * gb, Total: 4 * gb, HasReading: true}, memCritical},
		{memSample{Available: 0.27 * gb, Total: 4 * gb, HasReading: true}, memCritical},
		// Stale beats a normal-looking old value (the incident's gap was 152 s).
		{memSample{Available: 2.4 * gb, Total: 4 * gb, HasReading: true, SampleAge: 152 * time.Second}, memStale},
		{memSample{Available: 1 * gb, Total: 0, HasReading: true}, memOK}, // unknown total: never alert on the value
		{memSample{Total: 4 * gb}, memStale},                              // total but no available reading
	}
	for i, c := range cases {
		if got := memLevelFor(c.s); got != c.want {
			t.Errorf("case %d: memLevelFor = %v, want %v", i, got, c.want)
		}
	}
}

func TestMemAlerter(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	a := newMemAlerter()
	a.now = func() time.Time { return now }
	step := func(level memLevel, pct float64, wantAlert, wantRecovered bool) {
		t.Helper()
		al, rec := a.decide("i1", level, pct)
		if al != wantAlert || rec != wantRecovered {
			t.Fatalf("decide(%v, %.0f) = %t, %t; want %t, %t", level, pct, al, rec, wantAlert, wantRecovered)
		}
	}
	step(memOK, 60, false, false) // never alerted: no recovery notice
	step(memWarn, 19, true, false)
	step(memOK, 21, false, false) // hovering just above the threshold: no flapping
	step(memWarn, 19, false, false)
	step(memCritical, 8, true, false) // rise
	step(memStale, 0, false, false)   // lower than critical, within the hour
	now = now.Add(61 * time.Minute)
	step(memStale, 0, true, false) // held for an hour
	step(memOK, 60, false, true)   // one recovery notice
	step(memOK, 60, false, false)
	step(memWarn, 19, true, false) // rising again alerts again
}

// fakeMetrics serves the three queries; values maps a query to
// resource_id -> value (several entries per id simulate several series).
func fakeMetrics(t *testing.T, values map[string][][3]string) (*httptest.Server, *[]string) {
	t.Helper()
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokens = append(tokens, r.Header.Get("X-Token"))
		if r.URL.Path != "/prometheus/api/v1/query" {
			http.NotFound(w, r)
			return
		}
		var parts []string
		for _, v := range values[r.URL.Query().Get("query")] {
			parts = append(parts, `{"metric":{"resource_name":"`+v[0]+`","resource_id":"`+v[1]+`"},"value":[1765713000,"`+v[2]+`"]}`)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[` + strings.Join(parts, ",") + `]}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &tokens
}

func levels(ss []memSample) map[string]memLevel {
	out := map[string]memLevel{}
	for _, s := range ss {
		out[s.Name] = memLevelFor(s)
	}
	return out
}

func TestMemMetricsSamples(t *testing.T) {
	values := map[string][][3]string{
		// Two series for eurobase-db (e.g. a standby): the lower one counts.
		memQueryAvailable: {{"eurobase-db", "a", "2400000000"}, {"eurobase-db", "a", "273000000"}, {"other-db", "b", "2400000000"}},
		memQueryTotal:     {{"eurobase-db", "a", "4096000000"}, {"other-db", "b", "2048000000"}},
		memQueryAge:       {{"eurobase-db", "a", "20"}, {"other-db", "b", "200"}},
	}
	srv, tokens := fakeMetrics(t, values)
	m := newMemMetrics(srv.URL+"/", "tok")
	m.client = srv.Client()
	ss, err := m.samples(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := levels(ss); got["eurobase-db"] != memCritical || got["other-db"] != memStale {
		t.Fatalf("levels = %v", got)
	}
	for _, tok := range *tokens {
		if tok != "tok" {
			t.Fatalf("token header = %q", tok)
		}
	}
}

func TestMemMetricsVanishedSeries(t *testing.T) {
	values := map[string][][3]string{
		memQueryAvailable: {{"eurobase-db", "a", "2400000000"}, {"irs18", "b", "1500000000"}},
		memQueryTotal:     {{"eurobase-db", "a", "4096000000"}, {"irs18", "b", "2048000000"}},
		memQueryAge:       {{"eurobase-db", "a", "30"}, {"irs18", "b", "30"}},
	}
	srv, _ := fakeMetrics(t, values)
	now := time.Date(2026, 12, 14, 11, 44, 0, 0, time.UTC)
	m := newMemMetrics(srv.URL, "tok")
	m.client = srv.Client()
	m.now = func() time.Time { return now }
	if _, err := m.samples(context.Background()); err != nil {
		t.Fatal(err)
	}
	// eurobase-db stops reporting and its series is gone (5-minute lookback).
	for q := range values {
		values[q] = values[q][1:]
	}
	now = now.Add(6 * time.Minute)
	ss, err := m.samples(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := levels(ss); got["eurobase-db"] != memStale || got["irs18"] != memOK {
		t.Fatalf("levels = %v", got)
	}
	// Forgotten after memForgetAfter (a deleted instance).
	now = now.Add(memForgetAfter)
	ss, _ = m.samples(context.Background())
	if _, ok := levels(ss)["eurobase-db"]; ok {
		t.Fatal("vanished instance not forgotten")
	}
}

func TestMemMetricsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()
	m := newMemMetrics(srv.URL, "tok")
	if _, err := m.samples(context.Background()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v", err)
	}
}

func TestMemMetricsNoRedirect(t *testing.T) {
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = r.Header.Get("X-Token") }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x", http.StatusFound)
	}))
	defer srv.Close()
	m := newMemMetrics(srv.URL, "tok")
	if _, err := m.samples(context.Background()); err == nil {
		t.Fatal("redirect accepted")
	}
	if leaked != "" {
		t.Fatal("token sent to the redirect target")
	}
}

func TestRunMemCheck(t *testing.T) {
	type sent struct{ title, level string }
	var out []sent
	alert := func(title, _ string, level string) { out = append(out, sent{title, level}) }
	a := newMemAlerter()
	low := []memSample{{Name: "eurobase-db", ID: "a", Available: 3e8, Total: 4e9, HasReading: true}}
	ok := []memSample{{Name: "eurobase-db", ID: "a", Available: 2.5e9, Total: 4e9, HasReading: true}}
	for _, ss := range [][]memSample{low, low, ok} {
		ss := ss
		if err := runMemCheck(context.Background(), func(context.Context) ([]memSample, error) { return ss, nil }, a, alert); err != nil {
			t.Fatal(err)
		}
	}
	if len(out) != 2 || out[0].level != "critical" || !strings.Contains(out[0].title, "8% available") || out[1].level != "ok" {
		t.Fatalf("alerts = %+v", out)
	}
	if err := runMemCheck(context.Background(), func(context.Context) ([]memSample, error) { return nil, nil }, a, alert); err != errNoSamples {
		t.Fatalf("empty: err = %v", err)
	}
}

func TestTrackMemFailures(t *testing.T) {
	var levelsSent []string
	alert := func(_, _ string, level string) { levelsSent = append(levelsSent, level) }
	f := 0
	boom := errors.New("boom")
	for i := 0; i < memFailureAlertN-1; i++ {
		f = trackMemFailures(f, boom, alert)
	}
	if len(levelsSent) != 0 {
		t.Fatalf("alerted before %d failures", memFailureAlertN)
	}
	f = trackMemFailures(f, boom, alert) // 10th
	perHour := int(time.Hour / memCheckInterval)
	for i := 0; i < perHour; i++ { // one more after an hour
		f = trackMemFailures(f, boom, alert)
	}
	f = trackMemFailures(f, nil, alert) // readable again
	if f != 0 || strings.Join(levelsSent, ",") != "warning,warning,ok" {
		t.Fatalf("failures = %d, sent = %v", f, levelsSent)
	}
	// A short blip sends nothing.
	levelsSent = nil
	f = trackMemFailures(trackMemFailures(0, boom, alert), nil, alert)
	if len(levelsSent) != 0 {
		t.Fatalf("blip alerted: %v", levelsSent)
	}
}
