from build123d import *
import os, sys, json, math

PART_NAME = "kettle_scale_stand"

PARAMS = {
    "a_size": 172.0,        # READ kettle base A square side
    "a_height": 25.0,       # READ kettle base A height
    "b_width": 130.0,       # READ scale B width
    "b_depth": 160.0,       # READ scale B depth
    "b_height": 33.0,       # READ scale B height
    "pocket_clear": 1.0,    # ASSUMED clearance per side around A
    "wall": 4.0,            # ASSUMED tray wall thickness
    "top_t": 4.0,           # ASSUMED tray floor thickness
    "lip_h": 8.0,           # ASSUMED tray lip height above floor
    "b_clear_z": 5.0,       # READ headroom above scale B (confirmed 'that works')
    "leg_w": 10.0,          # ASSUMED side leg thickness
    "cord_w": 30.0,         # READ cord notch width, back centre (confirmed 'as modelled is good')
    "corner_r": 3.0,        # ASSUMED outer vertical corner fillet ('smoother')
    "tunnel_r": 10.0,       # ASSUMED tunnel ceiling corner fillet (pen arcs on sketch)
    "top_outer_r": 1.5,     # ASSUMED outer top perimeter fillet ('more fillets')
    "rim_r": 1.0,           # ASSUMED inner lip rim fillet ('more fillets')
    "opening_r": 2.0,       # ASSUMED tunnel opening edge fillet, front/back ('more fillets')
}
P = PARAMS

pocket = P["a_size"] + 2 * P["pocket_clear"]
W = pocket + 2 * P["wall"]
hw = W / 2
leg_h = P["b_height"] + P["b_clear_z"]
tray_h = P["top_t"] + P["lip_h"]
total_h = leg_h + tray_h
clear_w = W - 2 * P["leg_w"]
TOL = 1e-3


def as_part(s):
    return s if isinstance(s, Part) else Part(s.wrapped)


def try_fillet(shape, edges, r, label):
    if len(edges) == 0:
        print("fillet '%s': no edges selected, skipped" % label, file=sys.stderr)
        return shape
    try:
        res = as_part(fillet(edges, r))
        if res.is_valid and len(res.solids()) == 1 and res.volume < shape.volume:
            return res
        print("fillet '%s': result rejected, skipped" % label, file=sys.stderr)
    except Exception as ex:
        print("fillet '%s' failed (%s), skipped" % (label, ex), file=sys.stderr)
    return shape


# rounded outer envelope: vertical corners, then outer top perimeter
body = Pos(0, 0, total_h / 2) * Box(W, W, total_h)
body = fillet(body.edges().filter_by(Axis.Z), P["corner_r"])
body = fillet(body.edges().group_by(Axis.Z)[-1], P["top_outer_r"])

# tunnel under the tray, ceiling corners rounded (cutter fillet -> concave fillet in part)
tunnel = Pos(0, 0, (leg_h - 1) / 2) * Box(clear_w, W + 2, leg_h + 1)
tunnel = fillet(tunnel.edges().filter_by(Axis.Y).group_by(Axis.Z)[-1], P["tunnel_r"])

# square pocket for kettle base (corners kept square to fit the square base)
z0 = leg_h + P["top_t"]
cut_h = P["lip_h"] + 1
pocket_cut = Pos(0, 0, z0 + cut_h / 2) * Box(pocket, pocket, cut_h)

part = as_part(body - tunnel - pocket_cut)

# round the inner rim of the lip
def is_rim(e):
    bb = e.bounding_box()
    if bb.min.Z < total_h - TOL:
        return False
    m = max(abs(bb.min.X), abs(bb.max.X), abs(bb.min.Y), abs(bb.max.Y))
    return m <= pocket / 2 + TOL

part = try_fillet(part, part.edges().filter_by(is_rim), P["rim_r"], "lip rim")

# round the tunnel opening edges on the front and back faces
def is_opening(e):
    bb = e.bounding_box()
    on_face = (bb.min.Y > hw - TOL) or (bb.max.Y < -hw + TOL)
    if not on_face:
        return False
    if bb.max.Z > leg_h + TOL or bb.max.Z < TOL:
        return False
    return bb.min.X >= -clear_w / 2 - TOL and bb.max.X <= clear_w / 2 + TOL

part = try_fillet(part, part.edges().filter_by(is_opening), P["opening_r"], "tunnel openings")

# cord notch out the back (+Y), centred, lip only (confirmed)
notch_len = W / 2 + 1
notch_cut = Pos(0, notch_len / 2, z0 + cut_h / 2) * Box(P["cord_w"], notch_len, cut_h)
part = as_part(part - notch_cut)

out = os.environ["OUT_DIR"]
if not part.is_valid:
    print("part invalid before export", file=sys.stderr)
    sys.exit(1)

step_path = os.path.join(out, PART_NAME + ".step")
export_step(part, step_path)
back = import_step(step_path)
if len(back.solids()) != len(part.solids()):
    print("solid count mismatch after STEP round trip", file=sys.stderr)
    sys.exit(1)
if abs(back.volume - part.volume) > 0.0005 * part.volume:
    print("volume mismatch after STEP round trip", file=sys.stderr)
    sys.exit(1)

export_stl(part, os.path.join(out, PART_NAME + ".stl"))

visible, hidden = part.project_to_viewport((-100, -100, 70))
size = max(*Compound(children=visible + hidden).bounding_box().size)
svg = ExportSVG(scale=100 / size)
svg.add_layer("Visible")
svg.add_layer("Hidden", line_color=(99, 99, 99), line_type=LineType.ISO_DOT)
svg.add_shape(visible, layer="Visible")
svg.add_shape(hidden, layer="Hidden")
svg.write(os.path.join(out, PART_NAME + ".svg"))

bb = part.bounding_box()
print(json.dumps({"part": PART_NAME, "volume_mm3": round(part.volume, 2), "bbox_mm": [round(bb.size.X, 2), round(bb.size.Y, 2), round(bb.size.Z, 2)], "solids": len(part.solids())}))
