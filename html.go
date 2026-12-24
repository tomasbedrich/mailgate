package main

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	maxLink  = 500   // longest link destination shown whole
	maxLinks = 15000 // characters of destinations shown whole in one message
)

var (
	paragraphs = []atom.Atom{atom.P, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.Ul, atom.Ol, atom.Blockquote, atom.Pre}
	blocks     = []atom.Atom{atom.Div, atom.Li, atom.Tr, atom.Table, atom.Section, atom.Article, atom.Header, atom.Footer, atom.Main,
		atom.Aside, atom.Nav, atom.Dl, atom.Dt, atom.Dd, atom.Hr, atom.Form, atom.Fieldset, atom.Figure, atom.Address, atom.Center}
	unseen = []atom.Atom{atom.Script, atom.Style, atom.Head, atom.Title, atom.Noscript, atom.Template, atom.Iframe, atom.Object, atom.Svg}
)

// htmlReader renders HTML as the text its reader sees.
type htmlReader struct {
	b          strings.Builder
	newlines   int  // pending line breaks
	space      bool // pending space
	bullet     bool // right after a list bullet, where a block starts no new line
	pre        int
	links      bool // write link destinations after the link text
	budget     int
	last       string   // the last destination written
	mismatched []string // links whose text names another host than they open
}

// htmlToText returns the text of HTML, with links also the destination of each: text <https://...>.
func htmlToText(s string, links bool) (text string, mismatched []string) {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		return "", nil
	}
	r := &htmlReader{links: links, budget: maxLinks}
	r.walk(doc, false)
	return strings.TrimSpace(r.b.String()), r.mismatched
}

func (r *htmlReader) breakLine(n int) {
	if n > 0 && !r.bullet {
		r.newlines = max(r.newlines, n)
		r.space = false
	}
}

func (r *htmlReader) write(s string) {
	if r.b.Len() > 0 && !r.bullet {
		if r.newlines > 0 {
			r.b.WriteString(strings.Repeat("\n", min(r.newlines, 2)))
		} else if r.space {
			r.b.WriteByte(' ')
		}
	}
	r.newlines, r.space, r.bullet = 0, false, false
	r.b.WriteString(s)
}

func (r *htmlReader) text(s string) {
	if r.pre > 0 {
		if strings.TrimSpace(s) != "" {
			r.write(s)
		}
		return
	}
	for s != "" {
		rest := strings.TrimLeftFunc(s, unicode.IsSpace)
		if len(rest) < len(s) {
			r.space = r.newlines == 0
		}
		if rest == "" {
			return
		}
		end := strings.IndexFunc(rest, unicode.IsSpace)
		if end < 0 {
			end = len(rest)
		}
		r.write(rest[:end])
		s = rest[end:]
	}
}

// walk renders n. tiny means the inherited font size is zero: newsletters set it on layout cells
// and set it back on the text inside, so only text that is still tiny is hidden.
func (r *htmlReader) walk(n *html.Node, tiny bool) {
	if n.Type == html.TextNode {
		if !tiny {
			r.text(n.Data)
		}
		return
	}
	if n.Type == html.ElementNode {
		if slices.Contains(unseen, n.DataAtom) {
			return
		}
		hidden, size := hiddenStyle(n)
		if hidden {
			return
		}
		tiny = size == "zero" || (tiny && size == "")
	}
	gap := 0
	if slices.Contains(paragraphs, n.DataAtom) {
		gap = 2
	} else if slices.Contains(blocks, n.DataAtom) {
		gap = 1
	}
	if n.DataAtom == atom.Ul || n.DataAtom == atom.Ol {
		for p := n.Parent; p != nil; p = p.Parent {
			if p.DataAtom == atom.Li {
				gap = 1
			}
		}
	}
	r.breakLine(gap)
	switch n.DataAtom {
	case atom.Br:
		r.newlines, r.space, r.bullet = r.newlines+1, false, false
	case atom.Td, atom.Th:
		r.space = r.newlines == 0
	case atom.Li:
		r.write("- ")
		r.bullet = true
	case atom.Pre:
		r.pre++
		defer func() { r.pre-- }()
	}
	start := r.b.Len()
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		r.walk(c, tiny)
	}
	if n.DataAtom == atom.A && r.links && !tiny {
		r.link(strings.TrimSpace(r.b.String()[start:]), attr(n, "href"))
	}
	if n.DataAtom == atom.Li {
		r.bullet = false
	}
	r.breakLine(gap)
}

func (r *htmlReader) link(text, href string) {
	u := parseLink(href)
	if u == nil {
		return
	}
	if host := otherHost(text, u); host != "" && len(r.mismatched) < 5 {
		r.mismatched = append(r.mismatched, fmt.Sprintf("a link reads %s but opens %s", host, hostName(u)))
	}
	dest := showLink(u)
	if dest == r.last || sameLink(text, dest) {
		return
	}
	r.last = dest
	if len(dest) > maxLink || len(dest) > r.budget {
		dest = cut(u.Scheme+"://"+u.Host, maxLink) + "/..."
		if u.Host == "" {
			return
		}
	} else {
		r.budget -= len(dest)
	}
	if text != "" {
		r.space = true
	}
	r.write("<" + dest + ">")
}

// hostName is the host for a warning, which is outside the fence, so nothing but a name may pass.
func hostName(u *url.URL) string {
	return cut(strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(".-", r) {
			return r
		}
		return '?'
	}, u.Hostname()), 100)
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// parseLink returns the destination of an href as a browser reads it, nil unless it is web or mail.
func parseLink(href string) *url.URL {
	href = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(href))
	u, err := url.Parse(href)
	if err != nil {
		return nil
	}
	switch u.Scheme {
	case "http", "https":
		if u.Hostname() == "" {
			return nil
		}
	case "mailto":
	default:
		return nil
	}
	return u
}

func showLink(u *url.URL) string {
	return strings.NewReplacer("<", "%3C", ">", "%3E", " ", "%20", `"`, "%22").Replace(u.String())
}

func sameLink(text, dest string) bool {
	norm := func(s string) string {
		s = strings.TrimSuffix(strings.ToLower(s), "/")
		for _, p := range []string{"mailto:", "https://", "http://"} {
			s = strings.TrimPrefix(s, p)
		}
		return s
	}
	return norm(text) == norm(dest)
}

var (
	reHost      = regexp.MustCompile(`^(?:https?://)?((?:[a-z0-9-]+\.)+[a-z]{2,})(?:[/:?#\s]|$)`)
	fileEndings = strings.Fields("pdf doc docx xls xlsx ppt pptx odt ods zip rar jpg jpeg png gif txt csv xml htm html ics eml")
)

// otherHost returns the host the link text names when the link opens a different one.
func otherHost(text string, u *url.URL) string {
	if u.Scheme == "mailto" {
		return ""
	}
	m := reHost.FindStringSubmatch(strings.ToLower(text))
	if m == nil || slices.Contains(fileEndings, m[1][strings.LastIndexByte(m[1], '.')+1:]) {
		return ""
	}
	said, real := strings.TrimPrefix(m[1], "www."), strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if said == real || strings.HasSuffix(real, "."+said) || strings.HasSuffix(said, "."+real) {
		return ""
	}
	return m[1]
}

type cssDecl struct{ prop, value string }

func declarations(style string) []cssDecl {
	var out []cssDecl
	for _, d := range strings.Split(style, ";") {
		if k, v, ok := strings.Cut(d, ":"); ok {
			out = append(out, cssDecl{strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)})
		}
	}
	return out
}

var (
	reZero     = regexp.MustCompile(`^[0.]*0[0.]*(px|pt|em|rem|%)?$`)
	reRelative = regexp.MustCompile(`(em|%)$`)
)

// hiddenStyle says whether an element is hidden by its attributes, and whether it sets the font
// size to "zero", to something "visible", or not at all.
func hiddenStyle(n *html.Node) (hidden bool, size string) {
	for _, a := range n.Attr {
		if a.Key == "hidden" {
			return true, ""
		}
	}
	none, noHeight, clipped := false, false, false
	for _, d := range declarations(attr(n, "style")) {
		v := strings.TrimSpace(strings.TrimSuffix(strings.ToLower(d.value), "!important"))
		switch d.prop {
		case "display":
			none = v == "none"
		case "visibility":
			hidden = hidden || v == "hidden"
		case "opacity":
			hidden = hidden || reZero.MatchString(v)
		case "max-height", "height":
			noHeight = noHeight || reZero.MatchString(v)
		case "overflow":
			clipped = v == "hidden"
		case "font-size":
			switch {
			case reZero.MatchString(v):
				size = "zero"
			case !reRelative.MatchString(v) || strings.HasSuffix(v, "rem"):
				size = "visible"
			}
		}
	}
	return hidden || none || (noHeight && clipped), size
}

var (
	draftTags = []atom.Atom{atom.P, atom.Div, atom.Span, atom.Br, atom.B, atom.Strong, atom.I, atom.Em, atom.U, atom.S, atom.Strike,
		atom.Del, atom.Sub, atom.Sup, atom.Small, atom.Font, atom.Ul, atom.Ol, atom.Li, atom.A, atom.H1, atom.H2, atom.H3, atom.H4,
		atom.H5, atom.H6, atom.Blockquote, atom.Pre, atom.Code, atom.Hr, atom.Table, atom.Thead, atom.Tbody, atom.Tfoot, atom.Tr, atom.Td, atom.Th}
	draftAttrs = []string{"align", "valign", "width", "height", "colspan", "rowspan", "cellpadding", "cellspacing", "border", "start", "type", "color", "face", "size"}
)

// cleanDraft checks the HTML an agent wrote for a draft and returns it with only known tags and
// attributes. Remote content is refused: Mail would load it when the user opens the draft, and a
// URL can carry data out without anything being sent.
func cleanDraft(s string) (string, error) {
	nodes, err := html.ParseFragment(strings.NewReader(s), &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, n := range nodes {
		if n.Type == html.CommentNode {
			continue
		}
		if err := cleanNode(n); err != nil {
			return "", err
		}
		if err := html.Render(&b, n); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

func cleanNode(n *html.Node) error {
	if n.Type == html.ElementNode {
		if n.Namespace != "" || !slices.Contains(draftTags, n.DataAtom) {
			return fmt.Errorf("<%s> is not allowed in a draft, use text, lists, tables and links", cut(n.Data, 40))
		}
		var keep []html.Attribute
		for _, a := range n.Attr {
			switch {
			case a.Key == "href" && n.DataAtom == atom.A:
				u := parseLink(a.Val)
				if u == nil {
					return fmt.Errorf("link %q is not allowed, use a full http, https or mailto address", cut(a.Val, 100))
				}
				if host := otherHost(strings.TrimSpace(nodeText(n)), u); host != "" {
					return fmt.Errorf("a link reads %s but opens %s, make them match", host, u.Hostname())
				}
				a.Val = showLink(u)
				keep = append(keep, a)
			case a.Key == "style":
				var ds []string
				for _, d := range declarations(a.Val) {
					// Without these characters a value cannot name a URL, also not in an escape.
					if !strings.ContainsAny(d.prop+d.value, `(\@/<>`) {
						ds = append(ds, d.prop+": "+d.value)
					}
				}
				if len(ds) > 0 {
					a.Val = strings.Join(ds, "; ")
					keep = append(keep, a)
				}
			case slices.Contains(draftAttrs, a.Key):
				keep = append(keep, a)
			}
		}
		n.Attr = keep
	}
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		if c.Type == html.CommentNode {
			n.RemoveChild(c)
		} else if err := cleanNode(c); err != nil {
			return err
		}
		c = next
	}
	return nil
}

func nodeText(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.WriteString(nodeText(c))
	}
	return b.String()
}
