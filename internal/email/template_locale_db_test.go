package email

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Custom templates per language: the send path and the console API pick
// the user's language version, then the one for all languages, then the
// built-in translation. Without ?locale= the API works as before
// languages existed.
func TestTemplateLocales(t *testing.T) {
	adminURL := os.Getenv("EMAIL_LOG_TEST_ADMIN_URL")
	if adminURL == "" {
		t.Skip("EMAIL_LOG_TEST_ADMIN_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	b := make([]byte, 6)
	_, _ = rand.Read(b)
	suffix := hex.EncodeToString(b)
	projectID := "5e1a0c9d-0000-4000-8003-" + suffix
	if _, err := pool.Exec(ctx, `INSERT INTO platform_users (id, email) VALUES ($1, $2)`, projectID, "tpl-"+suffix+"@test.local"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO projects (id, owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
		VALUES ($1, $1, 'tpl-test', $2, $3, $4, 'fr-par', 'pro', 'active')`,
		projectID, "tpl-"+suffix, "tenant_tpl_"+suffix, "b-tpl-"+suffix); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM email_templates WHERE project_id = $1`, projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM projects WHERE id = $1`, projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, projectID)
	})

	h := NewTemplateHandler(pool, nil, nil)
	r := chi.NewRouter()
	r.Get("/p/{id}/email-templates", h.HandleList())
	r.Put("/p/{id}/email-templates/{type}", h.HandleUpdate())
	r.Delete("/p/{id}/email-templates/{type}", h.HandleDelete())
	r.Post("/p/{id}/email-templates/{type}/preview", h.HandlePreview())
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, "/p/"+projectID+path, strings.NewReader(body)))
		return rec
	}
	put := func(query, subject string) {
		t.Helper()
		if rec := call(http.MethodPut, "/email-templates/verification"+query, `{"subject":"`+subject+`","body_html":"<p>`+subject+` {{.ActionURL}}</p>"}`); rec.Code != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", query, rec.Code, rec.Body.String())
		}
	}
	verification := func(query string) templateResponse {
		t.Helper()
		rec := call(http.MethodGet, "/email-templates"+query, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", query, rec.Code, rec.Body.String())
		}
		var list []templateResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		for _, tr := range list {
			if tr.TemplateType == "verification" {
				return tr
			}
		}
		t.Fatalf("GET %s: no verification template", query)
		return templateResponse{}
	}
	sendPicks := func(lang string) string {
		t.Helper()
		c, err := customTemplateFor(ctx, pool, projectID, "verification", lang)
		if err != nil {
			t.Fatal(err)
		}
		return c.Subject
	}

	// Nothing custom: built-in in the language asked for.
	if tr := verification("?locale=de"); tr.Source != "default" || tr.IsCustom || tr.Subject != DefaultTemplatesFor("de")["verification"].Subject {
		t.Errorf("de, nothing custom: %+v", tr)
	}
	if got := sendPicks("de"); got != "" {
		t.Errorf("send de, nothing custom: %q", got)
	}

	// The version for all languages (no ?locale=, as before languages).
	put("", "All")
	put("?locale=de", "Deutsch")
	if rec := call(http.MethodPut, "/email-templates/verification?locale=xx", `{"subject":"x","body_html":"x"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("PUT ?locale=xx: %d, want 400", rec.Code)
	}
	if rec := call(http.MethodPut, "/email-templates/verification?locale=DE", `{"subject":"x","body_html":"x"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("PUT ?locale=DE: %d, want 400", rec.Code)
	}

	if tr := verification(""); tr.Source != "all_languages" || tr.Subject != "All" || !tr.HasAllLanguages || strings.Join(tr.CustomLocales, ",") != "de" {
		t.Errorf("no locale: %+v", tr)
	}
	if tr := verification("?locale=de"); tr.Source != "language" || tr.Subject != "Deutsch" {
		t.Errorf("de: %+v", tr)
	}
	if tr := verification("?locale=fr"); tr.Source != "all_languages" || tr.Subject != "All" {
		t.Errorf("fr: %+v", tr)
	}
	if got := sendPicks("de"); got != "Deutsch" {
		t.Errorf("send de = %q", got)
	}
	if got := sendPicks("fr"); got != "All" {
		t.Errorf("send fr = %q", got)
	}

	// Without the version for all languages, other languages get the
	// built-in translation.
	if rec := call(http.MethodDelete, "/email-templates/verification", ""); rec.Code != http.StatusOK {
		t.Fatalf("DELETE: %d", rec.Code)
	}
	if tr := verification("?locale=fr"); tr.Source != "default" || tr.Subject != DefaultTemplatesFor("fr")["verification"].Subject {
		t.Errorf("fr after deleting all-languages: %+v", tr)
	}
	if got := sendPicks("fr"); got != "" {
		t.Errorf("send fr after deleting all-languages = %q", got)
	}
	if got := sendPicks("de"); got != "Deutsch" {
		t.Errorf("send de after deleting all-languages = %q", got)
	}
	if rec := call(http.MethodDelete, "/email-templates/verification?locale=de", ""); rec.Code != http.StatusOK {
		t.Fatalf("DELETE de: %d", rec.Code)
	}
	if got := sendPicks("de"); got != "" {
		t.Errorf("send de after deleting it = %q", got)
	}

	// {{.ExpiresIn}}: in the language for a version written for it,
	// English for the version for all languages (as before languages).
	if got := expiresIn("de", customTemplate{BodyHTML: "x", Locale: "de"}, "1h"); got != Duration("de", "1h") {
		t.Errorf("expiresIn de version = %q", got)
	}
	if got := expiresIn("de", customTemplate{BodyHTML: "x"}, "1h"); got != Duration("en", "1h") {
		t.Errorf("expiresIn all-languages version = %q", got)
	}
	if got := expiresIn("de", customTemplate{}, "1h"); got != Duration("de", "1h") {
		t.Errorf("expiresIn built-in = %q", got)
	}

	// Preview in a language: built-in parts and {{.ExpiresIn}} in it.
	rec := call(http.MethodPost, "/email-templates/password_reset/preview?locale=de", `{"subject":"","body_html":"<p>{{.ExpiresIn}}</p>"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), Duration("de", "1h")) ||
		!strings.Contains(rec.Body.String(), DefaultTemplatesFor("de")["password_reset"].Subject) {
		t.Errorf("preview de: %d %s", rec.Code, rec.Body.String())
	}
}
