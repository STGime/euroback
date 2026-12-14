package email

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"

	"github.com/eurobase/euroback/internal/auth"
	"github.com/eurobase/euroback/internal/locale"
	"github.com/eurobase/euroback/internal/plans"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TemplateHandler handles email template CRUD operations.
type TemplateHandler struct {
	pool      *pgxpool.Pool
	service   *EmailService
	limitsSvc *plans.LimitsService
}

// NewTemplateHandler creates a new template handler.
func NewTemplateHandler(pool *pgxpool.Pool, service *EmailService, limitsSvc *plans.LimitsService) *TemplateHandler {
	return &TemplateHandler{pool: pool, service: service, limitsSvc: limitsSvc}
}

type templateResponse struct {
	TemplateType string `json:"template_type"`
	Subject      string `json:"subject"`
	BodyHTML     string `json:"body_html"`
	IsCustom     bool   `json:"is_custom"`
	// Source says where subject / body_html come from for the language
	// asked for: "language" (a custom version in that language),
	// "all_languages" (the custom version for every language without
	// its own) or "default" (the built-in template in that language).
	Source string `json:"source"`
	// Locale is the language the response describes ("" = all languages).
	Locale string `json:"locale"`
	// CustomLocales lists the languages with a custom version of their
	// own; HasAllLanguages tells whether a version for all languages exists.
	CustomLocales   []string `json:"custom_locales"`
	HasAllLanguages bool     `json:"has_all_languages"`
}

// templateLocale reads the optional ?locale= of the template routes: ""
// (no parameter) is the version for all languages, as before languages
// existed; otherwise one of the supported languages, exactly.
func templateLocale(r *http.Request) (string, bool) {
	l := r.URL.Query().Get("locale")
	if l == "" {
		return "", true
	}
	return l, locale.IsSupported(l)
}

const errBadTemplateLocale = "locale must be one of the supported email languages (en, de, fr, nl, sv, es, nb) or empty for all languages"

type templateUpdateRequest struct {
	Subject  string `json:"subject"`
	BodyHTML string `json:"body_html"`
}

type previewRequest struct {
	Subject  string `json:"subject"`
	BodyHTML string `json:"body_html"`
}

// HandleList returns every template type for a project. Without
// ?locale= it describes the version for all languages (the custom one, or
// the built-in English template), as before languages existed; with
// ?locale=xx it describes what an app user with language xx gets: their
// language's custom version, else the one for all languages, else the
// built-in template in xx.
func (h *TemplateHandler) HandleList() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "id")
		lang, ok := templateLocale(r)
		if !ok {
			writeJSONError(w, errBadTemplateLocale, http.StatusBadRequest)
			return
		}

		rows, err := h.pool.Query(r.Context(),
			`SELECT template_type, locale, subject, body_html FROM public.email_templates WHERE project_id = $1`,
			projectID,
		)
		if err != nil {
			writeJSONError(w, "failed to query templates", http.StatusInternalServerError)
			return
		}
		type row struct{ subject, body string }
		custom := map[string]map[string]row{} // type → locale → row
		for rows.Next() {
			var typ, loc string
			var rw row
			if err := rows.Scan(&typ, &loc, &rw.subject, &rw.body); err != nil {
				rows.Close()
				writeJSONError(w, "failed to read templates", http.StatusInternalServerError)
				return
			}
			if custom[typ] == nil {
				custom[typ] = map[string]row{}
			}
			custom[typ][loc] = rw
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			writeJSONError(w, "failed to read templates", http.StatusInternalServerError)
			return
		}

		defaults := DefaultTemplatesFor(lang)
		result := make([]templateResponse, 0, len(defaults))
		for typ, def := range defaults {
			tr := templateResponse{TemplateType: typ, Locale: lang, CustomLocales: []string{}}
			for loc := range custom[typ] {
				if loc == "" {
					tr.HasAllLanguages = true
				} else {
					tr.CustomLocales = append(tr.CustomLocales, loc)
				}
			}
			sort.Strings(tr.CustomLocales)
			if c, ok := custom[typ][lang]; ok && lang != "" {
				tr.Subject, tr.BodyHTML, tr.IsCustom, tr.Source = c.subject, c.body, true, "language"
			} else if c, ok := custom[typ][""]; ok {
				tr.Subject, tr.BodyHTML, tr.IsCustom, tr.Source = c.subject, c.body, true, "all_languages"
			} else {
				tr.Subject, tr.BodyHTML, tr.Source = def.Subject, def.BodyHTML, "default"
			}
			result = append(result, tr)
		}
		sort.Slice(result, func(i, j int) bool { return result[i].TemplateType < result[j].TemplateType })

		writeJSON(w, result, http.StatusOK)
	}
}

// HandleUpdate upserts a custom template.
func (h *TemplateHandler) HandleUpdate() http.HandlerFunc {
	validTypes := map[string]bool{
		"verification": true, "password_reset": true,
		"welcome": true, "password_changed": true,
		"magic_link": true,
	}

	return func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "id")
		templateType := chi.URLParam(r, "type")

		// Check if plan allows custom templates.
		if h.limitsSvc != nil {
			if err := h.limitsSvc.CheckCustomTemplates(r.Context(), projectID); err != nil {
				if !errors.Is(err, plans.ErrNotOnPlan) {
					slog.Error("custom templates: plan check failed", "project_id", projectID, "error", err)
					writeJSONError(w, "couldn't check the project's plan, try again", http.StatusServiceUnavailable)
					return
				}
				writeJSONError(w, err.Error(), http.StatusForbidden)
				return
			}
		}

		if !validTypes[templateType] {
			writeJSONError(w, "invalid template type", http.StatusBadRequest)
			return
		}
		lang, ok := templateLocale(r)
		if !ok {
			writeJSONError(w, errBadTemplateLocale, http.StatusBadRequest)
			return
		}

		var req templateUpdateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, "invalid request body", http.StatusBadRequest)
			return
		}
		if req.Subject == "" || req.BodyHTML == "" {
			writeJSONError(w, "subject and body_html are required", http.StatusBadRequest)
			return
		}

		_, err := h.pool.Exec(r.Context(),
			`INSERT INTO public.email_templates (project_id, template_type, locale, subject, body_html, updated_at)
			 VALUES ($1, $2, $3, $4, $5, now())
			 ON CONFLICT (project_id, template_type, locale)
			 DO UPDATE SET subject = EXCLUDED.subject, body_html = EXCLUDED.body_html, updated_at = now()`,
			projectID, templateType, lang, req.Subject, req.BodyHTML,
		)
		if err != nil {
			slog.Error("failed to upsert template", "error", err)
			writeJSONError(w, "failed to save template", http.StatusInternalServerError)
			return
		}

		writeJSON(w, map[string]string{"status": "ok"}, http.StatusOK)
	}
}

// HandleDelete resets a template to default.
func (h *TemplateHandler) HandleDelete() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "id")
		templateType := chi.URLParam(r, "type")
		lang, ok := templateLocale(r)
		if !ok {
			writeJSONError(w, errBadTemplateLocale, http.StatusBadRequest)
			return
		}

		_, err := h.pool.Exec(r.Context(),
			`DELETE FROM public.email_templates WHERE project_id = $1 AND template_type = $2 AND locale = $3`,
			projectID, templateType, lang,
		)
		if err != nil {
			writeJSONError(w, "failed to delete template", http.StatusInternalServerError)
			return
		}

		writeJSON(w, map[string]string{"status": "ok"}, http.StatusOK)
	}
}

// HandlePreview renders a template preview with sample data.
func (h *TemplateHandler) HandlePreview() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "id")
		templateType := chi.URLParam(r, "type")

		lang, ok := templateLocale(r)
		if !ok {
			writeJSONError(w, errBadTemplateLocale, http.StatusBadRequest)
			return
		}
		var req previewRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, "invalid request body", http.StatusBadRequest)
			return
		}

		// Load project name for preview
		projectName, err := ProjectDisplayName(r.Context(), h.pool, projectID)
		if err != nil {
			projectName = "My Project"
		}

		data := TemplateData{
			UserEmail:   "user@example.com",
			ProjectName: projectName,
			ActionURL:   "https://example.com/action?token=sample-token",
			ExpiresIn:   sampleExpiresIn(templateType, lang),
		}

		subject, body, err := RenderTemplateLocale(templateType, previewLang(lang), req.Subject, req.BodyHTML, data)
		if err != nil {
			writeJSONError(w, "failed to render template: "+err.Error(), http.StatusBadRequest)
			return
		}

		writeJSON(w, map[string]string{
			"subject": subject,
			"body":    body,
		}, http.StatusOK)
	}
}

// HandleTest sends a test email to the current user.
func (h *TemplateHandler) HandleTest() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.service.Configured() {
			writeJSONError(w, "email not configured", http.StatusServiceUnavailable)
			return
		}

		claims, ok := auth.ClaimsFromContext(r.Context())
		if !ok {
			writeJSONError(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		projectID := chi.URLParam(r, "id")
		templateType := chi.URLParam(r, "type")
		lang, ok := templateLocale(r)
		if !ok {
			writeJSONError(w, errBadTemplateLocale, http.StatusBadRequest)
			return
		}

		// The template an app user with this language gets: their
		// language's custom version, else the one for all languages,
		// else the built-in translation.
		custom, err := customTemplateFor(r.Context(), h.pool, projectID, templateType, lang)
		if err != nil {
			writeJSONError(w, "failed to load template", http.StatusInternalServerError)
			return
		}
		// Off the plan, real sends use the default template: so does the test.
		if h.limitsSvc != nil && custom.BodyHTML != "" {
			if gerr := h.limitsSvc.CheckCustomTemplates(r.Context(), projectID); errors.Is(gerr, plans.ErrNotOnPlan) {
				custom = customTemplate{}
			}
		}

		projectName, _ := ProjectDisplayName(r.Context(), h.pool, projectID)
		if projectName == "" {
			projectName = "My Project"
		}

		data := TemplateData{
			UserEmail:   claims.Email,
			ProjectName: projectName,
			ActionURL:   "https://example.com/action?token=test-token",
			ExpiresIn:   expiresIn(previewLang(lang), custom, expiresKey(templateType)),
		}

		subject, body, err := RenderTemplateLocale(templateType, previewLang(lang), custom.Subject, custom.BodyHTML, data)
		if err != nil {
			writeJSONError(w, "render error: "+err.Error(), http.StatusBadRequest)
			return
		}

		if err := h.service.client.Send(r.Context(), claims.Email, "[TEST] "+subject, body); err != nil {
			writeJSONError(w, "failed to send test email: "+err.Error(), http.StatusInternalServerError)
			return
		}

		writeJSON(w, map[string]string{"status": "ok", "sent_to": claims.Email}, http.StatusOK)
	}
}

// HandleEmailStatus returns whether email is configured.
func HandleEmailStatus(svc *EmailService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]bool{"configured": svc.Configured()}, http.StatusOK)
	}
}

func writeJSON(w http.ResponseWriter, v interface{}, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, msg string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// previewLang is the language a preview or test of the version for lang is
// rendered in: the built-in parts of the version for all languages ("")
// are shown in English.
func previewLang(lang string) string {
	if lang == "" {
		return locale.Default
	}
	return lang
}

// sampleExpiresIn is the {{.ExpiresIn}} of a preview: the link lifetime
// of that email type, in the language of the version being edited (English
// for the version for all languages, as when it's sent).
func sampleExpiresIn(templateType, lang string) string {
	return Duration(previewLang(lang), expiresKey(templateType))
}

// expiresKey is the Duration key of an email type's link lifetime.
func expiresKey(templateType string) string {
	switch templateType {
	case "password_reset":
		return "1h"
	case "magic_link":
		return "15m"
	}
	return "24h"
}
