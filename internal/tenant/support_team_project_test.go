package tenant

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eurobase/euroback/internal/auth"
)

// A member of a Team project may file a ticket about that project without
// Team beta access (e.g. a request for signed documents); without a Team
// project, the beta access is still required.
func TestSupportRequest_TeamProjectMember_DB(t *testing.T) {
	pool := setupTestDB(t)
	ctx := context.Background()
	u := time.Now().UnixNano()
	email := fmt.Sprintf("support-team-%d@test.eurobase.local", u)
	uid := insertTestPlatformUser(t, pool, email)
	mk := func(name, plan string) string {
		slug := fmt.Sprintf("test-sup-%s-%d", name, u)
		var id string
		if err := pool.QueryRow(ctx,
			`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
			 VALUES ($1, $2, $3, $4, $5, 'fr-par', $6, 'active') RETURNING id`,
			uid, name, slug, "tenant_"+strings.ReplaceAll(slug, "-", "_"), "eurobase-"+slug, plan).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM public.support_requests WHERE project_id = $1`, id)
			_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE id = $1`, id)
		})
		return id
	}
	team := mk("team", "team")
	free := mk("free", "free")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM public.support_requests WHERE platform_user_id = $1`, uid)
	})

	h := (&SupportHandler{Pool: pool}).HandleSubmitSupportRequest()
	postAs := func(userID, userEmail, projectID string) int {
		body := `{"subject":"Signed documents request","message":"Please send a signed DPA.","category":"other"`
		if projectID != "" {
			body += `,"project_id":"` + projectID + `"`
		}
		req := httptest.NewRequest(http.MethodPost, "/platform/support/request", strings.NewReader(body+"}"))
		req = req.WithContext(auth.ContextWithClaims(req.Context(), &auth.Claims{Subject: userID, Email: userEmail}))
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec.Code
	}
	post := func(projectID string) int { return postAs(uid, email, projectID) }
	if c := post(team); c != http.StatusCreated {
		t.Errorf("Team project owner without beta access: %d, want 201", c)
	}
	if c := post(free); c != http.StatusForbidden {
		t.Errorf("Free project: %d, want 403", c)
	}
	if c := post(""); c != http.StatusForbidden {
		t.Errorf("no project: %d, want 403", c)
	}
	for _, bad := range []string{"not-a-uuid", "urn:uuid:" + team, "{" + team + "}"} {
		if c := post(bad); c != http.StatusForbidden {
			t.Errorf("project id %q: %d, want 403", bad, c)
		}
	}

	// Another account: refused for someone else's Team project; admitted
	// as a project member; refused again once removed.
	otherEmail := fmt.Sprintf("support-other-%d@test.eurobase.local", u)
	other := insertTestPlatformUser(t, pool, otherEmail)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM public.support_requests WHERE platform_user_id = $1`, other)
		_, _ = pool.Exec(context.Background(), `DELETE FROM public.project_members WHERE user_id = $1`, other)
	})
	if c := postAs(other, otherEmail, team); c != http.StatusForbidden {
		t.Errorf("someone else's Team project: %d, want 403", c)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO public.project_members (project_id, user_id, role) VALUES ($1, $2, 'developer')`, team, other); err != nil {
		t.Fatal(err)
	}
	if c := postAs(other, otherEmail, team); c != http.StatusCreated {
		t.Errorf("project member of the Team project: %d, want 201", c)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM public.project_members WHERE project_id = $1 AND user_id = $2`, team, other); err != nil {
		t.Fatal(err)
	}
	if c := postAs(other, otherEmail, team); c != http.StatusForbidden {
		t.Errorf("removed member: %d, want 403", c)
	}

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.support_requests WHERE project_id = $1`, team).Scan(&n); err != nil || n != 2 {
		t.Errorf("tickets for the Team project = %d (%v), want 2 (owner, member)", n, err)
	}
}
