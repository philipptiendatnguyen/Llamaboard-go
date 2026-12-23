// The web tools: pages as Markdown, and a search through the service the user chose.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func publicIP(s string) bool {
	ip, err := netip.ParseAddr(s)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !cgnat.Contains(ip) &&
		!(ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip))
}

// Control runs on the resolved address of every connection, including redirects, so DNS tricks fail.
var fetchClient = &http.Client{Timeout: time.Minute, Transport: &http.Transport{DisableKeepAlives: true, DialContext: (&net.Dialer{
	Timeout: 15 * time.Second,
	Control: func(_, address string, _ syscall.RawConn) error {
		h, _, err := net.SplitHostPort(address)
		if err != nil || !publicIP(h) {
			return fmt.Errorf("blocked non-public address %s", address)
		}
		return nil
	}}).DialContext}}

const maxPage = 2 << 20

func webFetch(ctx context.Context, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.User != nil {
		return "", errors.New("only http(s) URLs without credentials")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "llamaboard-go")
	req.Header.Set("Accept", "text/markdown, text/html, text/plain, application/json, */*;q=0.5")
	res, err := fetchClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxPage))
	if err != nil {
		return "", err
	}
	kind := res.Header.Get("Content-Type")
	head := res.Status + "\n"
	if len(b) == maxPage {
		head += "[only the first 2 MB]\n"
	}
	if strings.Contains(kind, "html") {
		return head + markdown(b, res.Request.URL), nil
	}
	if isBinary(b) {
		return head + fmt.Sprintf("[%s, not text]", cmp.Or(kind, "unknown type")), nil
	}
	return head + string(b), nil
}

// webRisk notices an address that looks as if it carried data away.
func webRisk(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if redact(raw) != raw {
		return "the address contains something that looks like a key"
	}
	if len(u.RawQuery) > 300 || len(u.Path) > 600 {
		return "the address is long enough to carry data away"
	}
	return ""
}

// ---- HTML to Markdown ----

var (
	spaces = regexp.MustCompile(`[ \t\r\n\f]+`)
	blanks = regexp.MustCompile(`\n(?:[ \t]*\n){2,}`)
)

var (
	skipTags = map[atom.Atom]bool{atom.Script: true, atom.Style: true, atom.Noscript: true, atom.Svg: true, atom.Head: true, atom.Template: true,
		atom.Iframe: true, atom.Nav: true, atom.Button: true}
	blockTags = map[atom.Atom]bool{atom.P: true, atom.Div: true, atom.Section: true, atom.Article: true, atom.Main: true, atom.Ul: true, atom.Ol: true,
		atom.Dl: true, atom.Dt: true, atom.Dd: true, atom.Table: true, atom.Figure: true, atom.Header: true, atom.Footer: true, atom.Aside: true}
	headings = map[atom.Atom]string{atom.H1: "# ", atom.H2: "## ", atom.H3: "### ", atom.H4: "#### ", atom.H5: "##### ", atom.H6: "###### "}
)

func markdown(b []byte, base *url.URL) string {
	if !utf8.Valid(b) { // shortcut: every old encoding is read as Latin-1, tables for the others would add 1.5 MB
		rs := make([]rune, len(b))
		for i, c := range b {
			rs[i] = rune(c)
		}
		b = []byte(string(rs))
	}
	doc, err := html.Parse(bytes.NewReader(b))
	if err != nil {
		return string(b)
	}
	title := ""
	start := doc
	var find func(n *html.Node)
	find = func(n *html.Node) { // the main part of the page, where it is marked
		switch n.DataAtom {
		case atom.Title:
			if n.FirstChild != nil && title == "" {
				title = strings.TrimSpace(n.FirstChild.Data)
			}
		case atom.Main, atom.Article:
			if start == doc {
				start = n
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			find(c)
		}
	}
	find(doc)
	m := &mdWriter{base: base}
	m.node(start)
	text := strings.TrimSpace(blanks.ReplaceAllString(m.String(), "\n\n"))
	if start != doc && len(text) < 200 { // the marked part was only a shell
		m = &mdWriter{base: base}
		m.node(doc)
		text = strings.TrimSpace(blanks.ReplaceAllString(m.String(), "\n\n"))
	}
	if title != "" && !strings.HasPrefix(text, "# ") {
		text = "# " + title + "\n\n" + text
	}
	return text
}

type mdWriter struct {
	strings.Builder
	base  *url.URL
	pre   bool
	depth int // of lists
}

func (m *mdWriter) children(n *html.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		m.node(c)
	}
}

// inside renders the children on their own.
func (m *mdWriter) inside(n *html.Node) string {
	x := &mdWriter{base: m.base, pre: m.pre, depth: m.depth}
	x.children(n)
	return x.String()
}

func (m *mdWriter) line() {
	if s := m.String(); s != "" && !strings.HasSuffix(s, "\n") {
		m.WriteByte('\n')
	}
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func (m *mdWriter) node(n *html.Node) {
	if n.Type == html.TextNode {
		if m.pre {
			m.WriteString(n.Data)
			return
		}
		text := spaces.ReplaceAllString(n.Data, " ")
		if s := m.String(); s == "" || strings.HasSuffix(s, "\n") || strings.HasSuffix(s, " ") {
			text = strings.TrimLeft(text, " ")
		}
		m.WriteString(text)
		return
	}
	if skipTags[n.DataAtom] || attr(n, "aria-hidden") == "true" {
		return
	}
	switch tag := n.DataAtom; tag {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		if text := strings.Join(strings.Fields(m.inside(n)), " "); text != "" {
			m.WriteString("\n\n" + headings[tag] + text + "\n\n")
		}
	case atom.Br:
		m.WriteByte('\n')
	case atom.Hr:
		m.WriteString("\n\n---\n\n")
	case atom.Pre:
		m.pre = true
		text := strings.Trim(lf(m.inside(n)), "\n")
		m.pre = false
		m.WriteString("\n\n```\n" + text + "\n```\n\n")
	case atom.Code, atom.Kbd, atom.Samp:
		if text := m.inside(n); m.pre {
			m.WriteString(text)
		} else if text = strings.TrimSpace(text); text != "" {
			m.WriteString("`" + text + "`")
		}
	case atom.Strong, atom.B, atom.Em, atom.I:
		mark := "**"
		if tag == atom.Em || tag == atom.I {
			mark = "*"
		}
		if text := m.inside(n); strings.TrimSpace(text) == "" || m.pre {
			m.WriteString(text)
		} else {
			m.WriteString(mark + strings.TrimSpace(text) + mark)
		}
	case atom.A:
		text := strings.TrimSpace(m.inside(n))
		link, err := m.base.Parse(attr(n, "href"))
		if err != nil || text == "" || m.pre || attr(n, "href") == "" || strings.HasPrefix(attr(n, "href"), "#") || link.Scheme != "http" && link.Scheme != "https" {
			m.WriteString(text)
			return
		}
		m.WriteString("[" + strings.Join(strings.Fields(text), " ") + "](" + link.String() + ")")
	case atom.Img:
		if alt := attr(n, "alt"); alt != "" {
			m.WriteString("[image: " + alt + "]")
		}
	case atom.Li:
		m.line()
		mark := "- "
		if n.Parent != nil && n.Parent.DataAtom == atom.Ol {
			mark = "1. "
		}
		m.WriteString(strings.Repeat("  ", max(0, m.depth-1)) + mark + strings.TrimSpace(blanks.ReplaceAllString(m.inside(n), "\n")))
		m.WriteByte('\n')
	case atom.Ul, atom.Ol:
		m.line()
		m.depth++
		m.children(n)
		m.depth--
		m.line()
	case atom.Blockquote:
		text := strings.TrimSpace(m.inside(n))
		m.WriteString("\n\n> " + strings.ReplaceAll(text, "\n", "\n> ") + "\n\n")
	case atom.Tr:
		m.line()
		cells := []string{}
		header := false
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.DataAtom == atom.Td || c.DataAtom == atom.Th {
				header = header || c.DataAtom == atom.Th
				cells = append(cells, strings.ReplaceAll(strings.Join(strings.Fields(m.inside(c)), " "), "|", `\|`))
			}
		}
		if len(cells) > 0 {
			m.WriteString("| " + strings.Join(cells, " | ") + " |\n")
			if header && n.PrevSibling == nil {
				m.WriteString("|" + strings.Repeat(" --- |", len(cells)) + "\n")
			}
		}
	default:
		if blockTags[tag] {
			m.WriteString("\n\n")
			m.children(n)
			m.WriteString("\n\n")
			return
		}
		m.children(n)
	}
}

// ---- search ----

// searcher is the search service chosen in Settings. Its key is in the vault under "search".
type searcher struct{ engine, url string }

var searchEngines = []string{"searxng", "brave", "tavily"}

func (s *Server) searcher() searcher {
	set, _ := s.prefs.all()["search"].(map[string]any)
	engine, _ := set["engine"].(string)
	base, _ := set["url"].(string)
	return searcher{engine, strings.TrimRight(base, "/")}
}

func (s *Server) webSearch(ctx context.Context, query string) (string, error) {
	x := s.searcher()
	if strings.TrimSpace(query) == "" {
		return "", errors.New("empty query")
	}
	key := ""
	if x.engine == "brave" || x.engine == "tavily" {
		var err error
		if key, err = s.vault.get("search"); err != nil {
			return "", err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	q := url.QueryEscape(query)
	var req *http.Request
	var err error
	switch x.engine {
	case "searxng":
		if x.url == "" {
			return "", errors.New("the address of the SearXNG server is missing in Settings")
		}
		req, err = http.NewRequestWithContext(ctx, "GET", x.url+"/search?format=json&q="+q, nil)
	case "brave":
		if req, err = http.NewRequestWithContext(ctx, "GET", cmp.Or(x.url, "https://api.search.brave.com")+"/res/v1/web/search?count=8&q="+q, nil); err == nil {
			req.Header.Set("X-Subscription-Token", key)
		}
	case "tavily":
		b, _ := json.Marshal(map[string]any{"query": query, "max_results": 8})
		if req, err = http.NewRequestWithContext(ctx, "POST", cmp.Or(x.url, "https://api.tavily.com")+"/search", bytes.NewReader(b)); err == nil {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+key)
		}
	default:
		return "", errors.New("no search service is set up in Settings")
	}
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxPage))
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusOK {
		hint := ""
		if x.engine == "searxng" && res.StatusCode == http.StatusForbidden {
			hint = " (the server must allow the json format in its settings.yml)"
		}
		return "", fmt.Errorf("the search service answered %s%s", res.Status, hint)
	}
	type hit struct{ Title, URL, Content, Description string }
	var out struct {
		Results []hit
		Web     struct{ Results []hit }
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return "", fmt.Errorf("the search service sent no JSON: %w", err)
	}
	var text strings.Builder
	for i, h := range append(out.Results, out.Web.Results...) {
		if i == 8 {
			break
		}
		fmt.Fprintf(&text, "%d. %s\n   %s\n   %s\n", i+1, h.Title, h.URL, clip(strings.Join(strings.Fields(cmp.Or(h.Content, h.Description)), " "), 400))
	}
	if text.Len() == 0 {
		return "no results", nil
	}
	return text.String(), nil
}
