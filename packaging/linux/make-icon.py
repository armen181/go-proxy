#!/usr/bin/env python3
"""Generate the GoProxy clock icon (packaging/linux/icon.png).

Draws the same clock glyph the Flutter app paints at runtime for its tray
icon (see app/lib/tray/clock_icon.dart): white face, colored rim, hour
ticks and hands. Used by build-deb.sh for /usr/share/icons and by
build-appimage.sh for the AppImage icon.

Usage: python3 make-icon.py [out.png]   (default: icon.png next to this script)
"""

import math
import os
import sys

from PIL import Image, ImageDraw

SIZE = 256
CENTER = SIZE / 2
RADIUS = SIZE / 2 - 6
COLOR = (0x2E, 0x7D, 0x32)  # green = >=1 healthy account

def polar(cx, cy, r, deg):
    rad = math.radians(deg)
    return cx + r * math.cos(rad), cy + r * math.sin(rad)

def main():
    out = sys.argv[1] if len(sys.argv) > 1 else os.path.join(
        os.path.dirname(os.path.abspath(__file__)), "icon.png")

    img = Image.new("RGBA", (SIZE, SIZE), (0, 0, 0, 0))
    d = ImageDraw.Draw(img)

    # Face.
    d.ellipse([CENTER - RADIUS, CENTER - RADIUS,
               CENTER + RADIUS, CENTER + RADIUS], fill=(255, 255, 255, 255))
    # Rim.
    rim = max(3, SIZE // 32)
    d.ellipse([CENTER - RADIUS, CENTER - RADIUS,
               CENTER + RADIUS, CENTER + RADIUS],
              outline=COLOR, width=rim)

    # 12 hour ticks.
    for i in range(12):
        deg = i * 30
        outer = polar(CENTER, CENTER, RADIUS - rim - 3, deg - 90)
        inner = polar(CENTER, CENTER, RADIUS - SIZE // 14, deg - 90)
        d.line([outer, inner], fill=COLOR, width=SIZE // 32)

    # Hands (10:10 like a classic clock).
    d.line([CENTER, CENTER, *polar(CENTER, CENTER, RADIUS * 0.45, -60)],
           fill=COLOR, width=SIZE // 16)
    d.line([CENTER, CENTER, *polar(CENTER, CENTER, RADIUS * 0.68, -130)],
           fill=COLOR, width=SIZE // 16)
    # Center pin.
    d.ellipse([CENTER - SIZE // 24, CENTER - SIZE // 24,
               CENTER + SIZE // 24, CENTER + SIZE // 24], fill=COLOR)

    img.save(out, "PNG")
    print(f"wrote {out} ({SIZE}x{SIZE})")


if __name__ == "__main__":
    main()
