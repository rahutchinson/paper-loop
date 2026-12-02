// Package pdf builds the drawing sheets and sketch template. Each builder also
// returns the text it printed, so the vision step can tell handwriting from print.
package pdf

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-pdf/fpdf"
)

const mmPerInch = 25.4

type PageSize struct {
	Name     string
	WidthMM  float64
	HeightMM float64
}

func FromPixels(name string, w, h int, dpi float64) PageSize {
	return PageSize{Name: name, WidthMM: float64(w) / dpi * mmPerInch, HeightMM: float64(h) / dpi * mmPerInch}
}

// At the screen's aspect ratio a PDF fills it with no letterbox, 1 mm to 1 mm.
var (
	RM2      = FromPixels("rm2", 1404, 1872, 226)
	PaperPro = FromPixels("paperpro", 1620, 2160, 229)
)

// SizeByName accepts "rm2", "paperpro"/"pro", or "WIDTHxHEIGHT" in mm; "" = rm2.
func SizeByName(name string) (PageSize, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	switch n {
	case "", "rm2", "remarkable2", "remarkable 2":
		return RM2, nil
	case "paperpro", "pro", "paper-pro", "rmpp":
		return PaperPro, nil
	}
	ws, hs, ok := strings.Cut(strings.TrimSuffix(n, "mm"), "x")
	if ok {
		w, err1 := strconv.ParseFloat(strings.TrimSpace(ws), 64)
		h, err2 := strconv.ParseFloat(strings.TrimSpace(hs), 64)
		if err1 == nil && err2 == nil && w >= 50 && h >= 50 && w <= 1000 && h <= 1000 {
			return PageSize{Name: n, WidthMM: w, HeightMM: h}, nil
		}
	}
	return PageSize{}, fmt.Errorf("pdf: unknown page size %q (want rm2, paperpro, or WxH in mm)", name)
}

type Options struct {
	Size     PageSize
	MarginMM float64
	Location *time.Location

	noCompress bool // tests: leave content streams readable
}

func (o Options) norm() Options {
	if o.Size.WidthMM <= 0 || o.Size.HeightMM <= 0 {
		o.Size = RM2
	}
	if o.MarginMM <= 0 {
		o.MarginMM = 8
	}
	return o
}

type Doc struct {
	PDF  []byte
	Text string
}

func (d Doc) WriteFile(path string) error {
	return os.WriteFile(path, d.PDF, 0o644)
}

type page struct {
	f    *fpdf.Fpdf
	W, H float64 // page size
	M    float64 // margin
	fam  string  // font family; "" = Helvetica
}

func newPage(o Options, title string, created time.Time) *page {
	f := fpdf.NewCustom(&fpdf.InitType{
		OrientationStr: "P",
		UnitStr:        "mm",
		Size:           fpdf.SizeType{Wd: o.Size.WidthMM, Ht: o.Size.HeightMM},
	})
	f.SetCompression(!o.noCompress)
	f.SetAutoPageBreak(false, 0)
	f.SetMargins(o.MarginMM, o.MarginMM, o.MarginMM)
	f.SetCellMargin(0)
	f.SetTitle(encode1252(oneLine(title)), false)
	f.SetCreator("paper-loop", false)
	f.SetProducer("paper-loop", false)
	if created.IsZero() {
		created = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	// Fixed dates keep output deterministic.
	f.SetCreationDate(created)
	f.SetModificationDate(created)
	f.SetCatalogSort(true)
	f.AddPage()
	f.SetTextColor(0, 0, 0)
	f.SetDrawColor(0, 0, 0)
	return &page{f: f, W: o.Size.WidthMM, H: o.Size.HeightMM, M: o.MarginMM}
}

func (p *page) font(style string, size float64) {
	fam := p.fam
	if fam == "" {
		fam = "Helvetica"
	}
	p.f.SetFont(fam, style, size)
}

func lh(size float64) float64 { return size * 0.3528 * 1.3 }

func (p *page) text(x, y, w float64, size float64, style, s, align string) {
	p.font(style, size)
	p.f.SetXY(x, y)
	p.f.CellFormat(w, lh(size), encode1252(s), "", 0, align, false, 0, "")
}

func (p *page) wrap(s string, w float64, size float64, style string, maxLines int) (lines []string, truncated bool) {
	p.font(style, size)
	for _, para := range strings.Split(s, "\n") {
		words := strings.Fields(para)
		if len(words) == 0 {
			lines = append(lines, "")
			continue
		}
		cur := ""
		for _, word := range words {
			cand := word
			if cur != "" {
				cand = cur + " " + word
			}
			if p.width(cand) <= w {
				cur = cand
				continue
			}
			if cur != "" {
				lines = append(lines, cur)
			}
			// A word wider than the line is hard-broken.
			for p.width(word) > w {
				r := []rune(word)
				n := len(r) - 1
				for n > 1 && p.width(string(r[:n])) > w {
					n--
				}
				lines = append(lines, string(r[:n]))
				word = string(r[n:])
			}
			cur = word
		}
		lines = append(lines, cur)
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if maxLines > 0 && len(lines) > maxLines {
		lines = lines[:maxLines]
		last := lines[maxLines-1]
		for last != "" && p.width(last+"...") > w {
			r := []rune(last)
			last = strings.TrimRight(string(r[:len(r)-1]), " ")
		}
		lines[maxLines-1] = last + "..."
		truncated = true
	}
	return lines, truncated
}

func (p *page) checkbox(x, y, size float64) {
	p.f.SetLineWidth(0.45)
	p.f.SetDrawColor(0, 0, 0)
	p.f.Rect(x, y, size, size, "D")
}

func (p *page) rule(x1, y, x2, width float64, gray int) {
	p.f.SetLineWidth(width)
	p.f.SetDrawColor(gray, gray, gray)
	p.f.Line(x1, y, x2, y)
	p.f.SetDrawColor(0, 0, 0)
}

func (p *page) finish() ([]byte, error) {
	var buf bytes.Buffer
	if err := p.f.Output(&buf); err != nil {
		return nil, fmt.Errorf("pdf: %w", err)
	}
	return buf.Bytes(), nil
}

func (p *page) width(s string) float64 { return p.f.GetStringWidth(encode1252(s)) }

const (
	sizeTitle  = 17
	sizeHead   = 12
	sizeBody   = 10.5
	sizeSmall  = 8.5
	sizeFooter = 7
	boxSize    = 3.8 // checkbox edge, mm
	boxGap     = 2.6 // checkbox to text
	notesPitch = 7.5 // ruled line spacing for handwriting, mm
)
