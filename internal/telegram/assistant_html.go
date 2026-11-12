package telegram

import (
	"html"
	"regexp"
	"strings"
	"unicode/utf8"
)

// assistantHTML turns the Markdown of a model's answer into Telegram HTML:
// tables become a monospace block with aligned columns (Telegram shows no
// tables), **bold** and `code` their tags, list markers a bullet, headings
// bold; everything else is escaped. An answer longer than a message is
// cut.
func assistantHTML(md string) string {
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(md), "\r\n", "\n"), "\n")
	var out []string
	for i := 0; i < len(lines); {
		if isTableLine(lines[i]) {
			j := i
			for j < len(lines) && isTableLine(lines[j]) {
				j++
			}
			out = append(out, "<pre>"+html.EscapeString(alignTable(lines[i:j]))+"</pre>")
			i = j
			continue
		}
		out = append(out, inlineHTML(lines[i]))
		i++
	}
	text := strings.Join(out, "\n")
	if utf8.RuneCountInString(text) > maxMessageLen {
		text = stripHTML(text)
		r := []rune(text)
		text = html.EscapeString(string(r[:maxMessageLen-2])) + "…"
	}
	return text
}

// isTableLine tells a row of a Markdown table.
func isTableLine(l string) bool {
	l = strings.TrimSpace(l)
	return len(l) > 1 && strings.HasPrefix(l, "|") && strings.HasSuffix(l, "|")
}

var separatorCell = regexp.MustCompile(`^:?-{2,}:?$`)

// alignTable lays the rows of a Markdown table out in columns, without the
// separator row and the outer bars.
func alignTable(lines []string) string {
	var rows [][]string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		cells := strings.Split(l[1:len(l)-1], "|")
		sep := true
		for i := range cells {
			cells[i] = strings.TrimSpace(strings.ReplaceAll(cells[i], "**", ""))
			if !separatorCell.MatchString(cells[i]) {
				sep = false
			}
		}
		if !sep {
			rows = append(rows, cells)
		}
	}
	var widths []int
	for _, r := range rows {
		for i, c := range r {
			if i >= len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], utf8.RuneCountInString(c))
		}
	}
	var b strings.Builder
	for n, r := range rows {
		if n > 0 {
			b.WriteByte('\n')
		}
		for i, c := range r {
			if i > 0 {
				b.WriteString("  ")
			}
			b.WriteString(c)
			if i < len(r)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c)))
			}
		}
	}
	return b.String()
}

var (
	boldRe    = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	codeRe    = regexp.MustCompile("`([^`\n]+)`")
	headingRe = regexp.MustCompile(`^#{1,6}\s+(.*)$`)
	bulletRe  = regexp.MustCompile(`^(\s*)[*-]\s+`)
)

// inlineHTML escapes a line and renders its bold, code, heading and list
// marker.
func inlineHTML(l string) string {
	if m := headingRe.FindStringSubmatch(strings.TrimSpace(l)); m != nil {
		return "<b>" + html.EscapeString(strings.ReplaceAll(m[1], "**", "")) + "</b>"
	}
	l = bulletRe.ReplaceAllString(l, "${1}• ")
	l = html.EscapeString(l)
	l = boldRe.ReplaceAllString(l, "<b>$1</b>")
	l = codeRe.ReplaceAllString(l, "<code>$1</code>")
	return l
}

var tagRe = regexp.MustCompile(`</?(b|code|pre)>`)

// stripHTML turns assistantHTML back into plain text.
func stripHTML(s string) string {
	return html.UnescapeString(tagRe.ReplaceAllString(s, ""))
}
