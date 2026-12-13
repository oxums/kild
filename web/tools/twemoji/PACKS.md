# Twemoji packs (`web/src/assets/twemoji/*.bin`)

Every emoji the web app draws is Twemoji, shipped as gzipped binary packs
(docs/18-ui-design.md "Packing", D33). The format is the owner's kalm project's
(`kalm/interfaces/shared/tools/TWEMOJI_PACK.md`) with three Kild changes, marked
**Kild** below.

| File | Holds |
|---|---|
| `<group>.bin` | that group's emoji, plain (`smileys`, `people`, `nature`, `food`, `activity`, `travel`, `objects`, `symbols`, `flags`) |
| `<group>-<n>.bin` | the group's emoji that take a skin tone, in tone `n` (1 light to 5 dark); only `people` has any |
| `emoji.bin` | the emoji list (`KEL1`): groups, names, keywords, which emoji take a tone |

Built by `bun run gen:twemoji` in `web/` (`tools/twemoji/pack.ts`), which
downloads its sources at that moment only: the
[jdecked/twemoji](https://github.com/jdecked/twemoji) release tarball
(graphics CC-BY 4.0, code MIT) and
[emojibase-data](https://emojibase.dev) `en/data.json` (MIT). Versions are
pinned at the top of `pack.ts`; bump them and rerun to update. The packs are
committed, Vite content-hashes them into `dist/assets/`, and `-tags webembed`
puts them in the Go binary, which serves `assets/` as immutable. The app needs
no internet for emoji.

Read by `web/src/panel/emoji.ts` (`parseEmojiList`, `parseTwemojiPack`,
`expandTwemoji`); round-trip test `web/src/panel/emoji.test.ts`.

Each file is **gzipped** (level 9) as a whole: servers rarely compress binary,
and the browser unzips with `DecompressionStream("gzip")`. What follows is the
unzipped content.

## Numbers

- **uvarint**: unsigned, 7 bits per byte, low bits first; a byte with its top
  bit set is followed by another (protobuf's varint).
- **svarint**: a uvarint of the zigzag form (`0, -1, 1, -2…` → `0, 1, 2, 3…`).
- **coordinate**: an svarint of the value × 100, rounded (0.01 of a unit in
  Twemoji's 36×36 box).
- **string**: a uvarint byte length, then that many UTF-8 bytes.

## Pack (`KTW1`)

```text
magic    4 bytes  "KTW1"
colors   uvarint  N, then N colours
emoji    uvarint  M, then M index entries
records  the M emoji records, back to back, in index order
```

**Colour**: a tag byte, then `3`: `RR GG BB` (`#RGB` stored expanded); `4`:
`RR GG BB AA`; `0`: a string, for any other fill value.

**Index entry**: a uvarint count of code points, the code points as uvarints,
then the uvarint byte length of the record. An emoji's name is Twemoji's file
name: its code points in lowercase hex joined by `-`, U+FE0F dropped unless the
emoji is a ZWJ sequence.

**Record**: a uvarint shape count, then the shapes in drawing order. A shape
starts with a kind byte; its top bit (`0x80`) means extra attributes follow the
shape's data.

| kind | element | then |
|---|---|---|
| 1 | `<path>` | fill, path |
| 2 | `<circle>` | fill, cx cy r |
| 3 | `<ellipse>` | fill, cx cy rx ry |
| 4 | `<g>` opens | fill |
| 5 | closes the innermost open `g` / `defs` / `clipPath` (**Kild**: kalm closed `g` only) | nothing |
| 6 | `<defs>` opens (**Kild**) | fill (0) |
| 7 | `<clipPath>` opens (**Kild**) | fill (0) |

Kinds 6 and 7 exist for the 3 Twemoji 17 emoji that clip (🛜 1f6dc, 🪇 1fa87,
🫨 1fae8); their `id`, `clip-path` and `clipPathUnits` travel as extra
attributes.

**Fill**: a uvarint, `0` for none, else the colour's index + 1.

**Path**: a uvarint segment count, then segments. A segment is one byte: the
SVG command's index in `MmLlHhVvCcSsQqTtAaZz` (low 5 bits) and how many times
its arguments repeat minus 1 (top 3 bits, 1 to 8), then repeats × the
command's argument count of coordinates (`M L T` 2, `H V` 1, `C` 6, `S Q` 4,
`A` 7 with its flags as plain values, `Z` none). Longer runs are split; a split
`M` / `m` run continues as `L` / `l`. A path's first segment, when it is an
absolute `M`, stores its first point relative to the first point of the
emoji's previous path that started so (0,0 for the first).

**Extra attributes**: a string of `name=value` pairs split by `;`
(`transform=rotate(-45 18 18);opacity=.5`).

## Emoji list (`KEL1`)

```text
magic     4 bytes  "KEL1"
groups    uvarint  G, then G × (string "<id>\t<label>", uvarint emoji count)
emoji     every group's emoji in order, each:
            uvarint   code points × 2, + 1 when it takes a skin tone
            svarint   first code point − the previous emoji's first (0 before the first)
            uvarint…  the other code points: 0 = U+200D (ZWJ), 1 = U+FE0F, else the code point
names     string   every emoji's name (emojibase label), in order, joined by "\n"
keywords  string   every emoji's search keywords (emojibase tags, space separated, lower case), joined by "\n"
```

**Kild**: the group string carries an id and a label split by a tab (kalm: one
name), and the `keywords` column is new. It comes last, so a kalm reader still
reads the rest. A toned emoji is the plain one with the modifier right after
its first code point (a U+FE0F there is dropped); an emoji takes a tone only
when all five toned forms are exactly that and Twemoji draws them, so mixed-tone
pairs (🧑🏻‍🤝‍🧑🏿) stay plain.

## Reading it back

Each emoji expands to `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 36 36">`
with its shapes in order, `fill="#rrggbb"` (or the stored value), the extra
attributes as written and numbers with at most 2 decimals. The app builds it
the first time an emoji is drawn and keeps it as a blob URL.
