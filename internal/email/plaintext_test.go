package email

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTMLToText(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"empty", ``, ``},
		{"only markup", `<table><tr><td style="padding:8px"></td></tr></table>`, ``},
		{"paragraphs", `<p>Hi,</p><p>Second   line
			wraps.</p>`, "Hi,\n\nSecond line wraps."},
		{"button link", `<p>Click</p><a href="https://console.example/verify?token=abc&amp;x=1" style="x">Verify Email</a>`,
			"Click\n\nVerify Email (https://console.example/verify?token=abc&x=1)"},
		{"link text is the url", `<a href="https://a.example/">https://a.example/</a>`, "https://a.example/"},
		{"link without text", `<a href="https://a.example/"><img src="x.png"></a>`, "https://a.example/"},
		{"mailto", `Write to <a href="mailto:support@example.com?subject=Hi">our team</a>.`,
			"Write to our team (support@example.com)."},
		{"other scheme keeps text only", `<a href="javascript:alert(1)">click</a>`, "click"},
		{"inline spacing", `Hello <strong>world</strong>, again`, "Hello world, again"},
		{"br", `one<br>two<br/>three`, "one\ntwo\nthree"},
		{"list", `<ul><li>a</li><li>b</li></ul>`, "- a\n- b"},
		{"entities", `Eurobase &mdash; EU&nbsp;backend &amp; more`, "Eurobase — EU backend & more"},
		{"head and style dropped", `<html><head><title>T</title><style>p{color:red}</style></head><body><p>Body</p></body></html>`, "Body"},
		{"hidden preheader dropped", `<div style="display: none">preview</div><p>Body</p>`, "Body"},
		{"table cells", `<table><tr><td>A</td><td>B</td></tr><tr><td>C</td></tr></table>`, "A B\nC"},
		{"at most one blank line", `<p>a</p><p></p><p></p><div></div><p>b</p>`, "a\n\nb"},
		{"hr", `<p>a</p><hr><p>b</p>`, "a\n\n---\n\nb"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := HTMLToText(c.in); got != c.want {
				t.Errorf("got %q\nwant %q", got, c.want)
			}
		})
	}
}

// Every platform template converts to text that keeps its action link
// and has no leftover markup.
func TestHTMLToText_PlatformTemplates(t *testing.T) {
	data := TemplateData{
		UserEmail: "user@example.com", ProjectName: "Demo", ActionURL: "https://console.example/act?token=t0k3n",
		ExpiresIn: "24 hours", OrgName: "Org", InviterEmail: "admin@example.com",
	}
	for name := range DefaultTemplates() {
		t.Run(name, func(t *testing.T) {
			_, body, err := RenderTemplate(name, "", "", data)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			text := HTMLToText(body)
			if text == "" {
				t.Fatal("empty text")
			}
			if strings.Contains(body, data.ActionURL) && !strings.Contains(text, data.ActionURL) {
				t.Errorf("action link missing from text:\n%s", text)
			}
			if strings.ContainsAny(text, "<>") {
				t.Errorf("markup left in text:\n%s", text)
			}
		})
	}
}

// Both TEM payloads carry the text part next to the HTML.
func TestSend_IncludesTextPart(t *testing.T) {
	var got []temRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body temRequest
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		got = append(got, body)
		_, _ = w.Write([]byte(`{"emails":[{"id":"e1"}]}`))
	}))
	defer srv.Close()
	c := newClientPointingAt(srv.URL)

	html := `<p>Hi,</p><a href="https://x.example/v">Verify</a>`
	if err := c.Send(context.Background(), "to@example.com", "s", html); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SendBulk(context.Background(), []string{"a@example.com"}, "s", html); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d requests", len(got))
	}
	for i, r := range got {
		if r.Text != "Hi,\n\nVerify (https://x.example/v)" || r.HTML != html {
			t.Errorf("request %d: text %q html %q", i, r.Text, r.HTML)
		}
	}
}
