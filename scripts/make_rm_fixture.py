"""Generate small reMarkable v6 .rm files with rmscene's writer, for tests.

    uv run --no-project --quiet --with rmscene==0.8.0 \
        python -I scripts/make_rm_fixture.py OUT.rm SHAPE [WIDTHxHEIGHT]

SHAPE is one of:
  checkbox  - a ticked box near the top left plus a horizontal rule
  line      - one diagonal fineliner line
  highlight - a translucent highlighter swipe and a red ballpoint line
  scroll    - a line well below the screen bottom (tests canvas growth)
  empty     - a layer with no strokes

WIDTHxHEIGHT writes a SceneInfo paper_size (e.g. 1620x2160 for a Paper Pro).
"""

from __future__ import annotations

import sys
from uuid import UUID

from rmscene import CrdtId, LwwValue, write_blocks
from rmscene import scene_items as si
from rmscene.crdt_sequence import CrdtSequenceItem
from rmscene.scene_stream import (
    AuthorIdsBlock,
    MigrationInfoBlock,
    PageInfoBlock,
    SceneGroupItemBlock,
    SceneLineItemBlock,
    SceneInfo,
    SceneTreeBlock,
    TreeNodeBlock,
)

LAYER = CrdtId(0, 11)
AUTHOR = UUID("495ba59f-c943-2b5c-b455-3682f6948906")  # fixed for reproducible bytes


def pts(*xy: tuple[float, float], width: int = 16) -> list[si.Point]:
    """Points along the given polyline, densified every ~8px."""
    out: list[si.Point] = []
    for (x0, y0), (x1, y1) in zip(xy, xy[1:]):
        n = max(1, int(max(abs(x1 - x0), abs(y1 - y0)) / 8))
        for i in range(n):
            t = i / n
            out.append(si.Point(x0 + (x1 - x0) * t, y0 + (y1 - y0) * t, 10, 0, width, 200))
    x, y = xy[-1]
    out.append(si.Point(x, y, 10, 0, width, 200))
    return out


def line(points, tool=si.Pen.FINELINER_2, color=si.PenColor.BLACK, rgba=None) -> si.Line:
    return si.Line(color=color, tool=tool, points=points, thickness_scale=2.0,
                   starting_length=0.0, color_rgba=rgba)


SHAPES = {
    "checkbox": lambda: [
        # box: x is centred on 0, so the left margin is about -600
        line(pts((-600, 200), (-520, 200), (-520, 280), (-600, 280), (-600, 200))),
        # tick
        line(pts((-590, 240), (-565, 270), (-510, 180)), tool=si.Pen.BALLPOINT_2),
        # rule
        line(pts((-480, 260), (400, 260))),
    ],
    "line": lambda: [line(pts((-400, 600), (400, 1200)))],
    "highlight": lambda: [
        line(pts((-500, 900), (300, 900), width=120), tool=si.Pen.HIGHLIGHTER_2,
             color=si.PenColor.HIGHLIGHT, rgba=(255, 237, 117, 255)),
        line(pts((-500, 1000), (300, 1000)), tool=si.Pen.BALLPOINT_2, color=si.PenColor.RED),
    ],
    "scroll": lambda: [line(pts((-300, 2400), (300, 2500)))],
    "empty": lambda: [],
}


def blocks(lines: list[si.Line], paper_size: tuple[int, int] | None = None):
    yield AuthorIdsBlock(author_uuids={1: AUTHOR})
    yield MigrationInfoBlock(migration_id=CrdtId(1, 1), is_device=True)
    yield PageInfoBlock(loads_count=1, merges_count=0, text_chars_count=0, text_lines_count=0)
    if paper_size:
        # rmscene's reader expects tags 2 and 3 before the size (tag 5).
        yield SceneInfo(current_layer=LwwValue(timestamp=CrdtId(0, 1), value=LAYER),
                        background_visible=LwwValue(timestamp=CrdtId(0, 1), value=True),
                        root_document_visible=LwwValue(timestamp=CrdtId(0, 1), value=True),
                        paper_size=paper_size)
    yield SceneTreeBlock(tree_id=LAYER, node_id=CrdtId(0, 0), is_update=True,
                         parent_id=CrdtId(0, 1))
    yield TreeNodeBlock(si.Group(node_id=CrdtId(0, 1)))
    yield TreeNodeBlock(si.Group(node_id=LAYER,
                                 label=LwwValue(timestamp=CrdtId(0, 12), value="Layer 1")))
    yield SceneGroupItemBlock(
        parent_id=CrdtId(0, 1),
        item=CrdtSequenceItem(item_id=CrdtId(0, 13), left_id=CrdtId(0, 0),
                              right_id=CrdtId(0, 0), deleted_length=0, value=LAYER),
    )
    prev = CrdtId(0, 0)
    for i, ln in enumerate(lines):
        item_id = CrdtId(1, 100 + i)
        yield SceneLineItemBlock(
            parent_id=LAYER,
            item=CrdtSequenceItem(item_id=item_id, left_id=prev, right_id=CrdtId(0, 0),
                                  deleted_length=0, value=ln),
        )
        prev = item_id


def main(argv: list[str]) -> int:
    if len(argv) not in (3, 4) or argv[2] not in SHAPES:
        print(__doc__, file=sys.stderr)
        return 2
    size = None
    if len(argv) == 4:
        try:
            w, h = argv[3].lower().split("x")
            size = (int(w), int(h))
        except ValueError:
            print(__doc__, file=sys.stderr)
            return 2
    with open(argv[1], "wb") as f:
        write_blocks(f, blocks(SHAPES[argv[2]](), size), options={"version": "3.1"})
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
