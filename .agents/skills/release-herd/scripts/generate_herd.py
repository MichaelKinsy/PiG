#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# /// script
# dependencies = ["pillow"]
# ///
"""Generate a publication-ready 16:9 pixel-art PiG release herd image.

Renders a complete pixel-art scene directly inside the repository (no external
image model required):
- Night sky with streaked pixel stars
- Flying blue Go gopher with dotted speed trails (assets/gopher.png)
- Grassy pixel-art hill with dithering, dotted grid band, and pixel grass tufts
- One distinct-colour running pig per contributor (recoloured from
  assets/pig_base.png) with a crisp name tag directly above each pig,
  mathematically spaced across balanced rows (zero overlaps)
- The unlabelled dark teal-green leader pig (assets/leader.png) carrying the
  wooden flagpole in its back holster, flying a teal swallowtail "PiG <version>"
  pixel banner

Examples:
  uv run .agents/skills/release-herd/scripts/generate_herd.py \\
      --version 0.10.0 --since v0.9.0 --out-dir /tmp/herd-0.10.0

  uv run .agents/skills/release-herd/scripts/generate_herd.py \\
      --version 0.9.0 \\
      --handles "@jihongwei,@zochari,@xinaps-dev,@edersohe,@balcsida,@xoviat,@NicoSenerman,@tctien342,@grumpshaker,@SamarthBoranna,@MichaelKinsy" \\
      --out-dir /tmp/herd-0.9.0
"""

from __future__ import annotations

import argparse
import colorsys
import json
import math
import pathlib
import random
import subprocess

from PIL import Image, ImageDraw, ImageFont

W, H = 1376, 768
SKY = (10, 26, 23)
HILL = (40, 79, 61)
HILL_DARK = (31, 65, 50)
HILL_LIGHT = (52, 95, 74)
GRASS_DARK = (25, 53, 41)
TAG_BG = (242, 233, 211)
TAG_DARK = (24, 24, 24)
BANNER_FILL = (18, 60, 54)
BANNER_TEAL = (47, 191, 165)
BANNER_SHADOW = (11, 37, 33)

# 28 distinct high-contrast colours (none is dark teal-green #2F6B5E, reserved for leader).
PALETTE = [
    "#C832A0",  # magenta
    "#C9A070",  # tan
    "#F0B41E",  # gold
    "#2EC8E6",  # bright cyan
    "#B0263F",  # crimson
    "#5F7184",  # slate grey
    "#26397A",  # navy blue
    "#86D946",  # lime green
    "#F0621F",  # orange
    "#C39BE8",  # lavender
    "#7A5A4F",  # brown (maintainer default)
    "#2F6FE0",  # royal blue
    "#8A4FB0",  # purple
    "#F78FC8",  # pink
    "#8AD9B0",  # mint
    "#F0584A",  # coral
    "#F5A27A",  # peach
    "#8A8A2A",  # olive
    "#E6EAF0",  # silver white
    "#4A9BE0",  # sky blue
    "#E6302E",  # bright red
    "#F5E6B0",  # cream
    "#4B3FC4",  # indigo
    "#F7E03C",  # bright yellow
    "#B88A1A",  # dark mustard
    "#7A2A36",  # maroon
    "#D97543",  # terracotta
    "#35B88A",  # seafoam emerald
]

# Crisp 5x7 pixel bitmap font for the "PiG <version>" banner.
PIXEL_FONT: dict[str, list[str]] = {
    "P": ["11110", "10001", "10001", "11110", "10000", "10000", "10000"],
    "i": ["00100", "00000", "01100", "00100", "00100", "00100", "01110"],
    "G": ["01110", "10001", "10000", "10111", "10001", "10001", "01110"],
    "0": ["01110", "10001", "10011", "10101", "11001", "10001", "01110"],
    "1": ["00100", "01100", "00100", "00100", "00100", "00100", "01110"],
    "2": ["01110", "10001", "00001", "00110", "01000", "10000", "11111"],
    "3": ["11110", "00001", "00001", "01110", "00001", "00001", "11110"],
    "4": ["00010", "00110", "01010", "10010", "11111", "00010", "00010"],
    "5": ["11111", "10000", "11110", "00001", "00001", "10001", "01110"],
    "6": ["01110", "10000", "11110", "10001", "10001", "10001", "01110"],
    "7": ["11111", "00001", "00010", "00100", "01000", "01000", "01000"],
    "8": ["01110", "10001", "10001", "01110", "10001", "10001", "01110"],
    "9": ["01110", "10001", "10001", "01111", "00001", "00010", "01100"],
    ".": ["00000", "00000", "00000", "00000", "00000", "01100", "01100"],
    "-": ["00000", "00000", "00000", "11111", "00000", "00000", "00000"],
    " ": ["000", "000", "000", "000", "000", "000", "000"],
    "r": ["00000", "00000", "10110", "11001", "10000", "10000", "10000"],
    "c": ["00000", "00000", "01110", "10000", "10000", "10001", "01110"],
    "v": ["00000", "00000", "10001", "10001", "10001", "01010", "00100"],
    "a": ["00000", "00000", "01110", "00001", "01111", "10001", "01111"],
    "b": ["10000", "10000", "11110", "10001", "10001", "10001", "11110"],
}

BOTS = {"dependabot[bot]", "github-actions[bot]", "coderabbitai[bot]"}


def assets_dir() -> pathlib.Path:
    return pathlib.Path(__file__).resolve().parent.parent / "assets"


def mono_font(size: int) -> ImageFont.FreeTypeFont:
    for path in (
        "/System/Library/Fonts/Menlo.ttc",
        "/usr/share/fonts/truetype/dejavu/DejaVuSansMono-Bold.ttf",
        "/usr/share/fonts/truetype/liberation/LiberationMono-Bold.ttf",
        "/usr/share/fonts/truetype/dejavu/DejaVuSansMono.ttf",
    ):
        if pathlib.Path(path).exists():
            return ImageFont.truetype(path, size)
    return ImageFont.load_default()


def recolor_pig(base_rgba: Image.Image, target_hex: str) -> Image.Image:
    tr = int(target_hex[1:3], 16) / 255.0
    tg = int(target_hex[3:5], 16) / 255.0
    tb = int(target_hex[5:7], 16) / 255.0
    th, ts, tv = colorsys.rgb_to_hsv(tr, tg, tb)
    out = base_rgba.copy()
    op = out.load()
    cw, ch = out.size
    cyan_vs = []
    for y in range(ch):
        for x in range(cw):
            r, g, b, a = op[x, y]
            if a < 128:
                continue
            h, s, v = colorsys.rgb_to_hsv(r / 255.0, g / 255.0, b / 255.0)
            if 0.45 <= h <= 0.62 and s > 0.35 and v > 0.30:
                cyan_vs.append(v)
    ref_v = max(cyan_vs) if cyan_vs else 0.9
    for y in range(ch):
        for x in range(cw):
            r, g, b, a = op[x, y]
            if a < 128:
                continue
            h, s, v = colorsys.rgb_to_hsv(r / 255.0, g / 255.0, b / 255.0)
            if 0.43 <= h <= 0.65 and s > 0.30 and v > 0.28:
                rel_v = min(1.0, (v / ref_v) * tv)
                new_s = min(1.0, ts * (0.95 + 0.12 * (1.0 - v / ref_v)))
                nr, ng, nb = colorsys.hsv_to_rgb(th, new_s, rel_v)
                op[x, y] = (round(nr * 255), round(ng * 255), round(nb * 255), a)
    return out


def fetch_contributors_since(tag: str, repos: list[str], maintainer: str) -> list[str]:
    """Query GitHub for external issue/PR authors active since `tag`'s publish date."""
    res = subprocess.run(
        ["gh", "api", f"repos/{repos[0]}/releases/tags/{tag}", "--jq", ".published_at"],
        capture_output=True,
        text=True,
        check=True,
    )
    since = res.stdout.strip()
    if not since:
        raise SystemExit(f"Could not resolve published_at for tag {tag} in {repos[0]}")
    seen: dict[str, str] = {}
    for repo in repos:
        out = subprocess.run(
            [
                "gh",
                "api",
                f"repos/{repo}/issues?state=all&since={since}&per_page=100",
                "--paginate",
                "-q",
                f'.[] | select(.created_at >= "{since}" or (.closed_at != null and .closed_at >= "{since}")) | .user.login',
            ],
            capture_output=True,
            text=True,
            check=True,
        )
        for line in out.stdout.splitlines():
            login = line.strip()
            if login and login not in BOTS and login.lower() != maintainer.lstrip("@").lower():
                seen[login.lower()] = login
    ordered = [f"@{login}" for _, login in sorted(seen.items())]
    ordered.append(maintainer if maintainer.startswith("@") else f"@{maintainer}")
    return ordered


def draw_pixel_star(d: ImageDraw.ImageDraw, x: int, y: int, tail_len: int, color: tuple[int, int, int], plus: bool) -> None:
    for i in range(0, tail_len, 4):
        frac = 1.0 - (i / max(1, tail_len))
        col = tuple(round(SKY[c] + (color[c] - SKY[c]) * (0.25 + 0.75 * frac)) for c in range(3))
        d.rectangle((x - i - 3, y, x - i, y + 3), fill=col)
    if plus:
        d.rectangle((x, y - 4, x + 3, y + 7), fill=color)
        d.rectangle((x - 4, y, x + 7, y + 3), fill=color)


def draw_background(seed: int, hill_y0: float) -> Image.Image:
    img = Image.new("RGB", (W, H), SKY)
    cpx = img.load()
    k = 9.0e-5
    for x in range(W):
        hy = (int(round(hill_y0 + k * (x - W / 2) ** 2)) // 4) * 4
        for y in range(hy, H):
            dy = y - hy
            gx, gy = x // 4, y // 4
            if dy < 12 and (gx + gy) % 2 == 0:
                cpx[x, y] = HILL_DARK
            elif 48 <= dy < 68 and (gx % 3 == 0 and gy % 2 == 0):
                cpx[x, y] = HILL_LIGHT
            else:
                cpx[x, y] = HILL

    d = ImageDraw.Draw(img)
    rng = random.Random(seed)

    star_specs = [
        (82, 42, 24, (198, 152, 92), True),
        (246, 70, 28, (186, 154, 108), False),
        (306, 92, 48, (206, 224, 218), True),
        (172, 146, 68, (192, 148, 86), True),
        (72, 184, 34, (132, 118, 128), False),
        (360, 22, 40, (194, 156, 98), True),
        (720, 24, 36, (108, 168, 134), True),
        (488, 174, 16, (176, 138, 86), True),
        (952, 34, 42, (206, 224, 218), True),
        (1288, 28, 16, (166, 118, 122), True),
        (1348, 122, 28, (188, 206, 200), False),
        (1332, 198, 22, (182, 148, 106), False),
    ]
    for sx, sy, slen, scol, plus in star_specs:
        draw_pixel_star(d, sx, sy, slen, scol, plus)

    for _ in range(95):
        tx = rng.randrange(20, W - 20, 4)
        hy = (int(round(hill_y0 + k * (tx - W / 2) ** 2)) // 4) * 4
        ty = rng.randrange(hy + 16, H - 16, 4)
        col = rng.choice([HILL_DARK, GRASS_DARK, HILL_LIGHT])
        if rng.random() < 0.45:
            d.rectangle((tx, ty, tx + 3, ty + 3), fill=col)
            d.rectangle((tx + 4, ty + 4, tx + 7, ty + 7), fill=col)
            d.rectangle((tx + 8, ty, tx + 11, ty + 3), fill=col)
        else:
            d.rectangle((tx, ty, tx + 7, ty + 3), fill=col)
    return img


def measure_pixel_text(text: str, scale: int) -> tuple[int, int]:
    width = 0
    for idx, ch in enumerate(text):
        glyph = PIXEL_FONT.get(ch, PIXEL_FONT.get(ch.lower(), PIXEL_FONT[" "]))
        width += len(glyph[0]) * scale
        if idx < len(text) - 1:
            width += scale + 2
    return width, 7 * scale


def draw_pixel_text(
    d: ImageDraw.ImageDraw,
    x: int,
    y: int,
    text: str,
    scale: int,
    fill: tuple[int, int, int],
    shadow: tuple[int, int, int],
) -> None:
    cx = x
    for ch in text:
        glyph = PIXEL_FONT.get(ch, PIXEL_FONT.get(ch.lower(), PIXEL_FONT[" "]))
        for gy, row in enumerate(glyph):
            for gx, bit in enumerate(row):
                if bit == "1":
                    px0, py0 = cx + gx * scale, y + gy * scale
                    d.rectangle((px0 + 3, py0 + 3, px0 + scale + 3, py0 + scale + 2), fill=shadow)
        for gy, row in enumerate(glyph):
            for gx, bit in enumerate(row):
                if bit == "1":
                    px0, py0 = cx + gx * scale, y + gy * scale
                    d.rectangle((px0, py0, px0 + scale, py0 + scale - 1), fill=fill)
        cx += (len(glyph[0]) + 1) * scale + 2


def draw_banner(img: Image.Image, pole_x: int, top_y: int, version: str) -> tuple[int, int, int, int]:
    """Draw a rippled 16-bit swallowtail banner streaming left from pole_x."""
    label = f"PiG {version.lstrip('v')}"
    scale = 7 if len(label) <= 9 else (6 if len(label) <= 11 else 5)
    tw, th = measure_pixel_text(label, scale)
    pad_x = 34
    notch = 36
    bw = tw + pad_x * 2 + notch
    bh = th + 42
    x1 = pole_x - 3
    x0 = x1 - bw
    y0 = top_y + 12
    y1 = y0 + bh

    d = ImageDraw.Draw(img)
    step = 16
    top_pts = []
    bot_pts = []
    for x in range(x0, x1 + 1, step):
        frac = (x - x0) / max(1, x1 - x0)
        wave = round(math.sin(frac * math.pi * 2.0) * 6 / 4) * 4
        top_pts.append((x, y0 + wave))
        bot_pts.append((x, y1 + wave))
    top_pts.append((x1, y0))
    bot_pts.append((x1, y1))

    mid_y = (y0 + y1) // 2
    poly = top_pts + list(reversed(bot_pts)) + [(x0 + notch, mid_y)]
    d.polygon(poly, fill=BANNER_FILL)
    for i in range(len(top_pts) - 1):
        d.line([top_pts[i], top_pts[i + 1]], fill=BANNER_TEAL, width=6)
    for i in range(len(bot_pts) - 1):
        d.line([bot_pts[i], bot_pts[i + 1]], fill=BANNER_TEAL, width=6)
    d.line([(x1, y0), (x1, y1)], fill=BANNER_TEAL, width=6)
    d.line([top_pts[0], (x0 + notch, mid_y), bot_pts[0]], fill=BANNER_TEAL, width=6)

    tx = x0 + notch + ((x1 - (x0 + notch)) - tw) // 2
    ty = y0 + (bh - th) // 2
    draw_pixel_text(d, tx, ty, label, scale, BANNER_TEAL, BANNER_SHADOW)
    return (x0, y0, x1, y1)


def split_rows(n: int) -> list[int]:
    if n <= 4:
        return [n]
    if n <= 8:
        a = math.ceil(n / 2)
        return [a, n - a]
    if n <= 13:
        a = math.ceil(n / 3)
        rem = n - a
        b = math.ceil(rem / 2)
        return [a, b, rem - b]
    rows = 4 if n <= 22 else 5
    base, extra = divmod(n, rows)
    return [base + (1 if i < extra else 0) for i in range(rows)]


def render_herd(version: str, handles: list[str], out_dir: pathlib.Path, seed: int = 90) -> dict:
    if not handles:
        raise SystemExit("At least one contributor handle is required")
    handles = [h if h.startswith("@") else f"@{h}" for h in handles]

    ad = assets_dir()
    pig_base = Image.open(ad / "pig_base.png").convert("RGBA")
    leader_sp = Image.open(ad / "leader.png").convert("RGBA")
    gopher_sp = Image.open(ad / "gopher.png").convert("RGBA")

    row_counts = split_rows(len(handles))
    num_rows = len(row_counts)
    max_cols = max(row_counts)

    hill_y0 = 280.0 if num_rows <= 3 else 248.0
    canvas = draw_background(seed, hill_y0)
    d = ImageDraw.Draw(canvas)

    # Leader pig at bottom-right carrying the flagpole out of its back holster
    leader_scale = 1.04 if num_rows <= 3 else (0.90 if num_rows == 4 else 0.78)
    leader_s = leader_sp.resize((round(leader_sp.width * leader_scale), round(leader_sp.height * leader_scale)), Image.Resampling.NEAREST)
    lx = W - leader_s.width - 28
    ly = H - leader_s.height - 56

    lpx = leader_s.load()
    holster_pts = [
        (x, y)
        for y in range(leader_s.height)
        for x in range(leader_s.width)
        if lpx[x, y][3] > 200 and lpx[x, y][0] > 95 and lpx[x, y][0] > lpx[x, y][2] + 25
    ]
    hx_rel = sum(x for x, _ in holster_pts) // len(holster_pts)
    hy_top_rel = min(y for _, y in holster_pts)
    pole_x = lx + hx_rel
    pole_top_y = 54
    pole_bot_y = ly + hy_top_rel + 5

    canvas.paste(leader_s, (lx, ly), leader_s)
    d.rectangle((pole_x - 4, pole_top_y, pole_x + 4, pole_bot_y), fill=(30, 22, 16))
    d.rectangle((pole_x - 3, pole_top_y, pole_x + 3, pole_bot_y), fill=(138, 92, 46))
    d.rectangle((pole_x - 2, pole_top_y, pole_x, pole_bot_y), fill=(166, 114, 60))
    d.rectangle((pole_x - 8, pole_top_y - 12, pole_x + 8, pole_top_y + 2), fill=(30, 22, 16))
    d.rectangle((pole_x - 6, pole_top_y - 10, pole_x + 6, pole_top_y), fill=(240, 180, 30))
    d.rectangle((pole_x - 4, pole_top_y - 8, pole_x, pole_top_y - 4), fill=(255, 224, 120))
    banner_box = draw_banner(canvas, pole_x, pole_top_y, version)

    # Flying Go gopher positioned cleanly left of the banner with clear breathing room
    gopher_scale = 0.92
    gopher_s = gopher_sp.resize((round(gopher_sp.width * gopher_scale), round(gopher_sp.height * gopher_scale)), Image.Resampling.NEAREST)
    gx = max(220, banner_box[0] - gopher_s.width - 34)
    gy = 48
    canvas.paste(gopher_s, (gx, gy), gopher_s)

    # Compute herd bounding box and balanced row geometry
    x_left = 44
    x_right = lx - 46
    top_band = 224 if num_rows <= 3 else 200
    bot_band = H - 36
    row_pitch = (bot_band - top_band) / num_rows

    max_pig_h = row_pitch * 0.63
    max_pig_w = ((x_right - x_left) / max_cols) * 0.80
    pig_scale = min(1.08, max_pig_h / pig_base.height, max_pig_w / pig_base.width)
    tag_h = max(22, min(32, round(row_pitch * 0.19)))
    tag_gap = max(6, round(row_pitch * 0.055))
    slot_w = (x_right - x_left) / max_cols
    max_tag_w = max(80.0, slot_w - 14.0)
    font_px = round(tag_h * 0.68)
    tag_font = mono_font(font_px)
    while font_px > 10:
        pad = round(tag_h * 0.34)
        widest = max(d.textlength(h, font=tag_font) + 2 * pad for h in handles)
        if widest <= max_tag_w:
            break
        font_px -= 1
        tag_font = mono_font(font_px)

    maintainer_color = "#7A5A4F"
    has_maintainer = any(h.lower() == "@michaelkinsy" for h in handles)
    pool = [c for c in PALETTE if c != maintainer_color] if has_maintainer else list(PALETTE)
    colours: dict[str, str] = {}
    ci = 0
    for h in handles:
        if has_maintainer and h.lower() == "@michaelkinsy":
            colours[h] = maintainer_color
        else:
            colours[h] = pool[ci % len(pool)]
            ci += 1

    layout_boxes: dict[str, list[int]] = {
        "gopher": [gx, gy, gx + gopher_s.width, gy + gopher_s.height],
        "leader": [lx, ly, lx + leader_s.width, ly + leader_s.height],
        "pole": [pole_x - 4, pole_top_y, pole_x + 4, pole_bot_y],
        "banner": list(banner_box),
    }

    idx = 0
    for r_idx, count in enumerate(row_counts):
        row_handles = handles[idx : idx + count]
        idx += count
        sp_h = round(pig_base.height * pig_scale)
        sp_w = round(pig_base.width * pig_scale)
        unit_h = tag_h + tag_gap + sp_h
        band_top = top_band + r_idx * row_pitch
        tag_top = round(band_top + (row_pitch - unit_h) / 2)
        pig_top = tag_top + tag_h + tag_gap

        if count == max_cols:
            centers = [x_left + (x_right - x_left) * (i + 0.5) / count for i in range(count)]
        else:
            inset = (x_right - x_left) / (max_cols * 2.6)
            span = (x_right - x_left) - 2 * inset
            if count == 1:
                centers = [(x_left + x_right) / 2]
            else:
                centers = [x_left + inset + span * i / (count - 1) for i in range(count)]

        for handle, cx in zip(row_handles, centers):
            sp = recolor_pig(pig_base, colours[handle]).resize((sp_w, sp_h), Image.Resampling.NEAREST)
            px_x = round(cx - sp_w * 0.56)
            canvas.paste(sp, (px_x, pig_top), sp)

            text_w = d.textlength(handle, font=tag_font)
            pad = round(tag_h * 0.34)
            tw = round(text_w + 2 * pad)
            tag_cx = round(px_x + sp_w * 0.62)
            tx0 = max(12, min(round(x_right + 16 - tw), tag_cx - tw // 2))
            tx1 = tx0 + tw
            ty0, ty1 = tag_top, tag_top + tag_h
            d.rectangle((tx0, ty0, tx1, ty1), fill=TAG_BG, outline=TAG_DARK, width=2)
            d.text(((tx0 + tx1) / 2, (ty0 + ty1) / 2), handle, font=tag_font, fill=TAG_DARK, anchor="mm")

            layout_boxes[f"pig {handle}"] = [px_x, pig_top, px_x + sp_w, pig_top + sp_h]
            layout_boxes[f"tag {handle}"] = [tx0, ty0, tx1, ty1]

    out_dir.mkdir(parents=True, exist_ok=True)
    ver = version.lstrip("v")
    png_path = out_dir / f"PiG-v{ver}-herd.png"
    jpg_path = out_dir / f"PiG-v{ver}-herd.jpg"
    json_path = out_dir / "herd-layout.json"
    canvas.save(png_path)
    canvas.save(jpg_path, quality=95)
    meta = {"version": ver, "width": W, "height": H, "handles": handles, "boxes": layout_boxes}
    json_path.write_text(json.dumps(meta, indent=2) + "\n", encoding="utf-8")
    print(f"Wrote {png_path} ({W}x{H}, {len(handles)} contributors + leader = {len(handles)+1} pigs, rows={row_counts})")
    print(f"Wrote {jpg_path} and {json_path}")
    return meta


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True, help="Release version, e.g. 0.10.0")
    parser.add_argument("--handles", help="Comma-separated GitHub handles (with or without @)")
    parser.add_argument("--since", help="Previous release tag to discover active contributors from GitHub, e.g. v0.9.0")
    parser.add_argument("--repos", default="MichaelKinsy/PiG,MichaelKinsy/pigpen", help="Comma-separated repos to scan when --since is used")
    parser.add_argument("--maintainer", default="@MichaelKinsy", help="Maintainer handle placed at front right beside the leader")
    parser.add_argument("--out-dir", default=".", help="Output directory for PNG, JPG, and herd-layout.json")
    parser.add_argument("--seed", type=int, default=90, help="Deterministic grass-tuft RNG seed")
    args = parser.parse_args()

    if args.handles:
        handles = [h.strip() for h in args.handles.split(",") if h.strip()]
    elif args.since:
        repos = [r.strip() for r in args.repos.split(",") if r.strip()]
        handles = fetch_contributors_since(args.since, repos, args.maintainer)
    else:
        raise SystemExit("Provide either --handles or --since <previous-tag>")

    render_herd(args.version, handles, pathlib.Path(args.out_dir), seed=args.seed)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
