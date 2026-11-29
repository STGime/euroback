package email

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// HTMLToText turns an HTML mail body into the plain-text alternative sent
// with it. Mail with only an HTML part scores worse with spam filters,
// and some readers (screen readers, text-only clients) prefer the text.
//
// Rules: head, style, script, title and hidden elements (a preheader) are
// dropped; <pre> keeps its line breaks; block elements start
// a new line; list items get "- "; a link keeps its text followed by its
// address in parentheses ("Verify Email (https://…)"), or just the
// address when the text is empty or the same. Whitespace inside text is
// collapsed and at most one blank line is kept. Returns "" when the HTML
// has no text (the caller then sends HTML only).
func HTMLToText(htmlBody string) string {
	root, err := html.Parse(strings.NewReader(htmlBody))
	if err != nil {
		return ""
	}
	var w textWriter
	w.walk(root)
	return w.String()
}

type textWriter struct {
	b   strings.Builder
	pre int // depth of <pre> elements: text kept verbatim
}

var skipped = map[atom.Atom]bool{
	atom.Head: true, atom.Style: true, atom.Script: true, atom.Title: true,
	atom.Noscript: true, atom.Template: true,
}

var blocks = map[atom.Atom]bool{
	atom.P: true, atom.Div: true, atom.Table: true, atom.Tr: true,
	atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true, atom.H6: true,
	atom.Ul: true, atom.Ol: true, atom.Li: true, atom.Blockquote: true, atom.Pre: true,
	atom.Section: true, atom.Article: true, atom.Header: true, atom.Footer: true,
	atom.Hr: true, atom.Center: true,
}

// paragraphs get a blank line around them; other blocks a line break.
var paragraphs = map[atom.Atom]bool{
	atom.P: true, atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true,
	atom.H5: true, atom.H6: true, atom.Table: true, atom.Ul: true, atom.Ol: true,
	atom.Blockquote: true, atom.Hr: true,
}

// hidden reports elements a mail client doesn't show: the hidden
// attribute, or the inline styles mail templates use to hide a preheader
// (display:none, visibility:hidden, mso-hide:all, opacity:0, or a zero
// height / width / font size with overflow:hidden).
func hidden(n *html.Node) bool {
	for _, a := range n.Attr {
		if a.Key == "hidden" {
			return true
		}
	}
	decl := map[string]string{}
	for _, d := range strings.Split(attr(n, "style"), ";") {
		k, v, ok := strings.Cut(d, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(strings.ToLower(v)), "!important"))
		decl[strings.TrimSpace(strings.ToLower(k))] = v
	}
	if decl["display"] == "none" || decl["visibility"] == "hidden" || decl["mso-hide"] == "all" || isZero(decl["opacity"]) {
		return true
	}
	if decl["overflow"] == "hidden" {
		for _, k := range []string{"max-height", "height", "max-width", "width", "font-size"} {
			if isZero(decl[k]) {
				return true
			}
		}
	}
	return false
}

// isZero reports a CSS length or number of zero ("0", "0px", "0.0em").
func isZero(v string) bool {
	v = strings.TrimRight(strings.TrimSpace(v), "abcdefghijklmnopqrstuvwxyz%")
	if v == "" {
		return false
	}
	return strings.Trim(v, "0.") == ""
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func (w *textWriter) walk(n *html.Node) {
	switch n.Type {
	case html.TextNode:
		w.text(n.Data)
		return
	case html.ElementNode:
		if skipped[n.DataAtom] || hidden(n) {
			return
		}
		switch n.DataAtom {
		case atom.Br:
			w.newline()
			return
		case atom.A:
			w.link(n)
			return
		case atom.Td, atom.Th:
			w.space()
		}
		if paragraphs[n.DataAtom] {
			w.blankLine()
		} else if blocks[n.DataAtom] {
			w.newline()
		}
		if n.DataAtom == atom.Li {
			w.raw("- ")
		}
		if n.DataAtom == atom.Pre {
			w.pre++
			defer func() { w.pre-- }()
		}
		if n.DataAtom == atom.Hr {
			w.raw("---")
			w.blankLine()
			return
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		w.walk(c)
	}
	if n.Type == html.ElementNode {
		if paragraphs[n.DataAtom] {
			w.blankLine()
		} else if blocks[n.DataAtom] {
			w.newline()
		}
	}
}

func (w *textWriter) link(n *html.Node) {
	var inner textWriter
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		inner.walk(c)
	}
	label := strings.Join(strings.Fields(inner.String()), " ")
	href := strings.TrimSpace(attr(n, "href"))
	target := ""
	switch lower := strings.ToLower(href); {
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		target = href
	case strings.HasPrefix(lower, "mailto:"):
		target = href[len("mailto:"):]
		if i := strings.IndexByte(target, '?'); i >= 0 {
			target = target[:i]
		}
	}
	switch {
	case target == "" || label == target:
		w.text(label)
	case label == "":
		w.text(target)
	default:
		w.text(label + " (" + target + ")")
	}
}

// text appends s with its whitespace collapsed to single spaces (inside
// <pre>: as it is).
func (w *textWriter) text(s string) {
	if w.pre > 0 {
		w.raw(strings.ReplaceAll(s, "\r\n", "\n"))
		return
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		if s != "" {
			w.space()
		}
		return
	}
	if startsWithSpace(s) {
		w.space()
	}
	w.raw(strings.Join(fields, " "))
	if endsWithSpace(s) {
		w.space()
	}
}

// Same notion of space as strings.Fields (includes U+00A0, so
// "<b>Hi</b>&nbsp;there" keeps its space).
func startsWithSpace(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return s != "" && unicode.IsSpace(r)
}

func endsWithSpace(s string) bool {
	r, _ := utf8.DecodeLastRuneInString(s)
	return s != "" && unicode.IsSpace(r)
}

func (w *textWriter) raw(s string) { w.b.WriteString(s) }

func (w *textWriter) last() byte {
	s := w.b.String()
	if s == "" {
		return '\n'
	}
	return s[len(s)-1]
}

func (w *textWriter) space() {
	if c := w.last(); c != ' ' && c != '\n' {
		w.b.WriteByte(' ')
	}
}

func (w *textWriter) newline() {
	w.trimTrailingSpaces()
	if w.last() != '\n' {
		w.b.WriteByte('\n')
	}
}

func (w *textWriter) blankLine() {
	w.newline()
	s := w.b.String()
	if s != "" && !strings.HasSuffix(s, "\n\n") {
		w.b.WriteByte('\n')
	}
}

func (w *textWriter) trimTrailingSpaces() {
	s := w.b.String()
	t := strings.TrimRight(s, " ")
	if len(t) != len(s) {
		w.b.Reset()
		w.b.WriteString(t)
	}
}

func (w *textWriter) String() string {
	lines := strings.Split(w.b.String(), "\n")
	out := make([]string, 0, len(lines))
	blank := false
	for _, l := range lines {
		// Only <pre> text starts a line with spaces (text() never
		// does); keep its indentation.
		l = strings.TrimRight(l, " \t\r")
		if strings.TrimSpace(l) == "" {
			if !blank && len(out) > 0 {
				out = append(out, "")
			}
			blank = true
			continue
		}
		blank = false
		out = append(out, l)
	}
	return strings.Trim(strings.Join(out, "\n"), "\n")
}
