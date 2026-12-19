// Package pdftest builds small PDF files with a text layer for tests: the
// text is placed piece by piece at absolute positions and written with a
// composite font whose codes are decoded by a ToUnicode map, the way the
// receipts of a bank are. The files carry no font program, so they are for
// text extraction only, not for looking at.
package pdftest

import (
	"bytes"
	"fmt"
	"unicode/utf16"
)

// Cell is a piece of text at a position of the page (points from the left
// and from the bottom).
type Cell struct {
	X, Y float64
	Text string
}

// Build returns a PDF file with one page per element of pages.
func Build(pages ...[]Cell) []byte {
	// Objects: 1 the catalogue, 2 the page tree, 3 the font, 4 its
	// ToUnicode map, then a page and its content per page.
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"", // the page tree, below
		"<< /Type /Font /Subtype /Type0 /BaseFont /Synthetic /Encoding /Identity-H /ToUnicode 4 0 R >>",
		stream(toUnicode),
	}
	kids := ""
	for i, cells := range pages {
		page, content := 5+2*i, 6+2*i
		kids += fmt.Sprintf("%d 0 R ", page)
		objects = append(objects,
			fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 420] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", content),
			stream(contentOf(cells)))
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", kids, len(pages))

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for i, obj := range objects {
		offsets[i] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return buf.Bytes()
}

// toUnicode maps every two-byte code to the character of the same number.
const toUnicode = `/CIDInit /ProcSet findresource begin
12 dict begin
begincmap
/CMapName /Adobe-Identity-UCS def
/CMapType 2 def
1 begincodespacerange
<0000> <FFFF>
endcodespacerange
1 beginbfrange
<0000> <FFFF> <0000>
endbfrange
endcmap
CMapName currentdict /CMap defineresource pop
end
end`

func stream(body string) string {
	return fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(body), body)
}

// contentOf writes the cells, each placed with its own text matrix.
func contentOf(cells []Cell) string {
	var buf bytes.Buffer
	buf.WriteString("BT\n/F1 10 Tf\n")
	for _, c := range cells {
		fmt.Fprintf(&buf, "1 0 0 1 %.2f %.2f Tm\n<", c.X, c.Y)
		for _, u := range utf16.Encode([]rune(c.Text)) {
			fmt.Fprintf(&buf, "%04X", u)
		}
		buf.WriteString("> Tj\n")
	}
	buf.WriteString("ET")
	return buf.String()
}

// Payment is one invented payment of a receipt page.
type Payment struct {
	// Service is the service as the bank prints it ("ВОДА").
	Service string
	// Total, Amount and Fee are printed as given ("93,40").
	Total, Amount, Fee string
	// When is the date and time as printed ("09/11/2026 10:15").
	When string
}

// BankPage is a page laid out like Testbank's electronic receipt: the
// payer and the recipient side by side, then the payment. Every value is
// invented.
func BankPage(p Payment) []Cell {
	return []Cell{
		{406, 380, "вул. Вигадана, 1, м. Тестоград, 00000"},
		{434, 372, "Тел.: 0000  E-mail: help@bank.example"},
		{20, 355, "Квитанція електронна"},
		{20, 341, "0000-1111-2222-3333"},
		{20, 313, "Платник"}, {307, 313, "Отримувач"},
		{20, 298, "ТЕСТЕНКО Т.Т."}, {307, 298, "ТЕСТ"},
		{20, 273, "Банк-еквайр"}, {307, 273, "Код отримувача"},
		{20, 261, "АТ КБ Тестбанк"}, {307, 261, "00000000"},
		{20, 246, "Термінал"}, {307, 246, "Код діяльності"},
		{20, 234, "TestTerminal"}, {307, 234, "0000"},
		{20, 219, "ID платежу"}, {307, 219, "Рахунок отримувача"},
		{20, 207, "0.0.0000000000.1"}, {307, 207, "UA000000000000000000000000000"},
		{20, 192, "Унікальний номер платіжного інструмента"}, {307, 192, "Унікальний ідентифікатор отримувача"},
		{20, 180, "0000********0000"}, {307, 180, "UA0000****00"},
		{20, 137, "Платіж"}, {307, 137, "Загальна сума"},
		{307, 122, p.Total + " UAH"},
		{20, 116, "Призначення платежу"},
		{20, 103, "100200 " + p.Service + " від ТЕСТЕНКО Т.Т."},
		{307, 101, "Сума платежу"},
		{307, 90, p.Amount + " UAH"},
		{307, 73, "Сума комісії"},
		{307, 62, p.Fee + " UAH"},
		{20, 20, "Дата та час операції"}, {103, 20, p.When},
	}
}

// OtherPage is a page of an invented bank with a layout of its own: the
// captions on the left, each value under its caption.
func OtherPage(p Payment) []Cell {
	return []Cell{
		{20, 400, "ТЕСТБАНК ОНЛАЙН"},
		{20, 380, "Платіжна інструкція"},
		{20, 360, "Номер"}, {20, 348, "TB-000001"},
		{20, 330, "Дата операції"}, {20, 318, p.When},
		{20, 300, "Платник"}, {20, 288, "ТЕСТЕНКО Т.Т."},
		{20, 270, "Послуга"}, {20, 258, p.Service},
		{20, 240, "Сума"}, {20, 228, p.Amount + " грн"},
		{20, 210, "Комісія банку"}, {20, 198, p.Fee + " грн"},
		{20, 180, "Разом до сплати"}, {20, 168, p.Total + " грн"},
	}
}
