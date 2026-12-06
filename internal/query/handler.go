package query

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/eurobase/euroback/internal/db"
	"log/slog"
	"net/http"
	"strings"

	"github.com/eurobase/euroback/internal/audit"
	"github.com/eurobase/euroback/internal/events"
	"github.com/eurobase/euroback/internal/realtime"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// filterShape returns the column + operator of each filter, deliberately
// DROPPING the filter value. Filter values are routinely personal data
// (e.g. ?email=eq.john@example.com), so writing them into the append-only,
// retained, WORM-exported access log would turn the compliance log into a
// secondary PII store — the opposite of data minimisation. We log the query
// shape (which columns were filtered on, how), never the predicate values.
func filterShape(filters []Filter) []map[string]string {
	shape := make([]map[string]string, 0, len(filters))
	for _, f := range filters {
		shape = append(shape, map[string]string{"column": f.Column, "op": f.Operator})
	}
	return shape
}

// recordRead emits a personal-data access-log event for a tenant-table read.
// Fire-and-forget through the context recorder (a nil recorder is a safe
// no-op), so it never affects the read's latency or outcome.
func recordRead(ctx context.Context, table string, keys map[string]interface{}) {
	rec := audit.AccessRecorderFromContext(ctx)
	if rec == nil {
		return
	}
	endUserID := EndUserIDFromContext(ctx)
	rec.Record(audit.AccessEvent{
		ProjectID:   ProjectIDFromContext(ctx),
		EndUserID:   endUserID,
		ActorRole:   audit.EffectiveRole(KeyTypeFromContext(ctx), endUserID),
		Action:      audit.AccessActionRead,
		TargetTable: table,
		TargetKeys:  keys,
		IP:          audit.ClientIPFromContext(ctx),
	})
}

// jsonError writes a JSON error response with the given status code.
func jsonError(w http.ResponseWriter, msg string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// jsonResponse writes a JSON response with the given status code.
func jsonResponse(w http.ResponseWriter, data interface{}, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

// emitRowEvent hands a committed data-API write to the project's webhooks
// and function triggers (#845). Same payload as the realtime event.
func emitRowEvent(r *http.Request, eventType, table string, data map[string]any) {
	events.Emit(r.Context(), events.Event{
		ProjectID: ProjectIDFromContext(r.Context()),
		Type:      eventType,
		Table:     table,
		Data:      data,
	})
}

// HandleQuery returns a chi.Router that handles all /v1/db/ routes.
// Deprecated: prefer using the individual Handle* functions directly on
// the parent router so that explicit routes (like /sql) are not shadowed.
func HandleQuery(engine *QueryEngine) chi.Router {
	r := chi.NewRouter()

	r.Get("/{table}", handleSelectRows(engine))
	r.Get("/{table}/{id}", handleSelectRowByID(engine))
	r.Post("/{table}", handleInsertRow(engine, nil))
	r.Patch("/{table}/{id}", handleUpdateRow(engine, nil))
	r.Delete("/{table}/{id}", handleDeleteRow(engine, nil))

	return r
}

// HandleTableGet returns the handler for GET /v1/db/{table}.
func HandleTableGet(engine *QueryEngine) http.HandlerFunc {
	return handleSelectRows(engine)
}

// HandleTableGetByID returns the handler for GET /v1/db/{table}/{id}.
func HandleTableGetByID(engine *QueryEngine) http.HandlerFunc {
	return handleSelectRowByID(engine)
}

// HandleTableInsert returns the handler for POST /v1/db/{table}.
func HandleTableInsert(engine *QueryEngine, pub *realtime.EventPublisher) http.HandlerFunc {
	return handleInsertRow(engine, pub)
}

// HandleTableUpdate returns the handler for PATCH /v1/db/{table}/{id}.
func HandleTableUpdate(engine *QueryEngine, pub *realtime.EventPublisher) http.HandlerFunc {
	return handleUpdateRow(engine, pub)
}

// HandleTableDelete returns the handler for DELETE /v1/db/{table}/{id}.
func HandleTableDelete(engine *QueryEngine, pub *realtime.EventPublisher) http.HandlerFunc {
	return handleDeleteRow(engine, pub)
}

// HandleTableBulkDelete returns the handler for POST /v1/db/{table}/bulk-delete.
func HandleTableBulkDelete(engine *QueryEngine, pub *realtime.EventPublisher) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		schema := SchemaFromContext(r.Context())
		if schema == "" {
			jsonError(w, "tenant context not available", http.StatusBadRequest)
			return
		}

		tableName, ok := pathParam(r, "table")
		if !ok {
			jsonError(w, "invalid table name", http.StatusBadRequest)
			return
		}
		if tableName == "" {
			jsonError(w, "table name is required", http.StatusBadRequest)
			return
		}

		var body struct {
			IDs []string `json:"ids"`
		}
		if !decodeWriteBody(w, r, &body) {
			return
		}

		if len(body.IDs) == 0 {
			jsonError(w, "ids array is required", http.StatusBadRequest)
			return
		}
		if len(body.IDs) > 1000 {
			jsonError(w, "maximum 1000 IDs per request", http.StatusBadRequest)
			return
		}

		deletedRows, err := engine.DeleteRows(r.Context(), schema, tableName, body.IDs)
		if err != nil {
			slog.Error("bulk delete failed", "error", err, "schema", schema, "table", tableName)
			if !handleQueryError(w, err) {
				jsonError(w, "internal server error", http.StatusInternalServerError)
			}
			return
		}
		deleted := len(deletedRows)

		// Realtime fan-out key is the project UUID, not schema name —
		// the WebSocket subscriber also keys on the UUID (closes #62).
		projectID := ProjectIDFromContext(r.Context())
		if pub != nil {
			for _, key := range deletedRows {
				_ = pub.PublishDelete(r.Context(), projectID, tableName, map[string]interface{}{"id": key["id"]}, key)
			}
		}
		if deleted > 0 {
			evs := make([]events.Event, 0, deleted)
			for _, key := range deletedRows {
				evs = append(evs, events.Event{ProjectID: projectID, Type: events.DBDelete, Table: tableName, Data: map[string]any{"id": key["id"]}})
			}
			events.FromContext(r.Context()).EmitMany(r.Context(), evs)
		}

		slog.Debug("bulk delete complete", "schema", schema, "table", tableName, "deleted", deleted)
		jsonResponse(w, map[string]interface{}{"deleted": deleted}, http.StatusOK)
	}
}

// HandleRPC returns an http.HandlerFunc for POST /v1/db/rpc/{function}.
func HandleRPC(engine *QueryEngine) chi.Router {
	r := chi.NewRouter()
	r.Post("/{function}", handleCallFunction(engine))
	return r
}

// HandleSchemaIntrospection returns an http.HandlerFunc for schema introspection.
func HandleSchemaIntrospection(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "id")
		if projectID == "" {
			jsonError(w, "project ID is required", http.StatusBadRequest)
			return
		}

		// Look up schema name for this project.
		var schemaName string
		err := pool.QueryRow(r.Context(),
			`SELECT schema_name FROM projects WHERE id = $1`,
			projectID,
		).Scan(&schemaName)
		if err != nil {
			slog.Error("failed to look up project schema", "error", err, "project_id", projectID)
			jsonError(w, "project not found", http.StatusNotFound)
			return
		}

		// Catalog reads go to the project's dedicated database (Team,
		// #679); the projects lookup above stays on the platform DB.
		tp, err := tenantDDLPool(r.Context(), pool)
		if err != nil {
			jsonError(w, err.Error(), http.StatusServiceUnavailable)
			return
		}

		// Get all tables in the schema.
		tables, err := GetSchemaTables(r.Context(), tp, schemaName)
		if err != nil {
			slog.Error("failed to list schema tables", "error", err, "schema", schemaName)
			jsonError(w, "internal server error", http.StatusInternalServerError)
			return
		}
		tables = visibleSchemaTables(r.Context(), tables)

		// For each table, get column info enriched with constraints, indexes,
		// and triggers.
		type TableSchema struct {
			Name       string       `json:"name"`
			Columns    []ColumnInfo `json:"columns"`
			Indexes    []IndexInfo  `json:"indexes,omitempty"`
			Triggers   []DBTrigger  `json:"triggers,omitempty"`
			RLSEnabled bool         `json:"rls_enabled"`
			// ForceRLS: FORCE ROW LEVEL SECURITY, the table owner is
			// subject to the policies too.
			ForceRLS bool `json:"force_rls"`
		}

		// One query per kind for the whole schema (columns, constraints,
		// indexes, triggers, RLS flags) — not five per table, which made a
		// project with a few dozen tables take seconds.
		ctx := r.Context()
		colsBy, err := schemaColumns(ctx, tp, schemaName, nil)
		if err != nil {
			slog.Error("failed to get table columns", "error", err, "schema", schemaName)
			jsonError(w, "internal server error", http.StatusInternalServerError)
			return
		}
		consBy, err := schemaConstraints(ctx, tp, schemaName, nil)
		if err != nil {
			slog.Error("failed to get table constraints", "error", err, "schema", schemaName)
			jsonError(w, "internal server error", http.StatusInternalServerError)
			return
		}
		idxBy, err := schemaIndexes(ctx, tp, schemaName, nil)
		if err != nil {
			slog.Error("failed to get table indexes", "error", err, "schema", schemaName)
			jsonError(w, "internal server error", http.StatusInternalServerError)
			return
		}
		trgBy, err := schemaTriggers(ctx, tp, schemaName, nil)
		if err != nil {
			slog.Error("failed to get table triggers", "error", err, "schema", schemaName)
			jsonError(w, "internal server error", http.StatusInternalServerError)
			return
		}
		rlsBy, err := schemaRLS(ctx, tp, schemaName)
		if err != nil {
			slog.Error("failed to get rls flags", "error", err, "schema", schemaName)
			jsonError(w, "internal server error", http.StatusInternalServerError)
			return
		}

		result := make([]TableSchema, 0, len(tables))
		for _, t := range tables {
			triggers := trgBy[t]
			if triggers == nil {
				triggers = make([]DBTrigger, 0)
			}
			result = append(result, TableSchema{
				Name:       t,
				Columns:    applyConstraints(colsBy[t], consBy[t]),
				Indexes:    idxBy[t],
				Triggers:   triggers,
				RLSEnabled: rlsBy[t].On,
				ForceRLS:   rlsBy[t].Force,
			})
		}

		slog.Debug("schema introspection complete", "project_id", projectID, "schema", schemaName, "table_count", len(result))
		jsonResponse(w, result, http.StatusOK)
	}
}

// handleSelectRows handles GET /v1/db/{table}.
func handleSelectRows(engine *QueryEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		schema := SchemaFromContext(r.Context())
		if schema == "" {
			jsonError(w, "tenant context not available", http.StatusBadRequest)
			return
		}

		tableName, ok := pathParam(r, "table")
		if !ok {
			jsonError(w, "invalid table name", http.StatusBadRequest)
			return
		}
		if tableName == "" {
			jsonError(w, "table name is required", http.StatusBadRequest)
			return
		}

		params := ParseQueryParams(r)
		if len(params.Filters) > MaxFilters {
			jsonError(w, fmt.Sprintf("too many filters (max %d)", MaxFilters), http.StatusBadRequest)
			return
		}

		// If an aggregate is requested, use AggregateQuery instead.
		if params.Aggregate != "" {
			result, err := engine.AggregateQuery(r.Context(), schema, tableName, params)
			if err != nil {
				slog.Error("aggregate query failed", "error", err, "schema", schema, "table", tableName, "aggregate", params.Aggregate)
				if !handleQueryError(w, err) {
					jsonError(w, "internal server error", http.StatusInternalServerError)
				}
				return
			}

			slog.Debug("aggregate query complete", "schema", schema, "table", tableName, "aggregate", params.Aggregate)
			jsonResponse(w, map[string]interface{}{"result": result}, http.StatusOK)
			return
		}

		rows, totalCount, err := engine.SelectRows(r.Context(), schema, tableName, params)
		if err != nil {
			slog.Error("select query failed", "error", err, "schema", schema, "table", tableName)
			if !handleQueryError(w, err) {
				jsonError(w, "internal server error", http.StatusInternalServerError)
			}
			return
		}

		if rows == nil {
			rows = make([]map[string]interface{}, 0)
		}

		resp := map[string]interface{}{
			"data":  rows,
			"count": totalCount,
		}

		// GDPR access log: a tenant-table read happened. Record the query
		// SHAPE only (columns + operators, never predicate values, which are
		// themselves personal data) so we know who read what, when.
		recordRead(r.Context(), tableName, map[string]interface{}{
			"filters":  filterShape(params.Filters),
			"limit":    params.Limit,
			"offset":   params.Offset,
			"returned": len(rows),
		})

		slog.Debug("select query complete", "schema", schema, "table", tableName, "rows", len(rows), "total", totalCount)
		jsonResponse(w, resp, http.StatusOK)
	}
}

// handleSelectRowByID handles GET /v1/db/{table}/{id}.
func handleSelectRowByID(engine *QueryEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		schema := SchemaFromContext(r.Context())
		if schema == "" {
			jsonError(w, "tenant context not available", http.StatusBadRequest)
			return
		}

		tableName, okTable := pathParam(r, "table")
		rowID, okID := pathParam(r, "id")
		if !okTable || !okID {
			jsonError(w, "invalid table name or row ID", http.StatusBadRequest)
			return
		}
		if tableName == "" || rowID == "" {
			jsonError(w, "table name and row ID are required", http.StatusBadRequest)
			return
		}

		params := ParseQueryParams(r)
		if len(params.Filters) > MaxFilters {
			jsonError(w, fmt.Sprintf("too many filters (max %d)", MaxFilters), http.StatusBadRequest)
			return
		}
		params.Filters = append(params.Filters, Filter{
			Column:   "id",
			Operator: "eq",
			Value:    rowID,
		})
		params.Limit = 1
		params.Offset = 0

		rows, _, err := engine.SelectRows(r.Context(), schema, tableName, params)
		if err != nil {
			slog.Error("select by id failed", "error", err, "schema", schema, "table", tableName, "id", rowID)
			if !handleQueryError(w, err) {
				jsonError(w, "internal server error", http.StatusInternalServerError)
			}
			return
		}

		if len(rows) == 0 {
			jsonError(w, "row not found", http.StatusNotFound)
			return
		}

		// GDPR access log: a specific personal-data row was read.
		recordRead(r.Context(), tableName, map[string]interface{}{"id": rowID})

		jsonResponse(w, rows[0], http.StatusOK)
	}
}

// handleInsertRow handles POST /v1/db/{table}.
func handleInsertRow(engine *QueryEngine, pub *realtime.EventPublisher) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		schema := SchemaFromContext(r.Context())
		if schema == "" {
			jsonError(w, "tenant context not available", http.StatusBadRequest)
			return
		}

		tableName, ok := pathParam(r, "table")
		if !ok {
			jsonError(w, "invalid table name", http.StatusBadRequest)
			return
		}
		if tableName == "" {
			jsonError(w, "table name is required", http.StatusBadRequest)
			return
		}

		var data map[string]interface{}
		if !decodeWriteBody(w, r, &data) {
			return
		}

		row, err := engine.InsertRow(r.Context(), schema, tableName, data)
		if err != nil {
			if !errors.Is(err, ErrPlatformManagedTable) { // a refusal, logged where it is decided
				slog.Error("insert failed", "error", err, "schema", schema, "table", tableName)
			}
			if !handleQueryError(w, err) {
				jsonError(w, "internal server error", http.StatusInternalServerError)
			}
			return
		}

		if pub != nil {
			_ = pub.PublishInsert(r.Context(), ProjectIDFromContext(r.Context()), tableName, PublishableRow(tableName, row))
		}
		emitRowEvent(r, events.DBInsert, tableName, PublishableRow(tableName, row))

		slog.Debug("row inserted", "schema", schema, "table", tableName)
		jsonResponse(w, row, http.StatusCreated)
	}
}

// handleUpdateRow handles PATCH /v1/db/{table}/{id}.
func handleUpdateRow(engine *QueryEngine, pub *realtime.EventPublisher) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		schema := SchemaFromContext(r.Context())
		if schema == "" {
			jsonError(w, "tenant context not available", http.StatusBadRequest)
			return
		}

		tableName, okTable := pathParam(r, "table")
		rowID, okID := pathParam(r, "id")
		if !okTable || !okID {
			jsonError(w, "invalid table name or row ID", http.StatusBadRequest)
			return
		}
		if tableName == "" || rowID == "" {
			jsonError(w, "table name and row ID are required", http.StatusBadRequest)
			return
		}

		var data map[string]interface{}
		if !decodeWriteBody(w, r, &data) {
			return
		}

		row, err := engine.UpdateRow(r.Context(), schema, tableName, rowID, data)
		if err != nil {
			if !errors.Is(err, ErrPlatformManagedTable) { // a refusal, logged where it is decided
				slog.Error("update failed", "error", err, "schema", schema, "table", tableName, "id", rowID)
			}
			if !handleQueryError(w, err) {
				jsonError(w, "internal server error", http.StatusInternalServerError)
			}
			return
		}

		if pub != nil {
			_ = pub.PublishUpdate(r.Context(), ProjectIDFromContext(r.Context()), tableName, PublishableRow(tableName, row), nil)
		}
		emitRowEvent(r, events.DBUpdate, tableName, PublishableRow(tableName, row))

		slog.Debug("row updated", "schema", schema, "table", tableName, "id", rowID)
		jsonResponse(w, row, http.StatusOK)
	}
}

// handleDeleteRow handles DELETE /v1/db/{table}/{id}.
func handleDeleteRow(engine *QueryEngine, pub *realtime.EventPublisher) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		schema := SchemaFromContext(r.Context())
		if schema == "" {
			jsonError(w, "tenant context not available", http.StatusBadRequest)
			return
		}

		tableName, okTable := pathParam(r, "table")
		rowID, okID := pathParam(r, "id")
		if !okTable || !okID {
			jsonError(w, "invalid table name or row ID", http.StatusBadRequest)
			return
		}
		if tableName == "" || rowID == "" {
			jsonError(w, "table name and row ID are required", http.StatusBadRequest)
			return
		}

		key, err := engine.DeleteRow(r.Context(), schema, tableName, rowID)
		if err != nil {
			slog.Error("delete failed", "error", err, "schema", schema, "table", tableName, "id", rowID)
			if !handleQueryError(w, err) {
				jsonError(w, "internal server error", http.StatusInternalServerError)
			}
			return
		}

		if pub != nil {
			// key = id + the row's owner column(s), so the event reaches
			// the row's owner (#995).
			_ = pub.PublishDelete(r.Context(), ProjectIDFromContext(r.Context()), tableName, map[string]interface{}{"id": rowID}, key)
		}
		emitRowEvent(r, events.DBDelete, tableName, map[string]any{"id": rowID})

		slog.Debug("row deleted", "schema", schema, "table", tableName, "id", rowID)
		w.WriteHeader(http.StatusNoContent)
	}
}

// handleCallFunction handles POST /v1/db/rpc/{function}.
func handleCallFunction(engine *QueryEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		schema := SchemaFromContext(r.Context())
		if schema == "" {
			jsonError(w, "tenant context not available", http.StatusBadRequest)
			return
		}

		funcName, ok := pathParam(r, "function")
		if !ok {
			jsonError(w, "invalid function name", http.StatusBadRequest)
			return
		}
		if funcName == "" {
			jsonError(w, "function name is required", http.StatusBadRequest)
			return
		}

		var args map[string]interface{}
		if r.Body != nil && r.ContentLength > 0 {
			if !decodeWriteBody(w, r, &args) {
				return
			}
		}
		if args == nil {
			args = make(map[string]interface{})
		}

		result, err := engine.CallFunction(r.Context(), schema, funcName, args)
		if err != nil {
			e := rpcErrorFor(err, funcName, schema)
			if e.Status >= 500 {
				slog.Error("rpc call failed", "error", err, "schema", schema, "function", funcName)
			} else {
				slog.Info("rpc call refused", "error", err, "schema", schema, "function", funcName, "status", e.Status)
			}
			body := map[string]string{"error": e.Message}
			if e.Code != "" {
				body["code"] = e.Code
			}
			jsonResponse(w, body, e.Status)
			return
		}

		jsonResponse(w, map[string]interface{}{"result": result}, http.StatusOK)
	}
}

// maxWriteBodyBytes caps the JSON body of data API writes (insert,
// update, bulk delete, RPC). JSON of many small values takes far more
// memory once decoded than on the wire, so the body is capped before it
// is read.
const maxWriteBodyBytes = 1 << 20

// maxPlatformSQLBodyBytes caps console / MCP / CLI SQL requests, which may
// carry pasted scripts.
const maxPlatformSQLBodyBytes = 8 << 20

// decodeWriteBody decodes a data API write body into v, capped at
// maxWriteBodyBytes. On failure it writes the response (413 or 400) and
// returns false.
func decodeWriteBody(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeCappedBody(w, r, v, maxWriteBodyBytes)
}

// decodeCappedBody decodes a JSON request body into v, reading at most
// limit bytes. On failure it writes the response (413 or 400) and returns
// false.
func decodeCappedBody(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			jsonError(w, fmt.Sprintf("request body too large (max %d MiB)", limit>>20), http.StatusRequestEntityTooLarge)
			return false
		}
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return false
	}
	return true
}

// handleQueryError writes the appropriate HTTP error response for a query engine error.
// Returns true if it handled the error, false if the caller should use a generic 500.
func handleQueryError(w http.ResponseWriter, err error) bool {
	if errors.Is(err, ErrTenantLoginUnavailable) {
		// The project's per-project login couldn't be opened (not
		// configured, or a Team project's dedicated DB not serving): 503,
		// never a fall-through to a shared login. Matches /v1/db/sql + RPC.
		jsonError(w, "the project's database is not available right now", http.StatusServiceUnavailable)
		return true
	}
	if errors.Is(err, ErrPlatformManagedTable) || errors.Is(err, ErrInternalTable) {
		jsonError(w, err.Error(), http.StatusForbidden)
		return true
	}
	if errors.Is(err, db.ErrExtensionsChanged) {
		// Project code (a trigger, a policy function, an RPC body) tried to
		// change the database's extensions: refused, rolled back.
		jsonError(w, err.Error(), http.StatusForbidden)
		return true
	}
	if isRLSViolation(err) {
		policy := extractRLSPolicy(err)
		body := map[string]string{"error": "row-level security policy denied this operation"}
		if policy != "" {
			body["policy"] = policy
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(body)
		return true
	}
	// Any other permission error (e.g. a table the project's own login has
	// no privilege on, such as the credential tables): 403, not a 500.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42501" {
		jsonError(w, "permission denied", http.StatusForbidden)
		return true
	}
	// Errors the developer's own triggers or functions raise: a write
	// refused as read-only (25006, e.g. a trigger freezing a table during a
	// migration) or a RAISE EXCEPTION (P0xxx). The message is the
	// developer's own text — pass it on with the code, like RPC does,
	// instead of a 500.
	if pgErr != nil && (pgErr.Code == "25006" || strings.HasPrefix(pgErr.Code, "P0")) {
		status, msg := http.StatusBadRequest, pgErr.Message
		if pgErr.Code == "25006" {
			status = http.StatusConflict
			if msg == "" {
				msg = "table is read-only"
			}
		}
		if msg == "" {
			msg = "the operation was refused by a database function"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": pgErr.Code})
		return true
	}
	if isUniqueViolation(err) {
		field := extractConflictField(err)
		msg := "a record with this value already exists"
		if field != "" {
			msg = "a record with this " + field + " already exists"
		}
		jsonError(w, msg, http.StatusConflict)
		return true
	}
	if isTypeError(err) {
		jsonError(w, extractTypeErrorMessage(err), http.StatusBadRequest)
		return true
	}
	if isConstraintViolation(err) {
		jsonError(w, extractConstraintMessage(err), http.StatusBadRequest)
		return true
	}
	if isNotFoundError(err) {
		jsonError(w, err.Error(), http.StatusNotFound)
		return true
	}
	if isValidationError(err) {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return true
	}
	return false
}

// isNotFoundError checks if the error message indicates a not-found condition.
func isNotFoundError(err error) bool {
	msg := err.Error()
	return contains(msg, "not found") || contains(msg, "does not exist")
}

// isValidationError checks if the error message indicates a validation failure.
func isValidationError(err error) bool {
	msg := err.Error()
	return contains(msg, "invalid column") || contains(msg, "no data provided") ||
		contains(msg, "unsupported aggregate") || contains(msg, "foreign key") ||
		contains(msg, "a required field")
}

// isTypeError checks if the error is a PostgreSQL data type or syntax error (22xxx).
func isTypeError(err error) bool {
	msg := err.Error()
	return contains(msg, "SQLSTATE 22") || contains(msg, "invalid input syntax") || contains(msg, "invalid input value") || contains(msg, "out of range")
}

// extractTypeErrorMessage builds a user-friendly message from a PostgreSQL type error.
func extractTypeErrorMessage(err error) string {
	msg := err.Error()
	// "invalid input syntax for type bigint" → "invalid value for type bigint"
	if idx := strings.Index(msg, "invalid input syntax for type "); idx >= 0 {
		rest := msg[idx+len("invalid input syntax for type "):]
		if end := strings.IndexByte(rest, ' '); end >= 0 {
			return "invalid value for type " + rest[:end]
		}
		// Trim trailing quote/paren
		typeName := strings.TrimRight(rest, "\" ()")
		return "invalid value for type " + typeName
	}
	if contains(msg, "out of range") {
		return "value is out of range for this column type"
	}
	return "invalid value for this column type"
}

// isConstraintViolation checks for foreign key (23503) or not-null (23502) violations.
func isConstraintViolation(err error) bool {
	msg := err.Error()
	return contains(msg, "SQLSTATE 23503") || contains(msg, "SQLSTATE 23502") || contains(msg, "violates not-null") || contains(msg, "violates foreign key")
}

// extractConstraintMessage builds a user-friendly message from a constraint error.
func extractConstraintMessage(err error) string {
	msg := err.Error()
	if contains(msg, "violates not-null") || contains(msg, "SQLSTATE 23502") {
		field := extractConflictField(err)
		if field != "" {
			return field + " cannot be null"
		}
		return "a required field is missing"
	}
	if contains(msg, "violates foreign key") || contains(msg, "SQLSTATE 23503") {
		return "referenced record does not exist"
	}
	return "constraint violation"
}

// isUniqueViolation checks if the error is a PostgreSQL unique constraint violation (23505).
func isUniqueViolation(err error) bool {
	msg := err.Error()
	return contains(msg, "SQLSTATE 23505") || contains(msg, "duplicate key") || contains(msg, "unique constraint")
}

// isRLSViolation checks if the error is a PostgreSQL row-level security check
// failure (SQLSTATE 42501, "new row violates row-level security policy").
// SELECT-side denials silently filter rows and never reach this path; only
// INSERT/UPDATE/DELETE that fail WITH CHECK or USING surface as errors.
func isRLSViolation(err error) bool {
	msg := err.Error()
	return contains(msg, "new row violates row-level security policy") ||
		(contains(msg, "SQLSTATE 42501") && contains(msg, "row-level security"))
}

// extractRLSPolicy pulls the policy name out of a Postgres RLS violation
// message of the form: `new row violates row-level security policy "<name>" for table "<t>"`.
func extractRLSPolicy(err error) string {
	msg := err.Error()
	const marker = "row-level security policy \""
	idx := strings.Index(msg, marker)
	if idx < 0 {
		return ""
	}
	rest := msg[idx+len(marker):]
	if end := strings.IndexByte(rest, '"'); end >= 0 {
		return rest[:end]
	}
	return ""
}

// extractConflictField tries to extract the column name from a unique violation error.
func extractConflictField(err error) string {
	msg := err.Error()
	// PostgreSQL error format: "Key (email)=(alice@example.com) already exists"
	if idx := strings.Index(msg, "Key ("); idx >= 0 {
		rest := msg[idx+5:]
		if end := strings.Index(rest, ")"); end >= 0 {
			return rest[:end]
		}
	}
	return ""
}

// contains is a case-insensitive substring check.
func contains(s, substr string) bool {
	return len(s) >= len(substr) && containsLower(s, substr)
}

func containsLower(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
