package pdf

import (
	"math"
	"strings"
	"testing"
)

func TestParseBuild123dSVG(t *testing.T) {
	d, err := parseSVGFile("testdata/build123d_plate.svg")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Strokes) < 20 {
		t.Fatalf("strokes = %d", len(d.Strokes))
	}
	// The file draws inside viewBox x -24.97..24.97 with scale(1,-1); the
	// geometry spans x -22.6..22.6.
	if math.Abs(d.MinX+22.6) > 0.01 || math.Abs(d.MaxX-22.6) > 0.01 {
		t.Errorf("x range %.3f..%.3f", d.MinX, d.MaxX)
	}
	// y is flipped by the group transform: line y 13.976 ends up at -13.976.
	if math.Abs(d.MinY+13.977) > 0.01 || math.Abs(d.MaxY-13.977) > 0.01 {
		t.Errorf("y range %.3f..%.3f", d.MinY, d.MaxY)
	}
	var dashed, gray int
	for _, s := range d.Strokes {
		if s.Dashed {
			dashed++
		}
		if s.R == 119 {
			gray++
		}
	}
	if dashed == 0 || dashed != gray {
		t.Errorf("hidden layer: dashed %d gray %d", dashed, gray)
	}
}

func TestPathCommands(t *testing.T) {
	polys, err := parsePath("M10,10 h5 v5 H10 z m 20 0 l5-5 5 5 C 40 0 50 0 50 10 S 60 20 60 10 Q 70 0 80 10 T 90 10")
	if err != nil {
		t.Fatal(err)
	}
	if len(polys) != 2 {
		t.Fatalf("subpaths = %d", len(polys))
	}
	sq := polys[0]
	want := []pt{{10, 10}, {15, 10}, {15, 15}, {10, 15}, {10, 10}}
	if len(sq) != len(want) {
		t.Fatalf("square = %v", sq)
	}
	for i := range want {
		if sq[i] != want[i] {
			t.Errorf("square[%d] = %v want %v", i, sq[i], want[i])
		}
	}
	second := polys[1]
	if second[0] != (pt{30, 10}) || second[1] != (pt{35, 5}) || second[2] != (pt{40, 10}) {
		t.Errorf("relative move/implicit lineto wrong: %v", second[:3])
	}
	if last := second[len(second)-1]; math.Abs(last.X-90) > 1e-9 || math.Abs(last.Y-10) > 1e-9 {
		t.Errorf("end = %v", last)
	}
}

func TestArc(t *testing.T) {
	// Half circle radius 10 from (0,0) to (20,0), sweep=1: passes through (10,10)
	// in SVG's y-down space.
	polys, err := parsePath("M0 0 A10 10 0 0 1 20 0")
	if err != nil {
		t.Fatal(err)
	}
	p := polys[0]
	end := p[len(p)-1]
	if end != (pt{20, 0}) {
		t.Errorf("arc end = %v", end)
	}
	minY := 0.0
	for _, q := range p {
		if d := math.Hypot(q.X-10, q.Y); math.Abs(d-10) > 1e-6 {
			t.Fatalf("point %v off circle (r=%.4f)", q, d)
		}
		minY = math.Min(minY, q.Y)
	}
	if math.Abs(minY+10) > 0.2 {
		t.Errorf("sweep direction wrong, min y %.3f", minY)
	}
	// Compact flags and radii too small get scaled up.
	polys, err = parsePath("M0 0a1 1 0 0120 0")
	if err != nil {
		t.Fatal(err)
	}
	if end := polys[0][len(polys[0])-1]; end != (pt{20, 0}) {
		t.Errorf("compact arc end %v", end)
	}
}

func TestShapesAndTransforms(t *testing.T) {
	svg := `<?xml version="1.0"?>
<svg xmlns="http://www.w3.org/2000/svg" width="100mm" height="50mm">
  <defs><path d="M 0 0 L 1000 1000"/></defs>
  <g transform="translate(10, 20) scale(2)">
    <rect x="0" y="0" width="5" height="5" style="stroke: #ff0000"/>
    <circle cx="10" cy="10" r="1" stroke="none"/>
    <polygon points="0,0 1,0 1,1"/>
  </g>
  <g transform="rotate(90)"><line x1="0" y1="0" x2="10" y2="0"/></g>
  <line transform="matrix(1 0 0 1 100 0)" x1="0" y1="0" x2="1" y2="0" stroke-dasharray="2,2"/>
  <text>ignored</text>
</svg>`
	d, err := parseSVG(strings.NewReader(svg))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Strokes) != 4 {
		t.Fatalf("strokes = %d", len(d.Strokes))
	}
	rect := d.Strokes[0]
	if rect.R != 255 || rect.Pts[2] != (pt{20, 30}) {
		t.Errorf("rect = %+v", rect)
	}
	if poly := d.Strokes[1]; len(poly.Pts) != 4 || poly.Pts[3] != poly.Pts[0] {
		t.Errorf("polygon not closed: %v", poly.Pts)
	}
	rot := d.Strokes[2].Pts[1]
	if math.Abs(rot.X) > 1e-9 || math.Abs(rot.Y-10) > 1e-9 {
		t.Errorf("rotate: %v", rot)
	}
	if !d.Strokes[3].Dashed || d.Strokes[3].Pts[1] != (pt{101, 0}) {
		t.Errorf("matrix/dash: %+v", d.Strokes[3])
	}
	if d.MaxX != 101 || d.MinY != 0 || d.MaxY != 30 {
		t.Errorf("bbox %v %v %v %v", d.MinX, d.MinY, d.MaxX, d.MaxY)
	}
}

func TestSVGErrors(t *testing.T) {
	for _, bad := range []string{
		`<notsvg/>`,
		`<svg><path d="L 1 1"/></svg>`,
		`<svg><path d="M 1"/></svg>`,
		`<svg><g transform="wobble(1)"><line x2="1"/></g></svg>`,
		`<svg><path d="M0 0 A 1 1 0 2 1 3 3"/></svg>`,
	} {
		if _, err := parseSVG(strings.NewReader(bad)); err == nil {
			t.Errorf("expected error for %s", bad)
		}
	}
}

func TestColorsAndNumbers(t *testing.T) {
	for in, want := range map[string][3]int{"rgb(119,119,119)": {119, 119, 119}, "#0f0": {0, 255, 0}, "#123456": {0x12, 0x34, 0x56}, "gray": {128, 128, 128}, "weird": {0, 0, 0}, "rgb(100%,0%,50%)": {255, 0, 127}} {
		r, g, b := parseColor(in)
		if [3]int{r, g, b} != want {
			t.Errorf("parseColor(%q) = %v", in, [3]int{r, g, b})
		}
	}
	ns, err := parseNumbers("1-2.5.5e1,3E-1 -.5")
	if err != nil {
		t.Fatal(err)
	}
	want := []float64{1, -2.5, 5, 0.3, -0.5}
	for i := range want {
		if math.Abs(ns[i]-want[i]) > 1e-12 {
			t.Errorf("numbers = %v", ns)
		}
	}
}

func TestCleanText(t *testing.T) {
	if got := cleanText("a\tb\r\nc 🙂 “q” — Ø ⌀5 ≥ 3"); got != "a b\nc  “q” — Ø Ø5 >= 3" {
		t.Errorf("cleanText = %q", got)
	}
	if got := encode1252("€ é “"); got != "\x80 \xe9 \x93" {
		t.Errorf("encode1252 = %q", got)
	}
}
