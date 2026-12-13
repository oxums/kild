# Icon pack format

Built by `bun run gen:icons` (`pack.ts`), read by `web/src/panel/icons.ts`, tested
by `web/src/panel/icons.test.ts`. Same approach as the Twemoji packs
(`../twemoji/PACKS.md`). Every file is gzip (level 9) of a 4-byte ASCII magic plus
a body:

- `u`: unsigned LEB128 varint.
- `s`: zigzag varint.
- `text`: `u` length + UTF-8.
- `c`: a coordinate, `s` of value × 100.

## lucide.bin: `KIC1`

```
text version
u    count
repeat count:
  text name            kebab-case, sorted
  text tags            comma-separated
  u    shapes
  repeat shapes:
    byte kind | flags  kind = low 5 bits: 1 path, 2 circle, 3 ellipse, 4 rect, 5 line, 6 polyline, 7 polygon
                       0x80 has fill; rect: 0x40 has rx, 0x20 has ry
    path:     u runs; each run: byte (command index in "MmLlHhVvCcSsQqTtAaZz" | (repeats-1) << 5), then c × args
    circle:   c cx, c cy, c r
    ellipse:  c cx, c cy, c rx, c ry
    rect:     c x, c y, c w, c h, [c rx], [c ry]
    line:     c x1, c y1, c x2, c y2
    poly*:    u n, c × n (x y pairs)
    [text fill]
```

The reader indexes the offsets once and expands an icon's SVG the first time it is drawn.

## svgl.bin: `KSL1` (the catalogue, about 8 KiB)

```
u    categories, then text × categories
u    logos
repeat logos (sorted by title):
  text slug            SVGL file name, e.g. mysql-icon
  text title
  u    n, then u × n   category indexes
  byte light           1: has a light-background variant
  u    chunk           which svgl-<chunk>.bin holds it
```

The reader also accepts short names: lowercased slugs, slugs without the
`-icon` / `_dark` / `_light` / `-wordmark` suffixes, and a few aliases such as
`postgres` and `node`.

## svgl-&lt;n&gt;.bin: `KSV1` (48 logos each)

```
u    count
repeat count:
  text slug
  text svg             for dark backgrounds
  [text svg]           for light backgrounds, when the list says light
```

Logos are put into chunks in the Logos tab's display order: first category, with
the biggest category first. So the first screen needs one or two chunks. Logos
over 48 KiB (embedded bitmaps) are left out.
