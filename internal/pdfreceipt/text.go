// Package pdfreceipt reads bills that arrive as PDF files with a text layer:
// Text extracts the text of every page (pure Go, no OCR), LooksLikeReceipt
// tells a payment receipt from any other file, a Template turns the payment
// receipts of a bank (one payment per page) into payments with their
// service, amount and commission. No layout is built in: a model describes
// one once (learn.go) and the home keeps it.
package pdfreceipt

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"
)

const (
	// MaxPages caps the pages read from one file.
	MaxPages = 60
	// maxPageRunes caps the text kept of one page.
	maxPageRunes = 20000
)

// Errors of Text.
var (
	// ErrNotPDF: the bytes are no PDF file, or one that cannot be opened
	// (damaged, protected with a password).
	ErrNotPDF = errors.New("pdfreceipt: not a readable PDF file")
	// ErrNoText: the file has no text layer (a scan).
	ErrNoText = errors.New("pdfreceipt: the PDF has no text")
	// ErrTooLong: the file has more than MaxPages pages.
	ErrTooLong = errors.New("pdfreceipt: the PDF has too many pages")
)

// Page is the text of one page.
type Page struct {
	// Lines are the pieces of text of the page as it places them, top to
	// bottom and left to right, one piece (a label, a value) per line; the
	// lines of the text as the page writes it when it does not place its
	// text that way.
	Lines []string
}

// IsPDF reports whether data starts like a PDF file (the header may follow
// some leading bytes).
func IsPDF(data []byte) bool {
	return bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-"))
}

// Text extracts the text of every page of the PDF file data, the pages
// without any left out. It never panics on a malformed file.
func Text(data []byte) (pages []Page, err error) {
	defer func() {
		if r := recover(); r != nil {
			pages, err = nil, fmt.Errorf("%w: %v", ErrNotPDF, r)
		}
	}()
	if !IsPDF(data) {
		return nil, ErrNotPDF
	}
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotPDF, err)
	}
	n := r.NumPage()
	switch {
	case n <= 0:
		return nil, ErrNotPDF
	case n > MaxPages:
		return nil, ErrTooLong
	}
	for i := 1; i <= n; i++ {
		p := r.Page(i)
		if p.V.IsNull() {
			continue
		}
		if page, ok := pageText(p); ok {
			pages = append(pages, page)
		}
	}
	if len(pages) == 0 {
		return nil, ErrNoText
	}
	return pages, nil
}

// pageText reads one page; ok is false for a page without text.
func pageText(p pdf.Page) (Page, bool) {
	var page Page
	// The rows need the text placed with absolute positions; a page that
	// moves from one piece to the next relatively comes out as one row.
	if rows, err := p.GetTextByRow(); err == nil {
		filled := 0
		for _, row := range rows {
			var cells []string
			for _, cell := range row.Content {
				if s := strings.TrimSpace(clean(cell.S)); s != "" {
					cells = append(cells, s)
				}
			}
			if len(cells) > 0 {
				filled++
				page.Lines = append(page.Lines, cells...)
			}
		}
		if filled < 3 || fragmented(page.Lines) {
			page.Lines = nil
		}
	}
	if page.Lines == nil {
		plain, err := p.GetPlainText(nil)
		if err != nil {
			return page, false
		}
		for _, line := range strings.Split(clean(plain), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				page.Lines = append(page.Lines, line)
			}
		}
	}
	return page, len(page.Lines) > 0
}

// fragmented reports whether the pieces are single characters rather than
// words (a file that places every glyph on its own).
func fragmented(lines []string) bool {
	runes := 0
	for _, l := range lines {
		runes += utf8.RuneCountInString(l)
	}
	return len(lines) > 0 && runes < 3*len(lines)
}

// clean drops what is no text (control characters, broken encodings) and
// caps the length.
func clean(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == ' ' || r == ' ' || r == ' ':
			return ' '
		case r < 0x20 || r == 0x7f || r == utf8.RuneError:
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > maxPageRunes {
		s = string([]rune(s)[:maxPageRunes])
	}
	return s
}

// Join is the text of the pages for a reader that takes it whole, at most
// limit characters of it.
func Join(pages []Page, limit int) string {
	var sb strings.Builder
	for i, p := range pages {
		if i > 0 {
			sb.WriteString("\n\n")
		}
		if len(pages) > 1 {
			fmt.Fprintf(&sb, "--- page %d ---\n", i+1)
		}
		// The pieces one per line read better than the text as written,
		// which runs labels and values together.
		sb.WriteString(strings.Join(p.Lines, "\n"))
	}
	s := sb.String()
	if utf8.RuneCountInString(s) > limit {
		s = string([]rune(s)[:limit])
	}
	return s
}
