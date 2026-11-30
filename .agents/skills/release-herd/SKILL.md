---
name: release-herd
description: Generate a pixel-art PiG release herd image (PNG, JPG, and layout JSON) directly inside the repository for any release version and contributor list.
---

<!--
SPDX-License-Identifier: MIT
-->

# Generate a PiG release herd image

Generates the 16:9 retro pixel-art release herd image (`PiG-v<version>-herd.png`,
`PiG-v<version>-herd.jpg`, and `herd-layout.json`) entirely inside the
repository with zero external image model calls.

## Included sprite assets (`assets/`)

- `assets/pig_base.png` — recolourable pixel-art running pig (body, speed
  trails, dust puff, rosy cheeks, eyes, dark outline)
- `assets/leader.png` — dark teal-green leader pig with the wooden flagpole
  holster strapped to its back
- `assets/gopher.png` — flying Go gopher with red, blue, and yellow speed trails
  (Go gopher designed by Renee French, CC-BY-4.0)

## Step 1: Decide the contributor list

By default, include only contributors active in the release window since the
previous release tag (plus `@MichaelKinsy` at the front right beside the leader):

1. Check GitHub issues and PRs created or closed since the previous tag across
   `MichaelKinsy/PiG` and `MichaelKinsy/pigpen`, plus commit `Co-authored-by`
   trailers and Discord/issue credits named in the release notes.
2. Confirm exact GitHub login casing before rendering (`gh api users/<login> -q .login`).
3. Keep the list accurate to the release — do not inflate it with inactive
   handles from older releases unless the user explicitly asks for a combined
   herd.

## Step 2: Run the generator

From the repository root, using an explicit verified handle list:

```bash
uv run .agents/skills/release-herd/scripts/generate_herd.py \
  --version <X.Y.Z> \
  --handles "@alice,@bob,@MichaelKinsy" \
  --out-dir <output-dir>
```

Or auto-discover active issue/PR authors since the previous release tag via `gh`:

```bash
uv run .agents/skills/release-herd/scripts/generate_herd.py \
  --version <X.Y.Z> \
  --since v<PREV_X.Y.Z> \
  --out-dir <output-dir>
```

The script automatically:

- splits 1–28 contributors into balanced staggered rows (1 to 5 rows) with equal
  vertical pitch and horizontal spacing;
- assigns distinct high-contrast colours from `PALETTE` (reserving `#7A5A4F`
  brown for `@MichaelKinsy` and `#2F6B5E` dark teal-green for the unlabelled
  leader);
- mounts the wooden flagpole directly inside the leader pig's back holster and
  draws the rippled teal swallowtail banner reading `PiG <X.Y.Z>` in a crisp
  pixel bitmap font;
- writes `PiG-v<X.Y.Z>-herd.png`, `PiG-v<X.Y.Z>-herd.jpg`, and
  `herd-layout.json`.

## Step 3: Visually inspect the output

Open the generated `PiG-v<X.Y.Z>-herd.png` and verify:

1. Exact contributor count (`N` tagged pigs + 1 unlabelled leader = `N + 1` pigs).
2. Exact spelling and casing of every `@handle` tag.
3. Banner reads `PiG <X.Y.Z>` cleanly with no overlap against the gopher.
4. Wooden pole emerges cleanly from the leader's back holster.

## Optional: Animated loop clip

To turn the still into an 8-second 24 fps seamless loop clip, attach
`PiG-v<X.Y.Z>-herd.png` as the first frame in a video model and prompt for a
tracking shot keeping all pigs galloping in place while scrolling the star
streaks and hill grass right-to-left; keep `herd-layout.json` to stamp sharp
name tags back onto each video frame if the video model softens text.

Note: GitHub immutable releases do not allow uploading new assets after a
release is published; attach `PiG-v<X.Y.Z>-herd.jpg` before publishing a draft
release (or post it directly in the release social thread).
