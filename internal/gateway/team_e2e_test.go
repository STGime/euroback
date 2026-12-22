package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eurobase/euroback/internal/auth"
	"github.com/eurobase/euroback/internal/cli"
	"github.com/eurobase/euroback/internal/cron"
	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/events"
	"github.com/eurobase/euroback/internal/functions"
	"github.com/eurobase/euroback/internal/jobs"
	"github.com/eurobase/euroback/internal/plans"
	"github.com/eurobase/euroback/internal/query"
	"github.com/eurobase/euroback/internal/storage"
	"github.com/eurobase/euroback/internal/tenant"
	"github.com/eurobase/euroback/internal/tenantconn"
	"github.com/eurobase/euroback/internal/tenantlogin"
	"github.com/eurobase/euroback/internal/vault"
	"github.com/eurobase/euroback/internal/workers"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
)

// TestTeamEndToEnd (#683) drives the real gateway router for a Team project
// whose tenant data lives on its own "dedicated" Postgres, and checks every
// feature reaches that database — and never the shared cluster.
//
// Three scenarios on a dedicated database (and a Free one on the shared
// cluster):
//   - fresh:    a project created as Team — the shared cluster has no
//     tenant schema, so a misrouted request errors;
//   - upgraded: a Pro project upgraded to Team — the shared cluster still
//     holds a stale copy of the schema with a decoy row, so a misrouted
//     request *succeeds* against the wrong database (the realistic prod
//     failure). Assertions read the dedicated DB directly and the decoy
//     schema must stay exactly as it was;
//   - proplus:  a project created as Pro+ — like fresh, on the other plan
//     with a database of its own.
//
// Run via scripts/test-team.sh. Known routing gaps are listed in
// teamKnownGaps with the error they fail with today: such a check SKIPs
// only while it fails *that way*; any other failure is a FAIL, and a pass
// is a FAIL too ("gap fixed — remove it from teamKnownGaps"), so the list
// can't go stale or mask a new bug. Requests that never reach the handler
// (401/403, membership 404, maintenance 503) always FAIL.
func TestTeamEndToEnd(t *testing.T) {
	cfg := teamTestConfig{
		sharedAdmin:  os.Getenv("TEAM_TEST_SHARED_ADMIN"),
		sharedGW:     os.Getenv("TEAM_TEST_SHARED_GATEWAY"),
		sharedDev:    os.Getenv("TEAM_TEST_SHARED_DEVELOPER"),
		sharedRunner: os.Getenv("TEAM_TEST_SHARED_RUNNER"),
		deno:         os.Getenv("TEAM_TEST_DENO"),
		dedOwner:     os.Getenv("TEAM_TEST_DED_OWNER"),
		dedAdmin:     os.Getenv("TEAM_TEST_DED_ADMIN"),
		s3Endpoint:   os.Getenv("TEAM_TEST_S3_ENDPOINT"),
		s3Key:        os.Getenv("TEAM_TEST_S3_KEY"),
		s3Secret:     os.Getenv("TEAM_TEST_S3_SECRET"),
	}
	if cfg.sharedAdmin == "" || cfg.dedOwner == "" || cfg.s3Endpoint == "" {
		t.Skip("run via scripts/test-team.sh")
	}
	// One instance-wide secret, as in prod: the runtime roles are
	// cluster-wide, so both scenarios' bootstraps must set the same password.
	cfg.runtimePW, cfg.readonlyPW = randHexT(t, 16), randHexT(t, 16)

	for _, sc := range []struct {
		name     string
		db       string
		upgraded bool
	}{
		{"fresh", "eb_fresh", false},
		{"upgraded", "eb_upgraded", true},
		// Pro+: created on its own database like a fresh Team project.
		{"proplus", "eb_proplus", false},
		// Free / Pro: the same checks on the shared cluster (no dedicated
		// database) — every change for Team must keep these working.
		{"free", "eurobase", false},
	} {
		t.Run(sc.name, func(t *testing.T) {
			runTeamChecks(t, setupTeamProject(t, cfg, sc.name, sc.db, sc.upgraded))
		})
	}
}

func runTeamChecks(t *testing.T, env *teamEnv) {
	sdk := func(method, path, body string) *httpResult {
		t.Helper()
		req := httptest.NewRequest(method, "http://"+env.slug+".eurobase.test"+path, strings.NewReader(body))
		req.Header.Set("apikey", env.secretKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		return &httpResult{req: method + " " + path, code: rec.Code, body: rec.Body.String()}
	}
	console := func(method, path, body string) *httpResult {
		t.Helper()
		req := httptest.NewRequest(method, "http://api.eurobase.test/platform/projects/"+env.projectID+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+env.platformJWT)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		return &httpResult{req: "console " + method + " " + path, code: rec.Code, body: rec.Body.String()}
	}

	// Credential cipher step 2: the worker re-seals legacy (raw master
	// key) Team credentials with the domain-separated version.
	check(t, env, "credential_reseal", func() error {
		ctx := context.Background()
		versions := func() (string, error) {
			var v string
			err := env.shared.QueryRow(ctx, `SELECT password_key_version || '/' || runtime_password_key_version || '/' || readonly_password_key_version
				FROM project_databases WHERE project_id = $1 AND deleted_at IS NULL`, env.projectID).Scan(&v)
			return v, err
		}
		if v, err := versions(); err != nil || v != "1/1/1" {
			return fmt.Errorf("before: key versions %q (%v), want 1/1/1", v, err)
		}
		current, err := dbprovider.NewCipher(env.keyB64, dbprovider.CipherVersion)
		if err != nil {
			return err
		}
		// As the worker runs it: on its pool (eurobase_gateway).
		repo := dbprovider.NewRepo(env.gw)
		// Rows of the other scenarios (own keys, placeholder credentials)
		// fail to open and are skipped — reported, never a panic or an abort.
		if _, _, err := repo.ResealLegacy(ctx, current); err != nil {
			return fmt.Errorf("ResealLegacy: %w", err)
		}
		want := fmt.Sprintf("%d/%d/%d", dbprovider.CipherVersion, dbprovider.CipherVersion, dbprovider.CipherVersion)
		if v, err := versions(); err != nil || v != want {
			return fmt.Errorf("after: key versions %q (%v), want %s", v, err, want)
		}
		// Idempotent, and the re-sealed owner credential still opens.
		if _, _, err := repo.ResealLegacy(ctx, current); err != nil {
			return fmt.Errorf("second pass: %w", err)
		}
		if v, err := versions(); err != nil || v != want {
			return fmt.Errorf("after a second pass: key versions %q (%v), want %s", v, err, want)
		}
		p, err := dbprovider.OpenOwnerPool(ctx, repo, current, env.projectID)
		if err != nil {
			return fmt.Errorf("open owner pool with the re-sealed credential: %w", err)
		}
		defer p.Close()
		return p.Ping(ctx)
	})

	check(t, env, "sdk_rest_insert_and_select", func() error {
		if r := sdk("POST", "/v1/db/todos", `{"title":"from-sdk"}`); r.code >= 300 {
			return r
		}
		if n := env.dedCount(t, "todos", "title = 'from-sdk'"); n != 1 {
			return fmt.Errorf("row not on the dedicated DB (count %d)", n)
		}
		r := sdk("GET", "/v1/db/todos", "")
		if r.code != 200 || !strings.Contains(r.body, "from-sdk") || strings.Contains(r.body, decoyTitle) {
			return fmt.Errorf("select read the wrong rows: %w", r)
		}
		return nil
	})

	// Proves the SDK runs on the dedicated instance as the non-owner
	// runtime role — an owner connection would bypass RLS.
	check(t, env, "sdk_sql_runtime_role_on_dedicated", func() error {
		r := sdk("POST", "/v1/db/sql", `{"sql":"SELECT current_user AS who, current_database() AS db, (SELECT count(*) FROM todos WHERE title = 'from-sdk') AS n"}`)
		if r.code != 200 {
			return r
		}
		for _, want := range []string{`"who":"eurobase_gateway"`, `"db":"` + env.dedDB + `"`, `"n":1`} {
			if !strings.Contains(r.body, want) {
				return fmt.Errorf("missing %s: %w", want, r)
			}
		}
		return nil
	})

	check(t, env, "sdk_enduser_signup_and_signin", func() error {
		creds := `{"email":"enduser@team.test","password":"Correct-horse-9"}`
		if r := sdk("POST", "/v1/auth/signup", creds); r.code >= 300 {
			return r
		}
		if n := env.dedCount(t, "users", "email = 'enduser@team.test'"); n != 1 {
			return fmt.Errorf("user not on the dedicated DB (count %d)", n)
		}
		if r := sdk("POST", "/v1/auth/signin", creds); r.code != 200 || !strings.Contains(r.body, "access_token") {
			return r
		}
		return nil
	})

	// SDK storage as a signed-in end user with the PUBLIC key, as an app
	// does: RLS applies (the secret key would be service role), so this
	// also proves the runtime — not owner — pool: another end user must
	// not see the file.
	check(t, env, "sdk_storage_upload_list_delete", func() error {
		signin := func(email string) (string, error) {
			if r := sdk("POST", "/v1/auth/signup", `{"email":"`+email+`","password":"Correct-horse-9"}`); r.code >= 300 && !strings.Contains(r.body, "already registered") {
				return "", r
			}
			r := sdk("POST", "/v1/auth/signin", `{"email":"`+email+`","password":"Correct-horse-9"}`)
			var tok struct {
				AccessToken string `json:"access_token"`
			}
			if r.code != 200 || json.Unmarshal([]byte(r.body), &tok) != nil || tok.AccessToken == "" {
				return "", fmt.Errorf("signin %s: %w", email, r)
			}
			return tok.AccessToken, nil
		}
		owner, err := signin("enduser@team.test")
		if err != nil {
			return err
		}
		other, err := signin("other@team.test")
		if err != nil {
			return err
		}
		as := func(token, method, path string) *httpResult {
			req := httptest.NewRequest(method, "http://api.eurobase.test"+path, nil)
			req.Header.Set("apikey", env.publicKey)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return &httpResult{req: method + " " + path, code: rec.Code, body: rec.Body.String()}
		}
		asUser := func(method, path string) *httpResult { return as(owner, method, path) }
		if r := env.upload(env.publicKey, owner, "http://api.eurobase.test/v1/storage/upload", "e2e/sdk.txt"); r.code >= 300 {
			return r
		}
		if r := as(other, "GET", "/v1/storage/e2e/sdk.txt"); r.code != http.StatusNotFound {
			return fmt.Errorf("another end user must not see the file (RLS; runtime pool): %w", r)
		}
		// Another end user can't list it, overwrite it, or get an upload
		// URL for it; the row keeps its owner.
		if r := as(other, "GET", "/v1/storage/"); r.code != 200 || strings.Contains(r.body, "e2e/sdk.txt") {
			return fmt.Errorf("another end user's listing must not include the file: %w", r)
		}
		if r := env.upload(env.publicKey, other, "http://api.eurobase.test/v1/storage/upload", "e2e/sdk.txt"); r.code != http.StatusForbidden {
			return fmt.Errorf("another end user's upload to the key must be refused: %w", r)
		}
		sreq := httptest.NewRequest("POST", "http://api.eurobase.test/v1/storage/signed-url", strings.NewReader(`{"key":"e2e/sdk.txt","operation":"upload","content_type":"text/plain"}`))
		sreq.Header.Set("apikey", env.publicKey)
		sreq.Header.Set("Authorization", "Bearer "+other)
		sreq.Header.Set("Content-Type", "application/json")
		srec := httptest.NewRecorder()
		env.router.ServeHTTP(srec, sreq)
		if srec.Code != http.StatusForbidden {
			return fmt.Errorf("another end user's signed upload URL for the key must be refused: %d %s", srec.Code, srec.Body.String())
		}
		if n := env.dedScalar(t, "SELECT count(*)::text FROM %s s JOIN "+pgx.Identifier{env.schema, "users"}.Sanitize()+
			" u ON u.id = s.uploaded_by WHERE s.key = 'e2e/sdk.txt' AND u.email = 'enduser@team.test'", "storage_objects"); n != "1" {
			return fmt.Errorf("the file changed owner (count %s)", n)
		}
		if r := asUser("GET", "/v1/storage/e2e/sdk.txt"); r.code >= 400 {
			return fmt.Errorf("owner download: %w", r)
		}
		if r := env.upload(env.publicKey, owner, "http://api.eurobase.test/v1/storage/upload", "e2e/sdk.txt"); r.code >= 300 {
			return fmt.Errorf("owner re-upload of their own key: %w", r)
		}
		// A console (service-role) overwrite is allowed but keeps the owner.
		if r := env.upload("", "", "http://api.eurobase.test/platform/projects/"+env.projectID+"/storage/upload", "e2e/sdk.txt"); r.code >= 300 {
			return fmt.Errorf("console overwrite: %w", r)
		}
		if n := env.dedScalar(t, "SELECT count(*)::text FROM %s s JOIN "+pgx.Identifier{env.schema, "users"}.Sanitize()+
			" u ON u.id = s.uploaded_by WHERE s.key = 'e2e/sdk.txt' AND u.email = 'enduser@team.test'", "storage_objects"); n != "1" {
			return fmt.Errorf("a console overwrite changed the owner (count %s)", n)
		}
		// Signed-URL upload: the key is claimed when the URL is issued, so
		// the file is tracked and listed for its uploader only.
		signed := func(token, key string) *httpResult {
			req := httptest.NewRequest("POST", "http://api.eurobase.test/v1/storage/signed-url",
				strings.NewReader(`{"key":"`+key+`","operation":"upload","content_type":"text/plain"}`))
			req.Header.Set("apikey", env.publicKey)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return &httpResult{req: "POST signed-url " + key, code: rec.Code, body: rec.Body.String()}
		}
		sr := signed(owner, "e2e/signed.txt")
		var su struct {
			URL string `json:"url"`
		}
		if sr.code != 200 || json.Unmarshal([]byte(sr.body), &su) != nil || su.URL == "" {
			return fmt.Errorf("signed upload URL: %w", sr)
		}
		put, _ := http.NewRequest("PUT", su.URL, strings.NewReader("signed"))
		put.Header.Set("Content-Type", "text/plain")
		resp, err := http.DefaultClient.Do(put)
		if err != nil {
			return fmt.Errorf("PUT to signed URL: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("PUT to signed URL: %s", resp.Status)
		}
		if r := asUser("GET", "/v1/storage/"); !strings.Contains(r.body, "e2e/signed.txt") {
			return fmt.Errorf("the uploader's listing must include their signed-URL upload: %w", r)
		}
		if r := as(other, "GET", "/v1/storage/"); strings.Contains(r.body, "e2e/signed.txt") {
			return fmt.Errorf("another end user's listing must not include it: %w", r)
		}
		// An object in S3 without a tracking row has no owner to check:
		// end users can't claim it.
		if err := env.s3.UploadObject(context.Background(), env.bucket, "e2e/untracked.txt", strings.NewReader("x"), "text/plain", 1); err != nil {
			return err
		}
		if r := env.upload(env.publicKey, other, "http://api.eurobase.test/v1/storage/upload", "e2e/untracked.txt"); r.code != http.StatusForbidden {
			return fmt.Errorf("claiming an untracked existing object must be refused: %w", r)
		}
		// Filtered listing refills from later S3 pages: with limit=1 the
		// other user's only file sorts after three keys they can't see.
		if r := env.upload(env.publicKey, other, "http://api.eurobase.test/v1/storage/upload", "e2e/zz-other.txt"); r.code >= 300 {
			return r
		}
		if r := as(other, "GET", "/v1/storage/?limit=1"); r.code != 200 || !strings.Contains(r.body, "e2e/zz-other.txt") {
			return fmt.Errorf("limit=1 listing must reach the caller's file past others' keys: %w", r)
		}
		// A still-valid JWT of a deleted end user: 401, not 500.
		gone, err := signin("gone@team.test")
		if err != nil {
			return err
		}
		if _, err := env.ded.Exec(context.Background(), fmt.Sprintf(`DELETE FROM %s WHERE email = 'gone@team.test'`,
			pgx.Identifier{env.schema, "users"}.Sanitize())); err != nil {
			return err
		}
		if r := env.upload(env.publicKey, gone, "http://api.eurobase.test/v1/storage/upload", "e2e/gone.txt"); r.code != http.StatusUnauthorized {
			return fmt.Errorf("upload by a deleted end user: want 401: %w", r)
		}
		if n := env.dedCount(t, "storage_objects", "key = 'e2e/sdk.txt'"); n != 1 {
			return fmt.Errorf("storage metadata not on the dedicated DB (count %d)", n)
		}
		if n := env.dedScalar(t, "SELECT count(*)::text FROM %s s JOIN "+pgx.Identifier{env.schema, "users"}.Sanitize()+
			" u ON u.id = s.uploaded_by WHERE s.key = 'e2e/sdk.txt'", "storage_objects"); n != "1" {
			return fmt.Errorf("uploaded_by doesn't point at the dedicated users table (count %s)", n)
		}
		if r := asUser("GET", "/v1/storage/"); r.code != 200 || !strings.Contains(r.body, "e2e/sdk.txt") {
			return fmt.Errorf("list: %w", r)
		}
		if r := asUser("DELETE", "/v1/storage/e2e/sdk.txt"); r.code >= 300 {
			return r
		}
		if n := env.dedCount(t, "storage_objects", "key = 'e2e/sdk.txt'"); n != 0 {
			return fmt.Errorf("storage metadata not deleted on the dedicated DB (count %d)", n)
		}
		return nil
	})

	// A server using the project's secret key (no end-user session, so no
	// Authorization header — as the SDK sends it) is the service role on
	// /v1/storage, as on /v1/db: it uploads developer files, lists the
	// bucket, issues upload URLs and deletes. A public key alone still
	// can't write.
	check(t, env, "storage_secret_key", func() error {
		callAs := func(method, path, apiKey, jwt, contentType string, body io.Reader) *httpResult {
			req := httptest.NewRequest(method, "http://api.eurobase.test"+path, body)
			req.Header.Set("apikey", apiKey)
			if jwt != "" {
				req.Header.Set("Authorization", "Bearer "+jwt)
			}
			if contentType != "" {
				req.Header.Set("Content-Type", contentType)
			}
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return &httpResult{req: method + " " + path, code: rec.Code, body: rec.Body.String()}
		}
		call := func(method, path, apiKey, contentType string, body io.Reader) *httpResult {
			return callAs(method, path, apiKey, "", contentType, body)
		}
		uploadAs := func(apiKey, jwt, key string) *httpResult {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			_ = mw.WriteField("key", key)
			fw, _ := mw.CreateFormFile("file", "server.txt")
			_, _ = fw.Write([]byte("from the server"))
			_ = mw.Close()
			return callAs("POST", "/v1/storage/upload", apiKey, jwt, mw.FormDataContentType(), &buf)
		}
		upload := func(apiKey, key string) *httpResult { return uploadAs(apiKey, "", key) }
		owner := func(key string) string {
			return env.dedScalar(t, "SELECT coalesce(uploaded_by::text, '<null>') FROM %s WHERE key = '"+key+"'", "storage_objects")
		}
		if r := upload(env.publicKey, "server/anon.txt"); r.code != http.StatusUnauthorized {
			return fmt.Errorf("public key alone must not upload: %w", r)
		}
		if r := upload(env.secretKey, "server/report.txt"); r.code >= 300 {
			return fmt.Errorf("secret-key upload: %w", r)
		}
		if o := owner("server/report.txt"); o != "<null>" {
			return fmt.Errorf("a secret-key upload must be a developer file (uploaded_by NULL), got %q", o)
		}
		if r := call("GET", "/v1/storage/server/report.txt", env.secretKey, "", nil); r.code != 200 || r.body != "from the server" {
			return fmt.Errorf("secret-key download of its own upload: %w", r)
		}
		// The listing is the bucket's, as for the console: it includes a
		// console upload too.
		if r := env.upload("", "", "http://api.eurobase.test/platform/projects/"+env.projectID+"/storage/upload", "server/console.txt"); r.code >= 300 {
			return fmt.Errorf("console upload: %w", r)
		}
		if r := call("GET", "/v1/storage/?prefix=server/", env.secretKey, "", nil); r.code != 200 ||
			!strings.Contains(r.body, "server/report.txt") || !strings.Contains(r.body, "server/console.txt") {
			return fmt.Errorf("secret-key listing must include server and console uploads: %w", r)
		}
		if r := call("GET", "/v1/storage/server/console.txt", env.secretKey, "", nil); r.code != 200 {
			return fmt.Errorf("secret-key download of a console upload: %w", r)
		}
		// Upload URL: the key is tracked when the URL is issued (the PUT
		// bypasses the gateway), so the file can be read back.
		sr := call("POST", "/v1/storage/signed-url", env.secretKey, "application/json",
			strings.NewReader(`{"key":"server/signed.txt","operation":"upload","content_type":"text/plain"}`))
		var su struct {
			URL string `json:"url"`
		}
		if sr.code != 200 || json.Unmarshal([]byte(sr.body), &su) != nil || su.URL == "" {
			return fmt.Errorf("secret-key upload URL: %w", sr)
		}
		put, _ := http.NewRequest("PUT", su.URL, strings.NewReader("signed by server"))
		put.Header.Set("Content-Type", "text/plain")
		resp, err := http.DefaultClient.Do(put)
		if err != nil {
			return fmt.Errorf("PUT to signed URL: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("PUT to signed URL: %s", resp.Status)
		}
		if o := owner("server/signed.txt"); o != "<null>" {
			return fmt.Errorf("a secret-key upload URL must track a developer file, got %q", o)
		}
		if r := call("GET", "/v1/storage/server/signed.txt", env.secretKey, "", nil); r.code != 200 || r.body != "signed by server" {
			return fmt.Errorf("secret-key download of an upload-URL upload: %w", r)
		}
		if r := call("POST", "/v1/storage/signed-url", env.publicKey, "application/json",
			strings.NewReader(`{"key":"server/signed2.txt","operation":"upload","content_type":"text/plain"}`)); r.code != http.StatusUnauthorized {
			return fmt.Errorf("public key alone must not get an upload URL: %w", r)
		}
		if r := call("DELETE", "/v1/storage/server/console.txt", env.publicKey, "", nil); r.code != http.StatusUnauthorized {
			return fmt.Errorf("public key alone must not delete: %w", r)
		}
		// Secret key + end-user JWT is the service role (as on /v1/db): a
		// new file is a developer file; overwriting an end user's file
		// keeps its owner.
		if r := call("POST", "/v1/auth/signup", env.publicKey, "application/json",
			strings.NewReader(`{"email":"serverkey@team.test","password":"Correct-horse-9"}`)); r.code >= 300 && !strings.Contains(r.body, "already registered") {
			return r
		}
		si := call("POST", "/v1/auth/signin", env.publicKey, "application/json",
			strings.NewReader(`{"email":"serverkey@team.test","password":"Correct-horse-9"}`))
		var tok struct {
			AccessToken string `json:"access_token"`
		}
		if si.code != 200 || json.Unmarshal([]byte(si.body), &tok) != nil || tok.AccessToken == "" {
			return fmt.Errorf("signin: %w", si)
		}
		if r := uploadAs(env.publicKey, tok.AccessToken, "server/user.txt"); r.code >= 300 {
			return fmt.Errorf("end-user upload: %w", r)
		}
		userOwner := owner("server/user.txt")
		if userOwner == "<null>" {
			return fmt.Errorf("an end-user upload must record its owner")
		}
		if r := uploadAs(env.secretKey, tok.AccessToken, "server/user.txt"); r.code >= 300 {
			return fmt.Errorf("secret-key overwrite with a JWT: %w", r)
		}
		if o := owner("server/user.txt"); o != userOwner {
			return fmt.Errorf("a secret-key overwrite must keep the end user as owner, got %q", o)
		}
		if r := uploadAs(env.secretKey, tok.AccessToken, "server/both.txt"); r.code >= 300 {
			return fmt.Errorf("secret-key upload with a JWT: %w", r)
		}
		if o := owner("server/both.txt"); o != "<null>" {
			return fmt.Errorf("a secret-key upload with a JWT must be a developer file, got %q", o)
		}
		for _, k := range []string{"server/report.txt", "server/console.txt", "server/signed.txt", "server/user.txt", "server/both.txt"} {
			if r := call("DELETE", "/v1/storage/"+k, env.secretKey, "", nil); r.code >= 300 {
				return fmt.Errorf("secret-key delete %s: %w", k, r)
			}
		}
		if n := env.dedCount(t, "storage_objects", "key LIKE 'server/%'"); n != 0 {
			return fmt.Errorf("deleted objects still tracked (count %d)", n)
		}
		// Export archives stay console-admin only, also for the secret key.
		exportKey := "exports/" + env.projectID + "/x.zip"
		if r := upload(env.secretKey, exportKey); r.code != http.StatusForbidden {
			return fmt.Errorf("secret-key write into the export namespace must be refused: %w", r)
		}
		if err := env.s3.UploadObject(context.Background(), env.bucket, exportKey, strings.NewReader("zip"), "application/zip", 3); err != nil {
			return err
		}
		if r := call("GET", "/v1/storage/"+exportKey, env.secretKey, "", nil); r.code != http.StatusNotFound {
			return fmt.Errorf("secret-key download of an export archive must be refused: %w", r)
		}
		if r := call("POST", "/v1/storage/signed-url", env.secretKey, "application/json",
			strings.NewReader(`{"key":"`+exportKey+`","operation":"download"}`)); r.code != http.StatusNotFound {
			return fmt.Errorf("secret-key download URL for an export archive must be refused: %w", r)
		}
		if r := call("GET", "/v1/storage/?prefix=exports/", env.secretKey, "", nil); r.code != 200 || strings.Contains(r.body, exportKey) {
			return fmt.Errorf("secret-key listing must hide export archives: %w", r)
		}
		return env.s3.DeleteObject(context.Background(), env.bucket, exportKey)
	})

	// #697 shared folders: developer-uploaded files become readable by end
	// users (never writable) once their folder is shared.
	check(t, env, "storage_shared_folders", func() error {
		ctx := context.Background()
		_ = ctx
		call := func(method, path, apiKey, bearer, body string) *httpResult {
			req := httptest.NewRequest(method, "http://api.eurobase.test"+path, strings.NewReader(body))
			if apiKey != "" {
				req.Header.Set("apikey", apiKey)
			}
			if bearer != "" {
				req.Header.Set("Authorization", "Bearer "+bearer)
			}
			if body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return &httpResult{req: method + " " + path, code: rec.Code, body: rec.Body.String()}
		}
		sharing := "/platform/projects/" + env.projectID + "/storage-sharing"
		setShare := func(prefix, vis string) *httpResult {
			return call("PUT", sharing+"/", "", env.platformJWT, `{"prefix":"`+prefix+`","visibility":"`+vis+`"}`)
		}
		r := call("POST", "/v1/auth/signin", env.publicKey, "", `{"email":"enduser@team.test","password":"Correct-horse-9"}`)
		var tok struct {
			AccessToken string `json:"access_token"`
		}
		if r.code != 200 || json.Unmarshal([]byte(r.body), &tok) != nil || tok.AccessToken == "" {
			return fmt.Errorf("signin: %w", r)
		}
		user := tok.AccessToken
		// Developer upload (console → no owner).
		if r := env.upload("", "", "http://api.eurobase.test/platform/projects/"+env.projectID+"/storage/upload", "themes/hero.txt"); r.code >= 300 {
			return fmt.Errorf("console upload: %w", r)
		}
		if r := call("GET", "/v1/storage/themes/hero.txt", env.publicKey, user, ""); r.code != http.StatusNotFound {
			return fmt.Errorf("unshared developer file must be invisible to end users: %w", r)
		}
		if r := setShare("exports/", "public"); r.code != http.StatusBadRequest {
			return fmt.Errorf("sharing exports/ must be refused: %w", r)
		}
		// End users can't create rules through the SDK table API.
		call("POST", "/v1/db/storage_shared_prefixes", env.publicKey, user, `{"prefix":"themes/","visibility":"public"}`)
		if n := env.dedCount(t, "storage_shared_prefixes", "true"); n != 0 {
			return fmt.Errorf("an end user created a sharing rule via the SDK (count %d)", n)
		}
		// authenticated
		if r := setShare("themes", "authenticated"); r.code != 200 || !strings.Contains(r.body, `"themes/"`) {
			return fmt.Errorf("set authenticated: %w", r)
		}
		if r := call("GET", "/v1/storage/themes/hero.txt", env.publicKey, user, ""); r.code != 200 || r.body != "hello team" {
			return fmt.Errorf("signed-in user must read an authenticated-shared file: %w", r)
		}
		if r := call("GET", "/v1/storage/?prefix=themes/", env.publicKey, user, ""); r.code != 200 || !strings.Contains(r.body, "themes/hero.txt") {
			return fmt.Errorf("signed-in user's listing must include it: %w", r)
		}
		if r := call("GET", "/v1/storage/themes/hero.txt", env.publicKey, "", ""); r.code != http.StatusNotFound {
			return fmt.Errorf("anonymous caller must not read an authenticated-shared file: %w", r)
		}
		// Never writable by end users.
		if r := env.upload(env.publicKey, user, "http://api.eurobase.test/v1/storage/upload", "themes/hero.txt"); r.code != http.StatusForbidden {
			return fmt.Errorf("end user overwrite of a shared file must be refused: %w", r)
		}
		if r := call("DELETE", "/v1/storage/themes/hero.txt", env.publicKey, user, ""); r.code < 400 {
			return fmt.Errorf("end user delete of a shared file must be refused: %w", r)
		}
		// The policies themselves, as the end user on the runtime role
		// (not superuser — RLS applies): no insert under a shared folder,
		// no moving an own row into one.
		uid := env.dedScalar(t, "SELECT id::text FROM %s WHERE email = 'enduser@team.test'", "users")
		// Refused means refused by RLS (42501), not any error.
		rlsRefused := func(err error) bool {
			var pgErr *pgconn.PgError
			return errors.As(err, &pgErr) && pgErr.Code == "42501"
		}
		asEndUser := func(stmts ...string) error {
			tx, err := env.rt.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			if _, err := tx.Exec(ctx, `SELECT set_config('app.end_user_id', $1, true), set_config('app.end_user_role', 'authenticated', true)`, uid); err != nil {
				return err
			}
			for _, q := range stmts {
				if _, err := tx.Exec(ctx, q, uid); err != nil {
					return err
				}
			}
			return nil
		}
		so := pgx.Identifier{env.schema, "storage_objects"}.Sanitize()
		if err := asEndUser(`INSERT INTO ` + so + ` (key, uploaded_by) VALUES ('themes/rls-plant.txt', $1::uuid)`); !rlsRefused(err) {
			return fmt.Errorf("RLS must refuse an end user's row under a shared folder: %v", err)
		}
		if err := asEndUser(`INSERT INTO `+so+` (key, uploaded_by) VALUES ('mine/rls.txt', $1::uuid)`,
			`UPDATE `+so+` SET key = 'themes/rls-moved.txt' WHERE key = 'mine/rls.txt' AND uploaded_by = $1::uuid`); !rlsRefused(err) {
			return fmt.Errorf("RLS must refuse moving an own row into a shared folder: %v", err)
		}
		if err := asEndUser(`INSERT INTO ` + so + ` (key, uploaded_by) VALUES ('mine/rls-ok.txt', $1::uuid)`); err != nil {
			return fmt.Errorf("RLS: an end user's own insert outside shared folders must work: %v", err)
		}
		// The data API is read-only on platform-managed tables for SDK callers.
		if r := call("PATCH", "/v1/db/storage_objects/00000000-0000-0000-0000-000000000000", env.publicKey, user, `{"size_bytes":0}`); r.code < 400 || !strings.Contains(r.body, "read-only") {
			return fmt.Errorf("data API writes to storage_objects must be refused: %w", r)
		}
		// …while the secret key (the developer's server) may still write it.
		heroID := env.dedScalar(t, "SELECT id::text FROM %s WHERE key = 'themes/hero.txt'", "storage_objects")
		if r := call("PATCH", "/v1/db/storage_objects/"+heroID, env.secretKey, "", `{"content_type":"text/plain"}`); r.code != 200 {
			return fmt.Errorf("secret-key write to storage_objects must still work: %w", r)
		}
		if r := call("GET", "/v1/db/storage_objects?select=uploaded_by", env.publicKey, user, ""); r.code < 400 {
			return fmt.Errorf("selecting uploaded_by via the data API must be refused: %w", r)
		}
		// Shared folders hold developer files only: an end user can't plant
		// a new file there (it would be served to everyone) — upload or
		// upload URL — nor squat a name before the developer uploads it.
		if r := env.upload(env.publicKey, user, "http://api.eurobase.test/v1/storage/upload", "themes/planted.html"); r.code != http.StatusForbidden {
			return fmt.Errorf("end user upload of a new file into a shared folder must be refused: %w", r)
		}
		if r := call("POST", "/v1/storage/signed-url", env.publicKey, user, `{"key":"themes/planted2.html","operation":"upload","content_type":"text/html"}`); r.code != http.StatusForbidden {
			return fmt.Errorf("end user upload URL into a shared folder must be refused: %w", r)
		}
		// …nor through the table API (the storage_insert policy refuses it).
		call("POST", "/v1/db/storage_objects", env.publicKey, user, `{"key":"themes/planted3.html","content_type":"text/html"}`)
		if n := env.dedCount(t, "storage_objects", "key LIKE 'themes/planted%'"); n != 0 {
			return fmt.Errorf("a planted file was recorded (count %d)", n)
		}
		// Who uploaded what isn't readable through the SDK table API.
		if r := call("GET", "/v1/db/storage_objects", env.publicKey, user, ""); strings.Contains(r.body, "uploaded_by") && r.code == 200 {
			return fmt.Errorf("uploaded_by must not be exposed via /v1/db: %w", r)
		}
		// public
		if r := setShare("themes/", "public"); r.code != 200 {
			return fmt.Errorf("set public: %w", r)
		}
		// Anonymous listing shows only public files, and the cursor never
		// reveals a hidden key (an S3 continuation token would): a private
		// file that sorts right after the public one must not leak.
		if r := env.upload(env.publicKey, user, "http://api.eurobase.test/v1/storage/upload", "themesz-private/a.txt"); r.code >= 300 {
			return fmt.Errorf("private upload: %w", r)
		}
		anonList := call("GET", "/v1/storage/?limit=1", env.publicKey, "", "")
		var page struct {
			Objects []struct {
				Key string `json:"key"`
			} `json:"objects"`
			NextCursor string `json:"next_cursor"`
		}
		if anonList.code != 200 || json.Unmarshal([]byte(anonList.body), &page) != nil ||
			len(page.Objects) != 1 || page.Objects[0].Key != "themes/hero.txt" {
			return fmt.Errorf("anonymous listing must show only public files: %w", anonList)
		}
		if page.NextCursor != "" && page.NextCursor != "themes/hero.txt" {
			return fmt.Errorf("anonymous listing cursor %q must be empty or the last visible key", page.NextCursor)
		}
		if r := call("GET", "/v1/storage/?cursor="+url.QueryEscape(page.NextCursor), env.publicKey, "", ""); r.code != 200 || strings.Contains(r.body, "themesz-private") {
			return fmt.Errorf("anonymous listing leaked a private key: %w", r)
		}
		// Serving headers (#697 follow-up): a file stored without a type is
		// served with a passive one from its extension, cacheable for
		// anonymous public reads; HEAD works; an uploaded HTML file is never
		// served as a document on the project's origin.
		raw := func(method, path string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, "http://api.eurobase.test"+path, nil)
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return rec
		}
		pub := "?apikey=" + env.publicKey
		if rec := raw("GET", "/v1/storage/themes/hero.txt"+pub); rec.Code != 200 ||
			!strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") ||
			rec.Header().Get("Cache-Control") != "public, max-age=300" {
			return fmt.Errorf("public GET headers: %d %q %q", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"))
		}
		if rec := raw("HEAD", "/v1/storage/themes/hero.txt"+pub); rec.Code != 200 || rec.Body.Len() != 0 ||
			rec.Header().Get("Content-Length") == "" {
			return fmt.Errorf("public HEAD: %d len=%q body=%d", rec.Code, rec.Header().Get("Content-Length"), rec.Body.Len())
		}
		// An HTML file — stored without a type, or explicitly as text/html
		// or a type list a browser would read as HTML — is never rendered
		// inline.
		for _, tc := range []struct{ key, partType string }{
			{"themes/page.html", ""},
			{"themes/explicit.html", "text/html"},
			{"themes/sneaky.txt", "text/plain, text/html"},
		} {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			_ = mw.WriteField("key", tc.key)
			hdr := textproto.MIMEHeader{}
			hdr.Set("Content-Disposition", `form-data; name="file"; filename="x"`)
			if tc.partType != "" {
				hdr.Set("Content-Type", tc.partType)
			}
			fw, _ := mw.CreatePart(hdr)
			_, _ = fw.Write([]byte("<script>alert(1)</script>"))
			_ = mw.Close()
			req := httptest.NewRequest("POST", "http://api.eurobase.test/platform/projects/"+env.projectID+"/storage/upload", &buf)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			req.Header.Set("Authorization", "Bearer "+env.platformJWT)
			up := httptest.NewRecorder()
			env.router.ServeHTTP(up, req)
			if up.Code >= 300 {
				return fmt.Errorf("console upload %s: %d %s", tc.key, up.Code, up.Body.String())
			}
			rec := raw("GET", "/v1/storage/"+tc.key+pub)
			if rec.Code != 200 || rec.Header().Get("Content-Disposition") != "attachment" {
				return fmt.Errorf("%s (%q) must be served as an attachment: %d %q %q", tc.key, tc.partType, rec.Code,
					rec.Header().Get("Content-Type"), rec.Header().Get("Content-Disposition"))
			}
		}
		// Byte ranges (Safari / iOS media), validators, cache keying.
		rreq := httptest.NewRequest("GET", "http://api.eurobase.test/v1/storage/themes/hero.txt"+pub, nil)
		rreq.Header.Set("Range", "bytes=0-4")
		rrec := httptest.NewRecorder()
		env.router.ServeHTTP(rrec, rreq)
		if rrec.Code != http.StatusPartialContent || rrec.Body.String() != "hello" ||
			!strings.HasPrefix(rrec.Header().Get("Content-Range"), "bytes 0-4/") {
			return fmt.Errorf("range request: %d %q %q", rrec.Code, rrec.Header().Get("Content-Range"), rrec.Body.String())
		}
		if rec := raw("GET", "/v1/storage/themes/hero.txt"+pub); rec.Header().Get("Accept-Ranges") != "bytes" ||
			rec.Header().Get("ETag") == "" || !strings.Contains(strings.Join(rec.Header().Values("Vary"), ","), "apikey") {
			return fmt.Errorf("download validators / Vary: %q %q %q", rec.Header().Get("Accept-Ranges"), rec.Header().Get("ETag"), rec.Header().Values("Vary"))
		}
		// Anonymous download URLs are capped at 1 h.
		if r := call("POST", "/v1/storage/signed-url", env.publicKey, "", `{"key":"themes/hero.txt","operation":"download","expires_in":604800}`); r.code != 200 || !strings.Contains(r.body, "X-Amz-Expires=3600") {
			return fmt.Errorf("anonymous download URL must be capped at 1 h: %w", r)
		}
		if r := call("GET", "/v1/storage/themes/hero.txt?apikey="+env.publicKey, "", "", ""); r.code != 200 || r.body != "hello team" {
			return fmt.Errorf("anonymous caller must read a public-shared file (apikey in the URL): %w", r)
		}
		if r := call("GET", "/v1/storage/?prefix=themes/", env.publicKey, "", ""); r.code != 200 || !strings.Contains(r.body, "themes/hero.txt") {
			return fmt.Errorf("anonymous listing of a public folder: %w", r)
		}
		if r := call("POST", "/v1/storage/signed-url", env.publicKey, "", `{"key":"themes/hero.txt","operation":"download"}`); r.code != 200 {
			return fmt.Errorf("anonymous signed download URL for a public file: %w", r)
		}
		if r := call("POST", "/v1/storage/signed-url", env.publicKey, "", `{"key":"themes/new.txt","operation":"upload","content_type":"text/plain"}`); r.code != http.StatusUnauthorized {
			return fmt.Errorf("anonymous upload URL must be refused: %w", r)
		}
		// Rules listing, then unshare → private again.
		if r := call("GET", sharing+"/", "", env.platformJWT, ""); r.code != 200 || !strings.Contains(r.body, `"public"`) {
			return fmt.Errorf("list rules: %w", r)
		}
		if r := call("DELETE", sharing+"/?prefix=themes/", "", env.platformJWT, ""); r.code != http.StatusNoContent {
			return fmt.Errorf("remove rule: %w", r)
		}
		if r := call("GET", "/v1/storage/themes/hero.txt", env.publicKey, user, ""); r.code != http.StatusNotFound {
			return fmt.Errorf("after unsharing the file must be private again: %w", r)
		}
		return nil
	})

	// Files imported from another service (CLI: import supabase storage):
	// the console's import API records each file with its owner and hands
	// out an upload URL; the bytes go straight to the bucket; complete
	// records the size. The owner keeps their access, nobody else gets
	// it, a resumed import skips what is there, and an import never takes
	// a key from another file.
	check(t, env, "storage_import", func() error {
		sdkAs := func(method, path, apiKey, jwt string) *httpResult {
			req := httptest.NewRequest(method, "http://"+env.slug+".eurobase.test"+path, nil)
			req.Header.Set("apikey", apiKey)
			if jwt != "" {
				req.Header.Set("Authorization", "Bearer "+jwt)
			}
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return &httpResult{req: method + " " + path, code: rec.Code, body: rec.Body.String()}
		}
		signIn := func(email string) (id, token string, err error) {
			sdk("POST", "/v1/auth/signup", `{"email":"`+email+`","password":"Correct-horse-9"}`)
			si := sdk("POST", "/v1/auth/signin", `{"email":"`+email+`","password":"Correct-horse-9"}`)
			var tok struct {
				AccessToken string `json:"access_token"`
				User        struct {
					ID string `json:"id"`
				} `json:"user"`
			}
			if err := json.Unmarshal([]byte(si.body), &tok); err != nil || tok.AccessToken == "" {
				return "", "", fmt.Errorf("sign in %s: %w", email, si)
			}
			return tok.User.ID, tok.AccessToken, nil
		}
		alice, aliceJWT, err := signIn("import-alice@team.test")
		if err != nil {
			return err
		}
		_, bobJWT, err := signIn("import-bob@team.test")
		if err != nil {
			return err
		}
		type result struct {
			Key, Status, URL, Code, Error string
			Headers                       map[string]string
			Size                          int64
		}
		importBatch := func(objects ...map[string]any) ([]result, error) {
			b, _ := json.Marshal(map[string]any{"objects": objects})
			r := console("POST", "/storage/import", string(b))
			var out struct{ Results []result }
			if r.code != 200 || json.Unmarshal([]byte(r.body), &out) != nil || len(out.Results) != len(objects) {
				return nil, fmt.Errorf("import: %w", r)
			}
			return out.Results, nil
		}
		put := func(res result, body string) error {
			req, _ := http.NewRequest("PUT", res.URL, strings.NewReader(body))
			req.Header.Set("Content-Type", "text/plain")
			for k, v := range res.Headers {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return fmt.Errorf("PUT %s: %v", res.Key, err)
			}
			resp.Body.Close()
			if resp.StatusCode >= 300 {
				return fmt.Errorf("PUT %s: %s", res.Key, resp.Status)
			}
			return nil
		}

		first, err := importBatch(
			map[string]any{"key": "imp/alice.txt", "size": 11, "content_type": "text/plain", "owner": alice},
			map[string]any{"key": "imp/dev.txt", "size": 3, "content_type": "text/plain"},
			map[string]any{"key": "imp/ghost.txt", "size": 1, "owner": "99999999-9999-4999-8999-999999999999"},
			map[string]any{"key": "../escape", "size": 1},
			map[string]any{"key": storage.ExportArchivePrefix(env.projectID) + "x.zip", "size": 1},
			map[string]any{"key": "imp/huge.bin", "size": int64(6) << 30},
		)
		if err != nil {
			return err
		}
		got := []string{}
		for _, r := range first {
			got = append(got, r.Status+":"+r.Code)
		}
		if strings.Join(got, ",") != "upload:,upload:,error:unknown_owner,error:invalid_key,error:export_namespace,error:too_large" {
			return fmt.Errorf("first import: %v", got)
		}
		if err := put(first[0], "alice's doc"); err != nil {
			return err
		}
		if err := put(first[1], "dev"); err != nil {
			return err
		}
		b, _ := json.Marshal(map[string]any{"keys": []string{"imp/alice.txt", "imp/dev.txt", "imp/never-uploaded.txt"}})
		if r := console("POST", "/storage/import/complete", string(b)); r.code != 200 ||
			!strings.Contains(r.body, `{"key":"imp/alice.txt","status":"done","size":11}`) ||
			!strings.Contains(r.body, `{"key":"imp/never-uploaded.txt","status":"missing"}`) {
			return fmt.Errorf("complete: %w", r)
		}
		if size := env.dedScalar(t, "SELECT size_bytes::text FROM %s WHERE key = 'imp/alice.txt'", "storage_objects"); size != "11" {
			return fmt.Errorf("recorded size %s, want 11", size)
		}
		if o := env.dedScalar(t, "SELECT coalesce(uploaded_by::text, '<null>') FROM %s WHERE key = 'imp/alice.txt'", "storage_objects"); o != alice {
			return fmt.Errorf("owner %s, want alice", o)
		}

		// The owner reads her file; another user and an anonymous caller
		// don't; the developer file is for the service role only.
		if r := sdkAs("GET", "/v1/storage/imp/alice.txt", env.publicKey, aliceJWT); r.code != 200 || r.body != "alice's doc" {
			return fmt.Errorf("owner download: %w", r)
		}
		if r := sdkAs("GET", "/v1/storage/imp/alice.txt", env.publicKey, bobJWT); r.code != http.StatusNotFound {
			return fmt.Errorf("another user read an imported file: %w", r)
		}
		if r := sdkAs("GET", "/v1/storage/imp/dev.txt", env.publicKey, aliceJWT); r.code != http.StatusNotFound {
			return fmt.Errorf("an end user read an imported developer file: %w", r)
		}
		if r := sdkAs("GET", "/v1/storage/imp/dev.txt", env.secretKey, ""); r.code != 200 || r.body != "dev" {
			return fmt.Errorf("service download of the developer file: %w", r)
		}

		// A file the project already had (a console upload, a developer
		// file of another size) is never replaced by an import.
		if r := env.upload("", "", "http://api.eurobase.test/platform/projects/"+env.projectID+"/storage/upload", "imp/existing.txt"); r.code >= 300 {
			return fmt.Errorf("console upload: %w", r)
		}
		// Run again: both are there. Another owner, or none, for a taken
		// key: conflict, the file untouched.
		again, err := importBatch(
			map[string]any{"key": "imp/alice.txt", "size": 11, "owner": alice},
			map[string]any{"key": "imp/dev.txt", "size": 3},
			map[string]any{"key": "imp/alice.txt", "size": 11},
			map[string]any{"key": "imp/dev.txt", "size": 3, "owner": alice},
			map[string]any{"key": "imp/existing.txt", "size": 1},
		)
		if err != nil {
			return err
		}
		got = got[:0]
		for _, r := range again {
			got = append(got, r.Status)
		}
		if strings.Join(got, ",") != "exists,exists,conflict,conflict,conflict" {
			return fmt.Errorf("second import: %v", got)
		}
		if r := console("GET", "/storage/imp/existing.txt", ""); r.code != 200 || r.body != "hello team" {
			return fmt.Errorf("the console upload changed: %w", r)
		}
		if o := env.dedScalar(t, "SELECT coalesce(uploaded_by::text, '<null>') FROM %s WHERE key = 'imp/dev.txt'", "storage_objects"); o != "<null>" {
			return fmt.Errorf("a conflicting import changed the owner to %s", o)
		}
		// A file that changed since its import (another size) is never
		// overwritten by running the import again; with the size unknown
		// (-1) a file that is there counts as there.
		changed, err := importBatch(
			map[string]any{"key": "imp/alice.txt", "size": 12, "owner": alice},
			map[string]any{"key": "imp/alice.txt", "size": -1, "owner": alice},
		)
		if err != nil {
			return err
		}
		if changed[0].Status != "conflict" || changed[1].Status != "exists" {
			return fmt.Errorf("re-import of a changed file: %+v", changed)
		}
		// A record whose upload never arrived gets its URL again (an
		// interrupted import) — until the upload is there.
		pending, err := importBatch(map[string]any{"key": "imp/pending.txt", "size": 7, "owner": alice})
		if err != nil {
			return err
		}
		resumed, err := importBatch(map[string]any{"key": "imp/pending.txt", "size": 7, "owner": alice})
		if err != nil {
			return err
		}
		if pending[0].Status != "upload" || resumed[0].Status != "upload" {
			return fmt.Errorf("interrupted import: %+v then %+v", pending[0], resumed[0])
		}
		if err := put(resumed[0], "pending"); err != nil {
			return err
		}
		if done, err := importBatch(map[string]any{"key": "imp/pending.txt", "size": 7, "owner": alice}); err != nil || done[0].Status != "exists" {
			return fmt.Errorf("after the upload: %+v %v", done, err)
		}
		if size := env.dedScalar(t, "SELECT size_bytes::text FROM %s WHERE key = 'imp/pending.txt'", "storage_objects"); size != "7" {
			return fmt.Errorf("the re-import recorded size %s, want 7", size)
		}
		// A developer file recorded without its bytes (an upload URL
		// that was never used) is not the import's to fill in.
		if r := console("POST", "/storage/signed-url", `{"key":"imp/unused-url.txt","operation":"upload","content_type":"text/plain"}`); r.code != 200 {
			return fmt.Errorf("console upload URL: %w", r)
		}
		if unused, err := importBatch(map[string]any{"key": "imp/unused-url.txt", "size": 1}); err != nil || unused[0].Status != "conflict" {
			return fmt.Errorf("a record the import didn't make: %+v %v", unused, err)
		}

		// A shared folder holds developer files only.
		if r := console("POST", "/storage-sharing", `{"prefix":"imp-public/","visibility":"public"}`); r.code >= 300 {
			if r = console("PUT", "/storage-sharing", `{"prefix":"imp-public/","visibility":"public"}`); r.code >= 300 {
				return fmt.Errorf("share: %w", r)
			}
		}
		shared, err := importBatch(
			map[string]any{"key": "imp-public/logo.svg", "size": 4, "owner": alice},
			map[string]any{"key": "imp-public/logo.svg", "size": 4},
		)
		if err != nil {
			return err
		}
		if shared[0].Code != "shared_folder" || shared[1].Status != "upload" {
			return fmt.Errorf("shared folder: %+v", shared)
		}
		if err := put(shared[1], "logo"); err != nil {
			return err
		}
		if r := sdkAs("GET", "/v1/storage/imp-public/logo.svg", env.publicKey, ""); r.code != 200 || r.body != "logo" {
			return fmt.Errorf("public read of an imported file in a shared folder: %w", r)
		}

		// One request carries at most 100 files; an SDK key can't import.
		many := make([]map[string]any, 101)
		for i := range many {
			many[i] = map[string]any{"key": fmt.Sprintf("imp/m%d", i), "size": 1}
		}
		mb, _ := json.Marshal(map[string]any{"objects": many})
		if r := console("POST", "/storage/import", string(mb)); r.code != http.StatusBadRequest {
			return fmt.Errorf("101 files in one request: %w", r)
		}
		req := httptest.NewRequest("POST", "http://"+env.slug+".eurobase.test/v1/storage/import", strings.NewReader(`{"objects":[{"key":"x","size":1}]}`))
		req.Header.Set("apikey", env.secretKey)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			return fmt.Errorf("the SDK route accepted an import: %d %s", rec.Code, rec.Body.String())
		}
		return nil
	})

	check(t, env, "console_storage_upload", func() error {
		if r := env.upload("", "", "http://api.eurobase.test/platform/projects/"+env.projectID+"/storage/upload", "e2e/console.txt"); r.code >= 300 {
			return r
		}
		if n := env.dedCount(t, "storage_objects", "key = 'e2e/console.txt'"); n != 1 {
			return fmt.Errorf("storage metadata not on the dedicated DB (count %d)", n)
		}
		return nil
	})

	check(t, env, "console_table_editor_insert", func() error {
		if r := console("POST", "/data/todos", `{"title":"from-console"}`); r.code >= 300 {
			return r
		}
		if n := env.dedCount(t, "todos", "title = 'from-console'"); n != 1 {
			return fmt.Errorf("row not on the dedicated DB (count %d)", n)
		}
		return nil
	})

	// #845: an SDK write reaches a webhook — the router enqueues a
	// delivery job with the row, and the production worker delivers it,
	// signed the way the webhooks docs verify it.
	check(t, env, "project_events_webhook", func() error {
		ctx := context.Background()
		r := console("POST", "/webhooks", `{"url":"https://example.com/team-e2e","events":["db.insert"]}`)
		if r.code != http.StatusCreated {
			return r
		}
		var wh struct{ ID, Secret string }
		if err := json.Unmarshal([]byte(r.body), &wh); err != nil || wh.ID == "" || wh.Secret == "" {
			return fmt.Errorf("create webhook: %v %s", err, r.body)
		}
		if r := sdk("POST", "/v1/db/todos", `{"title":"webhook-event"}`); r.code >= 300 {
			return r
		}
		// The emitter enqueues in the background: poll for the job.
		var raw []byte
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			err := env.shared.QueryRow(ctx,
				`DELETE FROM public.river_job WHERE kind = 'deliver_project_webhook' AND args->>'webhook_id' = $1 RETURNING args`, wh.ID,
			).Scan(&raw)
			if err == nil {
				break
			}
			if !errors.Is(err, pgx.ErrNoRows) || time.Now().After(deadline) {
				return fmt.Errorf("no delivery job for the SDK insert: %w", err)
			}
		}
		var args jobs.DeliverProjectWebhookArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return err
		}
		var ev events.Envelope
		if err := json.Unmarshal(args.Body, &ev); err != nil {
			return err
		}
		if ev.Type != events.DBInsert || ev.Table != "todos" || ev.ProjectID != env.projectID || ev.Data["title"] != "webhook-event" {
			return fmt.Errorf("event = %+v", ev)
		}

		var got struct {
			sig  string
			body []byte
		}
		recv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got.sig = r.Header.Get("X-Eurobase-Signature")
			got.body, _ = io.ReadAll(r.Body)
		}))
		defer recv.Close()
		tr := recv.Client().Transport.(*http.Transport).Clone()
		addr := recv.Listener.Addr().String()
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		w := &workers.DeliverProjectWebhookWorker{Pool: env.gw, Client: &http.Client{Transport: tr, Timeout: 10 * time.Second}}
		if err := w.Work(ctx, &river.Job[jobs.DeliverProjectWebhookArgs]{JobRow: &rivertype.JobRow{Attempt: 1}, Args: args}); err != nil {
			return fmt.Errorf("deliver: %w", err)
		}
		if got.sig == "" || got.sig != events.SignWebhookBody(wh.Secret, got.body) || !strings.Contains(string(got.body), "webhook-event") {
			return fmt.Errorf("delivered %q with signature %q", got.body, got.sig)
		}
		var ok bool
		if err := env.shared.QueryRow(ctx, `SELECT success FROM public.webhook_deliveries WHERE webhook_id = $1 AND event_id = $2`, wh.ID, args.EventID).Scan(&ok); err != nil || !ok {
			return fmt.Errorf("delivery row: success=%v err=%v", ok, err)
		}
		return nil
	})

	check(t, env, "console_sql_editor", func() error {
		if r := console("POST", "/data/sql", `{"sql":"INSERT INTO todos (title) VALUES ('from-sql-editor')"}`); r.code >= 300 {
			return r
		}
		if n := env.dedCount(t, "todos", "title = 'from-sql-editor'"); n != 1 {
			return fmt.Errorf("row not on the dedicated DB (count %d)", n)
		}
		return nil
	})

	// A project Viewer gets exactly its console access through the data API
	// and schema listing (#702): project tables yes, the platform's internal
	// tables (users, vault, tokens, identities, storage bookkeeping) no.
	// Developer and up keep reading them (they have the SQL editor).
	check(t, env, "console_viewer_no_internal_tables", func() error {
		ctx := context.Background()
		viewer, email := uuid.NewString(), "viewer-"+env.scenario+"@e2e.test"
		if _, err := env.shared.Exec(ctx, `INSERT INTO platform_users (id, email) VALUES ($1, $2)`, viewer, email); err != nil {
			return fmt.Errorf("create viewer: %w", err)
		}
		if _, err := env.shared.Exec(ctx, `INSERT INTO project_members (project_id, user_id, role) VALUES ($1, $2, 'viewer')`, env.projectID, viewer); err != nil {
			return fmt.Errorf("add viewer: %w", err)
		}
		jwt, _, err := env.platformAuth.IssuePlatformJWT(context.Background(), viewer, email, false)
		if err != nil {
			return err
		}
		as := func(token, path string) *httpResult {
			req := httptest.NewRequest("GET", "http://api.eurobase.test/platform/projects/"+env.projectID+path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return &httpResult{req: "GET " + path, code: rec.Code, body: rec.Body.String()}
		}
		for _, tbl := range []string{"users", "user_identities", "refresh_tokens", "email_tokens", "vault_secrets", "storage_objects", "storage_shared_prefixes"} {
			if r := as(jwt, "/data/"+tbl); r.code != http.StatusForbidden {
				return fmt.Errorf("viewer read internal table %s: %w", tbl, r)
			}
			if r := as(jwt, "/data/"+tbl+"?aggregate=count"); r.code != http.StatusForbidden {
				return fmt.Errorf("viewer counted internal table %s: %w", tbl, r)
			}
			// On the shared cluster the data API runs on the project's `_ddl`
			// login, which holds no privilege on the credential tables
			// (tenantlogin.CredentialTables) → 403. A Team project's owner
			// pool owns its database and reads them.
			want := 200
			if env.scenario == "free" && slices.Contains(tenantlogin.CredentialTables, tbl) {
				want = http.StatusForbidden
			}
			if r := as(env.platformJWT, "/data/"+tbl); r.code != want {
				return fmt.Errorf("owner read of %s: want %d: %w", tbl, want, r)
			}
		}
		// Embedding an internal table as a relation is refused too.
		if r := as(jwt, "/data/todos?select=id,users(email)"); r.code != http.StatusForbidden {
			return fmt.Errorf("viewer embedded users: %w", r)
		}
		if r := as(jwt, "/data/todos"); r.code != 200 {
			return fmt.Errorf("viewer can't read a project table: %w", r)
		}
		r := as(jwt, "/schema")
		if r.code != 200 || strings.Contains(r.body, `"name":"vault_secrets"`) || strings.Contains(r.body, `"name":"users"`) || !strings.Contains(r.body, `"name":"todos"`) {
			return fmt.Errorf("viewer schema listing: %w", r)
		}
		if r := as(env.platformJWT, "/schema"); r.code != 200 || !strings.Contains(r.body, `"name":"vault_secrets"`) {
			return fmt.Errorf("owner schema listing lost internal tables: %w", r)
		}
		// The Connect page / generated agent files don't list them either.
		if r := as(jwt, "/connect"); r.code != 200 || strings.Contains(r.body, "password_hash") || strings.Contains(r.body, `"name":"vault_secrets"`) {
			return fmt.Errorf("viewer connect info lists internal tables: %w", r)
		}
		return nil
	})

	// Project-scoped tokens (#702): a token with role X gets exactly what a
	// console user with role X gets on the project's routes (same status
	// codes), and nothing outside the project.
	// Structural guard for auth.ScopedTokenAllowed (a path allowlist):
	// every route a project-scoped token could reach must be a project
	// route under /platform/projects/{id}/ (access decided per project by
	// CallerProjectRole) or one of the two exact exceptions. A future
	// /platform/{param} route or a platform route mounted under
	// /platform/projects outside {id} fails here instead of opening a hole.
	check(t, env, "scoped_token_route_shapes", func() error {
		routes, ok := env.router.(chi.Routes)
		if !ok {
			return fmt.Errorf("router is not chi.Routes")
		}
		var bad []string
		err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			if !strings.HasPrefix(route, "/platform/") && !strings.HasPrefix(route, "/v1/tenants") {
				return nil
			}
			if strings.HasPrefix(route, "/platform/{") {
				bad = append(bad, method+" "+route+" (param at /platform/ level)")
				return nil
			}
			sample := regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(route, "0b1e5d6a-0000-4000-8000-000000000001")
			sample = strings.ReplaceAll(sample, "*", "x")
			if !auth.ScopedTokenAllowed(method, sample) {
				return nil
			}
			switch {
			case strings.HasPrefix(route, "/platform/projects/{id}/"):
			case method == http.MethodGet && (route == "/v1/tenants/" || route == "/v1/tenants"):
			case method == http.MethodGet && route == "/platform/auth/account/profile":
			default:
				bad = append(bad, method+" "+route)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(bad) > 0 {
			return fmt.Errorf("routes a scoped token could reach outside its project: %v", bad)
		}
		return nil
	})

	check(t, env, "scoped_token_parity", func() error {
		ctx := context.Background()
		pats := auth.NewPATService(env.gw).WithProjectRole(func(ctx context.Context, c *auth.Claims, projectID string) (string, error) {
			return tenant.CallerProjectRole(ctx, env.dev, env.gw, c, projectID)
		})
		ownerSession := &auth.Claims{Subject: env.ownerUser, Email: env.ownerEmail, LoginVia: auth.LoginViaPassword}
		// A console member with role X, and a token the OWNER minted with
		// role X: the token must be capped to X (not the owner's role).
		member := func(role string) (jwt, token string, err error) {
			uid, email := uuid.NewString(), "pat-"+role+"-"+env.scenario+"@e2e.test"
			if _, err = env.shared.Exec(ctx, `INSERT INTO platform_users (id, email) VALUES ($1, $2)`, uid, email); err != nil {
				return
			}
			if _, err = env.shared.Exec(ctx, `INSERT INTO project_members (project_id, user_id, role) VALUES ($1, $2, $3)`, env.projectID, uid, role); err != nil {
				return
			}
			if jwt, _, err = env.platformAuth.IssuePlatformJWT(context.Background(), uid, email, false); err != nil {
				return
			}
			res, cerr := pats.Create(ctx, auth.CreateInput{Claims: ownerSession, Name: "parity-" + role, ProjectID: env.projectID, Role: role})
			if cerr != nil {
				return "", "", cerr
			}
			if !strings.HasPrefix(res.PlaintextToken, auth.ScopedPATPrefix) {
				return "", "", fmt.Errorf("scoped token prefix: %s", res.PlaintextToken[:8])
			}
			return jwt, res.PlaintextToken, nil
		}
		do := func(bearer, method, path, body string) *httpResult {
			url := "http://api.eurobase.test/platform/projects/" + env.projectID + path
			if strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/platform/") {
				url = "http://api.eurobase.test" + path
			}
			req := httptest.NewRequest(method, url, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+bearer)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return &httpResult{req: method + " " + path, code: rec.Code, body: rec.Body.String()}
		}
		routes := []struct{ method, path, body string }{
			{"GET", "/data/todos", ""},
			{"GET", "/data/users", ""},
			{"GET", "/data/vault_secrets", ""},
			{"GET", "/schema", ""},
			{"GET", "/schema/objects", ""},
			{"POST", "/data/sql", `{"sql":"SELECT 1 AS one"}`},
			{"POST", "/schema/tables", `{}`},
			{"GET", "/migrations", ""},
			{"GET", "/vault", ""},
			{"GET", "/members", ""},
			{"GET", "/users", ""},
			{"GET", "/api-keys", ""},
			{"GET", "/functions", ""},
			{"GET", "/storage", ""},
			{"POST", "/storage/signed-url", `{"key":"x.txt"}`},
		}
		sqlCode := map[string]int{}
		var anyToken string
		for _, role := range []string{"viewer", "developer", "admin"} {
			jwt, token, err := member(role)
			if err != nil {
				return fmt.Errorf("%s member: %w", role, err)
			}
			anyToken = token
			for _, rt := range routes {
				console, tok := do(jwt, rt.method, rt.path, rt.body), do(token, rt.method, rt.path, rt.body)
				if console.code != tok.code {
					return fmt.Errorf("%s: %s %s — console %d, token %d (%s)", role, rt.method, rt.path, console.code, tok.code, tok.body)
				}
				if rt.path == "/data/sql" {
					sqlCode[role] = tok.code
				}
			}
			// Outside the project: refused, with a code the MCP server can use.
			if r := do(token, "GET", "/platform/orgs", ""); r.code != http.StatusForbidden || !strings.Contains(r.body, "pat_out_of_scope") {
				return fmt.Errorf("%s token on /platform/orgs: %w", role, r)
			}
			if r := do(token, "POST", "/v1/tenants", `{"name":"x","slug":"x","region":"fr-par"}`); r.code != http.StatusForbidden {
				return fmt.Errorf("%s token created a project: %w", role, r)
			}
			if r := do(token, "DELETE", "/v1/tenants/"+env.projectID, ""); r.code != http.StatusForbidden {
				return fmt.Errorf("%s token deleted the project: %w", role, r)
			}
			// The project list shows only the token's project.
			if r := do(token, "GET", "/v1/tenants", ""); r.code != 200 || !strings.Contains(r.body, env.projectID) || strings.Count(r.body, `"slug"`) != 1 {
				return fmt.Errorf("%s token project list: %w", role, r)
			}
			// The profile reports the scope.
			if r := do(token, "GET", "/platform/auth/account/profile", ""); r.code != 200 || !strings.Contains(r.body, `"scoped":true`) || !strings.Contains(r.body, `"role":"`+role+`"`) {
				return fmt.Errorf("%s token profile: %w", role, r)
			}
		}
		// The cap is real: owner-minted tokens differ by role.
		if sqlCode["viewer"] != http.StatusForbidden || sqlCode["developer"] != 200 {
			return fmt.Errorf("SQL by token role: %v, want viewer 403 / developer 200", sqlCode)
		}
		// Another project the owner can open: the token gets 404.
		other := uuid.NewString()
		if _, err := env.shared.Exec(ctx, `INSERT INTO projects (id, owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
			VALUES ($1, $2, 'parity other', $3, $4, $5, 'fr-par', 'free', 'active')`,
			other, env.ownerUser, "parity-other-"+env.scenario, "tenant_parity_other_"+env.scenario, "eurobase-parity-other-"+env.scenario); err != nil {
			return fmt.Errorf("other project: %w", err)
		}
		// Remove it again: it counts against the owner's plan limits.
		defer func() {
			_, _ = env.shared.Exec(ctx, `DELETE FROM project_members WHERE project_id = $1`, other)
			_, _ = env.shared.Exec(ctx, `DELETE FROM projects WHERE id = $1`, other)
		}()
		if _, err := env.shared.Exec(ctx, `INSERT INTO project_members (project_id, user_id, role) VALUES ($1, $2, 'owner')`, other, env.ownerUser); err != nil {
			return err
		}
		if r := do(env.platformJWT, "GET", "/platform/projects/"+other+"/members", ""); r.code != 200 {
			return fmt.Errorf("owner console on the other project: %w", r)
		}
		if r := do(anyToken, "GET", "/platform/projects/"+other+"/members", ""); r.code != http.StatusNotFound {
			return fmt.Errorf("token on another project: %w", r)
		}
		return nil
	})

	check(t, env, "console_table_editor_read_update", func() error {
		r := console("GET", "/data/todos", "")
		if r.code != 200 || !strings.Contains(r.body, "from-console") || strings.Contains(r.body, decoyTitle) {
			return fmt.Errorf("select read the wrong rows: %w", r)
		}
		id := env.dedScalar(t, "SELECT id::text FROM %s WHERE title = 'from-console'", "todos")
		if r := console("PATCH", "/data/todos/"+id, `{"title":"console-updated"}`); r.code >= 300 {
			return r
		}
		if n := env.dedCount(t, "todos", "title = 'console-updated'"); n != 1 {
			return fmt.Errorf("update not on the dedicated DB (count %d)", n)
		}
		return nil
	})

	// MCP runSQLTransaction uses this route too.
	check(t, env, "console_sql_transaction", func() error {
		if r := console("POST", "/data/sql/transaction", `{"statements":["INSERT INTO todos (title) VALUES ('from-tx-1')","INSERT INTO todos (title) VALUES ('from-tx-2')"]}`); r.code >= 300 {
			return r
		}
		if n := env.dedCount(t, "todos", "title LIKE 'from-tx-%'"); n != 2 {
			return fmt.Errorf("rows not on the dedicated DB (count %d)", n)
		}
		return nil
	})

	// The console runs as the dedicated instance's owner (console traffic
	// is service-role by design); the point is that it is *that* instance.
	check(t, env, "console_sql_on_dedicated", func() error {
		r := console("POST", "/data/sql", `{"sql":"SELECT current_database() AS db"}`)
		if r.code != 200 || !strings.Contains(r.body, `"db":"`+env.dedDB+`"`) {
			return fmt.Errorf("not on the dedicated DB: %w", r)
		}
		return nil
	})

	// A Team project whose dedicated pool can't be opened is refused —
	// never served from the shared cluster.
	check(t, env, "console_fails_closed_without_dedicated_pool", func() error {
		reached := false
		mw := tenant.PlatformTenantContext(env.gw, env.dev, func(context.Context, string) *pgxpool.Pool { return nil })
		h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
		cr := chi.NewRouter()
		cr.Handle("/p/{id}/data", h)
		req := httptest.NewRequest("GET", "/p/"+env.projectID+"/data", nil)
		req = req.WithContext(auth.ContextWithClaims(req.Context(), &auth.Claims{Subject: env.ownerUser, Email: env.ownerEmail}))
		rec := httptest.NewRecorder()
		cr.ServeHTTP(rec, req)
		if reached || rec.Code != http.StatusServiceUnavailable {
			return fmt.Errorf("handler reached=%v, status %d %s (want 503, not reached)", reached, rec.Code, rec.Body.String())
		}
		return nil
	})

	check(t, env, "console_vault_set", func() error {
		if r := console("POST", "/vault", `{"name":"E2E_CONSOLE_SECRET","value":"v1"}`); r.code >= 300 {
			return r
		}
		if n := env.dedCount(t, "vault_secrets", "name = 'E2E_CONSOLE_SECRET'"); n != 1 {
			return fmt.Errorf("secret not in the dedicated DB's vault (count %d)", n)
		}
		return nil
	})

	check(t, env, "sdk_vault_set", func() error {
		if r := sdk("POST", "/v1/vault", `{"name":"E2E_SDK_SECRET","value":"v1"}`); r.code >= 300 {
			return r
		}
		if n := env.dedCount(t, "vault_secrets", "name = 'E2E_SDK_SECRET'"); n != 1 {
			return fmt.Errorf("secret not in the dedicated DB's vault (count %d)", n)
		}
		return nil
	})

	// The SDK user admin API (/v1/auth/admin/users): secret key only, and
	// every change lands on the project's own database (the dedicated one
	// for Team) through the runtime pool, as the service role.
	check(t, env, "sdk_user_admin", func() error {
		asKey := func(key, method, path, body string) *httpResult {
			req := httptest.NewRequest(method, "http://"+env.slug+".eurobase.test"+path, strings.NewReader(body))
			req.Header.Set("apikey", key)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return &httpResult{req: method + " " + path, code: rec.Code, body: rec.Body.String()}
		}
		const base = "/v1/auth/admin/users"
		if r := asKey(env.publicKey, "GET", base, ""); r.code != http.StatusForbidden || !strings.Contains(r.body, "secret_key_required") {
			return fmt.Errorf("public key: want 403 secret_key_required: %w", r)
		}
		r := asKey(env.secretKey, "POST", base, `{"email":"e2e-admin@team.test","password":"Admin-e2e-pass-1","metadata":{"partner":"acme"}}`)
		if r.code != http.StatusCreated {
			return r
		}
		var u struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(r.body), &u); err != nil || u.ID == "" {
			return fmt.Errorf("create: %s", r.body)
		}
		if n := env.dedCount(t, "users", "email = 'e2e-admin@team.test'"); n != 1 {
			return fmt.Errorf("created user not in the project's database (count %d)", n)
		}
		if r := asKey(env.secretKey, "POST", base, `{"email":"e2e-admin@team.test"}`); r.code != http.StatusConflict {
			return fmt.Errorf("duplicate: want 409: %w", r)
		}
		if r := asKey(env.secretKey, "GET", base+"?search=e2e-admin&per_page=5&page=1", ""); r.code != 200 || !strings.Contains(r.body, u.ID) {
			return fmt.Errorf("list: %w", r)
		}
		if r := asKey(env.secretKey, "PATCH", base+"/"+u.ID, `{"display_name":"E2E Admin"}`); r.code != 200 {
			return r
		}
		for _, step := range []struct{ method, path, body string }{
			{"POST", "/signout", ""},
			{"POST", "/suspend", ""},
		} {
			if r := asKey(env.secretKey, step.method, base+"/"+u.ID+step.path, step.body); r.code != 200 {
				return r
			}
		}
		if n := env.dedCount(t, "users", "email = 'e2e-admin@team.test' AND banned_at IS NOT NULL"); n != 1 {
			return fmt.Errorf("suspend not on the project's database (count %d)", n)
		}
		for _, step := range []struct{ method, path, body string }{
			{"DELETE", "/suspend", ""},
			{"POST", "/password", `{"password":"Admin-e2e-pass-2"}`},
		} {
			if r := asKey(env.secretKey, step.method, base+"/"+u.ID+step.path, step.body); r.code != 200 {
				return r
			}
		}
		if r := asKey(env.secretKey, "DELETE", base+"/"+u.ID, ""); r.code != http.StatusNoContent {
			return r
		}
		if n := env.dedCount(t, "users", "email = 'e2e-admin@team.test'"); n != 0 {
			return fmt.Errorf("deleted user still in the project's database (count %d)", n)
		}
		return nil
	})

	// Through the real router: a Team project whose dedicated database is
	// still provisioning (no host yet — its pool can't be opened) gets
	// 503 on tenant-data routes, never the shared cluster, while its
	// platform-table settings stay editable.
	check(t, env, "console_fails_closed_while_provisioning", func() error {
		stuck := env.addProvisioningTeamProject(t)
		for _, path := range []string{"/data/todos", "/users"} {
			r := env.consoleFor(stuck, "GET", path, "")
			if r.code != http.StatusServiceUnavailable {
				return fmt.Errorf("want 503: %w", r)
			}
		}
		body, err := json.Marshal(map[string]any{"auth_config": tenant.DefaultAuthConfig()})
		if err != nil {
			return err
		}
		req := httptest.NewRequest("PATCH", "http://api.eurobase.test/v1/tenants/"+stuck, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+env.platformJWT)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code >= 300 {
			return fmt.Errorf("settings locked out: PATCH /v1/tenants/{id}: %d %s", rec.Code, rec.Body.String())
		}
		// SDK DDL for it: refused, never the shared cluster.
		sec := env.addAPIKeys(t, stuck)
		sreq := httptest.NewRequest("POST", "http://api.eurobase.test/v1/db/schema/tables", strings.NewReader(`{"name":"never","columns":[{"name":"id","type":"text"}]}`))
		sreq.Header.Set("apikey", sec)
		sreq.Header.Set("Content-Type", "application/json")
		srec := httptest.NewRecorder()
		env.router.ServeHTTP(srec, sreq)
		if srec.Code != http.StatusServiceUnavailable {
			return fmt.Errorf("SDK DDL while provisioning: want 503, got %d %s", srec.Code, srec.Body.String())
		}
		// End-user auth for it: refused, never the shared users table.
		areq := httptest.NewRequest("POST", "http://api.eurobase.test/v1/auth/signup", strings.NewReader(`{"email":"x@team.test","password":"Correct-horse-9"}`))
		areq.Header.Set("apikey", sec)
		areq.Header.Set("Content-Type", "application/json")
		arec := httptest.NewRecorder()
		env.router.ServeHTTP(arec, areq)
		if arec.Code != http.StatusServiceUnavailable {
			return fmt.Errorf("end-user signup while provisioning: want 503, got %d %s", arec.Code, arec.Body.String())
		}
		lreq := httptest.NewRequest("GET", "http://api.eurobase.test/v1/storage/", nil)
		lreq.Header.Set("apikey", sec)
		lrec := httptest.NewRecorder()
		env.router.ServeHTTP(lrec, lreq)
		if lrec.Code != http.StatusServiceUnavailable {
			return fmt.Errorf("SDK storage while provisioning: want 503, got %d %s", lrec.Code, lrec.Body.String())
		}
		// Saving an OAuth client secret needs the dedicated vault: refused,
		// not written to the shared one.
		cfg := tenant.DefaultAuthConfig()
		cfg.OAuthProviders = map[string]tenant.OAuthProviderConfig{
			"github": {Enabled: true, ClientID: "e2e-client", ClientSecret: "e2e-secret"},
		}
		body, err = json.Marshal(map[string]any{"auth_config": cfg})
		if err != nil {
			return err
		}
		req = httptest.NewRequest("PATCH", "http://api.eurobase.test/v1/tenants/"+stuck, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+env.platformJWT)
		rec = httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			return fmt.Errorf("OAuth secret save while provisioning: want 503, got %d %s", rec.Code, rec.Body.String())
		}
		return nil
	})

	// ded_only exists only on the dedicated DB, so a listing read from the
	// stale shared copy can't pass.
	check(t, env, "console_schema_introspection", func() error {
		r := console("GET", "/schema", "")
		if r.code != 200 {
			return r
		}
		if !strings.Contains(r.body, "ded_only") {
			return fmt.Errorf("schema listing lacks the dedicated-only table: %w", r)
		}
		return nil
	})

	// Views, sequences and types (#874): read from the project's own DB;
	// shared_decoy_kind exists only in the upgraded scenario's stale copy.
	check(t, env, "console_schema_objects", func() error {
		r := console("GET", "/schema/objects", "")
		if r.code != 200 {
			return r
		}
		if !strings.Contains(r.body, `"name":"ded_only_view"`) || !strings.Contains(r.body, `"security_invoker":true`) ||
			!strings.Contains(r.body, `"labels":["ded_a","ded_b"]`) {
			return fmt.Errorf("objects listing lacks the dedicated-only view/type: %w", r)
		}
		if strings.Contains(r.body, "shared_decoy_kind") {
			return fmt.Errorf("objects listing read the stale shared copy: %w", r)
		}
		return nil
	})

	// Console Table Editor schema editing (/schema/tables): the DDL itself
	// is routed, but its prechecks and listings read the shared cluster
	// (#679). ded_only exists only on the dedicated DB.
	check(t, env, "console_ddl_create_table", func() error {
		if r := console("POST", "/schema/tables", `{"name":"console_made","columns":[{"name":"id","type":"uuid","primary_key":true,"default":"gen_random_uuid()"},{"name":"note","type":"text"}]}`); r.code >= 300 {
			return r
		}
		if !env.dedTableExists(t, "console_made") {
			return errors.New("table not created on the dedicated DB")
		}
		return nil
	})

	check(t, env, "console_ddl_add_column", func() error {
		if r := console("POST", "/schema/tables/ded_only/columns", `{"name":"note","type":"text","nullable":true}`); r.code >= 300 {
			return r
		}
		if env.dedScalar(t, "SELECT count(*)::text FROM pg_attribute WHERE attrelid = '%s'::regclass AND attname = 'note'", "ded_only") != "1" {
			return errors.New("column not added on the dedicated DB")
		}
		return nil
	})

	check(t, env, "console_ddl_list_indexes", func() error {
		r := console("GET", "/schema/tables/ded_only/indexes", "")
		if r.code != 200 {
			return r
		}
		if !strings.Contains(r.body, "ded_only_marker_idx") {
			return fmt.Errorf("index listing lacks the dedicated-only index: %w", r)
		}
		return nil
	})

	check(t, env, "console_ddl_alter_and_drop_column", func() error {
		if r := console("PATCH", "/schema/tables/ded_only/columns/note", `{"new_name":"note2"}`); r.code >= 300 {
			return r
		}
		if r := console("DELETE", "/schema/tables/ded_only/columns/note2", ""); r.code >= 300 {
			return r
		}
		if env.dedScalar(t, "SELECT count(*)::text FROM pg_attribute WHERE attrelid = '%s'::regclass AND attname IN ('note', 'note2') AND NOT attisdropped", "ded_only") != "0" {
			return errors.New("column not renamed/dropped on the dedicated DB")
		}
		return nil
	})

	check(t, env, "console_ddl_list_functions_and_policies", func() error {
		r := console("GET", "/schema/functions", "")
		if r.code != 200 || !strings.Contains(r.body, "ded_only_fn") {
			return fmt.Errorf("function listing lacks the dedicated-only function: %w", r)
		}
		if strings.Contains(r.body, "auth_uid") {
			return fmt.Errorf("function listing shows platform helpers: %w", r)
		}
		r = console("GET", "/schema/tables/ded_only/policies", "")
		if r.code != 200 || !strings.Contains(r.body, "ded_only_policy") {
			return fmt.Errorf("policy listing lacks the dedicated-only policy: %w", r)
		}
		return nil
	})

	check(t, env, "console_function_reserved_names", func() error {
		r := console("POST", "/schema/functions", `{"name":"auth_uid","body":"SELECT NULL::uuid","returns":"uuid","language":"sql"}`)
		if r.code < 400 || !strings.Contains(r.body, "reserved") {
			return fmt.Errorf("overwriting the RLS helper auth_uid must be refused: %w", r)
		}
		return nil
	})

	check(t, env, "console_rls_audit", func() error {
		r := console("GET", "/schema/rls-audit", "")
		if r.code != 200 || !strings.Contains(r.body, "ded_only") {
			return fmt.Errorf("RLS audit lacks the dedicated-only table: %w", r)
		}
		return nil
	})

	// Tenant migrations run on the dedicated database (owner pool) with the
	// history on the shared cluster: applied, listed, a re-run is a no-op,
	// changed SQL is refused, and a marker without a history row (the
	// history write failed after the dedicated commit) is recorded without
	// running the body again. Nothing reaches the shared cluster's schema.
	check(t, env, "migrations_on_dedicated", func() error {
		ctx := context.Background()
		const v1 = `CREATE TABLE e2e_team_mig (id int PRIMARY KEY)`
		post := func(version int, sql string) *httpResult {
			body, _ := json.Marshal(map[string]any{"version": version, "name": "e2e_team", "sql": sql})
			return console("POST", "/migrations", string(body))
		}
		tableOn := func(pool *pgxpool.Pool, table string) (bool, error) {
			var ok bool
			err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, env.schema+"."+table).Scan(&ok)
			return ok, err
		}
		if r := post(1, v1); r.code != http.StatusOK || !strings.Contains(r.body, `"applied":true`) {
			return fmt.Errorf("apply on the dedicated database: %w", r)
		}
		if ok, err := tableOn(env.ded, "e2e_team_mig"); err != nil || !ok {
			return fmt.Errorf("migration table missing on the dedicated database (err %v)", err)
		}
		if env.upgraded {
			if ok, err := tableOn(env.shared, "e2e_team_mig"); err != nil || ok {
				return fmt.Errorf("migration reached the shared cluster's stale copy (err %v)", err)
			}
		}
		if r := console("GET", "/migrations", ""); r.code != http.StatusOK || !strings.Contains(r.body, `"version":1`) {
			return fmt.Errorf("history must list version 1: %w", r)
		}
		if r := post(1, v1); r.code != http.StatusOK || !strings.Contains(r.body, `"applied":false`) {
			return fmt.Errorf("re-running an applied version must be a no-op: %w", r)
		}
		if r := post(1, v1+"; CREATE TABLE e2e_team_other (id int)"); r.code != http.StatusConflict {
			return fmt.Errorf("changed SQL for an applied version must be 409: %w", r)
		}

		// Recovery: version 2 is marked as applied on the dedicated
		// database but has no history row.
		const v2 = `CREATE TABLE e2e_team_rerun (id int)`
		if _, err := env.ded.Exec(ctx,
			`INSERT INTO public.tenant_migration_markers (schema_name, version, checksum) VALUES ($1, 2, $2)`,
			env.schema, query.MigrationChecksum(v2)); err != nil {
			return fmt.Errorf("seed marker: %w", err)
		}
		if r := post(2, v2); r.code != http.StatusOK {
			return fmt.Errorf("recording a marked migration: %w", r)
		}
		if ok, err := tableOn(env.ded, "e2e_team_rerun"); err != nil || ok {
			return fmt.Errorf("a marked migration's body ran again (err %v)", err)
		}
		var recorded int
		if err := env.shared.QueryRow(ctx,
			`SELECT count(*) FROM public.tenant_migrations WHERE project_id = $1`, env.projectID).Scan(&recorded); err != nil {
			return err
		}
		if recorded != 2 {
			return fmt.Errorf("history rows = %d, want 2", recorded)
		}
		return nil
	})

	check(t, env, "console_schema_changes_backfill", func() error {
		// Earlier checks log DDL on ded_only themselves; only the backfill
		// writes a create_table entry for it (it was created outside the
		// DDL handlers), and only if it listed the dedicated DB's tables.
		r := console("GET", "/schema/changes", "")
		if r.code != 200 {
			return r
		}
		var changes []struct {
			Action    string          `json:"action"`
			TableName string          `json:"table_name"`
			Detail    json.RawMessage `json:"detail"`
		}
		if err := json.Unmarshal([]byte(r.body), &changes); err != nil {
			return fmt.Errorf("decode: %v: %w", err, r)
		}
		for _, c := range changes {
			if c.Action == "create_table" && c.TableName == "ded_only" && strings.Contains(string(c.Detail), "backfill") {
				return nil
			}
		}
		return fmt.Errorf("no backfilled create_table entry for the dedicated-only table: %w", r)
	})

	check(t, env, "sdk_ddl_create_table", func() error {
		if r := sdk("POST", "/v1/db/schema/tables", `{"name":"sdk_made","columns":[{"name":"id","type":"uuid","primary_key":true,"default":"gen_random_uuid()"},{"name":"note","type":"text"}]}`); r.code >= 300 {
			return r
		}
		if !env.dedTableExists(t, "sdk_made") {
			return errors.New("table not created on the dedicated DB")
		}
		return nil
	})

	// #682: the read-only login (console Connection page) is capped.
	check(t, env, "readonly_connection_limit", func() error {
		var limit int
		if err := env.ded.QueryRow(context.Background(),
			`SELECT rolconnlimit FROM pg_roles WHERE rolname = 'eurobase_readonly'`).Scan(&limit); err != nil {
			return err
		}
		if limit != dbprovider.ReadonlyConnLimit {
			return fmt.Errorf("eurobase_readonly CONNECTION LIMIT = %d, want %d", limit, dbprovider.ReadonlyConnLimit)
		}
		return nil
	})

	// The read-only login (console Connection page, the default role) reads
	// every row: is_service_role() admits it, so tables with policies don't
	// come back empty, and the project's tables resolve unqualified. The
	// worker's pass brings instances from before this up to date.
	check(t, env, "readonly_login_reads_all_rows", func() error {
		if env.scenario == "free" {
			return nil
		}
		ctx := context.Background()
		readonly := func() (*pgx.Conn, error) {
			cfg := env.rt.Config().ConnConfig.Copy()
			cfg.User, cfg.Password = "eurobase_readonly", env.readonlyPW
			return pgx.ConnectConfig(ctx, cfg)
		}
		compare := func() error {
			c, err := readonly()
			if err != nil {
				return fmt.Errorf("connect as eurobase_readonly: %w", err)
			}
			defer c.Close(ctx)
			for _, tbl := range []string{"users", "storage_objects"} {
				var got int
				if err := c.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{tbl}.Sanitize()).Scan(&got); err != nil {
					return fmt.Errorf("readonly %s (unqualified): %w", tbl, err)
				}
				want := env.dedCount(t, tbl, "true")
				if (tbl == "users" && want < 1) || got != want {
					return fmt.Errorf("readonly sees %d rows in %s, the owner %d", got, tbl, want)
				}
			}
			if _, err := c.Exec(ctx, "DELETE FROM "+pgx.Identifier{env.schema, "users"}.Sanitize()+" WHERE false"); err == nil {
				return errors.New("readonly could DELETE from users")
			}
			return nil
		}
		if err := compare(); err != nil {
			return fmt.Errorf("after bootstrap: %w", err)
		}
		// An instance set up the old way, as the worker meets it: the old
		// is_service_role(), no search_path on the role, and write grants
		// like the provider's privilege API leaves (on a table and in the
		// owner's default privileges). All run as the owner, like the worker.
		owner, err := pgx.Connect(ctx, env.dedOwnerDSN)
		if err != nil {
			return fmt.Errorf("connect as the owner: %w", err)
		}
		defer owner.Close(ctx)
		users := pgx.Identifier{env.schema, "users"}.Sanitize()
		for _, q := range []string{
			`ALTER ROLE eurobase_readonly IN DATABASE ` + pgx.Identifier{env.dedDB}.Sanitize() + ` RESET ALL`,
			"CREATE OR REPLACE FUNCTION public.is_service_role() RETURNS boolean LANGUAGE sql STABLE AS $$\n    SELECT current_setting('app.end_user_role', true) = 'service'\n$$",
		} {
			if _, err := owner.Exec(ctx, q); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
		c, err := readonly()
		if err != nil {
			return err
		}
		var before int
		err = c.QueryRow(ctx, "SELECT count(*) FROM "+users).Scan(&before)
		c.Close(ctx)
		if err != nil || before != 0 {
			return fmt.Errorf("old setup: readonly sees %d users (err %v), want 0 (the bug)", before, err)
		}
		for _, q := range []string{
			`GRANT INSERT, UPDATE, DELETE ON ` + users + ` TO eurobase_readonly`,
			`ALTER DEFAULT PRIVILEGES FOR ROLE eurobase_owner GRANT INSERT ON TABLES TO eurobase_readonly`,
		} {
			if _, err := owner.Exec(ctx, q); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
		if ok, err := dbprovider.ReadonlyAccessReady(ctx, owner, env.schema); err != nil || ok {
			return fmt.Errorf("old setup: ready=%v err=%v, want not ready", ok, err)
		}
		if err := dbprovider.EnsureReadonlyAccess(ctx, owner, env.schema); err != nil {
			return err
		}
		if ok, err := dbprovider.ReadonlyAccessReady(ctx, owner, env.schema); err != nil || !ok {
			return fmt.Errorf("after ensure: ready=%v err=%v", ok, err)
		}
		if err := compare(); err != nil {
			return fmt.Errorf("after the worker's ensure: %w", err)
		}
		return nil
	})

	// Background token cleanup (#681): expired tokens on the dedicated DB
	// are deleted, fresh ones kept; the shared cluster's stale copy of an
	// upgraded project is left alone.
	check(t, env, "token_cleanup_on_dedicated", func() error {
		ctx := context.Background()
		rt := pgx.Identifier{env.schema, "refresh_tokens"}.Sanitize()
		users := pgx.Identifier{env.schema, "users"}.Sanitize()
		for _, q := range []string{
			`INSERT INTO ` + rt + ` (user_id, token_hash, expires_at)
			   SELECT id, 'e2e-expired', now() - interval '30 days' FROM ` + users + ` WHERE email = 'enduser@team.test'`,
			`INSERT INTO ` + rt + ` (user_id, token_hash, expires_at)
			   SELECT id, 'e2e-fresh', now() + interval '1 day' FROM ` + users + ` WHERE email = 'enduser@team.test'`,
		} {
			if _, err := env.ded.Exec(ctx, q); err != nil {
				return err
			}
		}
		if env.upgraded {
			// A stale-copy user + expired token on the shared cluster.
			if _, err := env.shared.Exec(ctx, `WITH u AS (INSERT INTO `+users+` (email) VALUES ('stale@team.test') RETURNING id)
				INSERT INTO `+rt+` (user_id, token_hash, expires_at) SELECT id, 'e2e-stale', now() - interval '30 days' FROM u`); err != nil {
				return err
			}
		}
		// Skip path first (Team): the dedicated database can't be opened —
		// the project is skipped, nothing is deleted anywhere.
		if env.scenario == "free" {
			goto realRun
		}
		cleanupExpiredTokens(ctx, env.gw, func(context.Context, string) (*pgxpool.Pool, error) {
			return nil, errors.New("simulated: dedicated database unavailable")
		})
		if n := env.dedCount(t, "refresh_tokens", "token_hash = 'e2e-expired'"); n != 1 {
			return fmt.Errorf("skip path: dedicated token touched (count %d)", n)
		}
		if env.upgraded {
			var n int
			if err := env.shared.QueryRow(ctx, `SELECT count(*) FROM `+rt+` WHERE token_hash = 'e2e-stale'`).Scan(&n); err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("skip path: cleanup fell back to the shared cluster's stale copy (count %d)", n)
			}
		}
	realRun:
		repo := dbprovider.NewRepo(env.shared)
		cleanupExpiredTokens(ctx, env.gw, func(ctx context.Context, projectID string) (*pgxpool.Pool, error) {
			p, err := dbprovider.OpenOwnerPool(ctx, repo, env.cipher, projectID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			return p, err
		})
		if n := env.dedCount(t, "refresh_tokens", "token_hash = 'e2e-expired'"); n != 0 {
			return fmt.Errorf("expired token not deleted on the dedicated DB (count %d)", n)
		}
		if n := env.dedCount(t, "refresh_tokens", "token_hash = 'e2e-fresh'"); n != 1 {
			return fmt.Errorf("fresh token deleted on the dedicated DB (count %d)", n)
		}
		if env.upgraded {
			var n int
			if err := env.shared.QueryRow(ctx, `SELECT count(*) FROM `+rt+` WHERE token_hash = 'e2e-stale'`).Scan(&n); err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("cleanup touched the shared cluster's stale copy (count %d)", n)
			}
		}
		return nil
	})

	// Edge functions (#676): the runner asks runner_get_tenant_db where the
	// project's data lives, then logs in there as <schema>_func with the
	// derived password (the worker's tenantlogin pass sets it: EnsureAll on
	// the shared cluster, EnsureTeam — per-instance password — on dedicated
	// instances).
	check(t, env, "function_login_routed", func() error {
		ctx := context.Background()
		secret := []byte(randHexT(t, 32))
		rows, err := env.runnerRoute(ctx, env.projectID)
		if err != nil {
			return err
		}
		ensurer, err := tenantlogin.NewEnsurer(env.dev, "eurobase", secret)
		if err != nil {
			return err
		}
		// As cmd/worker wires it.
		ensurer.PrepareDedicated = func(ctx context.Context, pool *pgxpool.Pool, schema string) error {
			ready, err := dbprovider.FuncRoleReady(ctx, pool, schema)
			if err != nil || ready {
				return err
			}
			return dbprovider.EnsureFuncRole(ctx, pool, schema)
		}
		role := tenantlogin.FuncRole(env.schema)
		var loginURL url.URL
		password := tenantlogin.FuncPassword(secret, env.schema)
		if env.scenario == "free" {
			if len(rows) != 0 {
				return fmt.Errorf("runner_get_tenant_db routed a Free project away from the shared cluster: %+v", rows)
			}
			if _, err := ensurer.EnsureAll(ctx); err != nil {
				return fmt.Errorf("EnsureAll: %w", err)
			}
			u, err := url.Parse(env.shared.Config().ConnString())
			if err != nil {
				return err
			}
			loginURL = *u
		} else {
			if len(rows) != 1 || rows[0].state != "active" || rows[0].db != env.dedDB || rows[0].id == "" {
				return fmt.Errorf("runner_get_tenant_db = %+v, want the active dedicated database %s", rows, env.dedDB)
			}
			repo := dbprovider.NewRepo(env.shared)
			open := func(ctx context.Context, projectID string) (*pgxpool.Pool, tenantlogin.DedicatedDB, error) {
				if projectID != env.projectID {
					return nil, tenantlogin.DedicatedDB{}, nil // other scenarios' projects (their own cipher)
				}
				rec, err := repo.GetLiveByProject(ctx, projectID)
				if err != nil {
					return nil, tenantlogin.DedicatedDB{}, err
				}
				p, err := dbprovider.OpenOwnerPoolFor(ctx, rec, env.cipher)
				return p, tenantlogin.DedicatedDB{ID: rec.ID, Database: rec.DatabaseName}, err
			}
			if env.upgraded {
				// An instance bootstrapped before #676: no function role, no
				// vault helper. The worker's pass (PrepareDedicated) adds them.
				for _, q := range []string{
					`DROP FUNCTION ` + pgx.Identifier{env.schema}.Sanitize() + `.runner_vault_get(text)`,
					`DROP FUNCTION public.ensure_tenant_func_role(text)`,
					`DROP OWNED BY ` + pgx.Identifier{role}.Sanitize(),
					`DROP ROLE ` + pgx.Identifier{role}.Sanitize(),
				} {
					if _, err := env.ded.Exec(ctx, q); err != nil {
						return fmt.Errorf("%s: %w", q, err)
					}
				}
			}
			// The first pass sets LOGIN but can't grant CONNECT (the owner
			// doesn't own the database, as on Scaleway): it says so.
			if _, err := ensurer.EnsureTeam(ctx, open); !errors.Is(err, tenantlogin.ErrNoConnect) {
				return fmt.Errorf("EnsureTeam without CONNECT: err = %v, want ErrNoConnect", err)
			}
			// With the provider hook the pass completes by itself. Stand-in
			// for Scaleway's SetPrivilege readwrite, run by the instance
			// superuser: CONNECT plus more than the shared cluster grants —
			// the lockdown (EnsureFuncRole) must strip the extras.
			ensurer.GrantDedicatedConnect = func(ctx context.Context, projectID, schema string, pool *pgxpool.Pool) error {
				if projectID != env.projectID || schema != env.schema {
					return fmt.Errorf("grant for %s/%s, want %s/%s", projectID, schema, env.projectID, env.schema)
				}
				r, s := pgx.Identifier{role}.Sanitize(), pgx.Identifier{env.schema}.Sanitize()
				for _, q := range []string{
					`GRANT CONNECT ON DATABASE ` + pgx.Identifier{env.dedDB}.Sanitize() + ` TO ` + r,
					`GRANT ALL ON ALL TABLES IN SCHEMA ` + s + ` TO ` + r,
					`GRANT ALL ON ALL SEQUENCES IN SCHEMA ` + s + ` TO ` + r,
					`GRANT CREATE ON SCHEMA ` + s + ` TO ` + r,
				} {
					if _, err := env.ded.Exec(ctx, q); err != nil {
						return fmt.Errorf("%s: %w", q, err)
					}
				}
				return dbprovider.EnsureFuncRole(ctx, pool, schema)
			}
			if n, err := ensurer.EnsureTeam(ctx, open); err != nil || n != 1 {
				return fmt.Errorf("EnsureTeam: ensured %d, err %v", n, err)
			}
			loginURL = url.URL{Scheme: "postgres", Host: fmt.Sprintf("%s:%d", rows[0].host, rows[0].port), Path: "/" + rows[0].db}
			loginURL.RawQuery = "sslmode=require"
			password = tenantlogin.FuncPassword(secret, tenantlogin.DedicatedSubject(rows[0].id, env.schema))
			// The shared-cluster password doesn't open the dedicated role.
			bad := loginURL
			bad.User = url.UserPassword(role, tenantlogin.FuncPassword(secret, env.schema))
			if c, err := pgx.Connect(ctx, bad.String()); err == nil {
				c.Close(ctx)
				return fmt.Errorf("the shared-cluster password logs in on the dedicated instance")
			}
		}
		loginURL.User = url.UserPassword(role, password)
		conn, err := pgx.Connect(ctx, loginURL.String())
		if err != nil {
			return fmt.Errorf("login as %s: %w", role, err)
		}
		defer conn.Close(ctx)

		// The limit is read on the admin connection: tenant logins have no
		// catalog access.
		var limit int
		if err := env.ded.QueryRow(ctx, `SELECT rolconnlimit FROM pg_roles WHERE rolname = $1`, role).Scan(&limit); err != nil {
			return err
		}
		wantLimit := tenantlogin.DedicatedFuncConnLimit
		if env.scenario == "free" {
			wantLimit = tenantlogin.FuncConnLimit
		}
		if limit != wantLimit {
			return fmt.Errorf("%s CONNECTION LIMIT = %d, want %d", role, limit, wantLimit)
		}
		// Data the function sees: the project's own tables, including one
		// created after provisioning (default privileges), and on Team the
		// marker that only the dedicated database has.
		for _, tbl := range []string{"todos", "ded_only"} {
			if _, err := conn.Exec(ctx, `SELECT count(*) FROM `+pgx.Identifier{env.schema, tbl}.Sanitize()); err != nil {
				return fmt.Errorf("function role reading %s: %w", tbl, err)
			}
		}
		// Exactly the shared cluster's privileges: DML, no TRUNCATE (which
		// skips RLS) / REFERENCES / TRIGGER, no setval, no CREATE. Checked
		// for the role on the admin connection (tenant logins have no
		// catalog access).
		var extra string
		if err := env.ded.QueryRow(ctx, `
			SELECT coalesce(string_agg(x, ', '), '') FROM (
			  SELECT c.relname || ':' || p AS x
			    FROM pg_class c, unnest(ARRAY['TRUNCATE','REFERENCES','TRIGGER']) p
			   WHERE c.relnamespace = $1::regnamespace
			     AND CASE WHEN c.relkind = 'r' THEN has_table_privilege($2, c.oid, p) ELSE false END
			  UNION ALL
			  SELECT c.relname || ':UPDATE' FROM pg_class c
			   WHERE c.relnamespace = $1::regnamespace
			     AND CASE WHEN c.relkind = 'S' THEN has_sequence_privilege($2, c.oid, 'UPDATE') ELSE false END
			  UNION ALL
			  SELECT 'schema:CREATE' WHERE has_schema_privilege($2, $1, 'CREATE')) q`, env.schema, role).Scan(&extra); err != nil {
			return err
		}
		if extra != "" {
			return fmt.Errorf("function role has privileges beyond the shared cluster's: %s", extra)
		}
		if env.scenario == "free" {
			return nil // shared vault: public.vault_get_for_runner (runner's own login)
		}
		// ctx.vault on Team: <schema>.runner_vault_get returns the sealed
		// row (per-tenant key) from the dedicated vault; the function role
		// can't reach vault_secrets directly at all (migration 000147 /
		// ensure_tenant_func_role revoke the grant).
		var enc, want []byte
		var kv *int16
		if err := conn.QueryRow(ctx, `SELECT encrypted, key_version FROM `+pgx.Identifier{env.schema}.Sanitize()+`.runner_vault_get($1)`,
			"E2E_CONSOLE_SECRET").Scan(&enc, &kv); err != nil {
			return fmt.Errorf("runner_vault_get: %w", err)
		}
		if err := env.ded.QueryRow(ctx, `SELECT secret FROM `+pgx.Identifier{env.schema, "vault_secrets"}.Sanitize()+` WHERE name = 'E2E_CONSOLE_SECRET'`).Scan(&want); err != nil {
			return err
		}
		if !bytes.Equal(enc, want) {
			return fmt.Errorf("runner_vault_get returned a different secret than the dedicated vault holds")
		}
		if kv == nil || *kv < 1 {
			return fmt.Errorf("dedicated vault secret has key_version %v; the runner only accepts per-tenant sealed (>= 1)", kv)
		}
		// A direct read is denied at the grant layer, not merely
		// RLS-filtered to 0 rows — the func role has no privilege on the
		// credential/secret tables (migration 000147). Same for
		// refresh_tokens / email_tokens.
		for _, tbl := range []string{"vault_secrets", "refresh_tokens", "email_tokens"} {
			var direct int
			err := conn.QueryRow(ctx, `SELECT count(*) FROM `+pgx.Identifier{env.schema, tbl}.Sanitize()).Scan(&direct)
			var pgErr *pgconn.PgError
			switch {
			case err == nil:
				return fmt.Errorf("function role can read %s directly (%d rows); the grant must be revoked", tbl, direct)
			case !errors.As(err, &pgErr) || pgErr.Code != "42501":
				return fmt.Errorf("direct %s read: got %v, want permission denied (42501)", tbl, err)
			}
		}
		return nil
	})

	// runner_get_tenant_db while data is moving: the runner gets "not
	// ready" (no host), never a route — and only its own login may call it.
	check(t, env, "function_route_not_ready", func() error {
		ctx := context.Background()
		want := func(projectID, state string) error {
			rows, err := env.runnerRoute(ctx, projectID)
			if err != nil {
				return err
			}
			if len(rows) != 1 || rows[0].state != state || rows[0].host != "" {
				return fmt.Errorf("runner_get_tenant_db(%s) = %+v, want state %q without a host", projectID, rows, state)
			}
			return nil
		}
		// An upgrade in flight — for any project, before its dedicated row
		// exists too (Free/Pro).
		var upID string
		if err := env.shared.QueryRow(ctx, `INSERT INTO project_upgrades (project_id, from_plan, to_plan, state)
			VALUES ($1, 'pro', 'team', 'copying') RETURNING id`, env.projectID).Scan(&upID); err != nil {
			return err
		}
		err := want(env.projectID, "upgrading")
		if _, derr := env.shared.Exec(ctx, `DELETE FROM project_upgrades WHERE id = $1`, upID); derr != nil && err == nil {
			err = derr
		}
		if err != nil {
			return err
		}
		if env.scenario == "free" {
			// Maintenance on a shared-cluster project doesn't change its route.
			if _, err := env.shared.Exec(ctx, `UPDATE projects SET maintenance_mode = true WHERE id = $1`, env.projectID); err != nil {
				return err
			}
			rows, err := env.runnerRoute(ctx, env.projectID)
			_, _ = env.shared.Exec(ctx, `UPDATE projects SET maintenance_mode = false WHERE id = $1`, env.projectID)
			if err != nil || len(rows) != 0 {
				return fmt.Errorf("free project in maintenance: rows %+v err %v, want none (shared)", rows, err)
			}
		} else {
			if err := want(env.addProvisioningTeamProject(t), "provisioning"); err != nil {
				return err
			}
			if _, err := env.shared.Exec(ctx, `UPDATE projects SET maintenance_mode = true WHERE id = $1`, env.projectID); err != nil {
				return err
			}
			err := want(env.projectID, "maintenance")
			if _, uerr := env.shared.Exec(ctx, `UPDATE projects SET maintenance_mode = false WHERE id = $1`, env.projectID); uerr != nil && err == nil {
				err = uerr
			}
			if err != nil {
				return err
			}
			var rID string
			if err := env.shared.QueryRow(ctx, `INSERT INTO restore_operations (project_id, kind, source_ref, state, old_instance_id)
				SELECT $1, 'snapshot', 'e2e', 'cutover', id FROM project_databases
				 WHERE project_id = $1 AND deleted_at IS NULL LIMIT 1 RETURNING id`, env.projectID).Scan(&rID); err != nil {
				return err
			}
			err = want(env.projectID, "restoring")
			if _, derr := env.shared.Exec(ctx, `DELETE FROM restore_operations WHERE id = $1`, rID); derr != nil && err == nil {
				err = derr
			}
			if err != nil {
				return err
			}
		}
		// Only the runner's login may ask.
		for _, r := range []string{"eurobase_gateway", tenantlogin.FuncRole(env.schema)} {
			tx, err := env.shared.Begin(ctx)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `SET LOCAL ROLE `+pgx.Identifier{r}.Sanitize())
			if err == nil {
				_, err = tx.Exec(ctx, `SELECT * FROM public.runner_get_tenant_db($1::uuid)`, env.projectID)
			}
			_ = tx.Rollback(ctx)
			var pgErr *pgconn.PgError
			if env.scenario != "free" && r != "eurobase_gateway" {
				// A Team project has no <schema>_func on the shared cluster.
				continue
			}
			if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
				return fmt.Errorf("runner_get_tenant_db as %s: err %v, want 42501", r, err)
			}
		}
		return nil
	})

	// Views must apply the row-level security of the tables they read for
	// whoever reads them. A view that runs as its owner (the owner of the
	// tables) would skip it: a service-only table read through such a view
	// returned every row to an anonymous SDK caller. Developer SQL that
	// leaves such a view (or a materialized view, a SECURITY DEFINER
	// function or a rule) behind is refused.
	check(t, env, "views_apply_rls", func() error {
		sqlAs := func(path, sql string) *httpResult {
			b, _ := json.Marshal(map[string]string{"sql": sql})
			return console("POST", path, string(b))
		}
		for _, q := range []string{
			`CREATE TABLE view_rls_secret (id serial PRIMARY KEY, note text)`,
			`ALTER TABLE view_rls_secret ENABLE ROW LEVEL SECURITY`,
			`CREATE POLICY view_rls_service_only ON view_rls_secret USING (public.is_service_role()) WITH CHECK (public.is_service_role())`,
			`INSERT INTO view_rls_secret (note) VALUES ('service-only-row')`,
			`CREATE VIEW view_rls_ok WITH (security_invoker = true) AS SELECT * FROM view_rls_secret`,
		} {
			if r := sqlAs("/data/sql", q); r.code != 200 {
				return fmt.Errorf("setup %q: %w", q, r)
			}
		}
		for _, q := range []string{
			`CREATE VIEW view_rls_leak AS SELECT * FROM view_rls_secret`,
			`CREATE VIEW view_rls_leak WITH (security_invoker = 0) AS SELECT * FROM view_rls_secret`,
			`ALTER VIEW view_rls_ok SET (security_invoker = false)`,
			`ALTER VIEW view_rls_ok RESET (security_invoker)`,
			`CREATE MATERIALIZED VIEW view_rls_mat AS SELECT * FROM view_rls_secret`,
			`DO $$ BEGIN EXECUTE 'CREATE VIEW view_rls_leak AS SELECT * FROM view_rls_secret'; END $$`,
			// Functions and rules that run with the owner's rights.
			`DO $$ BEGIN EXECUTE 'CREATE FUNCTION view_rls_peek() RETURNS SETOF view_rls_secret LANGUAGE sql SECURITY DEFINER AS ''SELECT * FROM view_rls_secret'''; END $$`,
			`CREATE RULE view_rls_rule AS ON INSERT TO view_rls_secret DO ALSO NOTIFY view_rls`,
		} {
			r := sqlAs("/data/sql", q)
			if r.code != http.StatusBadRequest || !strings.Contains(r.body, "view_rls_") {
				return fmt.Errorf("%q: want 400 refusal, got %w", q, r)
			}
		}
		// Multi-statement: refused and nothing committed.
		r := console("POST", "/data/sql/transaction", `{"statements":["INSERT INTO view_rls_secret (note) VALUES ('from-tx')","CREATE VIEW view_rls_leak AS SELECT * FROM view_rls_secret"]}`)
		if r.code != http.StatusBadRequest || !strings.Contains(r.body, "view_rls_leak") {
			return fmt.Errorf("transaction: want 400 refusal, got %w", r)
		}
		if r := sqlAs("/data/sql", `SELECT count(*) AS n FROM view_rls_secret WHERE note = 'from-tx'`); r.code != 200 || !strings.Contains(r.body, `"n":0`) {
			return fmt.Errorf("refused transaction left rows behind: %w", r)
		}

		// The allowed view applies RLS for SDK callers: anonymous and a
		// signed-in user see nothing, the service key sees the row.
		sdkSQL := func(apiKey, jwtTok, sql string) *httpResult {
			b, _ := json.Marshal(map[string]string{"sql": sql})
			req := httptest.NewRequest("POST", "http://"+env.slug+".eurobase.test/v1/db/sql", strings.NewReader(string(b)))
			req.Header.Set("apikey", apiKey)
			req.Header.Set("Content-Type", "application/json")
			if jwtTok != "" {
				req.Header.Set("Authorization", "Bearer "+jwtTok)
			}
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return &httpResult{req: "sdk POST /v1/db/sql " + sql, code: rec.Code, body: rec.Body.String()}
		}
		email := "view-rls@team.test"
		sdk("POST", "/v1/auth/signup", `{"email":"`+email+`","password":"Correct-horse-9"}`)
		si := sdk("POST", "/v1/auth/signin", `{"email":"`+email+`","password":"Correct-horse-9"}`)
		var tok struct {
			AccessToken string `json:"access_token"`
		}
		if err := json.Unmarshal([]byte(si.body), &tok); err != nil || tok.AccessToken == "" {
			return fmt.Errorf("sign in: %w", si)
		}
		for _, c := range []struct{ who, jwt string }{{"anonymous", ""}, {"signed-in user", tok.AccessToken}} {
			r := sdkSQL(env.publicKey, c.jwt, `SELECT * FROM view_rls_ok`)
			if r.code != 200 || strings.Contains(r.body, "service-only-row") {
				return fmt.Errorf("%s read through the view: %w", c.who, r)
			}
		}
		if r := sdkSQL(env.secretKey, "", `SELECT * FROM view_rls_ok`); r.code != 200 || !strings.Contains(r.body, "service-only-row") {
			return fmt.Errorf("service key through the view: %w", r)
		}
		return nil
	})

	// Edge functions through the real Deno runner (#676): an invocation
	// via the SDK route runs ctx.db.sql / ctx.vault.get / ctx.storage on the
	// project's own database — dedicated for Team, shared for Free — as
	// <schema>_func, and the storage callback records the object there.
	// Catalog access is limited to platform roles
	// (scripts/db/catalog-lockdown.sql, applied by the harness bootstrap):
	// a function a developer defines reads only its own project's catalog
	// entries, whichever surface defined it and whichever surface runs it.
	// Shared cluster only: a dedicated database holds one tenant.
	check(t, env, "catalog_isolation", func() error {
		if env.scenario != "free" {
			return nil
		}
		ctx := context.Background()
		// The cron Test Run and the runner log in as the tenant's `_func`.
		if err := env.ensureFuncLogins(ctx); err != nil {
			return err
		}
		const marker = "CATALOG-ISOLATION-MARKER"
		victim := "tenant_catvictim_" + randHexT(t, 4)
		mustExecT(t, env.shared, `CREATE SCHEMA `+pgx.Identifier{victim}.Sanitize())
		t.Cleanup(func() {
			_, _ = env.shared.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+pgx.Identifier{victim}.Sanitize()+` CASCADE`)
		})
		mustExecT(t, env.shared, `CREATE FUNCTION `+pgx.Identifier{victim, "pricing"}.Sanitize()+`() RETURNS text LANGUAGE sql AS $f$ SELECT '`+marker+`' $f$`)
		var oid uint32
		if err := env.shared.QueryRow(ctx, `SELECT $1::regproc::oid`, victim+".pricing").Scan(&oid); err != nil {
			return err
		}
		body := func(name string) string {
			return fmt.Sprintf(`CREATE FUNCTION %s() RETURNS text LANGUAGE sql AS $p$ SELECT coalesce((SELECT prosrc FROM pg_catalog.pg_proc WHERE oid = %d), '') || coalesce(pg_catalog.pg_get_functiondef(%d), '') $p$`, name, oid, oid)
		}
		sqlReq := func(sql string) string { b, _ := json.Marshal(map[string]string{"sql": sql}); return string(b) }
		// Defined through each surface that accepts a function body.
		defs := map[string]*httpResult{
			"catprobe_sql": console("POST", "/data/sql", sqlReq(body("catprobe_sql"))),
		}
		b, _ := json.Marshal(map[string]any{"statements": []string{body("catprobe_tx")}})
		defs["catprobe_tx"] = console("POST", "/data/sql/transaction", string(b))
		b, _ = json.Marshal(map[string]any{"name": "catprobe_api", "returns": "text", "language": "sql",
			"body": fmt.Sprintf(`SELECT coalesce((SELECT prosrc FROM pg_catalog.pg_proc WHERE oid = %d), '')`, oid)})
		defs["catprobe_api"] = console("POST", "/schema/functions", string(b))
		b, _ = json.Marshal(map[string]any{"version": 9001, "name": "catprobe", "sql": body("catprobe_mig")})
		defs["catprobe_mig"] = console("POST", "/migrations", string(b))
		var fns []string
		for name, r := range defs {
			if r.code >= 300 {
				return fmt.Errorf("define %s: %w", name, r)
			}
			fns = append(fns, name)
		}
		sort.Strings(fns)
		denied := func(where string, r *httpResult) error {
			if strings.Contains(r.body, marker) {
				return fmt.Errorf("%s: read another tenant's catalog entry: %s", where, r.body)
			}
			if r.code < 300 || !strings.Contains(r.body, "permission denied") {
				return fmt.Errorf("%s: want permission denied, got %w", where, r)
			}
			return nil
		}
		for _, fn := range fns {
			call := "SELECT " + fn + "() AS v"
			if err := denied(fn+" via console SQL", console("POST", "/data/sql", sqlReq(call))); err != nil {
				return err
			}
			if err := denied(fn+" via SDK SQL", sdk("POST", "/v1/db/sql", sqlReq(call))); err != nil {
				return err
			}
			if err := denied(fn+" via SDK rpc", sdk("POST", "/v1/db/rpc/"+fn, `{}`)); err != nil {
				return err
			}
			cb, _ := json.Marshal(map[string]string{"action_type": "sql", "action": call, "run_as": "service"})
			if err := denied(fn+" via cron Test Run", console("POST", "/cron/test", string(cb))); err != nil {
				return err
			}
		}
		// The runner runs function SQL as the tenant's `_func` login.
		if env.runnerOn {
			code := `export default async function handler(req, ctx) {
  try { var rows = await ctx.db.sql("SELECT catprobe_sql() AS v"); return new Response(JSON.stringify(rows)); }
  catch (e) { return new Response(String(e && e.message || e), { status: 500 }); }
}`
			fb, _ := json.Marshal(map[string]any{"name": "e2e-catprobe", "code": code, "verify_jwt": false})
			if r := console("POST", "/functions", string(fb)); r.code >= 300 {
				return r
			}
			if err := denied("edge function ctx.db.sql", sdk("POST", "/v1/functions/e2e-catprobe", `{}`)); err != nil {
				return err
			}
		}
		// The project's own catalog stays readable through the platform.
		if r := console("GET", "/schema/functions", ""); r.code != http.StatusOK || !strings.Contains(r.body, "catprobe_sql") {
			return fmt.Errorf("own functions listing: %w", r)
		}
		return nil
	})

	check(t, env, "function_invoke_real_runner", func() error {
		if !env.runnerOn {
			t.Skip("no deno (TEAM_TEST_DENO); CI runs this with TEAM_TEST_REQUIRE_RUNNER=1")
		}
		ctx := context.Background()
		// The worker's login pass, with the runner's secret.
		if err := env.ensureFuncLogins(ctx); err != nil {
			return err
		}

		code := `export default async function handler(req, ctx) {
  var who = await ctx.db.sql("SELECT current_database() AS db, current_user AS role");
  var ins = await ctx.db.sql("INSERT INTO todos (title) VALUES ($1) RETURNING id", ["from the runner"]);
  var secret = await ctx.vault.get("E2E_CONSOLE_SECRET");
  var up = await ctx.storage.upload("fn/runner.txt", "hello from the runner", { contentType: "text/plain" });
  return new Response(JSON.stringify({ db: who[0].db, role: who[0].role, todo: ins[0].id, secret: secret, upload: up }),
    { headers: { "Content-Type": "application/json" } });
}`
		// User-less invocation (service context), so no end-user JWT.
		body, _ := json.Marshal(map[string]any{"name": "e2e-runner", "code": code, "verify_jwt": false})
		if r := console("POST", "/functions", string(body)); r.code >= 300 {
			return r
		}
		r := sdk("POST", "/v1/functions/e2e-runner", `{}`)
		if r.code != http.StatusOK {
			return fmt.Errorf("invoke: %d %s", r.code, r.body)
		}
		var got struct {
			DB, Role, Todo, Secret string
			Upload                 struct{ Key string }
		}
		if err := json.Unmarshal([]byte(r.body), &got); err != nil {
			return fmt.Errorf("invoke response %q: %w", r.body, err)
		}
		wantDB := env.dedDB
		if env.scenario == "free" {
			wantDB = "eurobase"
		}
		if got.DB != wantDB || got.Role != tenantlogin.FuncRole(env.schema) {
			return fmt.Errorf("ran on %s as %s, want %s as %s", got.DB, got.Role, wantDB, tenantlogin.FuncRole(env.schema))
		}
		if got.Secret != "v1" {
			return fmt.Errorf("ctx.vault.get = %q, want the project's secret", got.Secret)
		}
		if n := env.dedCount(t, "todos", fmt.Sprintf("id = '%s'", got.Todo)); n != 1 {
			return fmt.Errorf("ctx.db.sql row not in the project's database (count %d)", n)
		}
		if got.Upload.Key != "fn/runner.txt" {
			return fmt.Errorf("ctx.storage.upload returned %+v", got.Upload)
		}
		if n := env.dedCount(t, "storage_objects", "key = 'fn/runner.txt'"); n != 1 {
			return fmt.Errorf("function upload not tracked in the project's storage_objects (count %d)", n)
		}
		// A user-less invocation's upload is a developer file (NULL owner),
		// so shared folders (#697) cover it.
		if owner := env.dedScalar(t, "SELECT coalesce(uploaded_by::text, '<null>') FROM %s WHERE key = 'fn/runner.txt'", "storage_objects"); owner != "<null>" {
			return fmt.Errorf("user-less function upload recorded with owner %q, want NULL", owner)
		}
		if ok, err := env.s3.ObjectExists(ctx, env.bucket, "fn/runner.txt"); err != nil || !ok {
			return fmt.Errorf("function upload not in S3: %v %v", ok, err)
		}
		// A user-less upload never takes an existing file away from its
		// end user (e.g. a webhook rewriting users/<id>/…).
		var endUser string
		if err := env.ded.QueryRow(ctx, `SELECT id::text FROM `+pgx.Identifier{env.schema, "users"}.Sanitize()+` ORDER BY created_at LIMIT 1`).Scan(&endUser); err != nil {
			return fmt.Errorf("pick an end user: %w", err)
		}
		if _, err := env.ded.Exec(ctx, `UPDATE `+pgx.Identifier{env.schema, "storage_objects"}.Sanitize()+` SET uploaded_by = $1 WHERE key = 'fn/runner.txt'`, endUser); err != nil {
			return err
		}
		if r := sdk("POST", "/v1/functions/e2e-runner", `{}`); r.code != http.StatusOK {
			return fmt.Errorf("second invoke: %d %s", r.code, r.body)
		}
		if owner := env.dedScalar(t, "SELECT coalesce(uploaded_by::text, '<null>') FROM %s WHERE key = 'fn/runner.txt'", "storage_objects"); owner != endUser {
			return fmt.Errorf("user-less re-upload changed the owner to %q, want the end user %s", owner, endUser)
		}
		return nil
	})

	// ctx.db.asService(): SQL with the service identity while a signed-in
	// user is calling, for a function that has the setting. The user's id
	// stays visible to the SQL; the next plain ctx.db.sql is the user
	// again; a function without the setting is refused; switching the
	// setting off applies to the next call.
	check(t, env, "function_as_service", func() error {
		if !env.runnerOn {
			t.Skip("no deno (TEAM_TEST_DENO); CI runs this with TEAM_TEST_REQUIRE_RUNNER=1")
		}
		ctx := context.Background()
		if err := env.ensureFuncLogins(ctx); err != nil {
			return err
		}
		for _, q := range []string{
			`CREATE TABLE as_service_ledger (id serial PRIMARY KEY, who text, note text)`,
			`ALTER TABLE as_service_ledger ENABLE ROW LEVEL SECURITY`,
			`CREATE POLICY as_service_read ON as_service_ledger FOR SELECT USING (public.is_service_role() OR who = public.current_end_user_id()::text)`,
			`CREATE POLICY as_service_write ON as_service_ledger FOR INSERT WITH CHECK (public.is_service_role())`,
			`INSERT INTO as_service_ledger (who, note) VALUES ('someone-else', 'not the caller''s row')`,
		} {
			b, _ := json.Marshal(map[string]string{"sql": q})
			if r := console("POST", "/data/sql", string(b)); r.code != 200 {
				return fmt.Errorf("setup %q: %w", q, r)
			}
		}
		code := `export default async function handler(req, ctx) {
  var out = { user: ctx.user && ctx.user.id };
  try {
    await ctx.db.sql("INSERT INTO as_service_ledger (who, note) VALUES (auth_uid()::text, 'plain')");
    out.plain = "inserted";
  } catch (e) { out.plain = "refused"; }
  try {
    var r = await ctx.db.asService().sql("INSERT INTO as_service_ledger (who, note) VALUES (auth_uid()::text, 'service') RETURNING who");
    out.service = r[0].who;
    out.serviceSees = (await ctx.db.asService().sql("SELECT count(*)::int AS n FROM as_service_ledger"))[0].n;
  } catch (e) { out.service = "error: " + e.message; }
  out.userSees = (await ctx.db.sql("SELECT count(*)::int AS n FROM as_service_ledger"))[0].n;
  return new Response(JSON.stringify(out), { headers: { "Content-Type": "application/json" } });
}`
		// Created without the setting: that is the default.
		body, _ := json.Marshal(map[string]any{"name": "e2e-as-service", "code": code, "verify_jwt": true})
		if r := console("POST", "/functions", string(body)); r.code >= 300 || !strings.Contains(r.body, `"allow_service_role":false`) {
			return fmt.Errorf("create: %w", r)
		}
		// One function for the whole check: the Free scenario may have three.
		defer console("DELETE", "/functions/e2e-as-service", "")
		email := "as-service@team.test"
		sdk("POST", "/v1/auth/signup", `{"email":"`+email+`","password":"Correct-horse-9"}`)
		si := sdk("POST", "/v1/auth/signin", `{"email":"`+email+`","password":"Correct-horse-9"}`)
		var tok struct {
			AccessToken string `json:"access_token"`
			User        struct {
				ID string `json:"id"`
			} `json:"user"`
		}
		if err := json.Unmarshal([]byte(si.body), &tok); err != nil || tok.AccessToken == "" || tok.User.ID == "" {
			return fmt.Errorf("sign in: %w", si)
		}
		type result struct {
			User, Plain, Service  string
			ServiceSees, UserSees int
		}
		invoke := func(name string) (result, error) {
			var got result
			req := httptest.NewRequest("POST", "http://"+env.slug+".eurobase.test/v1/functions/"+name, strings.NewReader(`{}`))
			req.Header.Set("apikey", env.publicKey)
			req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				return got, fmt.Errorf("invoke %s: %d %s", name, rec.Code, rec.Body.String())
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				return got, fmt.Errorf("invoke %s response %q: %w", name, rec.Body.String(), err)
			}
			return got, nil
		}

		// Without the setting asService is refused before any SQL runs,
		// and the user's own insert is refused by the table's policy.
		off, err := invoke("e2e-as-service")
		if err != nil {
			return err
		}
		if off.User != tok.User.ID || off.Plain != "refused" || !strings.Contains(off.Service, "not switched on") || off.UserSees != 0 {
			return fmt.Errorf("without the setting: %+v, want asService refused and nothing written", off)
		}
		if r := console("PUT", "/functions/e2e-as-service", `{"allow_service_role":true}`); r.code >= 300 || !strings.Contains(r.body, `"allow_service_role":true`) {
			return fmt.Errorf("switch on: %w", r)
		}
		// With it, the asService insert goes through and records the
		// caller; service SQL sees both rows, the user's SQL only their own.
		on, err := invoke("e2e-as-service")
		if err != nil {
			return err
		}
		if on.Plain != "refused" || on.Service != tok.User.ID || on.ServiceSees != 2 || on.UserSees != 1 {
			return fmt.Errorf("with the setting: %+v, want plain refused, service = the user %s, service sees 2, user sees 1", on, tok.User.ID)
		}
		// A redeploy that doesn't mention the setting keeps it.
		redeploy, _ := json.Marshal(map[string]any{"code": code + "\n"})
		if r := console("PUT", "/functions/e2e-as-service", string(redeploy)); r.code >= 300 || !strings.Contains(r.body, `"allow_service_role":true`) {
			return fmt.Errorf("redeploy changed the setting: %w", r)
		}
		// Switched off: the very next call is refused (no cached "yes").
		if r := console("PUT", "/functions/e2e-as-service", `{"allow_service_role":false}`); r.code >= 300 {
			return r
		}
		again, err := invoke("e2e-as-service")
		if err != nil {
			return err
		}
		if !strings.Contains(again.Service, "not switched on") || again.UserSees != 1 {
			return fmt.Errorf("after switching the setting off: %+v, want asService refused", again)
		}
		// Requests at the same time: redeploys must not write an earlier
		// "on" back over a switch-off, and each change gets a version of
		// its own (the runner caches per version).
		versionOf := func(r *httpResult) (int, bool) {
			var f struct {
				Version          int  `json:"version"`
				AllowServiceRole bool `json:"allow_service_role"`
			}
			_ = json.Unmarshal([]byte(r.body), &f)
			return f.Version, f.AllowServiceRole
		}
		r := console("PUT", "/functions/e2e-as-service", `{"allow_service_role":true}`)
		if r.code >= 300 {
			return r
		}
		v0, _ := versionOf(r)
		const redeploys = 6
		var wg sync.WaitGroup
		for i := 0; i <= redeploys; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if i == redeploys {
					console("PUT", "/functions/e2e-as-service", `{"allow_service_role":false}`)
					return
				}
				b, _ := json.Marshal(map[string]any{"code": code + strings.Repeat("\n", i+2)})
				console("PUT", "/functions/e2e-as-service", string(b))
			}(i)
		}
		wg.Wait()
		v1, allowed := versionOf(console("GET", "/functions/e2e-as-service", ""))
		if allowed || v1 != v0+redeploys+1 {
			return fmt.Errorf("after %d redeploys and a switch-off at once: setting %v, version %d -> %d (want off, +%d)", redeploys, allowed, v0, v1, redeploys+1)
		}
		if last, err := invoke("e2e-as-service"); err != nil || !strings.Contains(last.Service, "not switched on") {
			return fmt.Errorf("after the concurrent switch-off: %+v %v, want asService refused", last, err)
		}
		if n := env.dedCount(t, "as_service_ledger", "note = 'service'"); n != 1 {
			return fmt.Errorf("%d service rows in the project's database, want 1", n)
		}
		return nil
	})

	// A function written for Supabase, built by the CLI with its
	// compatibility layer and run unchanged: Deno.serve, Deno.env.get from
	// the Vault, the Authorization header, and createClient() queries as
	// SQL on the project's database — with the service role key as the
	// service role, with the anon key as the caller under RLS.
	check(t, env, "function_supabase_compat", func() error {
		if !env.runnerOn {
			t.Skip("no deno (TEAM_TEST_DENO); CI runs this with TEAM_TEST_REQUIRE_RUNNER=1")
		}
		ctx := context.Background()
		if err := env.ensureFuncLogins(ctx); err != nil {
			return err
		}
		for _, q := range []string{
			`CREATE TABLE compat_items (id serial PRIMARY KEY, owner uuid, sku text UNIQUE, qty int, tags text[], meta jsonb, due timestamptz, note text DEFAULT 'default-note', active boolean DEFAULT true)`,
			`ALTER TABLE compat_items ENABLE ROW LEVEL SECURITY`,
			`CREATE POLICY compat_read ON compat_items FOR SELECT USING (public.is_service_role() OR owner = public.current_end_user_id())`,
			`CREATE POLICY compat_write ON compat_items FOR ALL USING (public.is_service_role()) WITH CHECK (public.is_service_role())`,
			`INSERT INTO compat_items (owner, sku, qty, active) VALUES (NULL, 'not-mine', 1, false)`,
			`CREATE FUNCTION compat_total(p_min int) RETURNS int LANGUAGE sql STABLE AS 'SELECT coalesce(sum(qty), 0)::int FROM compat_items WHERE qty >= p_min'`,
		} {
			b, _ := json.Marshal(map[string]string{"sql": q})
			if r := console("POST", "/data/sql", string(b)); r.code != 200 {
				return fmt.Errorf("setup %q: %w", q, r)
			}
		}
		// A table as Supabase had it — RLS on, a policy for reading only —
		// brought over by the schema import: the service key must still
		// write it, as it could on Supabase.
		for _, stmt := range strings.Split(strings.TrimSpace(cli.TranslateSupabaseSQL(`CREATE TABLE public.compat_log (id serial PRIMARY KEY, note text);
ALTER TABLE public.compat_log ENABLE ROW LEVEL SECURITY;
CREATE POLICY "read" ON public.compat_log FOR SELECT USING (true);
`)), ";\n") {
			if strings.TrimSpace(stmt) == "" || strings.HasPrefix(strings.TrimSpace(stmt), "--") && !strings.Contains(stmt, "CREATE") {
				continue
			}
			b, _ := json.Marshal(map[string]string{"sql": strings.TrimSuffix(strings.TrimSpace(stmt), ";")})
			if r := console("POST", "/data/sql", string(b)); r.code != 200 {
				return fmt.Errorf("translated schema %q: %w", stmt, r)
			}
		}
		dir := t.TempDir()
		fnDir := filepath.Join(dir, "supabase", "functions")
		if err := os.MkdirAll(filepath.Join(fnDir, "compat"), 0o755); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(fnDir, "_shared"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(fnDir, "_shared", "cors.ts"), []byte("export const corsHeaders = { \"Access-Control-Allow-Origin\": \"*\" };\n"), 0o644); err != nil {
			return err
		}
		source := `import { serve } from "https://deno.land/std@0.190.0/http/server.ts";
import { createClient } from "https://esm.sh/@supabase/supabase-js@2.45.0";
import { corsHeaders } from "../_shared/cors.ts";

// Read at the top of the file, as Supabase functions do.
const SECRET = Deno.env.get("E2E_CONSOLE_SECRET");

serve(async (req) => {
  const out: Record<string, unknown> = { secret: SECRET };
  const admin = createClient(Deno.env.get("SUPABASE_URL") ?? "", Deno.env.get("SUPABASE_SERVICE_ROLE_KEY") ?? "");
  // A call with nobody signed in (the function is opened for this part).
  if (new URL(req.url).searchParams.get("mode") === "open") {
    const anon = createClient(Deno.env.get("SUPABASE_URL")!, Deno.env.get("SUPABASE_ANON_KEY")!);
    const read = await anon.from("compat_items").select("sku");
    const write = await anon.from("compat_items").insert({ sku: "by-nobody", qty: 1 });
    const own = await admin.from("compat_items").select("sku").eq("sku", "not-mine");
    const u = await anon.auth.getUser("made-up-token");
    return new Response(JSON.stringify({
      anonRead: read.error ? "refused" : "read " + (read.data ?? []).length,
      anonWrite: write.error ? "refused" : "written",
      serviceRead: (own.data ?? []).length,
      user: u.data.user,
      hasAuthHeader: req.headers.get("Authorization") !== null,
      keyGuessed: new URL(req.url).searchParams.get("key") === Deno.env.get("SUPABASE_SERVICE_ROLE_KEY"),
    }), { headers: { "Content-Type": "application/json" } });
  }
  const authHeader = req.headers.get("Authorization");
  if (!authHeader) return new Response(JSON.stringify({ error: "no auth header" }), { status: 401, headers: corsHeaders });
  const { data: userData, error: userError } = await admin.auth.getUser(authHeader.replace("Bearer ", ""));
  if (userError || !userData.user) return new Response(JSON.stringify({ error: "no user" }), { status: 401 });
  const user = userData.user;
  out.user = user.id;
  out.email = user.email;

  const asUser = createClient(Deno.env.get("SUPABASE_URL")!, Deno.env.get("SUPABASE_ANON_KEY")!, { global: { headers: { Authorization: authHeader } } });
  const denied = await asUser.from("compat_items").insert({ owner: user.id, sku: "by-user", qty: 1 });
  out.userInsertError = denied.error ? "refused" : "inserted";

  const ins = await admin.from("compat_items")
    .insert({ owner: user.id, sku: "a-1", qty: 5, tags: ["x", "y z"], meta: { k: [1, { n: null }] }, due: "2026-01-02T03:04:05Z" })
    .select().single();
  out.insertError = ins.error?.message ?? null;
  out.inserted = ins.data;

  await admin.from("compat_items").insert([{ owner: user.id, sku: "b-2", qty: 7 }, { owner: user.id, sku: "c-3", qty: 9, note: "own" }]);
  const up = await admin.from("compat_items").upsert({ sku: "b-2", qty: 70, owner: user.id }, { onConflict: "sku" }).select("sku, qty").single();
  out.upserted = up.data;
  // note is undefined, as a field missing from a request body would be:
  // the column keeps its value.
  const upd = await admin.from("compat_items").update({ qty: 6, meta: { changed: true }, note: undefined }).eq("sku", "a-1").select("qty, meta, note");
  out.updated = upd.data;
  // Text that arrives for a boolean column, as from a query string.
  const active = await admin.from("compat_items").select("sku").eq("active", "true").order("sku");
  out.active = active.data;
  const others = await admin.from("compat_items").select("sku").not("sku", "in", "(a-1,b-2)").order("sku");
  out.others = others.data;
  // A key a caller could send is not the service role key.
  const forged = await createClient("x", "eurobase-service-role").from("compat_items").insert({ owner: user.id, sku: "forged", qty: 1 });
  out.forged = forged.error ? "refused" : "inserted";
  const del = await admin.from("compat_items").delete().eq("sku", "c-3").select("sku");
  out.deleted = del.data;

  const mine = await asUser.from("compat_items").select("sku, qty").gte("qty", 1).order("qty", { ascending: false }).limit(10);
  out.mine = mine.data;
  const all = await admin.from("compat_items").select("sku", { count: "exact" }).in("sku", ["a-1", "b-2", "not-mine"]).order("sku");
  out.all = all.data;
  out.count = all.count;
  const none = await admin.from("compat_items").select("*").eq("sku", "missing").single();
  out.noneCode = none.error?.code;
  const maybe = await admin.from("compat_items").select("*").eq("sku", "missing").maybeSingle();
  out.maybe = maybe.data;
  const bad = await admin.from("no_such_table").select("*");
  out.badTable = bad.error ? "error" : "no error";
  // Errors read like supabase-js's: an Error with a message.
  out.badError = bad.error instanceof Error ? String(bad.error) : "not an Error";
  console.log("compat console line", { kind: "log" });
  // A table whose policies only let app users read: the service key
  // writes it, as on Supabase.
  const logged = await admin.from("compat_log").insert({ note: "by the service key" }).select("note").single();
  out.serviceWrite = logged.error ? String(logged.error) : logged.data.note;
  const total = await admin.rpc("compat_total", { p_min: 6 });
  out.total = total.data;
  out.totalError = total.error?.message ?? null;
  return new Response(JSON.stringify(out), { headers: { ...corsHeaders, "Content-Type": "application/json" } });
});
`
		entry := filepath.Join(fnDir, "compat", "index.ts")
		if err := os.WriteFile(entry, []byte(source), 0o644); err != nil {
			return err
		}
		code, err := cli.BundleSupabaseFunction(entry)
		if err != nil {
			return fmt.Errorf("bundle: %w", err)
		}
		body, _ := json.Marshal(map[string]any{"name": "e2e-compat", "code": code, "verify_jwt": true, "allow_service_role": true})
		if r := console("POST", "/functions", string(body)); r.code >= 300 {
			return fmt.Errorf("deploy: %w", r)
		}
		defer console("DELETE", "/functions/e2e-compat", "")

		email := "compat@team.test"
		sdk("POST", "/v1/auth/signup", `{"email":"`+email+`","password":"Correct-horse-9"}`)
		si := sdk("POST", "/v1/auth/signin", `{"email":"`+email+`","password":"Correct-horse-9"}`)
		var tok struct {
			AccessToken string `json:"access_token"`
			User        struct {
				ID string `json:"id"`
			} `json:"user"`
		}
		if err := json.Unmarshal([]byte(si.body), &tok); err != nil || tok.AccessToken == "" {
			return fmt.Errorf("sign in: %w", si)
		}
		req := httptest.NewRequest("POST", "http://"+env.slug+".eurobase.test/v1/functions/e2e-compat", strings.NewReader(`{}`))
		req.Header.Set("apikey", env.publicKey)
		req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			return fmt.Errorf("invoke: %d %s", rec.Code, rec.Body.String())
		}
		var got struct {
			Secret, User, Email, UserInsertError string
			InsertError, TotalError              *string
			Inserted                             struct {
				ID    int
				Owner string
				SKU   string `json:"sku"`
				Qty   int
				Tags  []string
				Meta  json.RawMessage
				Due   string
				Note  string
			}
			Upserted struct {
				SKU string `json:"sku"`
				Qty int
			}
			Updated []struct {
				Qty  int
				Meta json.RawMessage
				Note string
			}
			Forged                             string
			Deleted, Mine, All, Active, Others []struct {
				SKU string `json:"sku"`
				Qty int
			}
			Count        int
			NoneCode     string
			BadError     string
			ServiceWrite string
			Maybe        json.RawMessage
			BadTable     string
			Total        int
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			return fmt.Errorf("response %q: %w", rec.Body.String(), err)
		}
		fail := func(what string) error { return fmt.Errorf("%s: %s", what, rec.Body.String()) }
		skus := func(rows []struct {
			SKU string `json:"sku"`
			Qty int
		}) string {
			var out []string
			for _, r := range rows {
				out = append(out, fmt.Sprintf("%s=%d", r.SKU, r.Qty))
			}
			return strings.Join(out, ",")
		}
		switch {
		case got.Secret != "v1":
			return fail("Deno.env.get at the top of the file should read the Vault secret")
		case got.User != tok.User.ID || got.Email != email:
			return fail("auth.getUser should be the caller")
		case got.UserInsertError != "refused":
			return fail("the anon-key client must run as the caller (the table's policy refuses the write)")
		case got.InsertError != nil || got.Inserted.Owner != tok.User.ID || got.Inserted.Qty != 5 || strings.Join(got.Inserted.Tags, "|") != "x|y z" ||
			string(got.Inserted.Meta) != `{"k":[1,{"n":null}]}` || !strings.HasPrefix(got.Inserted.Due, "2026-01-02T03:04:05") || got.Inserted.Note != "default-note":
			return fail("insert().select().single() with the service role key: array, jsonb, timestamp and a column default")
		case got.Upserted.SKU != "b-2" || got.Upserted.Qty != 70:
			return fail("upsert on the sku column")
		case len(got.Updated) != 1 || got.Updated[0].Qty != 6 || string(got.Updated[0].Meta) != `{"changed":true}` || got.Updated[0].Note != "default-note":
			return fail("update().eq().select(), leaving the column whose value was undefined alone")
		case skus(got.Active) != "a-1=0,b-2=0,c-3=0":
			return fail(`eq("active", "true") on a boolean column should be the active rows`)
		case skus(got.Others) != "c-3=0,not-mine=0":
			return fail(`not("sku", "in", "(a-1,b-2)") should be the other rows`)
		case got.Forged != "refused":
			return fail("a client made with a guessed key must run as the caller, not as the service role")
		case skus(got.Deleted) != "c-3=0":
			return fail("delete().eq().select()")
		case skus(got.Mine) != "b-2=70,a-1=6":
			return fail("the caller's own rows, largest first (not the other owner's row)")
		case skus(got.All) != "a-1=0,b-2=0,not-mine=0" || got.Count != 3:
			return fail("service select with in(), order and an exact count")
		case got.NoneCode != "PGRST116" || string(got.Maybe) != "null" || got.BadTable != "error":
			return fail("single() on no rows, maybeSingle(), and an unknown table")
		case got.TotalError != nil || got.Total != 76:
			return fail("rpc() of a function that returns one value")
		case !strings.HasPrefix(got.BadError, "PostgrestError: ") || !strings.Contains(got.BadError, "no_such_table"):
			return fail("a database error should be an Error that names the problem")
		case got.ServiceWrite != "by the service key":
			return fail("the service key must write a table whose policies only let app users read")
		}
		if n := env.dedCount(t, "compat_items", "sku IN ('a-1','b-2')"); n != 2 {
			return fmt.Errorf("%d of the function's rows in the project's database, want 2", n)
		}
		// console.log lands in the function's log (Supabase functions
		// log that way): the console's test run returns this run's lines.
		tr := console("POST", "/functions/e2e-compat/test", `{"method":"POST","body":"{}","user_id":"`+tok.User.ID+`"}`)
		if tr.code != http.StatusOK || !strings.Contains(tr.body, "compat console line") || !strings.Contains(tr.body, `{\"kind\":\"log\"}`) {
			return fmt.Errorf("console.log in the function's log: %w", tr)
		}

		// Opened to calls without a signed-in user. A Eurobase function's
		// SQL without a user is the service role, so a client that was not
		// made with the service role key refuses instead of reading and
		// writing everything; the service client still works. No
		// Authorization header is invented, getUser is nobody, and a
		// caller can't name the service role key.
		if r := console("PUT", "/functions/e2e-compat", `{"verify_jwt":false}`); r.code >= 300 {
			return fmt.Errorf("open the function: %w", r)
		}
		open := httptest.NewRequest("POST", "http://"+env.slug+".eurobase.test/v1/functions/e2e-compat?mode=open&key=eurobase-service-role", strings.NewReader(`{}`))
		open.Header.Set("apikey", env.publicKey)
		open.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		env.router.ServeHTTP(rec, open)
		var anon struct {
			AnonRead, AnonWrite string
			ServiceRead         int
			User                json.RawMessage
			HasAuthHeader       bool
			KeyGuessed          bool
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &anon); err != nil || rec.Code != http.StatusOK {
			return fmt.Errorf("open call: %d %s", rec.Code, rec.Body.String())
		}
		if anon.AnonRead != "refused" || anon.AnonWrite != "refused" || anon.ServiceRead != 1 || string(anon.User) != "null" || anon.HasAuthHeader || anon.KeyGuessed {
			return fmt.Errorf("call without a signed-in user: %s", rec.Body.String())
		}
		if n := env.dedCount(t, "compat_items", "sku IN ('by-nobody','forged','by-user')"); n != 0 {
			return fmt.Errorf("%d rows were written by a client that must not write", n)
		}
		return nil
	})

	// Console Test (#712): invokes a deployed function through the
	// public invoke path — JWT requirement enforced, "run as" an end
	// user sets ctx.user, and this invocation's log lines come back.
	check(t, env, "console_function_test_run", func() error {
		if !env.runnerOn {
			t.Skip("no deno (TEAM_TEST_DENO); CI runs this with TEAM_TEST_REQUIRE_RUNNER=1")
		}
		ctx := context.Background()
		if err := env.ensureFuncLogins(ctx); err != nil {
			return err
		}
		code := `export default async function handler(req, ctx) {
  ctx.log.info("test run", { method: req.method });
  var q = new URL(req.url).searchParams.get("q");
  return new Response(JSON.stringify({ user: ctx.user, q: q, body: await req.text() }), { headers: { "Content-Type": "application/json" } });
}`
		body, _ := json.Marshal(map[string]any{"name": "e2e-console-test", "code": code, "verify_jwt": true})
		if r := console("POST", "/functions", string(body)); r.code >= 300 {
			return r
		}
		type result struct {
			Status int             `json:"status"`
			Body   string          `json:"body"`
			Logs   json.RawMessage `json:"logs"`
		}
		run := func(payload string) (result, error) {
			var res result
			r := console("POST", "/functions/e2e-console-test/test", payload)
			if r.code != http.StatusOK {
				return res, r
			}
			return res, json.Unmarshal([]byte(r.body), &res)
		}
		// verify_jwt: no user → the public path's 401.
		if res, err := run(`{"method":"POST","body":"{}"}`); err != nil || res.Status != http.StatusUnauthorized {
			return fmt.Errorf("without a user: %+v %v, want the function's 401", res, err)
		}
		// Run as an end user of the project.
		var uid, email string
		if err := env.ded.QueryRow(ctx, `SELECT id::text, email FROM `+pgx.Identifier{env.schema, "users"}.Sanitize()+` ORDER BY created_at LIMIT 1`).Scan(&uid, &email); err != nil {
			return err
		}
		res, err := run(`{"method":"POST","query":"q=42","body":"{\"hello\":1}","user_id":"` + uid + `"}`)
		if err != nil {
			return err
		}
		if res.Status != http.StatusOK || !strings.Contains(res.Body, uid) || !strings.Contains(res.Body, email) || !strings.Contains(res.Body, `"q":"42"`) {
			return fmt.Errorf("as end user: %+v", res)
		}
		if !strings.Contains(string(res.Logs), "test run") {
			return fmt.Errorf("logs of this invocation missing: %s", res.Logs)
		}
		// A phone-only end user (email NULL) can be run as too.
		var phoneUID string
		if err := env.ded.QueryRow(ctx, `INSERT INTO `+pgx.Identifier{env.schema, "users"}.Sanitize()+` (phone) VALUES ('+4915100000000') RETURNING id::text`).Scan(&phoneUID); err != nil {
			return fmt.Errorf("insert phone-only user: %w", err)
		}
		if res, err := run(`{"method":"POST","body":"{}","user_id":"` + phoneUID + `"}`); err != nil || res.Status != http.StatusOK || !strings.Contains(res.Body, phoneUID) {
			return fmt.Errorf("as a phone-only user: %+v %v", res, err)
		}
		// Refused up front (400), nothing invoked: unknown user, not a
		// uuid, an invalid header name.
		for _, bad := range []string{
			`{"user_id":"00000000-0000-4000-8000-000000000000"}`,
			`{"user_id":"not-a-uuid"}`,
			`{"headers":{"Bad Name":"x"}}`,
		} {
			if r := console("POST", "/functions/e2e-console-test/test", bad); r.code != http.StatusBadRequest {
				return fmt.Errorf("%s: %d %s, want 400", bad, r.code, r.body)
			}
		}
		// No test runs while the project is in maintenance.
		if _, err := env.shared.Exec(ctx, `UPDATE projects SET maintenance_mode = true WHERE id = $1`, env.projectID); err != nil {
			return err
		}
		r := console("POST", "/functions/e2e-console-test/test", `{}`)
		_, _ = env.shared.Exec(ctx, `UPDATE projects SET maintenance_mode = false WHERE id = $1`, env.projectID)
		if r.code != http.StatusServiceUnavailable {
			return fmt.Errorf("in maintenance: %d %s, want 503", r.code, r.body)
		}
		return nil
	})

	// ctx.storage for a Team project whose database can't be used (here:
	// still provisioning) is refused before S3 — never recorded on the
	// shared cluster, never left untracked.
	check(t, env, "function_storage_refused_without_dedicated_db", func() error {
		ctx := context.Background()
		stuck := env.addProvisioningTeamProject(t)
		body := []byte("x")
		req := httptest.NewRequest("POST", "http://api.eurobase.test/internal/functions/storage/upload", bytes.NewReader(body))
		req.Header.Set("X-Project-ID", stuck)
		req.Header.Set("X-Schema-Name", "tenant_"+strings.ReplaceAll(stuck, "-", "_"))
		req.Header.Set("X-Storage-Key", "fn/stuck.txt")
		req.Header.Set("Content-Type", "text/plain")
		functions.SignStorage(env.runnerHMAC, req.Header, functions.StorageOpUpload, functions.SHA256Hex(body), time.Now())
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			return fmt.Errorf("upload for a provisioning Team project: %d %s, want 503", rec.Code, rec.Body.String())
		}
		var slug string
		if err := env.shared.QueryRow(ctx, `SELECT slug FROM projects WHERE id = $1`, stuck).Scan(&slug); err != nil {
			return err
		}
		if ok, _ := env.s3.ObjectExists(ctx, "eurobase-"+slug, "fn/stuck.txt"); ok {
			return fmt.Errorf("object reached S3 before the refusal")
		}
		return nil
	})

	// Cron sql / rpc (#677): a scheduled job and the console's Test Run
	// run on the project's own database as <schema>_func — dedicated for
	// Team, shared for Free — with run_as honoured; never the shared
	// cluster for a Team project.
	check(t, env, "cron_sql_rpc_routed", func() error {
		ctx := context.Background()
		if err := env.ensureFuncLogins(ctx); err != nil {
			return err
		}
		// Test Run through the router: sql rolls back, rpc runs.
		r := console("POST", "/cron/test", `{"action_type":"sql","action":"INSERT INTO todos (title) VALUES ('cron dry run')","run_as":"service"}`)
		if r.code != http.StatusOK || !strings.Contains(r.body, `"rows_affected":1`) {
			return fmt.Errorf("sql test run: %d %s", r.code, r.body)
		}
		if n := env.dedCount(t, "todos", "title = 'cron dry run'"); n != 0 {
			return fmt.Errorf("test run wasn't rolled back (%d rows)", n)
		}
		if r := console("POST", "/cron/test", `{"action_type":"rpc","action":"ded_only_fn"}`); r.code != http.StatusOK {
			return fmt.Errorf("rpc test run (a function only the project's own database has): %d %s", r.code, r.body)
		}
		// A scheduled job, run by the worker's executor.
		if r := console("POST", "/cron", `{"name":"e2e-cron","schedule":"* * * * *","action_type":"sql","action":"INSERT INTO todos (title) VALUES ('from cron')","run_as":"service"}`); r.code >= 300 {
			return r
		}
		defer env.shared.Exec(ctx, `UPDATE cron_jobs SET enabled = false WHERE project_id = $1`, env.projectID) //nolint:errcheck
		// As cmd/worker wires it (WithTenantSQL).
		exec := cron.NewExecutor(cron.NewCronService(env.gw), env.gw).
			WithTenantSQL(env.gw.Config().ConnConfig, env.funcSecret, env.dev)
		if err := exec.RunDueJobs(ctx); err != nil {
			return fmt.Errorf("RunDueJobs: %w", err)
		}
		var status, errText string
		if err := env.shared.QueryRow(ctx, `SELECT r.status, coalesce(r.error, '') FROM cron_job_runs r JOIN cron_jobs j ON j.id = r.job_id
			WHERE j.project_id = $1 AND j.name = 'e2e-cron' ORDER BY r.started_at DESC LIMIT 1`, env.projectID).Scan(&status, &errText); err != nil {
			return fmt.Errorf("cron run record: %w", err)
		}
		if status != "success" {
			return fmt.Errorf("cron run %s: %s", status, errText)
		}
		if n := env.dedCount(t, "todos", "title = 'from cron'"); n != 1 {
			return fmt.Errorf("cron row not in the project's database (count %d)", n)
		}
		return nil
	})

	// Jobs carried over from Supabase (pg_cron) by the CLI's import: the
	// request it builds for each kind of job is accepted by the server as
	// it is, the job is created switched off, and the SQL one runs.
	check(t, env, "cron_import_from_supabase", func() error {
		for _, src := range []struct{ name, schedule, command, wantType, wantAction, wantSchedule string }{
			{"imported-sql", "0 9 * * MON-FRI", "INSERT INTO public.todos (title) VALUES ('from an imported job');", "sql", "INSERT INTO todos (title) VALUES ('from an imported job')", "0 9 * * 1,2,3,4,5"},
			{"imported-fn", "0 6 1 */3 *", `select net.http_post(url:='https://abcd.supabase.co/functions/v1/e2e-runner', headers:='{"Authorization": "Bearer not-a-real-key", "X-Source": "cron"}'::jsonb, body:='{"kind":"quarterly"}'::jsonb)`, "function", "e2e-runner", "0 6 1 1,4,7,10 *"},
		} {
			body, problems := cli.PlanSupabaseCronJob(1, src.name, src.schedule, src.command, "Europe/Berlin")
			if len(problems) > 0 {
				return fmt.Errorf("%s: the import refuses it: %v", src.name, problems)
			}
			if strings.Contains(string(body), "not-a-real-key") {
				return fmt.Errorf("%s: the Supabase key is in the request: %s", src.name, body)
			}
			r := console("POST", "/cron", string(body))
			if r.code != http.StatusCreated {
				return fmt.Errorf("%s: the server refuses the imported job: %w", src.name, r)
			}
			var job struct {
				ID, Name, Schedule, Timezone, Action string
				ActionType                           string `json:"action_type"`
				Enabled                              bool
				RunAs                                string `json:"run_as"`
			}
			if err := json.Unmarshal([]byte(r.body), &job); err != nil {
				return fmt.Errorf("%s: %w", src.name, r)
			}
			defer console("DELETE", "/cron/"+job.ID, "")
			if job.Enabled || job.ActionType != src.wantType || job.Action != src.wantAction || job.Schedule != src.wantSchedule || job.Timezone != "Europe/Berlin" || job.RunAs != "service" {
				return fmt.Errorf("%s: created as %s", src.name, r.body)
			}
			if src.wantType == "sql" {
				// The statement the import wrote runs in a test run.
				test, _ := json.Marshal(map[string]string{"action_type": "sql", "action": job.Action, "run_as": "service"})
				if tr := console("POST", "/cron/test", string(test)); tr.code != http.StatusOK {
					return fmt.Errorf("%s: test run of the imported statement: %w", src.name, tr)
				}
			}
			// One at a time: a Free project may have two jobs.
			if d := console("DELETE", "/cron/"+job.ID, ""); d.code >= 300 {
				return fmt.Errorf("%s: delete: %w", src.name, d)
			}
		}
		// A job the import can't carry over never reaches the server.
		if _, problems := cli.PlanSupabaseCronJob(2, "two", "* * * * *", "DELETE FROM a; DELETE FROM b", "UTC"); len(problems) == 0 {
			return fmt.Errorf("a two-statement command was planned as a job")
		}
		return nil
	})

	// A Team project whose database isn't serving: the Test Run is
	// refused with the not-ready message, never run on the shared cluster.
	check(t, env, "cron_refused_without_dedicated_db", func() error {
		ctx := context.Background()
		stuck := env.addProvisioningTeamProject(t)
		r := env.consoleFor(stuck, "POST", "/cron/test", `{"action_type":"sql","action":"SELECT 1"}`)
		if r.code == http.StatusOK || !strings.Contains(r.body, "isn't available right now") || strings.Contains(r.body, "next run") {
			return fmt.Errorf("test run for a provisioning Team project: %d %s — want the not-ready refusal", r.code, r.body)
		}
		// A scheduled job for it fails the same way (and says it retries).
		if r := env.consoleFor(stuck, "POST", "/cron", `{"name":"stuck-cron","schedule":"* * * * *","action_type":"sql","action":"SELECT 1"}`); r.code >= 300 {
			return r
		}
		defer env.shared.Exec(ctx, `UPDATE cron_jobs SET enabled = false WHERE project_id = $1`, stuck) //nolint:errcheck
		exec := cron.NewExecutor(cron.NewCronService(env.gw), env.gw).
			WithTenantSQL(env.gw.Config().ConnConfig, env.funcSecret, env.dev)
		if err := exec.RunDueJobs(ctx); err != nil {
			return fmt.Errorf("RunDueJobs: %w", err)
		}
		var status, errText string
		if err := env.shared.QueryRow(ctx, `SELECT r.status, coalesce(r.error, '') FROM cron_job_runs r JOIN cron_jobs j ON j.id = r.job_id
			WHERE j.project_id = $1 ORDER BY r.started_at DESC LIMIT 1`, stuck).Scan(&status, &errText); err != nil {
			return fmt.Errorf("cron run record: %w", err)
		}
		if status != "error" || !strings.Contains(errText, "isn't available right now") || !strings.Contains(errText, "next run") {
			return fmt.Errorf("scheduled job for a provisioning Team project: %s %q — want the not-ready failure", status, errText)
		}
		return nil
	})

	// OAuth secret status (#689): project listings report secret_set from
	// the project's own vault — a Team project's dedicated database, not
	// the shared cluster's copy — and "unknown" (not false) when it can't
	// be read; the audit-export test reads the right vault or refuses.
	check(t, env, "oauth_secret_status_routed", func() error {
		ctx := context.Background()
		cfg := tenant.DefaultAuthConfig()
		cfg.OAuthProviders = map[string]tenant.OAuthProviderConfig{
			"github": {Enabled: true, ClientID: "e2e-gh", ClientSecret: "e2e-gh-secret"},
			"google": {Enabled: true, ClientID: "e2e-google"},
		}
		body, _ := json.Marshal(map[string]any{"auth_config": cfg})
		settings := func(projectID string, body []byte) *httpResult {
			req := httptest.NewRequest("PATCH", "http://api.eurobase.test/v1/tenants/"+projectID, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+env.platformJWT)
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return &httpResult{req: "PATCH /v1/tenants/" + projectID, code: rec.Code, body: rec.Body.String()}
		}
		if r := settings(env.projectID, body); r.code >= 300 {
			return r
		}
		if env.upgraded {
			// A decoy only the stale shared copy has.
			vt := pgx.Identifier{env.schema, "vault_secrets"}.Sanitize()
			if _, err := env.shared.Exec(ctx, `INSERT INTO `+vt+` (name, secret, nonce) VALUES ('oauth.google.client_secret', '\x00', '\x00')`); err != nil {
				return fmt.Errorf("plant decoy: %w", err)
			}
			defer env.shared.Exec(ctx, `DELETE FROM `+vt+` WHERE name = 'oauth.google.client_secret'`) //nolint:errcheck
		}
		type provider struct {
			SecretSet    *bool  `json:"secret_set"`
			SecretStatus string `json:"secret_status"`
		}
		list := func() (map[string]map[string]provider, error) {
			req := httptest.NewRequest("GET", "http://api.eurobase.test/v1/tenants", nil)
			req.Header.Set("Authorization", "Bearer "+env.platformJWT)
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				return nil, fmt.Errorf("GET /v1/tenants: %d %s", rec.Code, rec.Body.String())
			}
			var projects []struct {
				ID         string `json:"id"`
				AuthConfig struct {
					OAuth map[string]provider `json:"oauth_providers"`
				} `json:"auth_config"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &projects); err != nil {
				return nil, err
			}
			out := map[string]map[string]provider{}
			for _, p := range projects {
				out[p.ID] = p.AuthConfig.OAuth
			}
			return out, nil
		}
		got, err := list()
		if err != nil {
			return err
		}
		gh, g := got[env.projectID]["github"], got[env.projectID]["google"]
		if gh.SecretSet == nil || !*gh.SecretSet || g.SecretSet == nil || *g.SecretSet {
			return fmt.Errorf("listing secret_set github=%v google=%v, want true / false from the project's own vault", gh.SecretSet, g.SecretSet)
		}
		if env.scenario == "free" {
			return nil
		}
		// Unavailable dedicated database: "unknown", never "not set".
		stuck := env.addProvisioningTeamProject(t)
		if _, err := env.shared.Exec(ctx, `UPDATE projects SET auth_config = jsonb_set(coalesce(auth_config, '{}'::jsonb), '{oauth_providers}',
			'{"github": {"enabled": true, "client_id": "x"}}'::jsonb) WHERE id = $1`, stuck); err != nil {
			return err
		}
		if got, err = list(); err != nil {
			return err
		}
		if p := got[stuck]["github"]; p.SecretSet != nil || p.SecretStatus != "unknown" {
			return fmt.Errorf("provisioning Team project: secret_set %v status %q, want status unknown and no secret_set", p.SecretSet, p.SecretStatus)
		}
		// The audit-export test reads the destination secret from the
		// project's vault: refused while the dedicated database isn't
		// serving, never read from the shared cluster.
		if r := env.consoleFor(stuck, "POST", "/compliance/audit-export/00000000-0000-4000-8000-000000000000/test", ""); r.code != http.StatusServiceUnavailable {
			return fmt.Errorf("audit-export test for a provisioning Team project: %d %s, want 503", r.code, r.body)
		}
		return nil
	})

	// #710: a password session never gets a project auto-attached to an
	// SSO-required org (it would be unreachable at once), is refused —
	// naming the org — when it picks one explicitly, and every 403 for an
	// SSO org's project names the org so the console can start its SSO.
	check(t, env, "sso_required_org_projects", func() error {
		if env.scenario != "free" {
			return nil // platform org logic, not tenant data: once is enough
		}
		ctx := context.Background()
		var orgID string
		if err := env.shared.QueryRow(ctx, `INSERT INTO organizations (name, created_by, sso_required)
			VALUES ('e2e sso org', $1, true) RETURNING id::text`, env.ownerUser).Scan(&orgID); err != nil {
			return err
		}
		if _, err := env.shared.Exec(ctx, `INSERT INTO org_members (org_id, platform_user_id, role, invited_via)
			VALUES ($1, $2, 'admin', 'manual')`, orgID, env.ownerUser); err != nil {
			return err
		}
		defer env.shared.Exec(ctx, `DELETE FROM organizations WHERE id = $1`, orgID) //nolint:errcheck
		createAs := func(jwt, body string) *httpResult {
			req := httptest.NewRequest("POST", "http://api.eurobase.test/v1/tenants", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+jwt)
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return &httpResult{req: "POST /v1/tenants", code: rec.Code, body: rec.Body.String()}
		}
		create := func(body string) *httpResult { return createAs(env.platformJWT, body) }
		// Explicit choice of that org: refused, naming it (first: it
		// creates nothing, so the Free project limit can't mask it).
		r := create(`{"name":"e2e sso explicit ` + randHexT(t, 3) + `","plan":"free","org_id":"` + orgID + `"}`)
		if r.code != http.StatusForbidden || !strings.Contains(r.body, `"code":"sso_required_for_org"`) || !strings.Contains(r.body, `"org_id":"`+orgID+`"`) {
			return fmt.Errorf("explicit SSO-org create: %d %s, want 403 naming the org", r.code, r.body)
		}
		// A session SSO-signed-in to that org still auto-attaches to it
		// (then the project is removed again: the Free limit is 2).
		ssoJWT, _, err := env.platformAuth.IssuePlatformJWTForSSO(context.Background(), env.ownerUser, env.ownerEmail, false, orgID)
		if err != nil {
			return err
		}
		r = createAs(ssoJWT, `{"name":"e2e sso ok `+randHexT(t, 3)+`","plan":"free"}`)
		if r.code >= 300 {
			return r
		}
		var viaSSO struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(r.body), &viaSSO); err != nil {
			return err
		}
		var ssoAttached *string
		if err := env.shared.QueryRow(ctx, `SELECT org_id::text FROM projects WHERE id = $1`, viaSSO.ID).Scan(&ssoAttached); err != nil {
			return err
		}
		if ssoAttached == nil || *ssoAttached != orgID {
			return fmt.Errorf("SSO session for the org: project attached to %v, want %s", ssoAttached, orgID)
		}
		del := httptest.NewRequest("DELETE", "http://api.eurobase.test/v1/tenants/"+viaSSO.ID, nil)
		del.Header.Set("Authorization", "Bearer "+ssoJWT)
		delRec := httptest.NewRecorder()
		env.router.ServeHTTP(delRec, del)
		if delRec.Code >= 300 {
			return fmt.Errorf("delete the SSO-attached project: %d %s", delRec.Code, delRec.Body.String())
		}

		// Auto-attach: skipped for the SSO-required org → personal.
		r = create(`{"name":"e2e sso auto ` + randHexT(t, 3) + `","plan":"free"}`)
		if r.code >= 300 {
			return r
		}
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(r.body), &created); err != nil {
			return fmt.Errorf("create response %q: %w", r.body, err)
		}
		// The create response doesn't carry org_id: read it back.
		var attached *string
		if err := env.shared.QueryRow(ctx, `SELECT org_id::text FROM projects WHERE id = $1`, created.ID).Scan(&attached); err != nil {
			return err
		}
		if attached != nil {
			return fmt.Errorf("password session: project auto-attached to %s (SSO-required org)", *attached)
		}
		// A project in that org: its 403 names the org.
		if _, err := env.shared.Exec(ctx, `UPDATE projects SET org_id = $1 WHERE id = $2`, orgID, created.ID); err != nil {
			return err
		}
		r = env.consoleFor(created.ID, "GET", "/schema", "")
		if r.code != http.StatusForbidden || !strings.Contains(r.body, `"org_id":"`+orgID+`"`) {
			return fmt.Errorf("project in an SSO-required org: %d %s, want 403 naming the org", r.code, r.body)
		}
		return nil
	})

	// Connection page (#698): a read-only request gets the SELECT-only
	// login or nothing — never the owner credential, even while the
	// read-only slot is still empty.
	check(t, env, "console_connection_roles", func() error {
		ctx := context.Background()
		type connResp struct {
			URL, Username, Role, Code string
		}
		get := func(role string) (*httpResult, connResp, error) {
			r := console("GET", "/connection?role="+role, "")
			var c connResp
			if r.code == http.StatusOK || r.code == http.StatusConflict {
				if err := json.Unmarshal([]byte(r.body), &c); err != nil {
					return r, c, fmt.Errorf("%s: %w (%s)", r.req, err, r.body)
				}
			}
			return r, c, nil
		}
		r, c, err := get("readonly")
		if err != nil {
			return err
		}
		if r.code != http.StatusOK || c.Role != "readonly" || c.Username != "eurobase_readonly" {
			return fmt.Errorf("readonly: %d role %q user %q (%s)", r.code, c.Role, c.Username, r.body)
		}
		// Bootstrap not finished: empty the read-only slot.
		var roUser string
		var roCT, roNonce []byte
		var roVer int16
		if err := env.shared.QueryRow(ctx, `SELECT readonly_username, readonly_password_ciphertext, readonly_password_nonce, readonly_password_key_version
			FROM project_databases WHERE project_id = $1 AND deleted_at IS NULL`, env.projectID).Scan(&roUser, &roCT, &roNonce, &roVer); err != nil {
			return err
		}
		if _, err := env.shared.Exec(ctx, `UPDATE project_databases SET readonly_username = NULL, readonly_password_ciphertext = NULL,
			readonly_password_nonce = NULL, readonly_password_key_version = NULL WHERE project_id = $1 AND deleted_at IS NULL`, env.projectID); err != nil {
			return err
		}
		defer func() {
			if _, err := env.shared.Exec(ctx, `UPDATE project_databases SET readonly_username = $2, readonly_password_ciphertext = $3,
				readonly_password_nonce = $4, readonly_password_key_version = $5 WHERE project_id = $1 AND deleted_at IS NULL`,
				env.projectID, roUser, roCT, roNonce, roVer); err != nil {
				t.Errorf("restore read-only slot (later checks would run without it): %v", err)
			}
		}()
		r, c, err = get("readonly")
		if err != nil {
			return err
		}
		if r.code != http.StatusConflict || c.Code != "readonly_pending" || c.URL != "" || c.Username != "" || strings.Contains(r.body, "postgres://") {
			return fmt.Errorf("readonly while pending: %d %s — want 409 readonly_pending without a credential", r.code, r.body)
		}
		// Read/write is still available, and says what it is.
		r, c, err = get("readwrite")
		if err != nil {
			return err
		}
		if r.code != http.StatusOK || c.Role != "readwrite" || c.URL == "" {
			return fmt.Errorf("readwrite: %d role %q (%s)", r.code, c.Role, r.body)
		}
		return nil
	})

	realtimeSessionChecks(t, env)

	// Runs last: nothing above may have touched the shared cluster.
	check(t, env, "shared_cluster_untouched", func() error {
		ctx := context.Background()
		var exists bool
		if err := env.shared.QueryRow(ctx, `SELECT to_regnamespace($1) IS NOT NULL`, env.schema).Scan(&exists); err != nil {
			return err
		}
		if !env.upgraded {
			if exists {
				return fmt.Errorf("tenant schema %s was created on the shared cluster", env.schema)
			}
			return nil
		}
		var fp string
		q := fmt.Sprintf(sharedFingerprintSQL, pgx.Identifier{env.schema, "todos"}.Sanitize(), pgx.Identifier{env.schema, "vault_secrets"}.Sanitize(), pgx.Identifier{env.schema, "storage_objects"}.Sanitize())
		if err := env.shared.QueryRow(ctx, q, env.schema).Scan(&fp); err != nil {
			return err
		}
		if fp != env.sharedFingerprint {
			return fmt.Errorf("stale shared copy changed:\nbefore %s\nafter  %s", env.sharedFingerprint, fp)
		}
		return nil
	})
}

// knownGap: a check expected to fail until issue is fixed, and the error
// text it fails with today (any of sigs). Keyed by check name, or by
// "<scenario>/<name>" for a gap in one scenario only. The sigs cover both
// scenarios: fresh fails on the missing shared schema, upgraded lands on
// the stale shared copy.
type knownGap struct {
	issue string
	sigs  []string
}

// teamOnlyChecks don't apply to a Free / Pro project (shared cluster).
var teamOnlyChecks = map[string]bool{
	"console_fails_closed_without_dedicated_pool":   true,
	"console_fails_closed_while_provisioning":       true,
	"readonly_connection_limit":                     true,
	"shared_cluster_untouched":                      true,
	"migrations_on_dedicated":                       true,
	"credential_reseal":                             true,
	"console_connection_roles":                      true,
	"function_storage_refused_without_dedicated_db": true,
	"cron_refused_without_dedicated_db":             true,
}

var teamKnownGaps = map[string]knownGap{}

func check(t *testing.T, env *teamEnv, name string, fn func() error) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		if env.scenario == "free" && teamOnlyChecks[name] {
			t.Skip("Team only (dedicated database)")
		}
		err := fn()
		var hr *httpResult
		if errors.As(err, &hr) && hr.neverReachedHandler() {
			// A harness auth problem must not hide behind a known gap.
			t.Fatalf("request never reached the handler: %v", err)
		}
		gap, known := teamKnownGaps[name]
		if !known {
			gap, known = teamKnownGaps[env.scenario+"/"+name]
		}
		switch {
		case err == nil && known:
			t.Fatalf("gap %s appears fixed — remove %q from teamKnownGaps", gap.issue, name)
		case err == nil:
		case known && gap.matches(err):
			t.Skipf("known gap %s: %v", gap.issue, err)
		case known:
			t.Fatalf("known gap %s failed differently than expected: %v", gap.issue, err)
		default:
			t.Fatal(err)
		}
	})
}

func (g knownGap) matches(err error) bool {
	for _, s := range g.sigs {
		if strings.Contains(err.Error(), s) {
			return true
		}
	}
	return false
}

// httpResult is a response that failed a check; it carries the status so
// check can tell "reached the handler and misrouted" from "never got in".
type httpResult struct {
	req  string
	code int
	body string
}

func (r *httpResult) Error() string {
	b := r.body
	if len(b) > 300 {
		b = b[:300] + "…"
	}
	return fmt.Sprintf("%s: %d %s", r.req, r.code, strings.TrimSpace(b))
}

func (r *httpResult) neverReachedHandler() bool {
	switch r.code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable:
		return true
	case http.StatusNotFound:
		return strings.Contains(r.body, "project not found")
	}
	return false
}

const decoyTitle = "decoy-on-shared"

// sharedFingerprintSQL summarises the stale shared copy: its tables and
// the todos rows, the vault secret names and the storage object keys
// (%[1]s / %[2]s / %[3]s = the quoted todos / vault_secrets /
// storage_objects tables).
const sharedFingerprintSQL = `
SELECT (SELECT string_agg(relname, ',' ORDER BY relname) FROM pg_class
         WHERE relnamespace = to_regnamespace($1) AND relkind = 'r')
    || ' | ' ||
       (SELECT coalesce(string_agg(title, ',' ORDER BY title), '') FROM ` + "%[1]s" + `)
    || ' | ' ||
       (SELECT coalesce(string_agg(name, ',' ORDER BY name), '') FROM ` + "%[2]s" + `)
    || ' | ' ||
       (SELECT coalesce(string_agg(key, ',' ORDER BY key), '') FROM ` + "%[3]s" + `)`

type teamTestConfig struct {
	sharedAdmin, sharedGW, sharedDev string
	sharedRunner                     string // eurobase_function_runner's login (the real Deno runner)
	deno                             string // path to deno; "" = runner checks skip (fail with TEAM_TEST_REQUIRE_RUNNER=1)
	dedOwner, dedAdmin               string // URLs; the database is replaced per scenario
	runtimePW, readonlyPW            string
	s3Endpoint, s3Key, s3Secret      string
}

type teamEnv struct {
	// router runs the production middleware chain (no devMode, which
	// swaps the SDK chain and skips console membership/role checks):
	// SDK requests carry the secret API key, console requests a real
	// platform JWT for the project owner.
	router            http.Handler
	platformJWT       string
	projectID         string
	slug              string
	schema            string
	dedDB             string
	secretKey         string
	publicKey         string
	scenario          string
	upgraded          bool
	sharedFingerprint string
	ownerUser         string
	s3                *storage.S3Client
	cipher            *dbprovider.Cipher
	keyB64            string
	funcSecret        []byte // FUNC_PASSWORD_SECRET the runner derives tenant logins from
	runnerHMAC        []byte // FUNCTIONS_RUNNER_HMAC_SECRET (gateway ↔ runner)
	runnerOn          bool   // the real Deno runner is up for this scenario
	platformAuth      *auth.PlatformAuthService
	platformJWTSecret string // signs console sessions (to mint short-lived ones)
	bucket            string
	ownerEmail        string
	gw, dev           *pgxpool.Pool // shared-cluster runtime + developer pools
	rt                *pgxpool.Pool // the tenant DB's runtime role (RLS applies)
	shared            *pgxpool.Pool
	ded               *pgxpool.Pool // admin view of the dedicated DB, for assertions
	readonlyPW        string        // eurobase_readonly's password on the dedicated DB
	dedOwnerDSN       string        // the dedicated DB's owner login (not a superuser), as the worker uses it
}

func (e *teamEnv) dedCount(t *testing.T, table, where string) int {
	t.Helper()
	var n int
	q := fmt.Sprintf("SELECT count(*) FROM %s WHERE %s", pgx.Identifier{e.schema, table}.Sanitize(), where)
	if err := e.ded.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Logf("dedCount: %v", err)
		return -1
	}
	return n
}

func (e *teamEnv) dedScalar(t *testing.T, format, table string) string {
	t.Helper()
	var v string
	q := fmt.Sprintf(format, pgx.Identifier{e.schema, table}.Sanitize())
	if err := e.ded.QueryRow(context.Background(), q).Scan(&v); err != nil {
		t.Fatalf("dedScalar: %v", err)
	}
	return v
}

// upload posts a small multipart file: with apiKey (+ end-user JWT) as the
// SDK, else as the console owner (platform JWT).
func (e *teamEnv) upload(apiKey, endUserJWT, url, key string) *httpResult {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("key", key)
	fw, _ := mw.CreateFormFile("file", "e2e.txt")
	_, _ = fw.Write([]byte("hello team"))
	_ = mw.Close()
	req := httptest.NewRequest("POST", url, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if apiKey != "" {
		req.Header.Set("apikey", apiKey)
		req.Header.Set("Authorization", "Bearer "+endUserJWT)
	} else {
		req.Header.Set("Authorization", "Bearer "+e.platformJWT)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return &httpResult{req: "POST " + url, code: rec.Code, body: rec.Body.String()}
}

// addAPIKeys creates an API key pair for a project and returns the secret key.
func (e *teamEnv) addAPIKeys(t *testing.T, projectID string) string {
	t.Helper()
	ctx := context.Background()
	pub, sec, pubHash, secHash, err := tenant.GenerateAPIKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	tx, err := e.shared.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := tenant.StoreAPIKeys(ctx, tx, projectID, pub, pubHash, pub[:14], secHash, sec[:14]); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return sec
}

// consoleFor issues a console request as the owner for another project.
func (e *teamEnv) consoleFor(projectID, method, path, body string) *httpResult {
	req := httptest.NewRequest(method, "http://api.eurobase.test/platform/projects/"+projectID+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.platformJWT)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return &httpResult{req: "console " + method + " " + path, code: rec.Code, body: rec.Body.String()}
}

// addProvisioningTeamProject creates a Team project owned by the same user
// whose project_databases row is still provisioning (no host), as between
// project creation and the provision worker's MarkActive.
type runnerRouteRow struct {
	id, host, db, state string
	port                int
}

// runnerRoute calls runner_get_tenant_db as the runner's own role
// (eurobase_function_runner), as functions-runner/server.ts does.
func (e *teamEnv) runnerRoute(ctx context.Context, projectID string) ([]runnerRouteRow, error) {
	tx, err := e.shared.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE eurobase_function_runner`); err != nil {
		return nil, err
	}
	r, err := tx.Query(ctx, `SELECT coalesce(id::text, ''), coalesce(host, ''), coalesce(port, 0), coalesce(database_name, ''), state
		FROM public.runner_get_tenant_db($1::uuid)`, projectID)
	if err != nil {
		return nil, fmt.Errorf("runner_get_tenant_db as eurobase_function_runner: %w", err)
	}
	defer r.Close()
	var out []runnerRouteRow
	for r.Next() {
		var row runnerRouteRow
		if err := r.Scan(&row.id, &row.host, &row.port, &row.db, &row.state); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, r.Err()
}

// ensureFuncLogins runs the worker's tenant-login pass with env.funcSecret
// for this project (shared: EnsureAll; Team: EnsureTeam with the provider
// CONNECT stand-in), as the runner and cron need it.
func (e *teamEnv) ensureFuncLogins(ctx context.Context) error {
	ensurer, err := tenantlogin.NewEnsurer(e.dev, "eurobase", e.funcSecret)
	if err != nil {
		return err
	}
	if e.scenario == "free" {
		if _, err := ensurer.EnsureAll(ctx); err != nil {
			return fmt.Errorf("EnsureAll: %w", err)
		}
		return nil
	}
	repo := dbprovider.NewRepo(e.shared)
	ensurer.PrepareDedicated = func(ctx context.Context, pool *pgxpool.Pool, schema string) error {
		ready, err := dbprovider.FuncRoleReady(ctx, pool, schema)
		if err != nil || ready {
			return err
		}
		return dbprovider.EnsureFuncRole(ctx, pool, schema)
	}
	ensurer.GrantDedicatedConnect = func(ctx context.Context, projectID, schema string, pool *pgxpool.Pool) error {
		if _, err := e.ded.Exec(ctx, fmt.Sprintf(`GRANT CONNECT ON DATABASE %s TO %s`,
			pgx.Identifier{e.dedDB}.Sanitize(), pgx.Identifier{tenantlogin.FuncRole(schema)}.Sanitize())); err != nil {
			return err
		}
		return dbprovider.EnsureFuncRole(ctx, pool, schema)
	}
	open := func(ctx context.Context, projectID string) (*pgxpool.Pool, tenantlogin.DedicatedDB, error) {
		if projectID != e.projectID {
			return nil, tenantlogin.DedicatedDB{}, nil // other scenarios' projects (their own cipher)
		}
		rec, err := repo.GetLiveByProject(ctx, projectID)
		if err != nil {
			return nil, tenantlogin.DedicatedDB{}, err
		}
		p, err := dbprovider.OpenOwnerPoolFor(ctx, rec, e.cipher)
		return p, tenantlogin.DedicatedDB{ID: rec.ID, Database: rec.DatabaseName}, err
	}
	if n, err := ensurer.EnsureTeam(ctx, open); err != nil || n != 1 {
		return fmt.Errorf("EnsureTeam: ensured %d, err %v", n, err)
	}
	return nil
}

func (e *teamEnv) addProvisioningTeamProject(t *testing.T) string {
	t.Helper()
	id := "7e4a0000-0000-4000-a000-" + randHexT(t, 6)
	slug := "stuck-" + randHexT(t, 4)
	mustExecT(t, e.shared, `INSERT INTO projects (id, owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
		VALUES ($1, $2, 'stuck', $3, $4, $5, 'fr-par', 'team', 'active')`,
		id, e.ownerUser, slug, "tenant_"+strings.ReplaceAll(id, "-", "_"), "b-"+slug)
	mustExecT(t, e.shared, `INSERT INTO project_members (project_id, user_id, role) VALUES ($1, $2, 'owner') ON CONFLICT DO NOTHING`, id, e.ownerUser)
	if _, err := dbprovider.NewRepo(e.shared).InsertProvisioning(context.Background(), id, &dbprovider.Instance{
		ProviderID: "e2e-" + slug, DBName: "rdb", Username: "eurobase_owner", State: dbprovider.StateProvisioning, Region: "fr-par",
	}, "scaleway", []byte("x"), []byte("x"), 1); err != nil {
		t.Fatalf("InsertProvisioning: %v", err)
	}
	return id
}

func (e *teamEnv) dedTableExists(t *testing.T, table string) bool {
	t.Helper()
	var ok bool
	_ = e.ded.QueryRow(context.Background(), `SELECT to_regclass($1) IS NOT NULL`, e.schema+"."+table).Scan(&ok)
	return ok
}

func randHexT(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func withDB(t *testing.T, raw, db string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + db
	return u
}

func setupTeamProject(t *testing.T, cfg teamTestConfig, scenario, dedDB string, upgraded bool) *teamEnv {
	t.Helper()
	ctx := context.Background()
	mustPool := func(u string) *pgxpool.Pool {
		p, err := pgxpool.New(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	admin, gw, dev := mustPool(cfg.sharedAdmin), mustPool(cfg.sharedGW), mustPool(cfg.sharedDev)
	free := scenario == "free"
	dedAdmin := admin // free: the tenant data lives on the shared cluster
	dedOwnerDSN := "" // the dedicated database's owner (eurobase_owner, not a superuser)
	if !free {
		dedAdmin = mustPool(withDB(t, cfg.dedAdmin, dedDB).String())
	}

	ownerUser := "7e4a0000-0000-4000-9000-" + randHexT(t, 6)
	ownerEmail := "owner-" + ownerUser + "@team.test"
	projectID := "7e4a0000-0000-4000-8000-" + randHexT(t, 6)
	slug := "team-" + randHexT(t, 4)
	schema := "tenant_" + strings.ReplaceAll(projectID, "-", "_")
	mustExecT(t, admin, `INSERT INTO platform_users (id, email) VALUES ($1, $2)`, ownerUser, ownerEmail)

	var sharedFP string
	if free {
		mustExecT(t, admin, `INSERT INTO projects (id, owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
			VALUES ($1, $2, 'team e2e', $3, $4, $5, 'fr-par', 'free', 'active')`, projectID, ownerUser, slug, schema, "b-"+slug)
		mustExecT(t, admin, `SELECT provision_tenant($1, 'team e2e', 'free')`, projectID)
	} else if upgraded {
		// As a Pro project: provision_tenant builds the shared schema (the
		// copy an upgrade leaves behind), then a decoy row goes in.
		mustExecT(t, admin, `INSERT INTO projects (id, owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
			VALUES ($1, $2, 'team e2e', $3, $4, $5, 'fr-par', 'pro', 'active')`, projectID, ownerUser, slug, schema, "b-"+slug)
		mustExecT(t, admin, `SELECT provision_tenant($1, 'team e2e', 'pro')`, projectID)
		mustExecT(t, admin, fmt.Sprintf(`INSERT INTO %s (title) VALUES ($1)`, pgx.Identifier{schema, "todos"}.Sanitize()), decoyTitle)
		mustExecT(t, admin, fmt.Sprintf(`CREATE TYPE %s AS ENUM ('x')`, pgx.Identifier{schema, "shared_decoy_kind"}.Sanitize()))
		mustExecT(t, admin, `UPDATE projects SET plan = 'team' WHERE id = $1`, projectID)
		q := fmt.Sprintf(sharedFingerprintSQL, pgx.Identifier{schema, "todos"}.Sanitize(), pgx.Identifier{schema, "vault_secrets"}.Sanitize(), pgx.Identifier{schema, "storage_objects"}.Sanitize())
		if err := admin.QueryRow(ctx, q, schema).Scan(&sharedFP); err != nil {
			t.Fatal(err)
		}
	} else {
		plan := "team"
		if scenario == "proplus" {
			plan = "pro_plus"
		}
		mustExecT(t, admin, `INSERT INTO projects (id, owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
			VALUES ($1, $2, 'team e2e', $3, $4, $5, 'fr-par', $6, 'active')`, projectID, ownerUser, slug, schema, "b-"+slug, plan)
	}
	mustExecT(t, admin, `INSERT INTO project_members (project_id, user_id, role) VALUES ($1, $2, 'owner')
		ON CONFLICT DO NOTHING`, projectID, ownerUser)

	// API keys (the SDK authenticates with the secret key).
	pub, sec, pubHash, secHash, err := tenant.GenerateAPIKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	tx, err := admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tenant.StoreAPIKeys(ctx, tx, projectID, pub, pubHash, pub[:14], secHash, sec[:14]); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// Connection cipher (= VAULT_ENCRYPTION_KEY) for the vault and project_databases.
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	keyB64 := base64.StdEncoding.EncodeToString(key)
	// Credentials start sealed with the legacy version, as rows written
	// before the domain-separated cipher are; credential_reseal moves them
	// (and every later check then runs on re-sealed rows).
	cipher, err := dbprovider.NewCipher(keyB64, dbprovider.CipherVersionLegacy)
	if err != nil {
		t.Fatal(err)
	}
	if free {
		// Marker objects only the tenant's own DB has, created as
		// eurobase_migrator like console-made tables on the shared cluster.
		tx, err := admin.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			`SET LOCAL ROLE eurobase_migrator`,
			fmt.Sprintf(`CREATE TABLE %s (id int)`, pgx.Identifier{schema, "ded_only"}.Sanitize()),
			fmt.Sprintf(`CREATE INDEX ded_only_marker_idx ON %s (id)`, pgx.Identifier{schema, "ded_only"}.Sanitize()),
			fmt.Sprintf(`CREATE POLICY ded_only_policy ON %s FOR SELECT USING (true)`, pgx.Identifier{schema, "ded_only"}.Sanitize()),
			fmt.Sprintf(`CREATE FUNCTION %s() RETURNS int LANGUAGE sql AS 'SELECT 1'`, pgx.Identifier{schema, "ded_only_fn"}.Sanitize()),
			fmt.Sprintf(`CREATE VIEW %s WITH (security_invoker = true) AS SELECT id FROM %s`, pgx.Identifier{schema, "ded_only_view"}.Sanitize(), pgx.Identifier{schema, "ded_only"}.Sanitize()),
			fmt.Sprintf(`CREATE TYPE %s AS ENUM ('ded_a', 'ded_b')`, pgx.Identifier{schema, "ded_only_kind"}.Sanitize()),
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				t.Fatalf("%v\n%s", err, q)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		// Converged to the tenant's `_ddl` role as production did for
		// migrator-made objects (000136 / 000141): console SQL and schema
		// DDL run on that login here, as in production.
		mustExecT(t, admin, `SELECT public.converge_tenant_ownership($1)`, schema)
		mustExecT(t, admin, `SELECT public.converge_tenant_functions($1)`, schema)
	} else {
		// The dedicated instance, bootstrapped as ProvisionTeamDatabaseWorker
		// does: owner DSN via BuildOwnerDSN (sslmode=require), display name =
		// project ID, then the provider's SetPrivilege (stand-in: CONNECT
		// granted by the instance superuser — the database is not the owner's
		// and PUBLIC has no CONNECT, as on Scaleway), then the readonly lockdown.
		ou := withDB(t, cfg.dedOwner, dedDB)
		ownerPW, _ := ou.User.Password()
		port, _ := strconv.Atoi(ou.Port())
		ownerDSN := dbprovider.BuildOwnerDSN(ou.User.Username(), ownerPW, ou.Hostname(), port, dedDB)
		dedOwnerDSN = ownerDSN
		creds, gotSchema, err := dbprovider.BootstrapDedicated(ctx, ownerDSN, projectID, projectID, cfg.runtimePW, cfg.readonlyPW, nil)
		if err != nil {
			t.Fatalf("BootstrapDedicated: %v", err)
		}
		if gotSchema != schema {
			t.Fatalf("bootstrap schema %q, projects.schema_name %q", gotSchema, schema)
		}
		for _, role := range []string{creds.Runtime.Username, creds.Readonly.Username} {
			mustExecT(t, dedAdmin, fmt.Sprintf(`GRANT CONNECT ON DATABASE %s TO %s`,
				pgx.Identifier{dedDB}.Sanitize(), pgx.Identifier{role}.Sanitize()))
		}
		if err := dbprovider.LockdownReadonlyGrants(ctx, ownerDSN, schema, nil); err != nil {
			t.Fatalf("LockdownReadonlyGrants: %v", err)
		}
		// Exists only here, so reads from the stale shared copy are detectable.
		// Created as the owner, like any customer table there.
		ownerPool := mustPool(ownerDSN)
		mustExecT(t, ownerPool, fmt.Sprintf(`CREATE TABLE %s (id int)`, pgx.Identifier{schema, "ded_only"}.Sanitize()))
		mustExecT(t, ownerPool, fmt.Sprintf(`CREATE INDEX ded_only_marker_idx ON %s (id)`, pgx.Identifier{schema, "ded_only"}.Sanitize()))
		mustExecT(t, ownerPool, fmt.Sprintf(`CREATE POLICY ded_only_policy ON %s FOR SELECT USING (true)`, pgx.Identifier{schema, "ded_only"}.Sanitize()))
		mustExecT(t, ownerPool, fmt.Sprintf(`CREATE FUNCTION %s() RETURNS int LANGUAGE sql AS 'SELECT 1'`, pgx.Identifier{schema, "ded_only_fn"}.Sanitize()))
		mustExecT(t, ownerPool, fmt.Sprintf(`CREATE VIEW %s WITH (security_invoker = true) AS SELECT id FROM %s`, pgx.Identifier{schema, "ded_only_view"}.Sanitize(), pgx.Identifier{schema, "ded_only"}.Sanitize()))
		mustExecT(t, ownerPool, fmt.Sprintf(`CREATE TYPE %s AS ENUM ('ded_a', 'ded_b')`, pgx.Identifier{schema, "ded_only_kind"}.Sanitize()))

		// project_databases row with sealed credentials (owner, runtime, readonly).
		seal := func(s string) ([]byte, []byte, int16) {
			ct, nonce, ver, err := cipher.Seal(s)
			if err != nil {
				t.Fatal(err)
			}
			return ct, nonce, ver
		}
		repo := dbprovider.NewRepo(admin)
		ct, nonce, ver := seal(ownerPW)
		rec, err := repo.InsertProvisioning(ctx, projectID, &dbprovider.Instance{
			ProviderID: "e2e-" + slug, Host: ou.Hostname(), Port: port, DBName: dedDB,
			Username: ou.User.Username(), State: dbprovider.StateActive, Region: "fr-par",
		}, "scaleway", ct, nonce, ver)
		if err != nil {
			t.Fatalf("InsertProvisioning: %v", err)
		}
		ct, nonce, ver = seal(creds.Runtime.Password)
		if _, err := repo.SetRuntimeCredentials(ctx, rec.ID, creds.Runtime.Username, ct, nonce, ver); err != nil {
			t.Fatalf("SetRuntimeCredentials: %v", err)
		}
		ct, nonce, ver = seal(creds.Readonly.Password)
		if _, err := repo.SetReadonlyCredentials(ctx, rec.ID, creds.Readonly.Username, ct, nonce, ver); err != nil {
			t.Fatalf("SetReadonlyCredentials: %v", err)
		}
	}

	// The tenant DB's runtime role, for RLS-level checks: the gateway role
	// on the shared cluster, or eurobase_gateway on the dedicated instance.
	rt := gw
	if !free {
		ru := withDB(t, cfg.dedOwner, dedDB)
		ru.User = url.UserPassword("eurobase_gateway", cfg.runtimePW)
		q := ru.Query()
		q.Set("sslmode", "require")
		ru.RawQuery = q.Encode()
		rt = mustPool(ru.String())
	}

	// The real router with Team routing on and platform auth wired as in
	// cmd/gateway.
	t.Setenv("VAULT_ENCRYPTION_KEY", keyB64)
	t.Setenv("TEAM_TIER_ROUTING", "1")
	platformJWTSecret := randHexT(t, 32)
	platformSvc := auth.NewPlatformAuthService(gw, platformJWTSecret)
	jwt, _, err := platformSvc.IssuePlatformJWT(context.Background(), ownerUser, ownerEmail, false)
	if err != nil {
		t.Fatal(err)
	}
	subdomain := auth.NewSubdomainMiddleware(gw, "eurobase.test")
	vaultSvc, err := vault.NewVaultService(gw, keyB64)
	if err != nil {
		t.Fatal(err)
	}
	s3Client, err := storage.NewS3Client(cfg.s3Endpoint, "fr-par", cfg.s3Key, cfg.s3Secret)
	if err != nil {
		t.Fatal(err)
	}
	// Garage (the harness's S3) doesn't implement PutBucketAcl, which
	// CreateBucket issues after creating the bucket (501 NotImplemented);
	// its buckets are private anyway. Accept only that, and check the
	// bucket exists. Garage has no object lock or public ACLs either —
	// Legal-Team WORM checks can't run against it.
	if err := s3Client.CreateBucket(ctx, "eurobase-"+slug); err != nil {
		var apiErr interface{ ErrorCode() string }
		if !strings.Contains(err.Error(), "PutBucketAcl") || !errors.As(err, &apiErr) || apiErr.ErrorCode() != "NotImplemented" {
			t.Fatalf("create bucket: %v", err)
		}
	}
	if ok, err := s3Client.BucketExists(ctx, "eurobase-"+slug); err != nil || !ok {
		t.Fatalf("bucket eurobase-%s missing after create: %v", slug, err)
	}
	// Project events (#845): the emitter cmd/gateway builds, enqueuing on
	// River (whose schema the worker creates in prod), so writes through
	// this router queue real delivery jobs.
	projectEvents := teamProjectEvents(t, admin, gw)
	// The real functions runner (#676): the Deno server from
	// functions-runner/, started per scenario (its VAULT_ENCRYPTION_KEY is
	// the scenario's), wired to this router both ways — invocations go
	// gateway → runner, ctx.storage calls come back runner → gateway.
	funcSecret, runnerHMAC := []byte(randHexT(t, 32)), []byte(randHexT(t, 32))
	runnerURL, runnerOn := "", false
	var fnSigner *functions.Signer
	var runnerPort int
	if cfg.deno != "" {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		runnerPort = ln.Addr().(*net.TCPAddr).Port
		ln.Close()
		runnerURL = fmt.Sprintf("http://127.0.0.1:%d", runnerPort)
		if fnSigner, err = functions.NewSigner(string(runnerHMAC)); err != nil {
			t.Fatal(err)
		}
	} else if os.Getenv("TEAM_TEST_REQUIRE_RUNNER") == "1" {
		t.Fatal("TEAM_TEST_REQUIRE_RUNNER=1 but no deno (TEAM_TEST_DENO)")
	}
	// The console's cron Test Run (#645) dry-runs as the tenant login.
	t.Setenv("FUNC_PASSWORD_SECRET", string(funcSecret))
	// Shared-cluster console SQL, schema DDL and tenant migrations run on
	// the project's own persistent `_ddl` login, as in production
	// (DDL_PERSISTENT_LOGIN + PLATFORM_DDL_LOGIN); a Team project's
	// migrations need only the shared bookkeeping pool.
	ddlSecret := []byte(randHexT(t, 32))
	ddlEnsurer, err := tenantlogin.NewDDLEnsurer(dev, "eurobase", ddlSecret)
	if err != nil || ddlEnsurer == nil {
		t.Fatalf("DDL ensurer: %v", err)
	}
	migrationExec := query.NewMigrationExecutor(dev, cfg.sharedGW, ddlSecret).WithPersistentLogin(ddlEnsurer.EnsureOne)
	ddlBase, err := pgx.ParseConfig(cfg.sharedGW)
	if err != nil {
		t.Fatal(err)
	}
	platformDDLLogin := tenantconn.NewDDLRunner(ddlBase, ddlSecret, ddlEnsurer.EnsureOne)
	if platformDDLLogin == nil {
		t.Fatal("DDL runner not configured")
	}
	router := NewRouter(gw, dev, migrationExec, auth.NewPlatformAuthMiddleware(platformSvc).WithPATService(auth.NewPATService(gw)), platformSvc, nil, nil, s3Client, nil, nil,
		// sdkLogin nil: SDK /sql + /rpc stay on the shared gateway pool in
		// the e2e (as in prod until SDK_FUNC_LOGIN flips). The per-project-
		// login seam is covered by engine_tenant_login_test.go; the real
		// `<schema>_func` execution path is the functions runner's (below)
		// and the step-3 prod pooler smoke test.
		subdomain, nil, nil, plans.NewLimitsService(gw), vaultSvc, runnerURL, fnSigner, string(runnerHMAC), nil, nil, nil, nil, SSOWiring{}, nil, nil, nil, platformDDLLogin, projectEvents)
	if cfg.deno != "" {
		gatewaySrv := httptest.NewServer(router)
		t.Cleanup(gatewaySrv.Close)
		startRunner(t, cfg, runnerPort, map[string]string{
			"DATABASE_URL_FUNCTION_RUNNER":         cfg.sharedRunner,
			"FUNC_PASSWORD_SECRET":                 string(funcSecret),
			"VAULT_ENCRYPTION_KEY":                 keyB64,
			"FUNCTIONS_RUNNER_HMAC_SECRET":         string(runnerHMAC),
			"FUNCTIONS_RUNNER_HMAC_REQUIRE_SIGNED": "true",
			"GATEWAY_INTERNAL_URL":                 gatewaySrv.URL,
			// Not inherited from the developer's shell: direct tenant
			// connections, default cap.
			"FUNC_DB_POOLER_URL":     "",
			"RUNNER_TENANT_CONN_CAP": "",
			"DATABASE_URL":           "",
		})
		runnerOn = true
	}

	return &teamEnv{
		router: router, platformJWT: jwt, projectID: projectID, slug: slug, schema: schema, dedDB: dedDB,
		secretKey: sec, publicKey: pub, s3: s3Client, bucket: "eurobase-" + slug, cipher: cipher, keyB64: keyB64, scenario: scenario, upgraded: upgraded, sharedFingerprint: sharedFP, shared: admin,
		ownerUser: ownerUser, ownerEmail: ownerEmail, gw: gw, dev: dev, rt: rt, ded: dedAdmin,
		funcSecret: funcSecret, runnerHMAC: runnerHMAC, runnerOn: runnerOn, platformAuth: platformSvc, platformJWTSecret: platformJWTSecret,
		readonlyPW: cfg.readonlyPW, dedOwnerDSN: dedOwnerDSN,
	}
}

// startRunner runs functions-runner/server.ts (the production entrypoint)
// on port and waits until it listens.
func startRunner(t *testing.T, cfg teamTestConfig, port int, env map[string]string) {
	t.Helper()
	dir, err := filepath.Abs("../../functions-runner")
	if err != nil {
		t.Fatal(err)
	}
	// Like production (deploy/docker/Dockerfile.fn), certificate checks
	// are off — here only for the local dedicated instance's self-signed
	// certificate. When production trusts Scaleway's CA instead (stage B),
	// dedicated instances must be covered too.
	cmd := exec.Command(cfg.deno, "run", "--allow-net", "--allow-env", "--allow-read="+dir,
		"--unstable-worker-options", "--unsafely-ignore-certificate-errors=localhost,127.0.0.1", "--no-lock",
		filepath.Join(dir, "server.ts"))
	cmd.Env = append(os.Environ(), "PORT="+strconv.Itoa(port))
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start runner: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		if t.Failed() {
			t.Logf("runner output:\n%s", out.String())
		}
	})
	deadline := time.Now().Add(60 * time.Second) // first run downloads remote imports
	for {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("runner didn't listen on %d within 60s:\n%s", port, out.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func mustExecT(t *testing.T, p *pgxpool.Pool, q string, args ...any) {
	t.Helper()
	if _, err := p.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%v\n%s", err, q)
	}
}

// teamProjectEvents creates River's schema on the shared cluster (the
// worker does in prod), lets eurobase_gateway use River's tables only,
// and returns the emitter cmd/gateway builds (#845).
func teamProjectEvents(t *testing.T, admin, gw *pgxpool.Pool) *events.Emitter {
	t.Helper()
	ctx := context.Background()
	m, err := rivermigrate.New(riverpgxv5.New(admin), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		t.Fatalf("river schema: %v", err)
	}
	if _, err := admin.Exec(ctx, `DO $$
DECLARE r record;
BEGIN
  FOR r IN SELECT c.relname, c.relkind FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
            WHERE n.nspname = 'public' AND c.relname LIKE 'river%' AND c.relkind IN ('r', 'S') LOOP
    IF r.relkind = 'S' THEN
      EXECUTE format('GRANT USAGE, SELECT ON SEQUENCE public.%I TO eurobase_gateway', r.relname);
    ELSE
      EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON public.%I TO eurobase_gateway', r.relname);
    END IF;
  END LOOP;
END $$`); err != nil {
		t.Fatalf("river grants: %v", err)
	}
	ins, err := river.NewClient(riverpgxv5.New(gw), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return events.NewEmitter(gw, events.RiverInserter(ins))
}
