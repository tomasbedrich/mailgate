package main

import (
	"cmp"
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
	maxNotes = 5     // findings about links reported for a message
	maxLinks = 15000 // characters of destinations shown whole in one message
)

var (
	paragraphs = []atom.Atom{atom.P, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.Ul, atom.Ol, atom.Blockquote, atom.Pre}
	blocks     = []atom.Atom{atom.Div, atom.Li, atom.Tr, atom.Table, atom.Section, atom.Article, atom.Header, atom.Footer, atom.Main,
		atom.Aside, atom.Nav, atom.Dl, atom.Dt, atom.Dd, atom.Hr, atom.Form, atom.Fieldset, atom.Figure, atom.Address, atom.Center}
	unseen = []atom.Atom{atom.Script, atom.Style, atom.Head, atom.Title, atom.Noscript, atom.Template, atom.Iframe, atom.Object, atom.Svg,
		atom.Video, atom.Audio, atom.Canvas, atom.Dialog, atom.Datalist, atom.Noframes}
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
	last       string          // the last destination written
	mismatched []string        // links whose text names another host than they open
	sheet      map[string]look // class and id selectors of style sheets
}

// htmlToText returns the text of HTML, with links also the destination of each: text <https://...>.
func htmlToText(s string, links bool) (text string, mismatched []string) {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil { // nested too deep
		s = reBreaks.ReplaceAllString(reScript.ReplaceAllString(s, " "), "\n")
		return strings.TrimSpace(html.UnescapeString(reTag.ReplaceAllString(s, " "))), nil
	}
	r := &htmlReader{links: links, budget: maxLinks, sheet: map[string]look{}}
	r.styleSheets(doc)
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
		if s != "" {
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
		st := r.styleOf(n)
		if st.hidden {
			return
		}
		tiny = st.size == "zero" || (tiny && st.size == "" && n.DataAtom != atom.Table)
		if st.pre || n.DataAtom == atom.Pre {
			r.pre++
			defer func() { r.pre-- }()
		}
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
	if len(text) > maxLink {
		text = strings.ToValidUTF8(text[:maxLink], "")
	}
	u := parseLink(href)
	if u == nil {
		// A browser may still open it, so show it instead of only its text.
		if h := strings.ToLower(strings.TrimSpace(href)); strings.HasPrefix(h, "http") {
			r.space = true
			r.write("<" + strings.NewReplacer("<", "", ">", "").Replace(cut(oneLine(href), 200)) + ">")
			r.mismatch("a link has a malformed address")
		}
		return
	}
	if host := otherHost(text, u); host != "" {
		r.mismatch(fmt.Sprintf("a link reads %s but opens %s", cut(host, 60), hostName(u)))
	}
	dest := showLink(u)
	if dest == r.last || sameLink(text, dest) {
		return
	}
	r.last = dest
	if len(dest) > maxLink || len(dest) > r.budget {
		if u.Host == "" {
			return
		}
		dest = cut(u.Scheme+"://"+u.Host, maxLink) + "/..."
	} else {
		r.budget -= len(dest)
	}
	if text != "" {
		r.space = true
	}
	r.write("<" + dest + ">")
}

func (r *htmlReader) mismatch(s string) {
	if len(r.mismatched) < maxNotes && !slices.Contains(r.mismatched, s) {
		r.mismatched = append(r.mismatched, s)
	}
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
	if m := reWeb.FindStringSubmatch(href); m != nil {
		// Browsers take any slashes after http: and read a backslash as a slash.
		rest, query, found := strings.Cut(href[len(m[0]):], "?")
		href = m[1] + "://" + strings.ReplaceAll(rest, `\`, "/")
		if found {
			href += "?" + query
		}
	}
	u, err := url.Parse(href)
	if err != nil {
		return nil
	}
	switch u.Scheme {
	case "http", "https":
		if u.Hostname() == "" {
			return nil
		}
	case "mailto", "tel":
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
		for _, p := range []string{"mailto:", "tel:", "https://", "http://"} {
			s = strings.TrimPrefix(s, p)
		}
		return s
	}
	return norm(text) == norm(dest)
}

var (
	reWeb       = regexp.MustCompile(`(?i)^(https?):[/\\]*`)
	reHost      = regexp.MustCompile(`^(https?://|www\.)?((?:[a-z0-9-]+\.)+[a-z]{2,})(?:[/:?#\s]|$)`)
	fileEndings = strings.Fields("pdf doc docx xls xlsx ppt pptx odt ods zip rar jpg jpeg png gif txt csv xml htm html ics eml " +
		"go js ts jsx tsx md sh py rs rb java cpp cs php json yaml yml toml css sql log mjs cjs vue rst lock")
)

// otherHost returns the host the link text names when the link opens a different one.
func otherHost(text string, u *url.URL) string {
	if u.Host == "" {
		return ""
	}
	if strings.HasSuffix(u.Hostname(), ".safelinks.protection.outlook.com") {
		if in := parseLink(u.Query().Get("url")); in != nil {
			u = in
		}
	}
	m := reHost.FindStringSubmatch(strings.ToLower(oneLine(text)))
	if m == nil || (m[1] == "" && slices.Contains(fileEndings, m[2][strings.LastIndexByte(m[2], '.')+1:])) {
		return ""
	}
	said, real := strings.TrimPrefix(m[2], "www."), strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if said == real || strings.HasSuffix(real, "."+said) || strings.HasSuffix(said, "."+real) {
		return ""
	}
	return m[2]
}

type cssDecl struct{ prop, value string }

func declarations(style string) []cssDecl {
	var out []cssDecl
	for _, d := range strings.Split(reComment.ReplaceAllString(style, ""), ";") {
		if k, v, ok := strings.Cut(d, ":"); ok {
			out = append(out, cssDecl{strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)})
		}
	}
	return out
}

var (
	reBreaks    = regexp.MustCompile(`(?i)<br\s*/?>|</(p|div|li|tr|h[1-6])>`)
	reComment   = regexp.MustCompile(`(?s)/\*.*?\*/`)
	reImportant = regexp.MustCompile(`\s*!\s*important$`)
	reZero      = regexp.MustCompile(`^(0*\.?0+(px|pt|em|rem|%)?|0?\.\d+p[xt]|1px)$`)
	reFaint     = regexp.MustCompile(`^0*\.0\d*$`)
	reFarLeft   = regexp.MustCompile(`^-\d{4,}`)
	reFontSize  = regexp.MustCompile(`(?:^|\s)(0|[0-9.]+(?:px|pt|em|rem|%))(?:[/\s]|$)`)
	reRelative  = regexp.MustCompile(`([^r]em|%)$`)
	reSelector  = regexp.MustCompile(`^[a-z0-9]*[.#][a-z0-9_-]+$`)
)

// look is what a style says about an element: whether it is hidden or explicitly shown, whether it
// sets the font size to "zero", to something "visible", or not at all, and if line breaks count.
type look struct {
	hidden, shown, pre bool
	size               string
}

func lookOf(style string) (l look) {
	none, noHeight, clipped := false, false, false
	fontSize := func(v string) {
		if reZero.MatchString(v) {
			l.size = "zero"
		} else if !reRelative.MatchString(v) {
			l.size = "visible"
		}
	}
	for _, d := range declarations(style) {
		v := reImportant.ReplaceAllString(strings.ToLower(d.value), "")
		switch d.prop {
		case "display":
			none, l.shown = v == "none", v != "none"
		case "visibility":
			l.hidden = l.hidden || v == "hidden" || v == "collapse"
		case "opacity":
			l.hidden = l.hidden || reZero.MatchString(v) || reFaint.MatchString(v)
		case "left", "text-indent":
			l.hidden = l.hidden || reFarLeft.MatchString(v)
		case "max-height", "height":
			noHeight = noHeight || reZero.MatchString(v)
		case "overflow", "overflow-x", "overflow-y":
			clipped = clipped || v == "hidden"
		case "white-space":
			l.pre = strings.HasPrefix(v, "pre") && v != "pre-line"
		case "font-size":
			fontSize(v)
		case "font":
			if m := reFontSize.FindStringSubmatch(v); m != nil {
				fontSize(m[1])
			}
		}
	}
	l.hidden = l.hidden || none || (noHeight && clipped)
	return l
}

// styleOf returns the look from the element's attributes and the style sheets.
func (r *htmlReader) styleOf(n *html.Node) look {
	l := lookOf(attr(n, "style"))
	if n.DataAtom == atom.Font && attr(n, "size") != "" {
		l.size = "visible"
	}
	for _, a := range n.Attr {
		if a.Key == "hidden" {
			l.hidden = true
		}
	}
	if len(r.sheet) > 0 {
		var names []string
		for _, c := range strings.Fields(attr(n, "class")) {
			names = append(names, "."+strings.ToLower(c))
		}
		if id := attr(n, "id"); id != "" {
			names = append(names, "#"+strings.ToLower(id))
		}
		for _, name := range names {
			s, ok := r.sheet[n.Data+name]
			if !ok {
				s = r.sheet[name]
			}
			l.hidden = l.hidden || (s.hidden && !l.shown)
			l.size = cmp.Or(l.size, s.size)
		}
	}
	return l
}

// styleSheets notes what plain class and id selectors say. Rules inside @media are
// left out, they are mostly for phones.
func (r *htmlReader) styleSheets(n *html.Node) {
	if n.DataAtom == atom.Style {
		css := strings.ToLower(reComment.ReplaceAllString(strings.NewReplacer("<!--", "", "-->", "").Replace(nodeText(n)), ""))
		depth, start, selector := 0, 0, ""
		for i := 0; i < len(css); i++ {
			switch css[i] {
			case '{':
				if depth++; depth == 1 {
					selector, start = css[start:i], i+1
					selector = selector[strings.LastIndexByte(selector, ';')+1:] // after @charset or @import
				}
			case '}':
				if depth--; depth > 0 {
					continue
				}
				if depth == 0 && !strings.Contains(selector, "@") {
					l := lookOf(css[start:i])
					for _, sel := range strings.Split(selector, ",") {
						if sel = strings.TrimSpace(sel); reSelector.MatchString(sel) && (l.hidden || l.shown || l.size != "") {
							s := r.sheet[sel]
							s.hidden = l.hidden || (s.hidden && !l.shown)
							s.size = cmp.Or(l.size, s.size)
							r.sheet[sel] = s
						}
					}
				}
				depth, start = 0, i+1
			}
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		r.styleSheets(c)
	}
}

var (
	draftTags = []atom.Atom{atom.P, atom.Div, atom.Span, atom.Br, atom.B, atom.Strong, atom.I, atom.Em, atom.U, atom.S, atom.Strike,
		atom.Del, atom.Sub, atom.Sup, atom.Small, atom.Font, atom.Ul, atom.Ol, atom.Li, atom.A, atom.H1, atom.H2, atom.H3, atom.H4,
		atom.H5, atom.H6, atom.Blockquote, atom.Pre, atom.Code, atom.Hr, atom.Mark, atom.Table, atom.Caption, atom.Colgroup, atom.Col, atom.Thead, atom.Tbody, atom.Tfoot, atom.Tr, atom.Td, atom.Th,
		atom.Kbd, atom.Samp, atom.Var, atom.Cite, atom.Q, atom.Ins, atom.Abbr, atom.Dl, atom.Dt, atom.Dd, atom.Section, atom.Article}
	dropped    = []atom.Atom{atom.Style, atom.Title, atom.Meta} // the head of a whole document
	draftAttrs = []string{"align", "valign", "width", "height", "colspan", "rowspan", "cellpadding", "cellspacing", "border", "start", "type", "face"}
	// Properties that cannot hide text: the user must see everything a draft sends.
	draftStyles = regexp.MustCompile(`^(font-(weight|style|family)|text-(align|decoration)|vertical-align|list-style-type|white-space|(margin|padding|border)(-[a-z]+)*)$`)
	quoteAttrs  = []string{"color", "bgcolor", "size", "dir"}
	reSpacing   = regexp.MustCompile(`^(margin|padding|border)`)
	reFar       = regexp.MustCompile(`(^|\s)-|\d{3}|\d{2}(\.\d+)?(r?em|v[wh])|\de\d`)
	reRGB       = regexp.MustCompile(`(?i)\brgba?\([\d\s.,%/]+\)`)
	quoteStyles = regexp.MustCompile(`^(color|background|background-color|font-size|line-height|width)$`)
)

// cleanDraft checks the HTML an agent wrote for a draft and returns it with only known tags and
// attributes. Remote content is refused: Mail would load it when the user opens the draft, and a
// URL can carry data out without anything being sent.
func cleanDraft(s string) (string, error) {
	if !reTag.MatchString(s) { // plain text
		s = strings.ReplaceAll(strings.TrimSpace(s), "\n", "<br>")
	}
	return cleanHTML(s, true)
}

// cleanQuote returns the original's HTML for the quote in a reply without scripts, images, hidden
// parts and remote styles. Parsing also closes its tags, so it cannot break out of the quote.
func cleanQuote(s string) (string, error) { return cleanHTML(s, false) }

func cleanHTML(s string, strict bool) (string, error) {
	nodes, err := html.ParseFragment(strings.NewReader(s), &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body})
	if err != nil {
		return "", err
	}
	root := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	for _, n := range nodes {
		root.AppendChild(n)
	}
	if err := cleanChildren(root, strict); err != nil {
		return "", err
	}
	var b strings.Builder
	for c := root.FirstChild; c != nil; c = c.NextSibling {
		if err := html.Render(&b, c); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

func cleanChildren(n *html.Node, strict bool) error {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		switch {
		case c.Type == html.TextNode:
			c.Data = strings.Map(func(r rune) rune {
				// Emoji are joined and coloured by the exceptions.
				if unicode.Is(invisible, r) && r != 0x200d && (r < 0xfe00 || r > 0xfe0f) {
					return -1
				}
				return r
			}, c.Data)
		case c.Type != html.ElementNode:
			n.RemoveChild(c)
		case c.Namespace != "" || !slices.Contains(draftTags, c.DataAtom):
			if strict && !slices.Contains(dropped, c.DataAtom) {
				return fmt.Errorf("<%s> is not allowed in a draft, use text, lists, tables and links", cut(c.Data, 40))
			}
			if c.Namespace == "" && c.DataAtom != atom.Img && !slices.Contains(unseen, c.DataAtom) {
				// Keep what is inside an unknown element.
				first := c.FirstChild
				for g := c.FirstChild; g != nil; g = c.FirstChild {
					c.RemoveChild(g)
					n.InsertBefore(g, next)
				}
				if first != nil {
					next = first
				}
			}
			n.RemoveChild(c)
		case !strict && (lookOf(attr(c, "style")).hidden || slices.ContainsFunc(c.Attr, func(a html.Attribute) bool { return a.Key == "hidden" })):
			n.RemoveChild(c)
		default:
			if err := cleanAttrs(c, strict); err != nil {
				return err
			}
			if err := cleanChildren(c, strict); err != nil {
				return err
			}
		}
		c = next
	}
	return nil
}

func cleanAttrs(n *html.Node, strict bool) error {
	var keep []html.Attribute
	for _, a := range n.Attr {
		switch {
		case a.Key == "href" && n.DataAtom == atom.A:
			u := parseLink(a.Val)
			if u == nil {
				if strict {
					return fmt.Errorf("link %q is not allowed, use a full http, https, mailto or tel address", cut(a.Val, 100))
				}
				continue
			}
			if strict {
				if host := otherHost(strings.TrimSpace(nodeText(n)), u); host != "" {
					return fmt.Errorf("a link reads %s but opens %s, make them match", cut(host, 60), hostName(u))
				}
			}
			a.Val = showLink(u)
			keep = append(keep, a)
		case a.Key == "style":
			var ds []string
			for _, d := range declarations(a.Val) {
				allowed := draftStyles.MatchString(d.prop) || (!strict && quoteStyles.MatchString(d.prop))
				// A large or negative margin moves text out of sight. Without the characters below a
				// value cannot name a URL, also not in an escape.
				far := reSpacing.MatchString(d.prop) && reFar.MatchString(reRGB.ReplaceAllString(d.value, ""))
				tiny := d.prop == "font-size" && reZero.MatchString(strings.ToLower(d.value))
				if allowed && !far && !tiny && !strings.ContainsAny(reRGB.ReplaceAllString(d.value, ""), `(\@/<>`) {
					ds = append(ds, d.prop+": "+d.value)
				}
			}
			if len(ds) > 0 {
				a.Val = strings.Join(ds, "; ")
				keep = append(keep, a)
			}
		case slices.Contains(draftAttrs, a.Key), !strict && slices.Contains(quoteAttrs, a.Key):
			keep = append(keep, a)
		}
	}
	n.Attr = keep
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
