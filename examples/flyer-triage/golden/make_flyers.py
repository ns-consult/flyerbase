"""Draws the golden flyer set. Run from this directory:

    python3 make_flyers.py

Each flyer is drawn from the entry in cases.json with the same id, so the
expected answer and the image cannot drift apart. Needs Pillow and the
DejaVu fonts.
"""
import json
import pathlib

from PIL import Image, ImageDraw, ImageFont

FONTS = "/usr/share/fonts/truetype/dejavu/"
W, H = 800, 1000


def font(name, size):
    return ImageFont.truetype(FONTS + name, size)


def draw(case):
    img = Image.new("RGB", (W, H), case["style"]["bg"])
    d = ImageDraw.Draw(img)
    fg, accent = case["style"]["fg"], case["style"]["accent"]
    d.rectangle([30, 30, W - 30, H - 30], outline=accent, width=8)
    y = 90
    for line in case["lines"]:
        kind, text = line[0], line[1]
        f = {
            "h1": font("DejaVuSerif-Bold.ttf", 64),
            "h2": font("DejaVuSans-Bold.ttf", 40),
            "p": font("DejaVuSans.ttf", 30),
            "small": font("DejaVuSans.ttf", 22),
        }[kind]
        colour = accent if kind == "h2" else fg
        for part in text.split("\n"):
            w = d.textlength(part, font=f)
            d.text(((W - w) / 2, y), part, font=f, fill=colour)
            y += int(f.size * 1.35)
        y += 24
    img.save(pathlib.Path("flyers") / (case["id"] + ".png"), optimize=True)


def main():
    cases = json.loads(pathlib.Path("cases.json").read_text())
    for c in cases:
        draw(c)
    print(f"drew {len(cases)} flyers")


if __name__ == "__main__":
    main()
