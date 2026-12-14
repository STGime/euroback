package workers

import (
	"context"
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
		{memSample{Available: 2.4 * gb, Total: 4 * gb, HasReading: true, SampleAge: 30 * time.Second}, memOK},
		{memSample{Available: 0.8 * gb, Total: 4 * gb, HasReading: true}, memWarn},
		{memSample{Available: 0.4 * gb, Total: 4 * gb, HasReading: true}, memCritical},
		{memSample{Available: 0.27 * gb, Total: 4 * gb, HasReading: true}, memCritical},
		// Stale beats a normal-looking old value.
		{memSample{Available: 2.4 * gb, Total: 4 * gb, HasReading: true, SampleAge: 3 * time.Minute}, memStale},
		{memSample{Available: 1 * gb, Total: 0, HasReading: true}, memOK}, // unknown total: never alert
		{memSample{SampleAge: 10 * time.Second}, memOK},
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
	step := func(level memLevel, wantAlert, wantRecovered bool) {
		t.Helper()
		al, rec := a.decide("i1", level)
		if al != wantAlert || rec != wantRecovered {
			t.Fatalf("decide(%v) = %t, %t; want %t, %t", level, al, rec, wantAlert, wantRecovered)
		}
	}
	step(memOK, false, false) // never alerted: no recovery notice
	step(memWarn, true, false)
	step(memWarn, false, false)
	step(memCritical, true, false) // rise
	step(memStale, false, false)   // lower than critical, within the hour
	now = now.Add(61 * time.Minute)
	step(memStale, true, false) // held for an hour
	step(memOK, false, true)    // one recovery notice
	step(memOK, false, false)
	step(memWarn, true, false) // rising again alerts again
}

func TestMemMetricsSamples(t *testing.T) {
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokens = append(tokens, r.Header.Get("X-Token"))
		if r.URL.Path != "/prometheus/api/v1/query" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query().Get("query")
		val := map[string][2]string{
			memMetricAvailable: {"273000000", "2400000000"},
			memMetricTotal:     {"4096000000", "2048000000"},
			"time() - timestamp(" + memMetricAvailable + ")": {"20", "200"},
		}[q]
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[` +
			`{"metric":{"resource_name":"eurobase-db","resource_id":"a"},"value":[1765713000,"` + val[0] + `"]},` +
			`{"metric":{"resource_name":"other-db","resource_id":"b"},"value":[1765713000,"` + val[1] + `"]}]}}`))
	}))
	defer srv.Close()
	m := &memMetrics{baseURL: srv.URL + "/", token: "tok", client: srv.Client()}
	ss, err := m.samples(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]memLevel{}
	for _, s := range ss {
		got[s.Name] = memLevelFor(s)
	}
	if got["eurobase-db"] != memCritical || got["other-db"] != memStale {
		t.Fatalf("levels = %v", got)
	}
	for _, tok := range tokens {
		if tok != "tok" {
			t.Fatalf("token header = %q", tok)
		}
	}
}

func TestMemMetricsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()
	m := &memMetrics{baseURL: srv.URL, token: "tok", client: srv.Client()}
	if _, err := m.samples(context.Background()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v", err)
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
