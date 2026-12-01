"""Known-good fixture: 40 x 22 x 5 mm plate with two M3 clearance holes.

Writes $OUT_DIR/plate.step and $OUT_DIR/plate.svg (isometric hidden-line view).
"""
import os

from build123d import (
    Compound,
    Box,
    Cylinder,
    ExportSVG,
    LineType,
    Pos,
    export_step,
)

OUT = os.environ["OUT_DIR"]
NAME = "plate"

L, W, T = 40.0, 22.0, 5.0
M3_CLEAR = 3.4  # M3 close-fit clearance diameter
PITCH = 30.0  # hole spacing along X

plate = Box(L, W, T)
for x in (-PITCH / 2, PITCH / 2):
    plate -= Pos(x, 0, 0) * Cylinder(M3_CLEAR / 2, T)

assert plate.is_valid
assert abs(plate.bounding_box().size.X - L) < 1e-6

export_step(plate, os.path.join(OUT, f"{NAME}.step"))

visible, hidden = plate.project_to_viewport((60, -80, 70), viewport_up=(0, 0, 1))
scale = 100 / max(*Compound(children=visible).bounding_box().size)
svg = ExportSVG(scale=scale, margin=5)
svg.add_layer("visible", line_weight=0.5)
svg.add_layer("hidden", line_color=(120, 120, 120), line_type=LineType.ISO_DOT)
svg.add_shape(visible, layer="visible")
svg.add_shape(hidden, layer="hidden")
svg.write(os.path.join(OUT, f"{NAME}.svg"))
print(f"volume={plate.volume:.3f}")
