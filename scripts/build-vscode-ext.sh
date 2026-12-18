#!/usr/bin/env sh
# Build the Kild Functions VS Code extension (extensions/kild-functions) into
# core/fneditor/ext, which the kild binary embeds and serves to the editor
# page (D122). Needs bun. Run after changing the extension: `just vscode-ext`.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
src="$root/extensions/kild-functions"
out="$root/core/fneditor/ext"
command -v bun >/dev/null 2>&1 || { echo "build-vscode-ext: bun is not installed. Install it (https://bun.sh, or: mise install) and run again." >&2; exit 1; }
[ -d "$src/node_modules/@types/vscode" ] || (cd "$src" && bun install --frozen-lockfile 2>/dev/null || bun install)
rm -rf "$out.tmp" && mkdir -p "$out.tmp/media"
# The extension runs in VS Code's web worker extension host: one CommonJS file, vscode external.
bun build "$src/src/extension.ts" --target=browser --format=cjs --external=vscode --minify --outfile="$out.tmp/extension.js"
bun build "$src/src/webview/main.ts" --target=browser --format=iife --minify --outfile="$out.tmp/media/panel.js"
# The editor page runs it before VS Code: where webviews load from, and SHA digests on plain HTTP (D144).
bun build "$src/src/boot.ts" --target=browser --format=iife --minify --outfile="$out.tmp/media/boot.js"
cp "$src/media/panel.css" "$src/media/kild.svg" "$out.tmp/media/"
# .kild/function.json's schema (triggers and limits), from the API's own OpenAPI document (just gen writes it).
mkdir -p "$out.tmp/schemas"
bun "$src/tools/settings-schema.ts" "$root/gen/openapi/kild.json" "$out.tmp/schemas/function-settings.json"
# The manifest VS Code reads, without the build's own fields.
bun -e 'const [from, to] = process.argv.slice(-2); const p = await Bun.file(from).json(); delete p.scripts; delete p.devDependencies; await Bun.write(to, JSON.stringify(p, null, 2) + "\n");' "$src/package.json" "$out.tmp/package.json"
rm -rf "$out" && mv "$out.tmp" "$out"
echo "build-vscode-ext: wrote $out"
