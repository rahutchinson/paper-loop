package pdf

import (
	"fmt"
	"strings"
	"time"
)

// TemplateName is the visible name the new-sketch template is uploaded as.
const TemplateName = "New sketch template"

// Dot grid: 5 mm pitch, small grey dots that show on e-ink without
// competing with ink.
const (
	dotPitch = 5.0
	dotR     = 0.3
	dotGray  = 150
)

// box is a labelled rectangle on a template page.
type box struct {
	label string
	x, y  float64
	w, h  float64
	dots  bool // dot grid inside (a drawing box)
	ruled bool // faint writing lines inside
}

// SketchTemplate builds the three-page sheet you duplicate into /Sketches
// to start a part: page 1 is the brief (labelled information boxes) and a
// dot-grid "Main view"; pages 2 and 3 are dot-grid drawing room ("Other
// views", "Details & sections", "More room") and a small "Notes" box.
// Doc.Text describes every printed label so handwriting can be told apart.
func SketchTemplate(opt Options) (Doc, error) {
	opt = opt.norm()
	p := newPage(opt, TemplateName, time.Time{})
	W, H, M := p.W, p.H, p.M
	inner := W - 2*M
	gap := 2.5
	const pages = 3

	var txt strings.Builder
	txt.WriteString("New-part sketch template (3 pages), printed by paper-loop. Everything printed is layout, not geometry: page headers, box outlines, the small grey box labels listed below, the page footers and a 5 mm grey dot grid inside the drawing boxes. Handwriting in the information boxes is the design brief; drawings in the drawing boxes are the part.\n")

	header := func(n int, title string) float64 {
		y := M
		p.text(M, y, inner, 18, "B", title, "L")
		p.f.SetTextColor(110, 110, 110)
		p.text(M, y+(lh(18)-lh(sizeFooter))/2, inner, sizeFooter, "", fmt.Sprintf("sketch template - page %d of %d", n, pages), "R")
		p.f.SetTextColor(0, 0, 0)
		y += lh(18) + 1
		p.rule(M, y, W-M, 0.4, 0)
		return y + gap
	}
	footer := func(s string) float64 {
		top := H - M - lh(sizeFooter)
		p.f.SetTextColor(110, 110, 110)
		p.text(M, top, inner, sizeFooter, "", s, "L")
		p.f.SetTextColor(0, 0, 0)
		return top - gap
	}
	describe := func(n int, title string, boxes []box) {
		fmt.Fprintf(&txt, "\nPAGE %d: %q\n", n, title)
		for _, b := range boxes {
			kind := "information box (write by hand)"
			switch {
			case b.dots:
				kind = "dot-grid drawing box"
			case b.ruled:
				kind = "ruled notes box"
			}
			fmt.Fprintf(&txt, "- %s: %s\n", b.label, kind)
		}
	}

	// Page 1: the brief and the main view.
	y := header(1, "New part")
	hint := "Dimensions in mm unless marked. Duplicate this file into /Sketches, rename it to the part name, draw, sync."
	bottom := footer(hint)
	half := (inner - gap) / 2
	rowH := 13.0
	info := []box{
		{label: "Part name", x: M, y: y, w: inner*0.7 - gap/2, h: 11},
		{label: "Quantity", x: M + inner*0.7 + gap/2, y: y, w: inner*0.3 - gap/2, h: 11},
	}
	y += 11 + gap
	info = append(info,
		box{label: "What it's for / where it goes", x: M, y: y, w: inner, h: rowH},
		box{label: "Mates with / fits around (measured sizes)", x: M, y: y + rowH + gap, w: inner, h: rowH + 4},
	)
	y += 2*rowH + 4 + 2*gap
	info = append(info,
		box{label: "Material & printer", x: M, y: y, w: half, h: 17},
		box{label: "Must-haves / constraints", x: M + half + gap, y: y, w: half, h: 17},
	)
	y += 17 + gap
	page1 := append(info, box{label: "Main view", x: M, y: y, w: inner, h: bottom - y, dots: true})
	for _, b := range page1 {
		p.drawBox(b)
	}
	describe(1, "New part", page1)
	fmt.Fprintf(&txt, "Printed hint at the bottom of page 1: %q\n", hint)

	// Page 2: other views and details.
	p.f.AddPage()
	y = header(2, "Other views")
	bottom = footer("Label each view (FRONT / TOP / SIDE, SECTION A-A). Write dimensions on the drawing.")
	avail := bottom - y - gap
	h1 := avail * 0.6
	page2 := []box{
		{label: "Other views (front / top / side)", x: M, y: y, w: inner, h: h1, dots: true},
		{label: "Details & sections", x: M, y: y + h1 + gap, w: inner, h: avail - h1, dots: true},
	}
	for _, b := range page2 {
		p.drawBox(b)
	}
	describe(2, "Other views", page2)

	// Page 3: more room and notes.
	p.f.AddPage()
	y = header(3, "More room")
	bottom = footer("Anything here is part of the same part unless it says otherwise.")
	notesH := 36.0
	page3 := []box{
		{label: "More room", x: M, y: y, w: inner, h: bottom - y - gap - notesH, dots: true},
		{label: "Notes", x: M, y: bottom - notesH, w: inner, h: notesH, ruled: true},
	}
	for _, b := range page3 {
		p.drawBox(b)
	}
	describe(3, "More room", page3)
	txt.WriteString("\nThe dots are a 5 mm grid: they help judge proportions, but written dimensions always win.\n")

	b, err := p.finish()
	if err != nil {
		return Doc{}, err
	}
	return Doc{PDF: b, Text: txt.String()}, nil
}

// drawBox draws a labelled box: the label small and grey in the top-left
// corner, then (for drawing boxes) a dot grid below the label row.
func (p *page) drawBox(b box) {
	p.f.SetLineWidth(0.35)
	p.f.SetDrawColor(60, 60, 60)
	p.f.Rect(b.x, b.y, b.w, b.h, "D")
	p.f.SetDrawColor(0, 0, 0)
	const ls = 7.5
	p.f.SetTextColor(100, 100, 100)
	p.text(b.x+1.5, b.y+0.8, b.w-3, ls, "B", b.label, "L")
	p.f.SetTextColor(0, 0, 0)
	labelBottom := b.y + 0.8 + lh(ls)

	switch {
	case b.dots:
		nx := int((b.w - 2) / dotPitch)
		ny := int((b.h - 2) / dotPitch)
		x0 := b.x + (b.w-float64(nx)*dotPitch)/2
		y0 := b.y + (b.h-float64(ny)*dotPitch)/2
		p.f.SetFillColor(dotGray, dotGray, dotGray)
		for j := 0; j <= ny; j++ {
			dy := y0 + float64(j)*dotPitch
			if dy < labelBottom+1 {
				continue // keep the label row clear
			}
			for i := 0; i <= nx; i++ {
				dx := x0 + float64(i)*dotPitch
				p.f.Circle(dx, dy, dotR, "F")
			}
		}
		p.f.SetFillColor(255, 255, 255)
	case b.ruled:
		for ly := labelBottom + 7; ly < b.y+b.h-2; ly += 7 {
			p.rule(b.x+3, ly, b.x+b.w-3, 0.2, 190)
		}
	}
}
