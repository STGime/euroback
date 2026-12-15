package query

import (
	"context"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Row-level-security expansion.
//
// Reading a table with row-level security adds its policies to the query.
// A policy whose expression reads another protected table adds that
// table's policies too, recursively, and the server rewrites and plans the
// whole tree before it runs anything. That work isn't bounded by work_mem
// and doesn't check statement_timeout often enough: measured on PG16, a
// single chain of policies 12 levels deep takes ~700 MB to plan, 14 levels
// ~3.4 GB. On the shared cluster that stalls every project.
//
// The estimate (rlsExpansion) follows the policy graph:
//
//	E(table) = 1 + Σ over the table's policies for the command,
//	               over each table reference in their expressions:
//	                 2·E(ref)  if ref has row-level security,
//	                 E(ref)    if ref is a view,
//	                 1         otherwise.
//
// Recursion uses the SELECT policies (a subquery reads). Calibrated on
// PG16 (chains, fan-out 2 and 3): about 60–140 KB of backend memory per
// unit, so the limit of 500 is roughly 30–70 MB for one table reference;
// a statement reading several such tables adds them up. Functions called from a policy don't
// count: they aren't inlined into the query (they run at execution and are
// planned on their own).
//
// The guard (withOwnerRightsGuard) compares the estimate before and after
// a developer's SQL. On the shared cluster it refuses a change that leaves
// a table or view above the limit with a higher estimate than before; on a
// database of the project's own it only warns. Existing designs that are
// already above the limit and don't change are left alone here; the
// platform pauses those separately (public.rls_policy_blocked).

const (
	rlsExpansionLimit = 500
	rlsExpansionCap   = 1_000_000_000
)

// rlsPolicy is one policy of a table: its command and the tables its
// USING and WITH CHECK expressions read.
type rlsPolicy struct {
	table string // oid
	cmd   string // r, a, w, d or *
	using []string
	check []string
}

// rlsGraph is a schema's policy graph, from public.owner_rights_objects.
type rlsGraph struct {
	names    map[string]string // oid → name (tables and views)
	rls      map[string]bool   // table oid → row-level security on
	views    map[string][]string
	policies map[string][]rlsPolicy // table oid → policies
}

func newRLSGraph() *rlsGraph {
	return &rlsGraph{
		names:    map[string]string{},
		rls:      map[string]bool{},
		views:    map[string][]string{},
		policies: map[string][]rlsPolicy{},
	}
}

func splitOids(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := parts[:0]
	for _, p := range parts {
		if p != "" && p != "0" {
			out = append(out, p)
		}
	}
	return out
}

// add records one rls_* row; other kinds are ignored. It reports whether
// the row belonged to the graph.
func (g *rlsGraph) add(kind, key, name string, options []string) bool {
	switch kind {
	case "rls_table":
		g.names[key] = name
		g.rls[key] = len(options) > 0 && (options[0] == "true" || options[0] == "t")
	case "rls_view":
		g.names[key] = name
		if len(options) > 0 {
			g.views[key] = splitOids(options[0])
		} else {
			g.views[key] = nil
		}
	case "rls_policy":
		if len(options) < 4 {
			return true
		}
		p := rlsPolicy{table: options[0], cmd: options[1], using: splitOids(options[2]), check: splitOids(options[3])}
		g.policies[p.table] = append(g.policies[p.table], p)
	default:
		return false
	}
	return true
}

// refs lists the tables and views reading oid with cmd adds: a view's
// relations, or the tables the table's policies for cmd read (WITH CHECK
// too for INSERT and UPDATE). Nothing for a table without row-level
// security. Self references are left out (the server refuses them).
func (g *rlsGraph) refs(oid, cmd string) []string {
	var out []string
	if vr, isView := g.views[oid]; isView {
		for _, r := range vr {
			if r != oid {
				out = append(out, r)
			}
		}
		return out
	}
	if !g.rls[oid] {
		return nil
	}
	for _, p := range g.policies[oid] {
		if p.cmd != "*" && p.cmd != cmd {
			continue
		}
		for _, r := range p.using {
			if r != oid {
				out = append(out, r)
			}
		}
		if cmd == "a" || cmd == "w" {
			for _, r := range p.check {
				if r != oid {
					out = append(out, r)
				}
			}
		}
	}
	return out
}

// components numbers the strongly connected components of the graph of
// SELECT expansion (a reference expands with the referenced table's
// SELECT policies), so references inside a cycle can be cut the same way
// whatever order the graph is walked in.
func (g *rlsGraph) components() map[string]int {
	nodes := make([]string, 0, len(g.names))
	for oid := range g.names {
		nodes = append(nodes, oid)
	}
	sort.Strings(nodes)
	index, low := map[string]int{}, map[string]int{}
	onStack := map[string]bool{}
	comp := map[string]int{}
	var stack []string
	next, ncomp := 0, 0
	var visit func(v string)
	visit = func(v string) {
		index[v], low[v] = next, next
		next++
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range g.refs(v, "r") {
			if _, seen := index[w]; !seen {
				visit(w)
				if low[w] < low[v] {
					low[v] = low[w]
				}
			} else if onStack[w] && index[w] < low[v] {
				low[v] = index[w]
			}
		}
		if low[v] == index[v] {
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp[w] = ncomp
				if w == v {
					break
				}
			}
			ncomp++
		}
	}
	for _, v := range nodes {
		if _, seen := index[v]; !seen {
			visit(v)
		}
	}
	return comp
}

// expansion returns E for every table and view of the graph: the largest
// over the commands a statement can run on it. A reference to a table in
// the same cycle counts 1 (the server refuses the recursion when it
// expands it), which keeps the result independent of walk order.
func (g *rlsGraph) expansion() map[string]int64 {
	comp := g.components()
	sameCycle := func(a, b string) bool {
		ca, okA := comp[a]
		cb, okB := comp[b]
		return okA && okB && ca == cb
	}
	memo := map[string]int64{}
	var est func(oid, cmd string) int64
	weight := func(from, ref string) int64 {
		if sameCycle(from, ref) {
			return 1
		}
		if _, ok := g.views[ref]; ok {
			return est(ref, "r")
		}
		if g.rls[ref] {
			return 2 * est(ref, "r")
		}
		return 1
	}
	est = func(oid, cmd string) int64 {
		key := oid + "/" + cmd
		if v, ok := memo[key]; ok {
			return v
		}
		total := int64(1)
		for _, r := range g.refs(oid, cmd) {
			if total >= rlsExpansionCap {
				break
			}
			total += weight(oid, r)
			if total > rlsExpansionCap {
				total = rlsExpansionCap
			}
		}
		memo[key] = total
		return total
	}
	out := map[string]int64{}
	for oid := range g.names {
		var m int64
		for _, c := range []string{"r", "a", "w", "d"} {
			if v := est(oid, c); v > m {
				m = v
			}
		}
		out[oid] = m
	}
	return out
}

// rlsOverLimit is a table or view whose estimate is above the limit.
type rlsOverLimit struct {
	Name     string
	Estimate int64
}

// rlsExpansionGrowth lists the tables and views that end above the limit
// with a higher estimate than before (new ones included), largest first.
func rlsExpansionGrowth(before, after *rlsGraph) []rlsOverLimit {
	if after == nil {
		return nil
	}
	var prev map[string]int64
	if before != nil {
		prev = before.expansion()
	}
	var out []rlsOverLimit
	for oid, e := range after.expansion() {
		if e <= rlsExpansionLimit {
			continue
		}
		if p, ok := prev[oid]; ok && e <= p {
			continue
		}
		out = append(out, rlsOverLimit{Name: after.names[oid], Estimate: e})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Estimate != out[j].Estimate {
			return out[i].Estimate > out[j].Estimate
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// RLSExpansionMode is how the guard treats a change that makes a table's
// row-level security expand too far on the shared cluster.
type RLSExpansionMode string

const (
	RLSExpansionOff     RLSExpansionMode = "off"
	RLSExpansionLog     RLSExpansionMode = "log"     // log and alert, refuse nothing
	RLSExpansionEnforce RLSExpansionMode = "enforce" // refuse
)

var (
	rlsExpansionMu    sync.RWMutex
	rlsExpansionMode  = RLSExpansionLog
	rlsExpansionAlert func(schema string, tables []string)
)

// ParseRLSExpansionMode reads RLS_EXPANSION_GUARD: off, log (default) or
// enforce. Anything else is logged and treated as log.
func ParseRLSExpansionMode(v string) RLSExpansionMode {
	switch m := RLSExpansionMode(strings.ToLower(strings.TrimSpace(v))); m {
	case RLSExpansionOff, RLSExpansionLog, RLSExpansionEnforce:
		return m
	case "":
		return RLSExpansionLog
	default:
		slog.Error("RLS_EXPANSION_GUARD: unknown value, using log", "value", v)
		return RLSExpansionLog
	}
}

// ConfigureRLSExpansionGuard sets the mode and the ops alert for log mode
// (called once at startup; alert may be nil).
func ConfigureRLSExpansionGuard(mode RLSExpansionMode, alert func(schema string, tables []string)) {
	rlsExpansionMu.Lock()
	defer rlsExpansionMu.Unlock()
	rlsExpansionMode = mode
	rlsExpansionAlert = alert
}

// RLSExpansionModeFromEnv is ParseRLSExpansionMode(os.Getenv(...)).
func RLSExpansionModeFromEnv() RLSExpansionMode {
	return ParseRLSExpansionMode(os.Getenv("RLS_EXPANSION_GUARD"))
}

func currentRLSExpansionMode() (RLSExpansionMode, func(string, []string)) {
	rlsExpansionMu.RLock()
	defer rlsExpansionMu.RUnlock()
	return rlsExpansionMode, rlsExpansionAlert
}

// checkRLSExpansion applies the rule to one request's before/after
// graphs: a refusal on the shared cluster (enforce), a log line and an
// alert (log), a warning on a database of the project's own.
func checkRLSExpansion(ctx context.Context, schemaName string, before, after *rlsGraph) error {
	mode, alert := currentRLSExpansionMode()
	if mode == RLSExpansionOff {
		return nil
	}
	grown := rlsExpansionGrowth(before, after)
	if len(grown) == 0 {
		return nil
	}
	described := make([]string, len(grown))
	for i, o := range grown {
		described[i] = o.Name + " (" + strconv.FormatInt(o.Estimate, 10) + ")"
	}
	if dedicatedDatabase(ctx) {
		for _, o := range grown {
			AddWarning(ctx, Warning{
				Code:     "rls_expansion",
				Table:    o.Name,
				Estimate: o.Estimate,
				Message: "Reading " + o.Name + " expands to about " + strconv.FormatInt(o.Estimate, 10) +
					" nested row-level-security checks: its policies read protected tables whose policies read further tables. " +
					"Queries on it can take a lot of memory to plan. Flatten the chain (see Docs > Row-level security > Nested policies).",
			})
		}
		return nil
	}
	if mode == RLSExpansionLog {
		slog.Warn("rls expansion guard: change would be refused", "schema", schemaName, "tables", strings.Join(described, ", "))
		if alert != nil {
			alert(schemaName, described)
		}
		return nil
	}
	o := grown[0]
	return refusedf("reading %s would expand to about %d nested row-level-security checks (limit %d): "+
		"its policies read protected tables whose policies read further tables, and each level multiplies the work "+
		"the database does before running the query. Flatten the chain: check access against one membership table, "+
		"or move the check into a function (functions in policies aren't expanded). See Docs > Row-level security > Nested policies",
		quoteList([]string{o.Name}), o.Estimate, rlsExpansionLimit)
}

// dedicatedDatabase reports whether the request runs on a database of the
// project's own (Pro+, Team, Legal Team).
func dedicatedDatabase(ctx context.Context) bool {
	return HasDedicatedDBFromContext(ctx) || TenantPoolFromContext(ctx) != nil
}

// rlsGraphSelects is the policy graph of the schema in the CTE ns, as
// public.owner_rights_objects returns it (000187): rls_table, rls_policy
// and rls_view rows. Used by the guard's direct catalog query (databases
// without the helper) and by the RLS audit, so both see the same graph.
const rlsGraphSelects = `
		SELECT 'rls_table', c.oid::text, c.relname, ARRAY[c.relrowsecurity::text]
		  FROM pg_catalog.pg_class c
		 WHERE c.relnamespace = (SELECT oid FROM ns) AND c.relkind IN ('r', 'p')
		UNION ALL
		SELECT 'rls_policy', p.oid::text, c.relname,
		       ARRAY[c.oid::text, p.polcmd::text,
		             coalesce((SELECT pg_catalog.string_agg(m[1], ',') FROM pg_catalog.regexp_matches(coalesce(p.polqual::text, ''),
		                       ':rtekind 0 :relid (\d+)', 'g') AS m), ''),
		             coalesce((SELECT pg_catalog.string_agg(m[1], ',') FROM pg_catalog.regexp_matches(coalesce(p.polwithcheck::text, ''),
		                       ':rtekind 0 :relid (\d+)', 'g') AS m), '')]
		  FROM pg_catalog.pg_policy p
		  JOIN pg_catalog.pg_class c ON c.oid = p.polrelid
		 WHERE c.relnamespace = (SELECT oid FROM ns)
		UNION ALL
		SELECT 'rls_view', c.oid::text, c.relname,
		       ARRAY[coalesce((SELECT pg_catalog.string_agg(m[1], ',')
		                         FROM pg_catalog.pg_rewrite r,
		                              pg_catalog.regexp_matches(r.ev_action::text, ':rtekind 0 :relid (\d+)', 'g') AS m
		                        WHERE r.ev_class = c.oid AND r.rulename = '_RETURN'), '')]
		  FROM pg_catalog.pg_class c
		 WHERE c.relnamespace = (SELECT oid FROM ns) AND c.relkind IN ('v', 'm')`
