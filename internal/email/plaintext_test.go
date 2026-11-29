package email

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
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
		{"pre keeps lines and indentation", "<p>Code:</p><pre>await x()\n// comment\n  const k = 1</pre><p>after</p>",
			"Code:\n\nawait x()\n// comment\n  const k = 1\n\nafter"},
		{"nbsp between elements", `<b>Hi</b>&nbsp;there and <i>a</i>&nbsp;<i>b</i>`, "Hi there and a b"},
		{"preheader mso/max-height", `<div style="mso-hide:all;max-height:0;overflow:hidden">PRE</div><p>Body</p>`, "Body"},
		{"preheader font-size 0", `<span style="font-size:0px; overflow : hidden">PRE</span>Body`, "Body"},
		{"visibility hidden", `<span style="visibility:hidden">PRE</span>Body`, "Body"},
		{"opacity 0", `<span style="opacity:0 !important">PRE</span>Body`, "Body"},
		{"hidden attribute", `<span hidden>PRE</span>Body`, "Body"},
		{"overflow hidden alone is visible", `<div style="overflow:hidden;max-height:200px">Shown</div>`, "Shown"},
		{"uppercase padded scheme", `<a href="  HTTPS://a.example/x ">Go</a>`, "Go (HTTPS://a.example/x)"},
		{"relative and custom scheme keep label", `<a href="/x">One</a> <a href="myapp://y">Two</a>`, "One Two"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := HTMLToText(c.in); got != c.want {
				t.Errorf("got %q\nwant %q", got, c.want)
			}
		})
	}
}

// Every built-in mail (auth templates in every language, platform
// notices, the onboarding series) converts to text that keeps its action
// link as "Label (url)" and has no leftover tags.
func TestHTMLToText_BuiltInMails(t *testing.T) {
	const action = "https://console.example/act?token=t0k3n&lang=x"
	data := TemplateData{
		UserEmail: "user@example.com", ProjectName: "Demo", ActionURL: action,
		ExpiresIn: "24 hours", OrgName: "Org", InviterEmail: "admin@example.com",
	}
	bodies := map[string]string{}
	for lang, tpls := range localeTemplates {
		for name, tpl := range tpls {
			_, body, err := RenderTemplate(name, tpl.Subject, tpl.BodyHTML, data)
			if err != nil {
				t.Fatalf("%s/%s: %v", lang, name, err)
			}
			bodies[lang+"/"+name] = body
		}
	}
	for name := range platformTemplates {
		_, body, err := RenderPlatformTemplate(name, data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		bodies["platform/"+name] = body
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			text := HTMLToText(body)
			if strings.Contains(body, "token=t0k3n") && !strings.Contains(text, " ("+action+")") {
				t.Errorf("action link missing from text:\n%s", text)
			}
			if tag.MatchString(text) {
				t.Errorf("markup left in text:\n%s", text)
			}
		})
	}
	// The auth templates must all carry the link (guards the condition
	// above against an escaping change).
	for lang, tpls := range localeTemplates {
		for _, name := range []string{"verification", "password_reset", "magic_link"} {
			if _, ok := tpls[name]; !ok {
				continue
			}
			if !strings.Contains(HTMLToText(bodies[lang+"/"+name]), " ("+action+")") {
				t.Errorf("%s/%s: no action link", lang, name)
			}
		}
	}

	od := OnboardingData{UserEmail: "u@example.com", DisplayName: "Ann", ProjectName: "Demo", ProjectSlug: "demo",
		UnsubscribeURL: "https://console.example/unsub?t=1&u=2", DocsURL: "https://console.example/docs", ConsoleURL: "https://console.example"}
	for step := 0; step < len(onboardingTemplates); step++ {
		_, body, err := RenderOnboardingStep(step, od)
		if err != nil {
			t.Fatalf("onboarding %d: %v", step, err)
		}
		text := HTMLToText(body)
		if text == "" || tag.MatchString(text) {
			t.Errorf("onboarding %d: bad text:\n%s", step, text)
		}
		if strings.Contains(body, "unsub?t=1") && !strings.Contains(text, od.UnsubscribeURL) {
			t.Errorf("onboarding %d: unsubscribe link missing:\n%s", step, text)
		}
	}
}

// tag matches an HTML tag (not "=>" or "a < b" in code samples).
var tag = regexp.MustCompile(`</?[a-zA-Z][a-zA-Z0-9]*[\s/>]`)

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
