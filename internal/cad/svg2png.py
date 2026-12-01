"""Convert an SVG to a PNG on a white background.

usage: uv run --with cairosvg==2.8.2 python -I svg2png.py IN.svg OUT.png [WIDTH]
"""
import sys


def main(argv):
    if len(argv) not in (3, 4):
        print(__doc__, file=sys.stderr)
        return 2
    import cairosvg

    width = int(argv[3]) if len(argv) == 4 else 1400
    cairosvg.svg2png(
        url=argv[1],
        write_to=argv[2],
        output_width=width,
        background_color="white",
        unsafe=False,
    )
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
