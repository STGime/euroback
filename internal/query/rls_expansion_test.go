package query

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// chainGraph builds t0..tn where every t_k (k ≥ 1) has RLS and one
// SELECT policy reading t_{k-1} `fan` times; t0 has no RLS.
func chainGraph(n, fan int) *rlsGraph {
	g := newRLSGraph()
	for k := 0; k <= n; k++ {
		oid := strconv.Itoa(1000 + k)
		g.add("rls_table", oid, "t"+strconv.Itoa(k), []string{strconv.FormatBool(k > 0)})
		if k > 0 {
			refs := make([]string, fan)
			for i := range refs {
				refs[i] = strconv.Itoa(1000 + k - 1)
			}
			g.add("rls_policy", "p"+oid, "t"+strconv.Itoa(k), []string{oid, "*", strings.Join(refs, ","), ""})
		}
	}
	return g
}

func TestRLSExpansion_Chain(t *testing.T) {
	e := chainGraph(14, 1).expansion()
	// E(t0) = 1 (no RLS), E(t1) = 1 + 1 = 2 (t0 is unprotected),
	// E(t_k) = 1 + 2·E(t_{k-1}) after that.
	want := int64(2)
	for k := 2; k <= 14; k++ {
		want = 1 + 2*want
	}
	if got := e["1014"]; got != want {
		t.Fatalf("E(t14) = %d, want %d", got, want)
	}
	if e["1000"] != 1 || e["1001"] != 2 || e["1002"] != 5 {
		t.Fatalf("E(t0..t2) = %d %d %d", e["1000"], e["1001"], e["1002"])
	}
}

func TestRLSExpansion_FanOutAndWide(t *testing.T) {
	// Two references per level, depth 6 (the lab's 458 MB case):
	// E(t1) = 3, then E = 1 + 4·E.
	if got := chainGraph(6, 2).expansion()["1006"]; got != 3413 {
		t.Fatalf("fan-out 2, depth 6: E = %d, want 3413", got)
	}
	// 250 references to an unprotected table in one policy: cheap.
	g := newRLSGraph()
	g.add("rls_table", "1", "base", []string{"false"})
	g.add("rls_table", "2", "t", []string{"true"})
	refs := strings.TrimSuffix(strings.Repeat("1,", 250), ",")
	g.add("rls_policy", "p", "t", []string{"2", "r", refs, ""})
	if got := g.expansion()["2"]; got != 251 {
		t.Fatalf("wide: E = %d, want 251", got)
	}
}

func TestRLSExpansion_CommandsViewsCyclesSelf(t *testing.T) {
	g := newRLSGraph()
	g.add("rls_table", "1", "members", []string{"true"})
	g.add("rls_table", "2", "docs", []string{"true"})
	g.add("rls_table", "3", "plain", []string{"false"})
	g.add("rls_view", "4", "v", []string{"2,3"})
	// members: SELECT reads itself (ignored: the server refuses recursion).
	g.add("rls_policy", "p1", "members", []string{"1", "r", "1", ""})
	// docs: SELECT reads members; INSERT checks plain via WITH CHECK only.
	g.add("rls_policy", "p2", "docs", []string{"2", "r", "1", ""})
	g.add("rls_policy", "p3", "docs", []string{"2", "a", "", "3,3,3,3,3,3,3,3,3"})
	e := g.expansion()
	if e["1"] != 1 {
		t.Fatalf("self reference counted: %d", e["1"])
	}
	// docs: SELECT 1 + 2·1 = 3; INSERT 1 + 9 = 10 → max 10.
	if e["2"] != 10 {
		t.Fatalf("E(docs) = %d, want 10", e["2"])
	}
	// A view reads with the SELECT policies and weighs a protected table
	// like a policy does: 1 + 2·E(docs, SELECT)=2·3 + plain 1 = 8.
	if e["4"] != 8 {
		t.Fatalf("E(v) = %d, want 8", e["4"])
	}
	// A cycle between two tables terminates.
	c := newRLSGraph()
	c.add("rls_table", "1", "a", []string{"true"})
	c.add("rls_table", "2", "b", []string{"true"})
	c.add("rls_policy", "pa", "a", []string{"1", "*", "2", ""})
	c.add("rls_policy", "pb", "b", []string{"2", "*", "1", ""})
	if e := c.expansion(); e["1"] <= 0 || e["2"] <= 0 {
		t.Fatalf("cycle: %v", e)
	}
}

func TestRLSExpansion_Cap(t *testing.T) {
	if got := chainGraph(80, 3).expansion()["1080"]; got != rlsExpansionCap {
		t.Fatalf("E = %d, want the cap", got)
	}
}

func TestRLSExpansionGrowth(t *testing.T) {
	before := chainGraph(7, 1) // E(t7) = 1 + 2·(…) = 191 < 500
	after := chainGraph(9, 1)  // E(t8) = 383, E(t9) = 767
	got := rlsExpansionGrowth(before, after)
	if len(got) != 1 || got[0].Name != "t9" || got[0].Estimate != 767 {
		t.Fatalf("growth = %+v", got)
	}
	// Unchanged over-limit table: no growth.
	if got := rlsExpansionGrowth(after, chainGraph(9, 1)); len(got) != 0 {
		t.Fatalf("unchanged: %+v", got)
	}
	// Lowered but still over the limit: allowed.
	if got := rlsExpansionGrowth(chainGraph(10, 1), chainGraph(9, 1)); len(got) != 0 {
		t.Fatalf("lowered: %+v", got)
	}
	// No graph (helper from before 000187): nothing.
	if got := rlsExpansionGrowth(newRLSGraph(), newRLSGraph()); len(got) != 0 {
		t.Fatalf("empty: %+v", got)
	}
}

func TestCheckRLSExpansion_Modes(t *testing.T) {
	t.Cleanup(func() { ConfigureRLSExpansionGuard(RLSExpansionLog, nil) })
	before, after := chainGraph(7, 1), chainGraph(9, 1)

	var alerted []string
	ConfigureRLSExpansionGuard(RLSExpansionLog, func(schema string, tables []string) { alerted = append(alerted, tables...) })
	if err := checkRLSExpansion(context.Background(), "tenant_x", before, after); err != nil {
		t.Fatalf("log mode refused: %v", err)
	}
	if len(alerted) != 1 || alerted[0] != "t9 (767)" {
		t.Fatalf("alerted = %v", alerted)
	}

	ConfigureRLSExpansionGuard(RLSExpansionEnforce, nil)
	err := checkRLSExpansion(context.Background(), "tenant_x", before, after)
	var refused *RefusedError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), `"t9"`) || !strings.Contains(err.Error(), "767") {
		t.Fatalf("enforce: err = %v", err)
	}

	// A database of the project's own: never refused, a warning instead.
	ctx := WithWarnings(WithDedicatedDB(context.Background()))
	if err := checkRLSExpansion(ctx, "tenant_x", before, after); err != nil {
		t.Fatalf("dedicated refused: %v", err)
	}
	if w := Warnings(ctx); len(w) != 1 || w[0].Code != "rls_expansion" || w[0].Table != "t9" || w[0].Estimate != 767 {
		t.Fatalf("warnings = %+v", w)
	}

	ConfigureRLSExpansionGuard(RLSExpansionOff, nil)
	if err := checkRLSExpansion(context.Background(), "tenant_x", before, after); err != nil {
		t.Fatalf("off refused: %v", err)
	}
}

func TestParseRLSExpansionMode(t *testing.T) {
	for in, want := range map[string]RLSExpansionMode{
		"": RLSExpansionLog, "log": RLSExpansionLog, "ENFORCE": RLSExpansionEnforce,
		" off ": RLSExpansionOff, "yes": RLSExpansionLog,
	} {
		if got := ParseRLSExpansionMode(in); got != want {
			t.Errorf("ParseRLSExpansionMode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWarningsMiddleware(t *testing.T) {
	h := WarningsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		AddWarning(r.Context(), Warning{Code: "rls_expansion", Table: "lag_ö", Estimate: 767, Message: "m"})
		AddWarning(r.Context(), Warning{Code: "rls_expansion", Table: "lag_ö", Estimate: 767, Message: "m"}) // deduplicated
		jsonResponse(w, map[string]string{"ok": "1"}, http.StatusCreated)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
	raw := rec.Header().Get(WarningsHeader)
	for _, r := range raw {
		if r > 0x7e {
			t.Fatalf("non-ASCII in header: %q", raw)
		}
	}
	var got []Warning
	if err := json.Unmarshal([]byte(raw), &got); err != nil || len(got) != 1 || got[0].Table != "lag_ö" || got[0].Message != "" {
		t.Fatalf("header %q → %+v, %v", raw, got, err)
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d", rec.Code)
	}
	// No warnings: no header.
	rec = httptest.NewRecorder()
	WarningsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("x"))
	})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if _, ok := rec.Header()[WarningsHeader]; ok {
		t.Fatal("header without warnings")
	}
}

func TestAsciiJSON(t *testing.T) {
	got := asciiJSON([]byte(`{"a":"ö😀"}`))
	var v map[string]string
	if err := json.Unmarshal([]byte(got), &v); err != nil || v["a"] != "ö😀" {
		t.Fatalf("%q → %v, %v", got, v, err)
	}
}

func TestHeaderWarnings_Capped(t *testing.T) {
	var list []Warning
	for i := 1; i <= 20; i++ {
		list = append(list, Warning{Code: "rls_expansion", Table: "t" + strconv.Itoa(i), Estimate: int64(500 + i), Message: strings.Repeat("x", 300)})
	}
	got := headerWarnings(list)
	if len(got) != 4 || got[0].Table != "t20" || got[2].Table != "t18" || got[3].Code != "more" || got[3].Estimate != 17 {
		t.Fatalf("got %+v", got)
	}
	b, _ := json.Marshal(got)
	if len(b) > 512 {
		t.Fatalf("header %d bytes", len(b))
	}
}

func TestRLSExpansion_CycleDeterministic(t *testing.T) {
	// A and B read each other several times, and each reads a chain; the
	// estimates must not depend on which one the walk starts from.
	build := func() *rlsGraph {
		g := chainGraph(4, 1)
		g.add("rls_table", "1", "a", []string{"true"})
		g.add("rls_table", "2", "b", []string{"true"})
		g.add("rls_policy", "pa", "a", []string{"1", "*", "2,2,2,1004", ""})
		g.add("rls_policy", "pb", "b", []string{"2", "r", "1,1,1003", ""})
		return g
	}
	first := build().expansion()
	for i := 0; i < 200; i++ {
		e := build().expansion()
		if e["1"] != first["1"] || e["2"] != first["2"] {
			t.Fatalf("run %d: a=%d b=%d, first a=%d b=%d", i, e["1"], e["2"], first["1"], first["2"])
		}
	}
	// In-cycle references count 1: a = 1 + 3 + 2·E(t4), b = 1 + 2 + 2·E(t3).
	e4, e3 := first["1004"], first["1003"]
	if first["1"] != 4+2*e4 || first["2"] != 3+2*e3 {
		t.Fatalf("a=%d b=%d (t4=%d t3=%d)", first["1"], first["2"], e4, e3)
	}
}
