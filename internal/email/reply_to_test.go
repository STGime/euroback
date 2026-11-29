package email

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// captureTEM records every TEM request body.
func captureTEM(t *testing.T) (*EmailClient, func() []temRequest) {
	t.Helper()
	var mu sync.Mutex
	var got []temRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body temRequest
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		got = append(got, body)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"emails":[{"id":"e1"}]}`))
	}))
	t.Cleanup(srv.Close)
	return newClientPointingAt(srv.URL), func() []temRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]temRequest(nil), got...)
	}
}

func replyTo(r temRequest) []string {
	var out []string
	for _, h := range r.AdditionalHeaders {
		if h.Key == "Reply-To" {
			out = append(out, h.Value)
		}
	}
	return out
}

func TestClientReplyTo(t *testing.T) {
	c, got := captureTEM(t)
	ctx := context.Background()
	rc := c.WithReplyTo("contact@example.com")

	_ = c.Send(ctx, "a@mail.de", "s", "<p>x</p>")                // no Reply-To
	_ = rc.Send(ctx, "a@mail.de", "s", "<p>x</p>")               // Reply-To
	_, _ = rc.SendWithHeaders(ctx, "a@mail.de", "s", "<p>x</p>", // own Reply-To kept
		[]Header{{Key: "reply-to", Value: "own@example.com"}})
	_, _ = rc.SendWithHeaders(ctx, "a@mail.de", "s", "<p>x</p>", // merged with others
		ListUnsubscribeHeaders("https://u.example/x"))
	_, _ = rc.SendBulk(ctx, []string{"b@mail.de"}, "s", "<p>x</p>") // bulk BCC too

	reqs := got()
	if len(reqs) != 5 {
		t.Fatalf("got %d requests", len(reqs))
	}
	want := [][]string{nil, {"contact@example.com"}, nil, {"contact@example.com"}, {"contact@example.com"}}
	for i, w := range want {
		if g := replyTo(reqs[i]); len(g) != len(w) || (len(w) == 1 && g[0] != w[0]) {
			t.Errorf("request %d: Reply-To %q, want %q", i, g, w)
		}
	}
	if n := len(reqs[2].AdditionalHeaders); n != 1 {
		t.Errorf("own Reply-To: %d headers, want 1", n)
	}
	if n := len(reqs[3].AdditionalHeaders); n != 3 {
		t.Errorf("merged headers: %d, want 3 (2 List-Unsubscribe + Reply-To)", n)
	}
	if c.replyTo != "" {
		t.Error("WithReplyTo changed the original client")
	}
}

// Platform mail carries the Reply-To; a project's mail to its own app
// users never does.
func TestServiceReplyTo_PlatformOnly(t *testing.T) {
	c, got := captureTEM(t)
	s := NewEmailService(c, nil, "https://console.example").
		WithBulkSender("hello@news.example.com", "News").
		WithReplyTo("contact@example.com")
	ctx := context.Background()

	if _, err := s.sendProjectScoped(ctx, "p1", "enduser@mail.de", "s", "<p>x</p>"); err != nil {
		t.Fatal(err)
	}
	projectReqs := len(got())

	_ = s.SendRaw(ctx, "owner@mail.de", "s", "<p>x</p>")
	_ = s.SendPlatformPasskeysClearedEmail(ctx, "owner@mail.de")
	_ = s.SendBulkMail(ctx, "owner@mail.de", "s", "<p>x</p>", "https://u.example/x")
	_, _ = s.SendBroadcast(ctx, []BroadcastMessage{{To: "owner@mail.de", HTMLBody: "<p>x</p>"}}, "s")
	_, _ = s.SendServiceNotice(ctx, []BroadcastMessage{{To: "owner@mail.de", HTMLBody: "<p>x</p>"}}, "s", nil)
	_, _ = s.SendBulkBCC(ctx, []string{"owner@mail.de"}, "s", "<p>x</p>")

	reqs := got()
	if projectReqs != 1 || len(reqs) != 7 {
		t.Fatalf("requests: project %d, total %d", projectReqs, len(reqs))
	}
	if g := replyTo(reqs[0]); len(g) != 0 {
		t.Errorf("project mail has Reply-To %q", g)
	}
	for i, r := range reqs[1:] {
		if g := replyTo(r); len(g) != 1 || g[0] != "contact@example.com" {
			t.Errorf("platform request %d (%s): Reply-To %q", i+1, r.From.Email, g)
		}
	}
	// The bulk sender keeps its own From.
	if reqs[3].From.Email != "hello@news.example.com" {
		t.Errorf("bulk From %q", reqs[3].From.Email)
	}
}

func TestReplyToFromEnv(t *testing.T) {
	for in, want := range map[string]string{
		"":                               "",
		"contact@example.com":            "contact@example.com",
		" contact@example.com ":          "contact@example.com",
		"Eurobase <contact@example.com>": "",
		"not an address":                 "",
		"a@example.com, b@example.com":   "",
	} {
		t.Setenv("EMAIL_REPLY_TO", in)
		if got := ReplyToFromEnv(); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

// The template test send (a developer previewing their project's mail)
// uses the plain client, like the project mail it previews.
func TestTemplateTestSend_NoReplyTo(t *testing.T) {
	c, got := captureTEM(t)
	s := NewEmailService(c, nil, "https://console.example").WithReplyTo("contact@example.com")
	if err := s.client.Send(context.Background(), "dev@mail.de", "[TEST] s", "<p>x</p>"); err != nil {
		t.Fatal(err)
	}
	if g := replyTo(got()[0]); len(g) != 0 {
		t.Errorf("template test send has Reply-To %q", g)
	}
}
