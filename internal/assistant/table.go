package assistant

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// table is the Markdown answer of a tool: a few lines of summary, then the
// rows. The summary carries what was computed over every row (totals,
// extremes), so a model never has to count or add up by itself, and says
// when rows were left out.
type table struct {
	notes   []string
	headers []string
	rows    [][]string
	// total is the number of rows before limit cut them (0: len(rows)).
	total int
	// logged, when set, is what the log keeps in place of the answer.
	logged string
}

// note adds a summary line.
func (t *table) note(format string, args ...any) {
	t.notes = append(t.notes, fmt.Sprintf(format, args...))
}

// add appends a row.
func (t *table) add(cells ...string) { t.rows = append(t.rows, cells) }

// keepLast keeps the last n rows (the most recent ones in a list oldest
// first) and remembers how many there were.
func (t *table) keepLast(n int) {
	if n > 0 && len(t.rows) > n {
		t.total = len(t.rows)
		t.rows = t.rows[len(t.rows)-n:]
	}
}

// keepFirst keeps the first n rows.
func (t *table) keepFirst(n int) {
	if n > 0 && len(t.rows) > n {
		t.total = len(t.rows)
		t.rows = t.rows[:n]
	}
}

// truncated reports whether rows were left out.
func (t *table) truncated() bool { return t.total > len(t.rows) }

// String renders the summary and the table.
func (t *table) String() string {
	var b strings.Builder
	for _, n := range t.notes {
		b.WriteString(n)
		b.WriteByte('\n')
	}
	if t.truncated() {
		fmt.Fprintf(&b, "Shown %d of %d rows; the summary above covers all of them.\n", len(t.rows), t.total)
	}
	if len(t.rows) == 0 {
		if len(t.headers) > 0 {
			b.WriteString("No rows.\n")
		}
		return strings.TrimRight(b.String(), "\n")
	}
	if b.Len() > 0 {
		b.WriteByte('\n')
	}
	b.WriteString("| " + strings.Join(t.headers, " | ") + " |\n")
	b.WriteString("|" + strings.Repeat("---|", len(t.headers)) + "\n")
	for _, r := range t.rows {
		cells := make([]string, len(r))
		for i, c := range r {
			cells[i] = strings.ReplaceAll(c, "|", "/")
		}
		b.WriteString("| " + strings.Join(cells, " | ") + " |\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// rowCount is the number of rows before any were left out.
func (t *table) rowCount() int {
	if t.truncated() {
		return t.total
	}
	return len(t.rows)
}

// f1 formats a number with one decimal ("12.5", "3").
func f1(v float64) string {
	return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64)
}

// hours formats minutes as hours with one decimal.
func hours(minutes int) string { return f1(float64(minutes) / 60) }

// optInt formats an optional integer ("—" when unknown).
func optInt(p *int) string {
	if p == nil {
		return "—"
	}
	return strconv.Itoa(*p)
}

// optF1 formats an optional number with one decimal ("—" when unknown).
func optF1(p *float64) string {
	if p == nil {
		return "—"
	}
	return f1(*p)
}
