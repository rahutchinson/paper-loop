package pdf

import (
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
)

// This file is a small SVG-to-polyline flattener, enough for the line
// drawings build123d's ExportSVG writes (<g transform>, <line>, <path> with
// M/L/H/V/C/S/Q/T/A/Z, plus <polyline>, <polygon>, <rect>, <circle>,
// <ellipse>). fpdf's own SVGBasicParse only reads top-level <path> elements
// with unitless width/height, which build123d output never is.

type pt struct{ X, Y float64 }

// mat is an affine transform [a c e; b d f; 0 0 1] as in SVG matrix(a,b,c,d,e,f).
type mat struct{ a, b, c, d, e, f float64 }

var identity = mat{1, 0, 0, 1, 0, 0}

func (m mat) mul(n mat) mat { // m then n applied inside m: m*n
	return mat{
		a: m.a*n.a + m.c*n.b,
		b: m.b*n.a + m.d*n.b,
		c: m.a*n.c + m.c*n.d,
		d: m.b*n.c + m.d*n.d,
		e: m.a*n.e + m.c*n.f + m.e,
		f: m.b*n.e + m.d*n.f + m.f,
	}
}

func (m mat) apply(p pt) pt {
	return pt{m.a*p.X + m.c*p.Y + m.e, m.b*p.X + m.d*p.Y + m.f}
}

// svgStroke is one drawable polyline with its resolved style.
type svgStroke struct {
	Pts     []pt
	R, G, B int
	Dashed  bool
}

type svgDrawing struct {
	Strokes                []svgStroke
	MinX, MinY, MaxX, MaxY float64
}

func (d *svgDrawing) empty() bool { return len(d.Strokes) == 0 }

type svgStyle struct {
	m       mat
	stroke  string // raw stroke value ("" = inherit default black)
	dash    bool
	visible bool
}

// parseSVGFile flattens an SVG file into polylines in user space.
func parseSVGFile(path string) (*svgDrawing, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseSVG(f)
}

func parseSVG(r io.Reader) (*svgDrawing, error) {
	dec := xml.NewDecoder(r)
	dec.Strict = false
	out := &svgDrawing{MinX: math.Inf(1), MinY: math.Inf(1), MaxX: math.Inf(-1), MaxY: math.Inf(-1)}
	stack := []svgStyle{{m: identity, visible: true}}
	sawSVG := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("svg: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			cur := stack[len(stack)-1]
			attrs := attrMap(t.Attr)
			if v, ok := attrs["transform"]; ok {
				tm, err := parseTransform(v)
				if err != nil {
					return nil, err
				}
				cur.m = cur.m.mul(tm)
			}
			if v, ok := attrs["stroke"]; ok {
				cur.stroke = strings.TrimSpace(v)
			}
			if v, ok := attrs["stroke-dasharray"]; ok {
				v = strings.TrimSpace(v)
				cur.dash = v != "" && v != "none"
			}
			if v := attrs["display"]; v == "none" {
				cur.visible = false
			}
			if v := attrs["visibility"]; v == "hidden" {
				cur.visible = false
			}
			name := t.Name.Local
			if name == "svg" {
				sawSVG = true
			}
			switch name {
			case "defs", "clipPath", "mask", "symbol", "marker", "pattern", "title", "desc", "metadata", "style", "text":
				cur.visible = false
			}
			stack = append(stack, cur)
			if !cur.visible {
				continue
			}
			polys, err := shapePolylines(name, attrs)
			if err != nil {
				return nil, err
			}
			if len(polys) == 0 || cur.stroke == "none" {
				continue
			}
			rr, gg, bb := parseColor(cur.stroke)
			for _, poly := range polys {
				if len(poly) < 2 {
					continue
				}
				s := svgStroke{R: rr, G: gg, B: bb, Dashed: cur.dash}
				for _, p := range poly {
					q := cur.m.apply(p)
					s.Pts = append(s.Pts, q)
					out.MinX = math.Min(out.MinX, q.X)
					out.MinY = math.Min(out.MinY, q.Y)
					out.MaxX = math.Max(out.MaxX, q.X)
					out.MaxY = math.Max(out.MaxY, q.Y)
				}
				out.Strokes = append(out.Strokes, s)
			}
		case xml.EndElement:
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	if !sawSVG {
		return nil, fmt.Errorf("svg: no <svg> root element")
	}
	return out, nil
}

func attrMap(attrs []xml.Attr) map[string]string {
	m := make(map[string]string, len(attrs))
	for _, a := range attrs {
		m[a.Name.Local] = a.Value
	}
	// Inline style="stroke:...;stroke-dasharray:..." overrides attributes.
	if st, ok := m["style"]; ok {
		for _, decl := range strings.Split(st, ";") {
			k, v, ok := strings.Cut(decl, ":")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			switch k {
			case "stroke", "stroke-dasharray", "display", "visibility":
				m[k] = strings.TrimSpace(v)
			}
		}
	}
	return m
}

func num(attrs map[string]string, k string) float64 {
	v := strings.TrimSpace(attrs[k])
	v = strings.TrimRight(v, "abcdefghijklmnopqrstuvwxyz%")
	f, _ := strconv.ParseFloat(v, 64)
	return f
}

// shapePolylines converts one element into polylines in its local space.
func shapePolylines(name string, a map[string]string) ([][]pt, error) {
	switch name {
	case "line":
		return [][]pt{{{num(a, "x1"), num(a, "y1")}, {num(a, "x2"), num(a, "y2")}}}, nil
	case "polyline", "polygon":
		ns, err := parseNumbers(a["points"])
		if err != nil {
			return nil, fmt.Errorf("svg %s points: %w", name, err)
		}
		var poly []pt
		for i := 0; i+1 < len(ns); i += 2 {
			poly = append(poly, pt{ns[i], ns[i+1]})
		}
		if name == "polygon" && len(poly) > 2 {
			poly = append(poly, poly[0])
		}
		return [][]pt{poly}, nil
	case "rect":
		x, y, w, h := num(a, "x"), num(a, "y"), num(a, "width"), num(a, "height")
		if w <= 0 || h <= 0 {
			return nil, nil
		}
		return [][]pt{{{x, y}, {x + w, y}, {x + w, y + h}, {x, y + h}, {x, y}}}, nil
	case "circle":
		r := num(a, "r")
		if r <= 0 {
			return nil, nil
		}
		return [][]pt{ellipsePoly(num(a, "cx"), num(a, "cy"), r, r)}, nil
	case "ellipse":
		rx, ry := num(a, "rx"), num(a, "ry")
		if rx <= 0 || ry <= 0 {
			return nil, nil
		}
		return [][]pt{ellipsePoly(num(a, "cx"), num(a, "cy"), rx, ry)}, nil
	case "path":
		return parsePath(a["d"])
	}
	return nil, nil
}

func ellipsePoly(cx, cy, rx, ry float64) []pt {
	const n = 48
	out := make([]pt, 0, n+1)
	for i := 0; i <= n; i++ {
		t := 2 * math.Pi * float64(i) / n
		out = append(out, pt{cx + rx*math.Cos(t), cy + ry*math.Sin(t)})
	}
	return out
}

// parseNumbers reads an SVG number list ("1,2 -3.5e2.5" style).
func parseNumbers(s string) ([]float64, error) {
	var out []float64
	sc := numScanner{s: s}
	for {
		sc.skipSep()
		if sc.done() {
			return out, nil
		}
		v, err := sc.number()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
}

type numScanner struct {
	s string
	i int
}

func (n *numScanner) done() bool { return n.i >= len(n.s) }

func (n *numScanner) skipSep() {
	for n.i < len(n.s) {
		switch n.s[n.i] {
		case ' ', '\t', '\n', '\r', ',':
			n.i++
		default:
			return
		}
	}
}

func (n *numScanner) number() (float64, error) {
	n.skipSep()
	start := n.i
	if n.i < len(n.s) && (n.s[n.i] == '-' || n.s[n.i] == '+') {
		n.i++
	}
	dot, digits := false, false
	for n.i < len(n.s) {
		c := n.s[n.i]
		if c >= '0' && c <= '9' {
			digits = true
			n.i++
		} else if c == '.' && !dot {
			dot = true
			n.i++
		} else {
			break
		}
	}
	if digits && n.i < len(n.s) && (n.s[n.i] == 'e' || n.s[n.i] == 'E') {
		j := n.i + 1
		if j < len(n.s) && (n.s[j] == '-' || n.s[j] == '+') {
			j++
		}
		k := j
		for k < len(n.s) && n.s[k] >= '0' && n.s[k] <= '9' {
			k++
		}
		if k > j {
			n.i = k
		}
	}
	if !digits {
		return 0, fmt.Errorf("expected number at %d in %q", start, abbreviate(n.s, 40))
	}
	return strconv.ParseFloat(n.s[start:n.i], 64)
}

// flag reads an arc flag, which may be written without separators ("0 01").
func (n *numScanner) flag() (bool, error) {
	n.skipSep()
	if n.done() {
		return false, fmt.Errorf("expected arc flag")
	}
	c := n.s[n.i]
	if c != '0' && c != '1' {
		return false, fmt.Errorf("bad arc flag %q", c)
	}
	n.i++
	return c == '1', nil
}

func abbreviate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

const curveSteps = 16

// parsePath flattens path data into polylines (one per subpath).
func parsePath(d string) ([][]pt, error) {
	sc := &numScanner{s: d}
	var polys [][]pt
	var cur []pt
	var p, start, lastCtl pt
	var lastCmd byte
	flush := func() {
		if len(cur) > 1 {
			polys = append(polys, cur)
		}
		cur = nil
	}
	lineTo := func(q pt) {
		if len(cur) == 0 {
			cur = append(cur, p)
		}
		cur = append(cur, q)
		p = q
	}
	var cmd byte
	for {
		sc.skipSep()
		if sc.done() {
			break
		}
		c := sc.s[sc.i]
		if isCmd(c) {
			if cmd == 0 && c != 'M' && c != 'm' {
				return nil, fmt.Errorf("svg path: must start with M, got %q", c)
			}
			cmd = c
			sc.i++
		} else if cmd == 0 {
			return nil, fmt.Errorf("svg path: expected command at %d in %q", sc.i, abbreviate(d, 40))
		} else if cmd == 'M' {
			cmd = 'L' // implicit lineto after moveto
		} else if cmd == 'm' {
			cmd = 'l'
		} else if cmd == 'Z' || cmd == 'z' {
			return nil, fmt.Errorf("svg path: number after Z at %d", sc.i)
		}
		rel := cmd >= 'a'
		up := cmd &^ 0x20
		base := pt{}
		if rel {
			base = p
		}
		read := func(k int) ([]float64, error) {
			vs := make([]float64, k)
			for i := range vs {
				v, err := sc.number()
				if err != nil {
					return nil, fmt.Errorf("svg path %c: %w", cmd, err)
				}
				vs[i] = v
			}
			return vs, nil
		}
		switch up {
		case 'M':
			v, err := read(2)
			if err != nil {
				return nil, err
			}
			flush()
			p = pt{base.X + v[0], base.Y + v[1]}
			start = p
		case 'L':
			v, err := read(2)
			if err != nil {
				return nil, err
			}
			lineTo(pt{base.X + v[0], base.Y + v[1]})
		case 'H':
			v, err := read(1)
			if err != nil {
				return nil, err
			}
			x := v[0]
			if rel {
				x += p.X
			}
			lineTo(pt{x, p.Y})
		case 'V':
			v, err := read(1)
			if err != nil {
				return nil, err
			}
			y := v[0]
			if rel {
				y += p.Y
			}
			lineTo(pt{p.X, y})
		case 'C', 'S':
			var c1 pt
			var rest []float64
			var err error
			if up == 'C' {
				var v []float64
				if v, err = read(6); err != nil {
					return nil, err
				}
				c1 = pt{base.X + v[0], base.Y + v[1]}
				rest = v[2:]
			} else {
				if rest, err = read(4); err != nil {
					return nil, err
				}
				c1 = p
				if lu := lastCmd &^ 0x20; lu == 'C' || lu == 'S' {
					c1 = pt{2*p.X - lastCtl.X, 2*p.Y - lastCtl.Y}
				}
			}
			c2 := pt{base.X + rest[0], base.Y + rest[1]}
			e := pt{base.X + rest[2], base.Y + rest[3]}
			p0 := p
			for i := 1; i <= curveSteps; i++ {
				t := float64(i) / curveSteps
				mt := 1 - t
				lineTo(pt{
					mt*mt*mt*p0.X + 3*mt*mt*t*c1.X + 3*mt*t*t*c2.X + t*t*t*e.X,
					mt*mt*mt*p0.Y + 3*mt*mt*t*c1.Y + 3*mt*t*t*c2.Y + t*t*t*e.Y,
				})
			}
			lastCtl = c2
		case 'Q', 'T':
			var c1, e pt
			if up == 'Q' {
				v, err := read(4)
				if err != nil {
					return nil, err
				}
				c1 = pt{base.X + v[0], base.Y + v[1]}
				e = pt{base.X + v[2], base.Y + v[3]}
			} else {
				v, err := read(2)
				if err != nil {
					return nil, err
				}
				c1 = p
				if lu := lastCmd &^ 0x20; lu == 'Q' || lu == 'T' {
					c1 = pt{2*p.X - lastCtl.X, 2*p.Y - lastCtl.Y}
				}
				e = pt{base.X + v[0], base.Y + v[1]}
			}
			p0 := p
			for i := 1; i <= curveSteps; i++ {
				t := float64(i) / curveSteps
				mt := 1 - t
				lineTo(pt{
					mt*mt*p0.X + 2*mt*t*c1.X + t*t*e.X,
					mt*mt*p0.Y + 2*mt*t*c1.Y + t*t*e.Y,
				})
			}
			lastCtl = c1
		case 'A':
			v, err := read(3)
			if err != nil {
				return nil, err
			}
			large, err := sc.flag()
			if err != nil {
				return nil, err
			}
			sweep, err := sc.flag()
			if err != nil {
				return nil, err
			}
			e, err := read(2)
			if err != nil {
				return nil, err
			}
			end := pt{base.X + e[0], base.Y + e[1]}
			for _, q := range arcPoints(p, end, v[0], v[1], v[2], large, sweep) {
				lineTo(q)
			}
		case 'Z':
			if len(cur) > 0 {
				lineTo(start)
			}
			flush()
			p = start
		}
		lastCmd = cmd
	}
	flush()
	return polys, nil
}

func isCmd(c byte) bool {
	return strings.IndexByte("MmLlHhVvCcSsQqTtAaZz", c) >= 0
}

// arcPoints flattens an SVG elliptical arc (endpoint parameterization, per
// SVG 1.1 appendix F.6) into points after p0, ending exactly at p1.
func arcPoints(p0, p1 pt, rx, ry, phiDeg float64, large, sweep bool) []pt {
	if p0 == p1 {
		return nil
	}
	rx, ry = math.Abs(rx), math.Abs(ry)
	if rx == 0 || ry == 0 {
		return []pt{p1}
	}
	phi := phiDeg * math.Pi / 180
	cosP, sinP := math.Cos(phi), math.Sin(phi)
	dx, dy := (p0.X-p1.X)/2, (p0.Y-p1.Y)/2
	x1 := cosP*dx + sinP*dy
	y1 := -sinP*dx + cosP*dy
	lam := x1*x1/(rx*rx) + y1*y1/(ry*ry)
	if lam > 1 {
		s := math.Sqrt(lam)
		rx, ry = rx*s, ry*s
	}
	num := rx*rx*ry*ry - rx*rx*y1*y1 - ry*ry*x1*x1
	den := rx*rx*y1*y1 + ry*ry*x1*x1
	co := 0.0
	if den != 0 && num > 0 {
		co = math.Sqrt(num / den)
	}
	if large == sweep {
		co = -co
	}
	cx1 := co * rx * y1 / ry
	cy1 := -co * ry * x1 / rx
	cx := cosP*cx1 - sinP*cy1 + (p0.X+p1.X)/2
	cy := sinP*cx1 + cosP*cy1 + (p0.Y+p1.Y)/2
	ang := func(ux, uy, vx, vy float64) float64 {
		return math.Atan2(ux*vy-uy*vx, ux*vx+uy*vy)
	}
	t1 := ang(1, 0, (x1-cx1)/rx, (y1-cy1)/ry)
	dt := ang((x1-cx1)/rx, (y1-cy1)/ry, (-x1-cx1)/rx, (-y1-cy1)/ry)
	if !sweep && dt > 0 {
		dt -= 2 * math.Pi
	} else if sweep && dt < 0 {
		dt += 2 * math.Pi
	}
	n := int(math.Ceil(math.Abs(dt) / (math.Pi / 24)))
	if n < 2 {
		n = 2
	}
	out := make([]pt, 0, n)
	for i := 1; i < n; i++ {
		t := t1 + dt*float64(i)/float64(n)
		x, y := rx*math.Cos(t), ry*math.Sin(t)
		out = append(out, pt{cosP*x - sinP*y + cx, sinP*x + cosP*y + cy})
	}
	return append(out, p1)
}

// parseTransform reads an SVG transform list.
func parseTransform(s string) (mat, error) {
	m := identity
	rest := strings.TrimSpace(s)
	for rest != "" {
		open := strings.IndexByte(rest, '(')
		close := strings.IndexByte(rest, ')')
		if open < 0 || close < open {
			return m, fmt.Errorf("svg transform: cannot parse %q", s)
		}
		name := strings.TrimSpace(strings.Trim(rest[:open], " ,"))
		args, err := parseNumbers(rest[open+1 : close])
		if err != nil {
			return m, fmt.Errorf("svg transform %s: %w", name, err)
		}
		arg := func(i int, def float64) float64 {
			if i < len(args) {
				return args[i]
			}
			return def
		}
		var t mat
		switch name {
		case "matrix":
			if len(args) != 6 {
				return m, fmt.Errorf("svg transform: matrix needs 6 numbers")
			}
			t = mat{args[0], args[1], args[2], args[3], args[4], args[5]}
		case "translate":
			t = mat{1, 0, 0, 1, arg(0, 0), arg(1, 0)}
		case "scale":
			sx := arg(0, 1)
			t = mat{sx, 0, 0, arg(1, sx), 0, 0}
		case "rotate":
			a := arg(0, 0) * math.Pi / 180
			r := mat{math.Cos(a), math.Sin(a), -math.Sin(a), math.Cos(a), 0, 0}
			cx, cy := arg(1, 0), arg(2, 0)
			t = mat{1, 0, 0, 1, cx, cy}.mul(r).mul(mat{1, 0, 0, 1, -cx, -cy})
		case "skewX":
			t = mat{1, 0, math.Tan(arg(0, 0) * math.Pi / 180), 1, 0, 0}
		case "skewY":
			t = mat{1, math.Tan(arg(0, 0) * math.Pi / 180), 0, 1, 0, 0}
		default:
			return m, fmt.Errorf("svg transform: unknown %q", name)
		}
		m = m.mul(t)
		rest = strings.TrimSpace(rest[close+1:])
		rest = strings.TrimLeft(rest, ", ")
	}
	return m, nil
}

var namedColors = map[string][3]int{
	"black": {0, 0, 0}, "white": {255, 255, 255}, "gray": {128, 128, 128}, "grey": {128, 128, 128},
	"red": {255, 0, 0}, "green": {0, 128, 0}, "blue": {0, 0, 255}, "darkgray": {169, 169, 169},
	"lightgray": {211, 211, 211}, "silver": {192, 192, 192},
}

// parseColor reads rgb(r,g,b), #rgb, #rrggbb or a few names; default black.
func parseColor(s string) (int, int, int) {
	s = strings.ToLower(strings.TrimSpace(s))
	if c, ok := namedColors[s]; ok {
		return c[0], c[1], c[2]
	}
	if strings.HasPrefix(s, "rgb(") && strings.HasSuffix(s, ")") {
		parts := strings.Split(s[4:len(s)-1], ",")
		if len(parts) == 3 {
			var v [3]int
			for i, p := range parts {
				p = strings.TrimSpace(p)
				if strings.HasSuffix(p, "%") {
					f, _ := strconv.ParseFloat(strings.TrimSuffix(p, "%"), 64)
					v[i] = int(math.Round(f * 2.55))
				} else {
					f, _ := strconv.ParseFloat(p, 64)
					v[i] = int(f)
				}
				v[i] = max(0, min(255, v[i]))
			}
			return v[0], v[1], v[2]
		}
	}
	if strings.HasPrefix(s, "#") {
		h := s[1:]
		if len(h) == 3 {
			h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
		}
		if len(h) == 6 {
			if n, err := strconv.ParseUint(h, 16, 32); err == nil {
				return int(n >> 16 & 0xff), int(n >> 8 & 0xff), int(n & 0xff)
			}
		}
	}
	return 0, 0, 0
}
