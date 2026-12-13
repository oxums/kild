# Terminal look (installer and CLI)

One visual language for `scripts/install.sh` (POSIX sh) and the `kild` CLI (Go). The owner asked for it to look as good as the web wizard, after Astro's `create astro` and OpenAI's Codex CLI.

## References

- `create astro` (withastro/astro, `packages/create-astro`, built on `@clack/prompts` and `@astrojs/cli-kit`): a mascot greeting, a short coloured **label chip in a left gutter** for each step (`dir`, `tmpl`, `deps`, `git`), spinners that resolve in place to a ✔ line, a final "next steps" block.
- `@clack/prompts`: a vertical rail (`│`) joining steps, `◆` active prompt, `◇` answered prompt, `▲` warning, `■` cancel, and an ASCII fallback set when the terminal is not Unicode.
- OpenAI Codex CLI (openai/codex, `codex-rs/tui`): rounded bordered panels for the session header, muted (dim) secondary text, colour used sparingly for state, compact one-line status rows.
- no-color.org (`NO_COLOR`), `CLICOLOR_FORCE`/`FORCE_COLOR`, and the clig.dev guidelines (human output by default, `--json` for machines, no colour or animation when not a TTY).

## Rules

| Element | Unicode | ASCII fallback | Colour |
|---|---|---|---|
| Brand chip (first line) | ` kild ` on the accent | `[kild]` | accent `#4d94f5` (truecolor), 256-colour 75, else blue |
| Step label in the gutter | right-aligned, 6 columns, lowercase: `host`, `deps`, `fetch`, `verify`, `units`, `start` | same | dim |
| Rail between steps | `│` | `\|` | dim |
| Done | `✔` | `+` | green |
| Warning | `▲` | `!` | yellow |
| Failed | `✖` | `x` | red |
| Info / pending | `●` | `*` | dim |
| Active prompt | `◆` | `>` | accent |
| Answered prompt | `◇` | `o` | dim |
| Spinner | `◐◓◑◒` at 120 ms (only on a TTY) | `|/-\` | accent |
| Panels (next steps, summaries) | rounded `╭─╮ │ ╰─╯` | `+-+ \| +-+` | border dim, title bold |

- **Errors** are always three parts in the same layout: `✖ <what happened>` (bold), then `why  <cause>` and `fix  <exact command or setting>` (labels dim, the command in the accent colour, copyable on its own line).
- **Colour** only when the stream is a TTY, `TERM` is not `dumb` and `NO_COLOR` is unset. `CLICOLOR_FORCE=1` or `FORCE_COLOR=1` forces it.
- **Unicode** when `LC_ALL`/`LC_CTYPE`/`LANG` mention UTF-8 (on Windows: always, Windows Terminal and conhost handle it) and `TERM` is not `linux`; `KILD_ASCII=1` forces ASCII.
- **Width**: wrap to the terminal width (min 40, max 100); panels shrink with it.
- **Not a TTY** (CI logs, pipes): no spinner frames, no cursor movement, no colour; each finished step is one plain line.
- **`--json`** (CLI) prints one JSON document (or NDJSON for streams) and nothing else on stdout; progress and prompts go to stderr or are skipped.
- **Non-interactive**: every prompt has a flag or env var; with `--yes` or no TTY, prompts take their default or fail with a what/why/fix error naming the flag.
