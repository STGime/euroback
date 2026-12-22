package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	"testing"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/eurobase/euroback/internal/auth"
	"github.com/eurobase/euroback/internal/enduser"
	"github.com/eurobase/euroback/internal/realtime"
)

// realtimeSessionChecks: open realtime connections made with a console
// session or an app user's token are re-checked while open (the hub's
// session sweep calls AuthorizedClient.Recheck). These run the real
// authorize function and its re-checks against the scenario's databases:
// a session that is still good keeps its connection, and each way a
// session ends closes it.
func realtimeSessionChecks(t *testing.T, env *teamEnv) {
	ctx := context.Background()
	// The app-user suspension check, on the project's own database (the
	// dedicated runtime pool for a project with one). A fresh service per
	// call, so its short cache doesn't hide a change made by the check.
	tenantPool := func(context.Context, string) (*pgxpool.Pool, error) { return env.rt, nil }
	banned := func(ctx context.Context, projectID, userID string) (bool, error) {
		return newRealtimeBanCheck(env.gw, enduser.NewAuthService(env.gw), tenantPool)(ctx, projectID, userID)
	}
	authorize := buildRealtimeAuthorize(env.gw, env.dev, auth.NewPlatformAuthMiddleware(env.platformAuth), banned)

	connect := func(token string) (realtime.AuthorizedClient, error) {
		ac, err := authorize(ctx, token, env.projectID)
		if err != nil {
			return ac, fmt.Errorf("connect: %w", err)
		}
		if ac.Recheck == nil {
			return ac, fmt.Errorf("connect: no re-check set for a token connection")
		}
		return ac, nil
	}
	expect := func(what string, ac realtime.AuthorizedClient, want bool) error {
		ok, err := ac.Recheck(ctx)
		if err != nil {
			return fmt.Errorf("%s: re-check failed: %w", what, err)
		}
		if ok != want {
			return fmt.Errorf("%s: re-check = %v, want %v", what, ok, want)
		}
		return nil
	}
	exec := func(sql string, args ...any) error {
		_, err := env.shared.Exec(ctx, sql, args...)
		return err
	}
	// A console user who is a direct member of the project with role.
	member := func(name, role string) (uid, token string, err error) {
		uid, email := uuid.NewString(), "rt-"+name+"-"+env.scenario+"@e2e.test"
		if err = exec(`INSERT INTO platform_users (id, email) VALUES ($1, $2)`, uid, email); err != nil {
			return
		}
		if err = exec(`INSERT INTO project_members (project_id, user_id, role) VALUES ($1, $2, $3)`, env.projectID, uid, role); err != nil {
			return
		}
		token, _, err = env.platformAuth.IssuePlatformJWT(ctx, uid, email, false)
		return
	}
	setRole := func(uid, role string) error {
		return exec(`UPDATE project_members SET role = $3 WHERE project_id = $1 AND user_id = $2`, env.projectID, uid, role)
	}
	// The project's admin API for app users (secret key).
	adminUsers := func(method, path string) *httpResult {
		req := httptest.NewRequest(method, "http://"+env.slug+".eurobase.test/v1/auth/admin/users"+path, nil)
		req.Header.Set("apikey", env.secretKey)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		return &httpResult{req: method + " " + path, code: rec.Code, body: rec.Body.String()}
	}
	// An app user's access token, through the SDK's own sign-in.
	appUserToken := func(name string) (string, error) {
		email := "rt-" + name + "-" + env.scenario + "@e2e.test"
		body := `{"email":"` + email + `","password":"Correct-horse-9"}`
		sdkCall := func(path string) *httpResult {
			req := httptest.NewRequest("POST", "http://"+env.slug+".eurobase.test"+path, strings.NewReader(body))
			req.Header.Set("apikey", env.publicKey)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			return &httpResult{req: "POST " + path, code: rec.Code, body: rec.Body.String()}
		}
		sdkCall("/v1/auth/signup")
		si := sdkCall("/v1/auth/signin")
		var tok struct {
			AccessToken string `json:"access_token"`
		}
		if si.code != 200 || json.Unmarshal([]byte(si.body), &tok) != nil || tok.AccessToken == "" {
			return "", si
		}
		return tok.AccessToken, nil
	}
	suspendProject := func() (restore func(), err error) {
		if err := exec(`UPDATE projects SET status = 'suspended' WHERE id = $1`, env.projectID); err != nil {
			return func() {}, err
		}
		return func() {
			if err := exec(`UPDATE projects SET status = 'active' WHERE id = $1`, env.projectID); err != nil {
				t.Errorf("restore project status: %v", err)
			}
		}, nil
	}

	check(t, env, "realtime_console_session_recheck", func() error {
		owner, err := connect(env.platformJWT)
		if err != nil {
			return err
		}
		if err := expect("owner, nothing changed", owner, true); err != nil {
			return err
		}

		// Role changes: a demotion below the tables the connection saw
		// ends it; a promotion, or a change that keeps them, doesn't.
		devUID, devTok, err := member("dev", "developer")
		if err != nil {
			return err
		}
		dev, err := connect(devTok)
		if err != nil {
			return err
		}
		for _, step := range []struct {
			role string
			want bool
		}{{"admin", true}, {"developer", true}, {"viewer", false}, {"developer", true}} {
			if err := setRole(devUID, step.role); err != nil {
				return err
			}
			if err := expect("developer connection, role now "+step.role, dev, step.want); err != nil {
				return err
			}
		}
		viewerUID, viewerTok, err := member("viewer", "viewer")
		if err != nil {
			return err
		}
		viewer, err := connect(viewerTok)
		if err != nil {
			return err
		}
		if err := setRole(viewerUID, "developer"); err != nil {
			return err
		}
		if err := expect("viewer connection promoted to developer", viewer, true); err != nil {
			return err
		}

		// Removed from the project.
		if err := exec(`DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, env.projectID, viewerUID); err != nil {
			return err
		}
		if err := expect("member removed", viewer, false); err != nil {
			return err
		}

		// Account suspended, then unsuspended.
		if err := exec(`UPDATE platform_users SET suspended_at = now() WHERE id = $1`, devUID); err != nil {
			return err
		}
		if err := expect("account suspended", dev, false); err != nil {
			return err
		}
		if err := exec(`UPDATE platform_users SET suspended_at = NULL WHERE id = $1`, devUID); err != nil {
			return err
		}
		if err := expect("account unsuspended", dev, true); err != nil {
			return err
		}

		// Project suspended, then active again.
		restore, err := suspendProject()
		defer restore()
		if err != nil {
			return err
		}
		if err := expect("project suspended", owner, false); err != nil {
			return err
		}
		restore()
		if err := expect("project active again", owner, true); err != nil {
			return err
		}

		// The session expires while the connection is open.
		now := time.Now()
		short, err := gojwt.NewWithClaims(gojwt.SigningMethodHS256, gojwt.MapClaims{
			"sub": env.ownerUser, "email": env.ownerEmail, "type": "platform", "iss": "eurobase",
			"iat": now.Unix(), "exp": now.Add(2 * time.Second).Unix(), "is_superadmin": false,
		}).SignedString([]byte(env.platformJWTSecret))
		if err != nil {
			return err
		}
		expiring, err := connect(short)
		if err != nil {
			return err
		}
		if err := expect("short session, not yet expired", expiring, true); err != nil {
			return err
		}
		time.Sleep(3 * time.Second)
		return expect("session expired", expiring, false)
	})

	check(t, env, "realtime_app_user_recheck", func() error {
		tok, err := appUserToken("app")
		if err != nil {
			return err
		}
		user, err := connect(tok)
		if err != nil {
			return err
		}
		if err := expect("app user, nothing changed", user, true); err != nil {
			return err
		}
		parsed, _, err := gojwt.NewParser().ParseUnverified(tok, gojwt.MapClaims{})
		if err != nil {
			return err
		}
		sub, _ := parsed.Claims.GetSubject()

		// The app user is suspended, then unsuspended, with the token
		// still valid.
		if r := adminUsers("POST", "/"+sub+"/suspend"); r.code != http.StatusOK {
			return fmt.Errorf("suspend: %w", r)
		}
		unsuspended := false
		unsuspend := func() error {
			if unsuspended {
				return nil
			}
			unsuspended = true
			if r := adminUsers("DELETE", "/"+sub+"/suspend"); r.code != http.StatusOK {
				return fmt.Errorf("unsuspend: %w", r)
			}
			return nil
		}
		defer func() {
			if err := unsuspend(); err != nil {
				t.Errorf("%v", err)
			}
		}()
		if err := expect("app user suspended", user, false); err != nil {
			return err
		}
		if _, err := authorize(ctx, tok, env.projectID); !errors.Is(err, realtime.ErrForbidden) {
			return fmt.Errorf("suspended app user connecting: err = %v, want ErrForbidden", err)
		}
		if err := unsuspend(); err != nil {
			return err
		}
		if err := expect("app user unsuspended", user, true); err != nil {
			return err
		}

		// The project's signing secret changes (tokens signed with the old
		// one stop being valid).
		var secret string
		if err := env.shared.QueryRow(ctx, `SELECT jwt_secret FROM projects WHERE id = $1`, env.projectID).Scan(&secret); err != nil {
			return err
		}
		if err := exec(`UPDATE projects SET jwt_secret = $2 WHERE id = $1`, env.projectID, randHexT(t, 32)); err != nil {
			return err
		}
		restored := false
		restoreSecret := func() {
			if restored {
				return
			}
			restored = true
			if err := exec(`UPDATE projects SET jwt_secret = $2 WHERE id = $1`, env.projectID, secret); err != nil {
				t.Errorf("restore jwt_secret: %v", err)
			}
		}
		defer restoreSecret()
		if err := expect("project secret changed", user, false); err != nil {
			return err
		}
		restoreSecret()
		if err := expect("project secret back", user, true); err != nil {
			return err
		}

		// Project suspended, then active again.
		restore, err := suspendProject()
		defer restore()
		if err != nil {
			return err
		}
		if err := expect("project suspended", user, false); err != nil {
			return err
		}
		restore()
		if err := expect("project active again", user, true); err != nil {
			return err
		}

		// The token expires while the connection is open.
		now := time.Now()
		short, err := gojwt.NewWithClaims(gojwt.SigningMethodHS256, gojwt.MapClaims{
			"sub": sub, "type": "enduser", "project_id": env.projectID,
			"iat": now.Unix(), "exp": now.Add(2 * time.Second).Unix(),
		}).SignedString([]byte(secret))
		if err != nil {
			return err
		}
		expiring, err := connect(short)
		if err != nil {
			return err
		}
		if err := expect("short token, not yet expired", expiring, true); err != nil {
			return err
		}
		time.Sleep(3 * time.Second)
		return expect("token expired", expiring, false)
	})

	// The same through the hub: a sweep keeps good sessions and closes
	// the one that ended; API-key connections aren't touched.
	check(t, env, "realtime_session_sweep", func() error {
		hub := realtime.NewHub()
		go hub.Run()
		srv := httptest.NewServer(realtime.HandleWebSocket(hub, authorize, func(*http.Request) bool { return true }, false))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "?project_id=" + url.QueryEscape(env.projectID) + "&token="

		dial := func(name, token string) (*websocket.Conn, error) {
			c, resp, err := websocket.DefaultDialer.Dial(wsURL+url.QueryEscape(token), nil)
			if err != nil {
				code := 0
				if resp != nil {
					code = resp.StatusCode
				}
				return nil, fmt.Errorf("%s: dial: %v (HTTP %d)", name, err, code)
			}
			_, _, _ = c.ReadMessage() // welcome
			return c, nil
		}
		uid, memberTok, err := member("sweep", "developer")
		if err != nil {
			return err
		}
		appTok, err := appUserToken("sweep")
		if err != nil {
			return err
		}
		conns := map[string]*websocket.Conn{}
		for name, tok := range map[string]string{"owner": env.platformJWT, "member": memberTok, "app user": appTok, "api key": env.secretKey} {
			c, err := dial(name, tok)
			if err != nil {
				return err
			}
			defer c.Close()
			conns[name] = c
		}
		if n := hub.SweepSessions(ctx); n != 0 {
			return fmt.Errorf("sweep closed %d connections while every session was good", n)
		}
		if err := exec(`DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, env.projectID, uid); err != nil {
			return err
		}
		if n := hub.SweepSessions(ctx); n != 1 {
			return fmt.Errorf("sweep closed %d connections after the member was removed, want 1", n)
		}
		_ = conns["member"].SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, _, err := conns["member"].ReadMessage(); err == nil {
			return fmt.Errorf("the removed member's connection is still open")
		}
		for _, name := range []string{"owner", "app user", "api key"} {
			c := conns[name]
			if err := c.WriteJSON(map[string]string{"action": "subscribe", "channel": "db:todos"}); err != nil {
				return fmt.Errorf("%s: write: %v", name, err)
			}
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, _, err := c.ReadMessage(); err != nil {
				return fmt.Errorf("%s connection was closed: %v", name, err)
			}
		}
		return nil
	})
}
