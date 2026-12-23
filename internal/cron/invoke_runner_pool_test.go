package cron

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// Free projects' scheduled and triggered runs go to the Free runner when
// one is configured; every other plan stays on the default runner.
func TestFunctionInvoker_RunnerByPlan(t *testing.T) {
	var defaultHits, freeHits atomic.Int32
	def := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { defaultHits.Add(1) }))
	defer def.Close()
	free := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { freeHits.Add(1) }))
	defer free.Close()

	call := func(plan string) FunctionCall {
		return FunctionCall{ProjectID: "p1", SchemaName: "tenant_p1", Plan: plan, FunctionID: "f1", FunctionName: "fn", FunctionVersion: 1}
	}
	for _, tc := range []struct {
		name, freeURL, plan string
		wantFree            bool
	}{
		{"free plan, free runner set", free.URL, "free", true},
		{"no plan, free runner set", free.URL, "", true},
		{"pro plan, free runner set", free.URL, "pro", false},
		{"team plan, free runner set", free.URL, "team", false},
		{"free plan, no free runner", "", "free", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defaultHits.Store(0)
			freeHits.Store(0)
			inv := &FunctionInvoker{RunnerURL: def.URL, FreeRunnerURL: tc.freeURL}
			if err := inv.Invoke(context.Background(), call(tc.plan)); err != nil {
				t.Fatal(err)
			}
			if got := freeHits.Load() == 1 && defaultHits.Load() == 0; got != tc.wantFree {
				t.Fatalf("free runner hits %d, default %d; want free=%v", freeHits.Load(), defaultHits.Load(), tc.wantFree)
			}
		})
	}
}
