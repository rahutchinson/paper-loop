"""Extra line drawings of a STEP file for the rev sheet's "More views" page.

Usage: python -I views.py <part.step>   (writes into $OUT_DIR)

Writes front.svg, top.svg, right.svg (orthographic, along the axes) and
iso2.svg (isometric from the corner opposite the model script's view), each
with hidden lines dotted. One view failing does not stop the others; the
last stdout line is JSON {"written": [...], "failed": {...}}.
"""
import json
import os
import sys

from build123d import Compound, ExportSVG, LineType, import_step

OUT = os.environ["OUT_DIR"]

# name -> (direction from the part's centre to the eye, viewport up)
VIEWS = [
    ("front", (0, -1, 0), (0, 0, 1)),
    ("top", (0, 0, 1), (0, 1, 0)),
    ("right", (1, 0, 0), (0, 0, 1)),
    ("iso2", (1, 1, 0.7), (0, 0, 1)),
]


def main():
    part = import_step(sys.argv[1])
    bb = part.bounding_box()
    c = bb.center()
    dist = 10 * max(bb.size.X, bb.size.Y, bb.size.Z, 1)
    written, failed = [], {}
    for name, d, up in VIEWS:
        try:
            eye = (c.X + d[0] * dist, c.Y + d[1] * dist, c.Z + d[2] * dist)
            visible, hidden = part.project_to_viewport(eye, viewport_up=up, look_at=(c.X, c.Y, c.Z))
            if name.startswith("iso"):
                size = max(*Compound(children=visible + hidden).bounding_box().size)
            else:
                # Front/top/right share one scale so they compare true to size.
                size = max(bb.size.X, bb.size.Y, bb.size.Z, 1e-6)
            svg = ExportSVG(scale=100 / size, margin=5)
            svg.add_layer("Visible", line_weight=0.5)
            svg.add_layer("Hidden", line_color=(99, 99, 99), line_type=LineType.ISO_DOT)
            svg.add_shape(visible, layer="Visible")
            if hidden:
                svg.add_shape(hidden, layer="Hidden")
            svg.write(os.path.join(OUT, name + ".svg"))
            written.append(name)
        except Exception as e:  # keep going: the other views are still useful
            failed[name] = f"{type(e).__name__}: {e}"
            print(f"view {name}: {failed[name]}", file=sys.stderr)
    print(json.dumps({"written": written, "failed": failed}))
    sys.exit(0 if written else 1)


main()
