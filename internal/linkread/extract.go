package linkread

import (
	"io"
	"strings"
	"unicode"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// The thresholds of a page that draws itself with JavaScript.
const (
	// thinText: a page with scripts and less text than this is a shell.
	thinText = 200
	// shortText: a page that asks for JavaScript in so many words and has
	// less text than this is a shell with a notice.
	shortText = 600
	// mainText: an <article> or <main> with at least this much text is
	// taken as the page, without what is around it.
	mainText = 400
)

// skipped are the elements whose text is not the page's content.
var skipped = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Noscript: true, atom.Template: true, atom.Svg: true, atom.Iframe: true,
	atom.Nav: true, atom.Footer: true, atom.Header: true, atom.Aside: true, atom.Form: true, atom.Button: true,
	atom.Select: true, atom.Head: true, atom.Canvas: true, atom.Dialog: true, atom.Menu: true, atom.Object: true,
	atom.Audio: true, atom.Video: true,
}

// breaking are the elements that start a new line.
var breaking = map[atom.Atom]bool{
	atom.P: true, atom.Div: true, atom.Br: true, atom.Li: true, atom.Tr: true, atom.H1: true, atom.H2: true,
	atom.H3: true, atom.H4: true, atom.H5: true, atom.H6: true, atom.Section: true, atom.Article: true,
	atom.Blockquote: true, atom.Pre: true, atom.Table: true, atom.Ul: true, atom.Ol: true, atom.Dt: true,
	atom.Dd: true, atom.Figcaption: true, atom.Hr: true, atom.Main: true, atom.Td: true, atom.Th: true,
}

// jsNotices are the words of a page that asks for JavaScript.
var jsNotices = []string{
	"enable javascript", "javascript is required", "requires javascript", "javascript is disabled",
	"javascript to run this app", "turn on javascript", "without javascript", "need to enable javascript",
	"увімкніть javascript", "включите javascript", "bitte aktivieren sie javascript",
}

// appRoots are the ids of the empty element a JavaScript application
// draws itself into.
var appRoots = map[string]bool{"root": true, "app": true, "__next": true, "__nuxt": true, "svelte": true, "gatsby-focus-wrapper": true, "___gatsby": true}

// extract reads the HTML of r into page: the title, the description and
// the main text, and whether the page needs JavaScript.
func extract(r io.Reader, page *Page) error {
	doc, err := html.Parse(r)
	if err != nil {
		return err
	}
	var (
		scripts  int
		notice   bool
		appRoot  bool
		mainNode *html.Node
		ogTitle  string
	)
	var scan func(n *html.Node)
	scan = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.DataAtom {
			case atom.Script:
				scripts++
			case atom.Title:
				if page.Title == "" {
					page.Title = tidyLine(textOf(n))
				}
			case atom.Meta:
				name := strings.ToLower(attr(n, "name") + attr(n, "property"))
				switch name {
				case "description", "og:description":
					if page.Description == "" {
						page.Description = tidyLine(attr(n, "content"))
					}
				case "og:title":
					ogTitle = tidyLine(attr(n, "content"))
				}
			case atom.Noscript:
				if containsAny(strings.ToLower(textOf(n)), jsNotices) || strings.Contains(strings.ToLower(textOf(n)), "javascript") {
					notice = true
				}
			case atom.Article, atom.Main:
				if mainNode == nil {
					mainNode = n
				}
			case atom.Div:
				if appRoots[attr(n, "id")] && n.FirstChild == nil {
					appRoot = true
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			scan(c)
		}
	}
	scan(doc)
	if page.Title == "" {
		page.Title = ogTitle
	}
	text := visible(doc)
	if mainNode != nil {
		if m := visible(mainNode); len([]rune(m)) >= mainText {
			text = m
		}
	}
	page.Text = text
	n := len([]rune(text))
	if containsAny(strings.ToLower(text), jsNotices) {
		notice = true
	}
	switch {
	case n < thinText && (scripts > 0 || appRoot):
		page.NeedsJS = true
	case n < shortText && notice && scripts > 0:
		page.NeedsJS = true
	}
	return nil
}

// visible returns the text of n people read, one block a line.
func visible(n *html.Node) string {
	var b strings.Builder
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		switch n.Type {
		case html.TextNode:
			b.WriteString(n.Data)
			return
		case html.ElementNode:
			if skipped[n.DataAtom] || attr(n, "hidden") != "" || attr(n, "aria-hidden") == "true" {
				return
			}
			if breaking[n.DataAtom] {
				b.WriteByte('\n')
			}
		case html.CommentNode, html.DoctypeNode:
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if n.Type == html.ElementNode && breaking[n.DataAtom] {
			b.WriteByte('\n')
		}
	}
	walk(n)
	return tidy(b.String())
}

// textOf returns all the text under n.
func textOf(n *html.Node) string {
	var b strings.Builder
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

// attr returns an attribute of n ("" without it; "true" for a bare one).
func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			if a.Val == "" && (key == "hidden") {
				return "true"
			}
			return a.Val
		}
	}
	return ""
}

func containsAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// tidy squeezes the spaces of every line and drops the empty lines and the
// characters that are not text.
func tidy(s string) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if l := tidyLine(line); l != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// tidyLine squeezes the spaces of one line.
func tidyLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || r == '\u200b' || r == '\ufeff'
	}), " ")
}
