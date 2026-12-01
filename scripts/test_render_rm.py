"""Tests for render_rm.py and make_rm_fixture.py.

    uv run --no-project --quiet --with rmscene==0.8.0 --with pillow==13.0.0 \
        python -I -m unittest discover -s scripts -p 'test_render_rm.py'
"""

from __future__ import annotations

import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import make_rm_fixture  # noqa: E402
import render_rm  # noqa: E402
from PIL import Image  # noqa: E402
from rmscene import read_tree, write_blocks  # noqa: E402


def make(path: str, shape: str, paper_size=None) -> None:
    with open(path, "wb") as f:
        write_blocks(f, make_rm_fixture.blocks(make_rm_fixture.SHAPES[shape](), paper_size),
                     options={"version": "3.1"})


def dark_pixels(img: Image.Image, box=None, threshold=100) -> int:
    g = img.convert("L")
    if box:
        g = g.crop(box)
    return sum(g.histogram()[:threshold])


def screen_px(x: float, y: float) -> tuple[int, int]:
    return int(x + render_rm.SCREEN_W / 2), int(y)


class RenderTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.d = self.tmp.name

    def tearDown(self):
        self.tmp.cleanup()

    def p(self, name):
        return os.path.join(self.d, name)

    def test_fixture_round_trips_through_rmscene(self):
        make(self.p("c.rm"), "checkbox")
        with open(self.p("c.rm"), "rb") as f:
            tree = read_tree(f)
        self.assertEqual(len(list(tree.walk())), 3)

    def test_fixture_is_deterministic(self):
        make(self.p("a.rm"), "checkbox")
        make(self.p("b.rm"), "checkbox")
        with open(self.p("a.rm"), "rb") as a, open(self.p("b.rm"), "rb") as b:
            self.assertEqual(a.read(), b.read())

    def test_checkbox_draws_ink_where_expected(self):
        make(self.p("c.rm"), "checkbox")
        res = render_rm.run({"pages": [{"rm": self.p("c.rm"), "out": self.p("c.png")}]})
        page = res["pages"][0]
        self.assertIsNone(page["error"])
        self.assertEqual(page["strokes"], 3)
        img = Image.open(self.p("c.png"))
        self.assertEqual(img.size, (1404, 1872))
        # The box's left edge at screen x=-600 spans y 200..280.
        x, y = screen_px(-600, 240)
        self.assertGreater(dark_pixels(img, (x - 4, y - 4, x + 4, y + 4)), 0)
        # The rule at y=260.
        x, y = screen_px(0, 260)
        self.assertGreater(dark_pixels(img, (x - 4, y - 4, x + 4, y + 4)), 0)
        # Bottom half of the page stays blank.
        self.assertEqual(dark_pixels(img, (0, 1000, 1404, 1872)), 0)

    def test_empty_and_missing_pages_are_blank(self):
        make(self.p("e.rm"), "empty")
        res = render_rm.run({"pages": [{"rm": self.p("e.rm"), "out": self.p("e.png")},
                                       {"rm": None, "out": self.p("n.png")}]})
        for page in res["pages"]:
            self.assertIsNone(page["error"])
            self.assertEqual(page["strokes"], 0)
            self.assertEqual(dark_pixels(Image.open(page["out"]), threshold=250), 0)

    def test_scroll_grows_canvas(self):
        make(self.p("s.rm"), "scroll")
        res = render_rm.run({"pages": [{"rm": self.p("s.rm"), "out": self.p("s.png")}]})
        self.assertGreater(res["pages"][0]["height"], 2400)
        img = Image.open(self.p("s.png"))
        self.assertGreater(dark_pixels(img, (0, 2300, 1404, img.height)), 0)

    def test_highlighter_is_translucent(self):
        make(self.p("h.rm"), "highlight")
        render_rm.run({"pages": [{"rm": self.p("h.rm"), "out": self.p("h.png")}]})
        img = Image.open(self.p("h.png")).convert("RGB")
        r, g, b = img.getpixel(screen_px(0, 900))
        self.assertGreater(min(r, g), 200)  # light yellow, not opaque
        self.assertLess(b, 250)  # but not white either

    def test_background_is_composited_under_strokes(self):
        # A grey "PDF page" in letter proportions.
        Image.new("RGB", (612, 792), (200, 200, 200)).save(self.p("bg.png"))
        make(self.p("c.rm"), "checkbox")
        render_rm.run({"pages": [{"rm": self.p("c.rm"), "out": self.p("o.png"),
                                  "background": self.p("bg.png")}]})
        img = Image.open(self.p("o.png")).convert("RGB")
        self.assertEqual(img.getpixel((700, 1000)), (200, 200, 200))
        x, y = screen_px(0, 260)
        self.assertGreater(dark_pixels(img, (x - 4, y - 4, x + 4, y + 4)), 0)
        # letter fits width-limited: 792*1404/612 = 1817 < 1872, so the bottom
        # strip stays white.
        self.assertEqual(img.getpixel((700, 1860)), (255, 255, 255))

    def test_paper_pro_page_size_from_file(self):
        # A Paper Pro page stores paper_size 1620x2160; ink and background
        # must both use it, or ticks drift off the printed boxes.
        make(self.p("pp.rm"), "checkbox", (1620, 2160))
        with open(self.p("pp.rm"), "rb") as f:
            self.assertEqual(read_tree(f).scene_info.paper_size, (1620, 2160))
        Image.new("RGB", (612, 792), (200, 200, 200)).save(self.p("bg.png"))
        res = render_rm.run({"pages": [{"rm": self.p("pp.rm"), "out": self.p("pp.png"),
                                        "background": self.p("bg.png")}]})
        self.assertIsNone(res["pages"][0]["error"])
        img = Image.open(self.p("pp.png")).convert("RGB")
        self.assertEqual(img.size, (1620, 2160))
        # Box left edge at screen x=-600 -> pixel 810-600 = 210.
        self.assertGreater(dark_pixels(img, (206, 236, 214, 244)), 0)
        # Letter background fitted to 1620 wide: 792*1620/612 = 2096 tall.
        self.assertEqual(img.getpixel((1500, 2050)), (200, 200, 200))
        self.assertEqual(img.getpixel((1500, 2140)), (255, 255, 255))

    def test_no_paper_size_is_rm2(self):
        make(self.p("c.rm"), "checkbox")
        with open(self.p("c.rm"), "rb") as f:
            self.assertEqual(render_rm.screen_size(read_tree(f)), (1404, 1872))
        self.assertEqual(render_rm.screen_size(None), (1404, 1872))

    def test_bad_file_reports_error_and_continues(self):
        with open(self.p("bad.rm"), "wb") as f:
            f.write(b"not an rm file at all")
        make(self.p("c.rm"), "checkbox")
        res = render_rm.run({"pages": [{"rm": self.p("bad.rm"), "out": self.p("x.png")},
                                       {"rm": self.p("c.rm"), "out": self.p("c.png")}]})
        self.assertIsNotNone(res["pages"][0]["error"])
        self.assertIsNone(res["pages"][1]["error"])

    def test_rotate(self):
        make(self.p("c.rm"), "checkbox")
        res = render_rm.run({"pages": [{"rm": self.p("c.rm"), "out": self.p("r.png"),
                                        "rotate": 90}]})
        self.assertEqual((res["pages"][0]["width"], res["pages"][0]["height"]), (1872, 1404))
        res = render_rm.run({"pages": [{"rm": None, "out": self.p("r2.png"), "rotate": 45}]})
        self.assertIsNotNone(res["pages"][0]["error"])

    def test_scale(self):
        make(self.p("c.rm"), "checkbox")
        res = render_rm.run({"scale": 0.5,
                             "pages": [{"rm": self.p("c.rm"), "out": self.p("c.png")}]})
        self.assertEqual((res["pages"][0]["width"], res["pages"][0]["height"]), (702, 936))
        with self.assertRaises(ValueError):
            render_rm.run({"scale": 100, "pages": []})


if __name__ == "__main__":
    unittest.main()
