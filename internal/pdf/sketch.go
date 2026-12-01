package pdf

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg" // decode JPEG views
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-pdf/fpdf"
)

// Sketch is the content of one CAD drawing sheet.
type Sketch struct {
	Name      string    // part name, e.g. "shelf_bracket"
	Rev       string    // revision letter, e.g. "A"
	Summary   string    // what Claude read from the sketch: dims, assumptions
	ViewPath  string    // rendered view: .svg (build123d ExportSVG), .png or .jpg; "" for none
	Views     []View    // extra views for the "More views" page; none skips that page
	Questions string    // open questions, one per line; "" for none
	Date      time.Time // printed in the title block; zero means today
}

// View is one labelled extra drawing (same formats as Sketch.ViewPath).
type View struct {
	Label string // e.g. "Front"
	Path  string
}

// SheetName is the visible document name the drawing is uploaded as.
func SheetName(name, rev string) string {
	return strings.TrimSpace(name) + " rev " + strings.ToUpper(strings.TrimSpace(rev))
}

// SketchSheet lays out a multi-page drawing sheet:
//
//	page 1: title, the rendered view as large as fits, the start of the
//	        summary, and the title block with the FINAL tick box;
//	page 2: "More views" (front/top/right/iso2 in a 2x2 grid), when given;
//	next:   the full "Read from your sketch" summary and every question with
//	        ruled answer space, flowing onto more pages as needed;
//	last:   "Design notes" (ruled) and "Redesign" (5 mm dot grid).
//
// Every page has a footer "<name> rev X · page n/N". A view that cannot be
// drawn (missing file, bad SVG, unsupported format) does not fail the sheet:
// a placeholder box says why, and Doc.Text says the same. Doc.Text describes
// every page's print in order.
func SketchSheet(opt Options, s Sketch) (Doc, error) {
	opt = opt.norm()
	date := s.Date
	if date.IsZero() {
		date = time.Now()
	}
	if opt.Location != nil {
		date = date.In(opt.Location)
	}
	name := oneLine(s.Name)
	if name == "" {
		name = "part"
	}
	rev := strings.ToUpper(oneLine(s.Rev))
	if rev == "" {
		rev = "A"
	}
	sheet := SheetName(name, rev)
	p := newPage(opt, sheet, time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, date.Location()))

	W, H, M := p.W, p.H, p.M
	const pad, gap = 3.0, 2.5
	x0, x1 := M+pad, W-M-pad
	cw := x1 - x0
	bottom := H - M - pad
	size := float64(sizeSmall + 1)
	summary := strings.TrimSpace(cleanText(s.Summary))
	qs := questionLines(s.Questions)

	// One text section per printed page, joined with page headers at the end.
	var pages []*strings.Builder
	var txt *strings.Builder
	frame := func() {
		p.f.SetLineWidth(0.5)
		p.f.SetDrawColor(0, 0, 0)
		p.f.Rect(M, M, W-2*M, H-2*M, "D")
	}
	// newSheet starts a page after the first: frame, section title and the
	// sheet name in grey on the right. It returns the first free y.
	newSheet := func(title string) float64 {
		p.f.AddPage()
		txt = &strings.Builder{}
		pages = append(pages, txt)
		frame()
		y := M + pad
		p.text(x0, y, cw, sizeHead, "B", title, "L")
		p.f.SetTextColor(110, 110, 110)
		p.text(x0, y+(lh(sizeHead)-lh(sizeFooter))/2, cw, sizeFooter, "", sheet, "R")
		p.f.SetTextColor(0, 0, 0)
		y += lh(sizeHead) + 1
		p.rule(M, y, W-M, 0.4, 0)
		fmt.Fprintf(txt, "Section title %q.\n", title)
		return y + gap
	}
	viewsPage := len(s.Views) > 0
	qPage := 2
	if viewsPage {
		qPage = 3
	}

	// ---- Page 1: title, big view, summary start, title block. ----
	txt = &strings.Builder{}
	pages = append(pages, txt)
	frame()
	y := M + pad
	p.text(x0, y, cw, 18, "B", name, "L")
	p.f.SetTextColor(70, 70, 70)
	p.text(x0, y+(lh(18)-lh(sizeHead))/2, cw, sizeHead, "B", "rev "+rev, "R")
	p.f.SetTextColor(0, 0, 0)
	y += lh(18) + 1
	p.rule(M, y, W-M, 0.4, 0)
	y += 2
	fmt.Fprintf(txt, "Title %q, \"rev %s\".\n", name, rev)

	tbRows := []struct{ k, v string }{
		{"PART", name}, {"REV", rev}, {"DATE", date.Format("2006-01-02")},
		{"SOURCE", "generated from sketch"}, {"UNITS", "mm, not to scale"},
		{"FINAL", "tick to file this rev as finished"},
	}
	tbRowH := 6.0
	tbW := min(88.0, (W-2*M)*0.62)
	tbH := tbRowH * float64(len(tbRows))
	tbX, tbY := W-M-tbW, H-M-tbH

	// The start of the summary sits above the title block; the view gets
	// everything between the title and it.
	head := "Summary"
	if rev != "A" {
		head = "Changes in this rev"
	}
	const excerptLines = 6
	var excerpt []string
	cut := false
	if summary != "" {
		excerpt, cut = p.wrap(summary, cw, size, "", excerptLines)
	}
	exH := 0.0
	if summary != "" {
		exH = lh(12) + 0.5 + float64(len(excerpt))*lh(size)
		if cut {
			exH += lh(sizeFooter)
		}
	}
	viewH := tbY - 3 - exH - 3 - y
	note := p.drawView(s.ViewPath, [4]float64{x0, y, cw, viewH})
	if note != "" {
		fmt.Fprintf(txt, "\nVIEW\n(%s)\n", note)
	} else {
		txt.WriteString("\nVIEW\n(rendered isometric view of the generated model)\n")
	}
	y += viewH + 3
	if summary != "" {
		p.text(x0, y, cw, 12, "B", head, "L")
		y += lh(12) + 0.5
		for _, l := range excerpt {
			p.text(x0, y, cw, size, "", l, "L")
			y += lh(size)
		}
		fmt.Fprintf(txt, "\n%s\n%s\n", strings.ToUpper(head), strings.Join(excerpt, "\n"))
		if cut {
			more := fmt.Sprintf("(continued in full on page %d)", qPage)
			p.f.SetTextColor(90, 90, 90)
			p.text(x0, y, cw, sizeFooter, "I", more, "L")
			p.f.SetTextColor(0, 0, 0)
			txt.WriteString(more + "\n")
		}
	}

	// Markup hint beside the title block, and the title block.
	hint := fmt.Sprintf("Mark up any page: circle, cross out, write dims. Questions: page %d. Notes and redesign: last page.", qPage)
	hl, _ := p.wrap(hint, tbX-x0-3, sizeFooter, "", 5)
	hy := tbY + tbH - float64(len(hl))*lh(sizeFooter) - 1
	p.f.SetTextColor(120, 120, 120)
	for _, l := range hl {
		p.text(x0, hy, tbX-x0-3, sizeFooter, "", l, "L")
		hy += lh(sizeFooter)
	}
	p.f.SetTextColor(0, 0, 0)
	p.f.SetLineWidth(0.5)
	p.f.Rect(tbX, tbY, tbW, tbH, "D")
	keyW := 18.0
	p.f.SetLineWidth(0.25)
	p.f.Line(tbX+keyW, tbY, tbX+keyW, tbY+tbH)
	txt.WriteString("\nTITLE BLOCK (bottom right of page 1)\n")
	for i, r := range tbRows {
		ry := tbY + float64(i)*tbRowH
		if i > 0 {
			p.f.Line(tbX, ry, tbX+tbW, ry)
		}
		p.f.SetTextColor(90, 90, 90)
		p.text(tbX+1.5, ry+(tbRowH-lh(7.5))/2, keyW-2, 7.5, "B", r.k, "L")
		p.f.SetTextColor(0, 0, 0)
		vx, vw, style := tbX+keyW+1.5, tbW-keyW-3, "B"
		if r.k == "FINAL" {
			// A real tick box: ticking it on the tablet files the part.
			box := tbRowH - 2
			p.f.SetLineWidth(0.4)
			p.f.Rect(vx, ry+1, box, box, "D")
			p.f.SetLineWidth(0.25)
			vx, vw, style = vx+box+2, vw-box-2, ""
		}
		val, _ := p.wrap(r.v, vw, sizeSmall, style, 1)
		v := ""
		if len(val) > 0 {
			v = val[0]
		}
		p.text(vx, ry+(tbRowH-lh(sizeSmall))/2, vw, sizeSmall, style, v, "L")
		fmt.Fprintf(txt, "%s: %s\n", r.k, v)
	}
	fmt.Fprintf(txt, "Grey hint left of the title block: %q\n", hint)
	txt.WriteString("A tick in the FINAL box files this rev as the finished part.\n")

	// ---- Page 2: more views, 2x2. ----
	if viewsPage {
		y := newSheet("More views")
		txt.WriteString("Extra line drawings of the same model (hidden lines dotted), each labelled:\n")
		cols := 2
		rows := (len(s.Views) + cols - 1) / cols
		cellW := (cw - gap) / 2
		cellH := (bottom - y - float64(rows-1)*gap) / float64(max(rows, 2))
		// Orthographic views (front/top/right) are drawn at one common
		// scale, the largest at which every one of them fits its cell, so
		// they read true to size against each other.
		lt := lh(sizeSmall) + 0.5
		common := 0.0
		for _, v := range s.Views {
			if !orthoView(v.Label) || strings.ToLower(filepath.Ext(v.Path)) != ".svg" {
				continue
			}
			if d, err := parseSVGFile(v.Path); err == nil && !d.empty() {
				if sc := fitScale(d, cellW-8, cellH-lt-8); common == 0 || sc < common {
					common = sc
				}
			}
		}
		for i, v := range s.Views {
			cx := x0 + float64(i%cols)*(cellW+gap)
			cy := y + float64(i/cols)*(cellH+gap)
			label := oneLine(v.Label)
			p.text(cx, cy, cellW, sizeSmall, "B", label, "L")
			sc := 0.0
			if orthoView(v.Label) {
				sc = common
			}
			note := p.drawViewAt(v.Path, [4]float64{cx, cy + lt, cellW, cellH - lt}, sc)
			if note != "" {
				fmt.Fprintf(txt, "- %s: (%s)\n", label, note)
			} else {
				fmt.Fprintf(txt, "- %s view\n", label)
			}
		}
	}

	// ---- Next: full summary, then every question, flowing. ----
	y = newSheet("Read from your sketch")
	if summary != "" {
		lines, _ := p.wrap(summary, cw, size, "", 0)
		txt.WriteString("\nREAD FROM YOUR SKETCH\n")
		for _, l := range lines {
			if y+lh(size) > bottom {
				y = newSheet("Read from your sketch (continued)")
				txt.WriteString("\nREAD FROM YOUR SKETCH (continued)\n")
			}
			p.text(x0, y, cw, size, "", l, "L")
			y += lh(size)
			txt.WriteString(l + "\n")
		}
	} else {
		p.f.SetTextColor(90, 90, 90)
		p.text(x0, y, cw, size, "I", "No summary.", "L")
		p.f.SetTextColor(0, 0, 0)
		y += lh(size)
		txt.WriteString("(No summary.)\n")
	}
	y += 4
	const answerPitch, answerLines = 7.5, 2
	answerH := answerPitch*answerLines + 4
	// Keep the heading with the first question (or the "None." line); on a
	// fresh page the section title is the heading.
	first := lh(size)
	if len(qs) > 0 {
		l, _ := p.wrap("Q1. "+qs[0], cw, size, "", 0)
		first = float64(len(l))*lh(size) + answerH
	}
	if y+lh(12)+1+first > bottom {
		y = newSheet("Questions")
	} else {
		p.text(x0, y, cw, 12, "B", "Questions", "L")
		y += lh(12) + 1
	}
	txt.WriteString("\nQUESTIONS\n")
	if len(qs) == 0 {
		msg := "None. Mark up anything that is wrong and sync for the next rev."
		p.f.SetTextColor(90, 90, 90)
		p.text(x0, y, cw, size, "I", msg, "L")
		p.f.SetTextColor(0, 0, 0)
		txt.WriteString("(" + msg + ")\n")
	}
	for i, q := range qs {
		label := fmt.Sprintf("Q%d. ", i+1)
		lines, _ := p.wrap(label+q, cw, size, "", 0)
		if y+float64(len(lines))*lh(size)+answerH > bottom {
			y = newSheet("Questions (continued)")
			txt.WriteString("\nQUESTIONS (continued)\n")
		}
		for _, l := range lines {
			p.text(x0, y, cw, size, "", l, "L")
			y += lh(size)
		}
		// Answer space: faint baselines to write on.
		for k := 1; k <= answerLines; k++ {
			p.rule(x0+6, y+float64(k)*answerPitch, x1, 0.2, 170)
		}
		y += answerH
		fmt.Fprintf(txt, "%s%s\n(answer space)\n", label, q)
	}

	// ---- Last: design notes and redesign. ----
	y = newSheet("Notes & redesign")
	sub := "Write notes or instructions for the next rev. Draw a new or changed shape in Redesign."
	p.f.SetTextColor(90, 90, 90)
	p.text(x0, y, cw, sizeFooter, "", sub, "L")
	p.f.SetTextColor(0, 0, 0)
	y += lh(sizeFooter) + 1.5
	notesH := (bottom - y - gap) * 0.32
	for _, b := range []box{
		{label: "Design notes", x: x0, y: y, w: cw, h: notesH, ruled: true},
		{label: "Redesign", x: x0, y: y + notesH + gap, w: cw, h: bottom - y - notesH - gap, dots: true},
	} {
		p.drawBox(b)
	}
	fmt.Fprintf(txt, "Grey line: %q\n- Design notes: ruled box (write by hand)\n- Redesign: large box with a 5 mm grey dot grid (draw by hand)\n", sub)

	// Footers, now that the page count is known.
	n := len(pages)
	for i := 1; i <= n; i++ {
		p.f.SetPage(i)
		p.f.SetTextColor(110, 110, 110)
		p.text(M, H-M+1, W-2*M, sizeFooter, "", fmt.Sprintf("%s · page %d/%d", sheet, i, n), "R")
		p.f.SetTextColor(0, 0, 0)
	}

	var out strings.Builder
	fmt.Fprintf(&out, "Drawing sheet %q (part %s, rev %s, %s, generated from sketch), %d pages.\n", sheet, name, rev, date.Format("2006-01-02"), n)
	out.WriteString("Every page has a frame and a footer \"" + sheet + " · page n/N\". Everything listed below is print; handwriting or marks on any page are the designer's markup for the next revision.\n")
	for i, t := range pages {
		fmt.Fprintf(&out, "\n=== PAGE %d/%d ===\n%s", i+1, n, t.String())
	}

	b, err := p.finish()
	if err != nil {
		return Doc{}, err
	}
	return Doc{PDF: b, Text: out.String()}, nil
}

func questionLines(s string) []string {
	var out []string
	for _, l := range strings.Split(cleanText(s), "\n") {
		l = strings.TrimSpace(l)
		l = strings.TrimLeft(l, "-*• ")
		l = strings.TrimSpace(l)
		if l != "" {
			out = append(out, strings.Join(strings.Fields(l), " "))
		}
	}
	return out
}

// drawView fits the view into box {x, y, w, h}. It returns "" when the view
// was drawn, or a short reason printed in a placeholder instead.
func orthoView(label string) bool {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "front", "top", "right", "left", "back", "bottom":
		return true
	}
	return false
}

// fitScale is the scale at which d fits a w x h box.
func fitScale(d *svgDrawing, w, h float64) float64 {
	dw, dh := d.MaxX-d.MinX, d.MaxY-d.MinY
	switch {
	case dw <= 0 && dh <= 0:
		return 1
	case dw <= 0:
		return h / dh
	case dh <= 0:
		return w / dw
	}
	return math.Min(w/dw, h/dh)
}

func (p *page) drawView(path string, box [4]float64) string { return p.drawViewAt(path, box, 0) }

// drawViewAt is drawView with a fixed SVG scale (0 = fit the box).
func (p *page) drawViewAt(path string, box [4]float64, scale float64) string {
	x, y, w, h := box[0], box[1], box[2], box[3]
	p.f.SetLineWidth(0.2)
	p.f.SetDrawColor(190, 190, 190)
	p.f.Rect(x, y, w, h, "D")
	p.f.SetDrawColor(0, 0, 0)
	const in = 4.0
	x, y, w, h = x+in, y+in, w-2*in, h-2*in

	reason := ""
	switch ext := strings.ToLower(filepath.Ext(path)); {
	case path == "":
		reason = "no view was rendered"
	case ext == ".svg":
		d, err := parseSVGFile(path)
		switch {
		case err != nil:
			reason = "view could not be read: " + shortErr(err)
		case d.empty():
			reason = "view has no drawable lines"
		default:
			p.drawSVGAt(d, x, y, w, h, scale)
		}
	case ext == ".png", ext == ".jpg", ext == ".jpeg":
		if err := p.drawRaster(path, x, y, w, h); err != nil {
			reason = "view could not be read: " + shortErr(err)
		}
	default:
		reason = fmt.Sprintf("view format %q is not supported", ext)
	}
	if reason != "" {
		p.f.SetTextColor(120, 120, 120)
		p.text(x, y+h/2-lh(12)/2, w, 12, "I", cleanText(reason), "C")
		p.f.SetTextColor(0, 0, 0)
	}
	return reason
}

func shortErr(err error) string {
	s := err.Error()
	if len(s) > 80 {
		s = s[:80] + "..."
	}
	return s
}

func (p *page) drawSVG(d *svgDrawing, x, y, w, h float64) { p.drawSVGAt(d, x, y, w, h, 0) }

// drawSVGAt draws d centred in the box at scale (0 = fit the box).
func (p *page) drawSVGAt(d *svgDrawing, x, y, w, h, scale float64) {
	dw, dh := d.MaxX-d.MinX, d.MaxY-d.MinY
	if scale <= 0 {
		scale = fitScale(d, w, h)
	}
	ox := x + (w-dw*scale)/2 - d.MinX*scale
	oy := y + (h-dh*scale)/2 - d.MinY*scale
	for _, s := range d.Strokes {
		// Darken light strokes a little: grays wash out on e-ink.
		r, g, b := s.R*3/4, s.G*3/4, s.B*3/4
		p.f.SetDrawColor(r, g, b)
		if s.Dashed {
			p.f.SetLineWidth(0.25)
			p.f.SetDashPattern([]float64{1.2, 0.9}, 0)
		} else {
			p.f.SetLineWidth(0.4)
			p.f.SetDashPattern(nil, 0)
		}
		p.f.SetLineCapStyle("round")
		p.f.SetLineJoinStyle("round")
		p.f.MoveTo(ox+s.Pts[0].X*scale, oy+s.Pts[0].Y*scale)
		for _, q := range s.Pts[1:] {
			p.f.LineTo(ox+q.X*scale, oy+q.Y*scale)
		}
		p.f.DrawPath("D")
	}
	p.f.SetDashPattern(nil, 0)
	p.f.SetDrawColor(0, 0, 0)
	p.f.SetLineCapStyle("butt")
}

// drawRaster decodes the image itself (so 16-bit, interlaced or alpha PNGs
// that fpdf rejects still work), flattens it onto white, and embeds it as an
// 8-bit PNG fitted into the box.
func (p *page) drawRaster(path string, x, y, w, h float64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	src, _, err := image.Decode(f)
	if err != nil {
		return err
	}
	bnd := src.Bounds()
	if bnd.Dx() == 0 || bnd.Dy() == 0 {
		return fmt.Errorf("empty image")
	}
	flat := image.NewRGBA(image.Rect(0, 0, bnd.Dx(), bnd.Dy()))
	draw.Draw(flat, flat.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.Draw(flat, flat.Bounds(), src, bnd.Min, draw.Over)
	var buf bytes.Buffer
	if err := png.Encode(&buf, flat); err != nil {
		return err
	}
	opts := fpdf.ImageOptions{ImageType: "PNG", ReadDpi: false}
	p.f.RegisterImageOptionsReader("view:"+path, opts, &buf)
	if err := p.f.Error(); err != nil {
		return err
	}
	iw, ih := float64(bnd.Dx()), float64(bnd.Dy())
	scale := math.Min(w/iw, h/ih)
	dw, dh := iw*scale, ih*scale
	p.f.ImageOptions("view:"+path, x+(w-dw)/2, y+(h-dh)/2, dw, dh, false, opts, 0, "")
	return nil
}
