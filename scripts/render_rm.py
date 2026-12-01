"""Render reMarkable v6 .rm pages to PNG, optionally over a PDF background.

Run via the Go renderer (internal/render), which invokes:

    uv run --no-project --quiet --with rmscene==0.8.0 --with pillow==13.0.0 \
        python -I scripts/render_rm.py < job.json

The job (JSON on stdin):

    {"scale": 1.0,
     "pages": [{"rm": "/path/page.rm" | null,
                "out": "/path/page.png",
                "background": "/path/bg.png" | null,
                "rotate": 0 | 90 | 180 | 270}]}   # counter-clockwise, applied last

and prints one JSON result on stdout:

    {"pages": [{"out": "...", "strokes": 3, "width": 1404, "height": 1872,
                "error": null}]}

A page that fails to parse gets an "error" string but the others still
render. The process exits non-zero only when the job itself is unusable.

Coordinates: v6 scenes use screen pixels with x=0 at the horizontal centre
of the page and y=0 at the top. The page size is the one the .rm file
stores (SceneInfo paper_size: 1404x1872 on a reMarkable 2, 1620x2160 on a
Paper Pro); files without it are taken as reMarkable 2. A PDF
background is fitted inside the screen, centred horizontally and aligned
to the top, which is how the tablet lays out a page at default zoom.
Strokes below or beside the screen (scrolled notebook pages) grow the
canvas so nothing is clipped.

The .rm files are untrusted input; this script never executes anything
from them, only parses with rmscene.
"""

from __future__ import annotations

import json
import sys
from dataclasses import dataclass

SCREEN_W = 1404
SCREEN_H = 1872
MAX_GROW = 4  # never grow a canvas past 4x the screen in either direction

# PenColor index -> RGB. Values follow rmc's palette.
PEN_RGB = {
    0: (0, 0, 0),  # black
    1: (125, 125, 125),  # gray
    2: (255, 255, 255),  # white
    3: (251, 247, 25),  # yellow
    4: (0, 255, 0),  # green
    5: (255, 192, 203),  # pink
    6: (78, 105, 201),  # blue
    7: (179, 62, 57),  # red
    8: (125, 125, 125),  # gray overlap
    9: (251, 247, 25),  # highlight (real colour in color_rgba)
    10: (161, 216, 125),  # green 2
    11: (139, 208, 229),  # cyan
    12: (183, 130, 205),  # magenta
    13: (247, 232, 81),  # yellow 2
}

ERASERS = {6, 8}  # Pen.ERASER, Pen.ERASER_AREA
HIGHLIGHTERS = {5, 18}  # Pen.HIGHLIGHTER_1/2
SHADER = 23
PENCILS = {1, 14, 7, 13}  # pencil / mechanical pencil: lighter


@dataclass
class Stroke:
    tool: int
    rgb: tuple[int, int, int]
    alpha: int
    points: list[tuple[float, float, float]]  # x, y, width (screen px)


def collect_strokes(tree) -> list[Stroke]:
    """Walk the scene tree, applying group anchor offsets."""
    from rmscene import scene_items as si

    out: list[Stroke] = []

    def walk(group, dx: float, dy: float) -> None:
        ox, oy = dx, dy
        if getattr(group, "anchor_id", None) is not None:
            origin = getattr(group, "anchor_origin_x", None)
            if origin is not None and origin.value is not None:
                ox += float(origin.value)
            # anchor_y depends on typed-text layout; strokes anchored to typed
            # text are drawn at their unanchored y (same fallback as rmc).
        for child in group.children.values():
            if isinstance(child, si.Group):
                vis = getattr(child, "visible", None)
                if vis is not None and vis.value is False:
                    continue
                walk(child, ox, oy)
            elif isinstance(child, si.Line):
                s = to_stroke(child, ox, oy)
                if s is not None:
                    out.append(s)

    walk(tree.root, 0.0, 0.0)
    return out


def to_stroke(line, dx: float, dy: float) -> Stroke | None:
    tool = int(line.tool)
    if tool in ERASERS or not line.points:
        return None
    rgb = PEN_RGB.get(int(line.color), (0, 0, 0))
    alpha = 255
    if line.color_rgba is not None:
        r, g, b, a = line.color_rgba
        rgb = (r, g, b)
        alpha = a if a else 255
    if tool in HIGHLIGHTERS or tool == SHADER:
        alpha = min(alpha, 90)
    elif tool in PENCILS:
        alpha = min(alpha, 200)
    scale = float(line.thickness_scale or 1.0)
    pts = []
    for p in line.points:
        # v2 points store width*4 as an integer (see rmscene point_from_stream).
        w = float(p.width) / 4.0
        if w <= 0:
            w = 2.0 * scale
        if tool in HIGHLIGHTERS:
            w = max(w, 20.0)
        pts.append((float(p.x) + dx, float(p.y) + dy, max(1.5, min(w, 80.0))))
    return Stroke(tool, rgb, alpha, pts)


def screen_size(tree) -> tuple[int, int]:
    """The page size the .rm file was written for, else reMarkable 2."""
    info = getattr(tree, "scene_info", None) if tree is not None else None
    size = getattr(info, "paper_size", None) if info is not None else None
    try:
        w, h = int(size[0]), int(size[1])
    except (TypeError, ValueError, IndexError):
        return SCREEN_W, SCREEN_H
    if 200 <= w <= 10000 and 200 <= h <= 10000:
        return w, h
    return SCREEN_W, SCREEN_H


def bounds(strokes: list[Stroke], sw: int = SCREEN_W,
           sh: int = SCREEN_H) -> tuple[float, float, float, float]:
    x0, x1, y0, y1 = -sw / 2, sw / 2, 0.0, float(sh)
    for s in strokes:
        for x, y, w in s.points:
            x0, x1 = min(x0, x - w), max(x1, x + w)
            y0, y1 = min(y0, y - w), max(y1, y + w)
    x0 = max(x0, -sw * MAX_GROW / 2)
    x1 = min(x1, sw * MAX_GROW / 2)
    y0 = max(y0, -sh * (MAX_GROW - 1))
    y1 = min(y1, sh * MAX_GROW)
    return x0, x1, y0, y1


def render_page(rm: str | None, out: str, background: str | None, scale: float,
                rotate: int = 0) -> dict:
    from PIL import Image, ImageDraw

    strokes: list[Stroke] = []
    sw, sh = SCREEN_W, SCREEN_H
    if rm:
        from rmscene import read_tree

        with open(rm, "rb") as f:
            tree = read_tree(f)
        strokes = collect_strokes(tree)
        sw, sh = screen_size(tree)

    x0, x1, y0, y1 = bounds(strokes, sw, sh)
    W = max(1, int(round((x1 - x0) * scale)))
    H = max(1, int(round((y1 - y0) * scale)))

    def px(x: float, y: float) -> tuple[float, float]:
        return ((x - x0) * scale, (y - y0) * scale)

    canvas = Image.new("RGBA", (W, H), (255, 255, 255, 255))

    if background:
        with Image.open(background) as bg:
            bg = bg.convert("RGBA")
            fit = min(sw / bg.width, sh / bg.height)
            bw = max(1, int(round(bg.width * fit * scale)))
            bh = max(1, int(round(bg.height * fit * scale)))
            bg = bg.resize((bw, bh), Image.LANCZOS)
            # Screen-space top-left of the fitted page: centred on x=0, top at y=0.
            left, top = px(-bg.width / (2 * scale), 0.0)
            canvas.alpha_composite(bg, (int(round(left)), int(round(top))))

    # Opaque ink straight onto the canvas; translucent tools on their own
    # layer so overlapping segments of one stroke don't stack up darker.
    for s in strokes:
        if s.alpha >= 255:
            draw_stroke(ImageDraw.Draw(canvas), s, px, scale, s.rgb + (255,))
        else:
            layer = Image.new("RGBA", (W, H), (0, 0, 0, 0))
            draw_stroke(ImageDraw.Draw(layer), s, px, scale, s.rgb + (255,))
            a = layer.getchannel("A").point(lambda v, k=s.alpha: v * k // 255)
            layer.putalpha(a)
            canvas.alpha_composite(layer)

    img = canvas.convert("RGB")
    if rotate:
        img = img.rotate(rotate, expand=True)
        W, H = img.size
    img.save(out, "PNG", optimize=True)
    return {"out": out, "strokes": len(strokes), "width": W, "height": H, "error": None}


def draw_stroke(draw, s: Stroke, px, scale: float, fill) -> None:
    pts = [(px(x, y), w * scale) for x, y, w in s.points]
    if len(pts) == 1:
        (cx, cy), w = pts[0]
        r = w / 2
        draw.ellipse((cx - r, cy - r, cx + r, cy + r), fill=fill)
        return
    for (a, wa), (b, wb) in zip(pts, pts[1:]):
        w = (wa + wb) / 2
        draw.line([a, b], fill=fill, width=max(1, int(round(w))))
        r = w / 2
        draw.ellipse((b[0] - r, b[1] - r, b[0] + r, b[1] + r), fill=fill)
    (cx, cy), w = pts[0]
    r = w / 2
    draw.ellipse((cx - r, cy - r, cx + r, cy + r), fill=fill)


def run(job: dict) -> dict:
    scale = float(job.get("scale") or 1.0)
    if not (0.1 <= scale <= 4.0):
        raise ValueError(f"scale {scale} out of range")
    results = []
    for p in job.get("pages", []):
        try:
            rotate = int(p.get("rotate") or 0)
            if rotate not in (0, 90, 180, 270):
                raise ValueError(f"rotate {rotate} must be 0, 90, 180 or 270")
            results.append(render_page(p.get("rm"), p["out"], p.get("background"), scale,
                                       rotate))
        except Exception as e:  # noqa: BLE001 - report per page, keep going
            results.append({"out": p.get("out"), "strokes": 0, "width": 0, "height": 0,
                            "error": f"{type(e).__name__}: {e}"})
    return {"pages": results}


def main() -> int:
    try:
        job = json.load(sys.stdin)
    except json.JSONDecodeError as e:
        print(f"render_rm: bad job JSON: {e}", file=sys.stderr)
        return 2
    try:
        res = run(job)
    except Exception as e:  # noqa: BLE001
        print(f"render_rm: {type(e).__name__}: {e}", file=sys.stderr)
        return 1
    json.dump(res, sys.stdout)
    sys.stdout.write("\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
