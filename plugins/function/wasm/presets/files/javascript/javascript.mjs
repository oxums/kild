// Makes a component from a JavaScript or TypeScript function: installs its
// package.json, bundles it with esbuild behind runtime.js and lets
// componentize-js start it once inside a WebAssembly sandbox. What went wrong
// goes to KILD_DIAGNOSTICS, one JSON object per line; diagnostics.go reads it.
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import fs from "node:fs";
import { SourceMap, createRequire, isBuiltin } from "node:module";
import os from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";

const env = process.env;
const app = env.KILD_APP ?? "/app";
const cache = env.KILD_CACHE ?? "/kild/cache";
const tool = env.KILD_TOOL ?? "/kild/tool";
const run = env.KILD_RUN ?? "/kild/run";
const wit = env.KILD_WIT ?? "/kild/wit";
const entry = env.KILD_ENTRY;

const { build, formatMessages } = createRequire(path.join(tool, "package.json"))("esbuild");
const { componentize } = await import(pathToFileURL(path.join(tool, "node_modules/@bytecodealliance/componentize-js/src/componentize.js")).href);

function report(entry) {
  fs.appendFileSync(env.KILD_DIAGNOSTICS, `kild-diagnostic: ${JSON.stringify(entry)}\n`);
}

const read = (file) => (fs.existsSync(file) ? fs.readFileSync(file) : Buffer.alloc(0));

/** Installs what package.json asks for and returns the folder that has node_modules. The
 * same package.json and lock file never need the network again. */
function install() {
  const file = path.join(app, "package.json");
  if (!fs.existsSync(file)) return app;
  let manifest;
  try {
    manifest = JSON.parse(fs.readFileSync(file, "utf8").replace(/^\uFEFF/, ""));
  } catch (e) {
    console.log(`package.json: ${e.message}`);
    const at = /line (\d+) column (\d+)/.exec(e.message);
    report({ file: "package.json", message: `this is not valid JSON: ${e.message}`, unit: "utf16", line: Number(at?.[1] ?? 0), column: Number(at?.[2] ?? 0) });
    return null;
  }
  const wanted = Object.values({ ...manifest?.dependencies, ...manifest?.optionalDependencies });
  if (!wanted.length && !manifest?.workspaces) return app;
  const lock = ["package-lock.json", "npm-shrinkwrap.json"].find((f) => fs.existsSync(path.join(app, f)));
  // Folders of the function's own are only there when npm runs in it.
  const local = manifest.workspaces || wanted.some((v) => typeof v !== "string" || /^(file|link|portal|patch|workspace|catalog):|^[./~]/.test(v));
  let folder = app;
  if (!local) {
    const files = ["package.json", lock, ".npmrc"].filter(Boolean);
    const key = createHash("sha256");
    for (const f of files) key.update(f).update("\0").update(createHash("sha256").update(read(path.join(app, f))).digest());
    const all = path.join(cache, "modules");
    folder = path.join(all, key.digest("hex"));
    if (fs.existsSync(path.join(folder, "done"))) return folder;
    fs.rmSync(all, { recursive: true, force: true });
    fs.mkdirSync(folder, { recursive: true });
    for (const f of files) if (fs.existsSync(path.join(app, f))) fs.copyFileSync(path.join(app, f), path.join(folder, f));
  }
  const args = [lock ? "ci" : "install", "--omit=dev", "--ignore-scripts", "--no-audit", "--no-fund", "--no-update-notifier", "--prefer-offline", "--fetch-retries=1", "--cache", path.join(cache, "npm")];
  const npm = spawnSync("npm", args, { cwd: folder, encoding: "utf8", stdio: ["ignore", "inherit", "pipe"], maxBuffer: 64 << 20, shell: os.platform() === "win32" });
  process.stdout.write(npm.stderr ?? "");
  if (npm.status === 0) {
    if (!local) fs.writeFileSync(path.join(folder, "done"), "");
    return folder;
  }
  const text = `${npm.error ?? ""}\n${npm.stderr ?? ""}`;
  const code = /npm (?:error|ERR!) code (\w+)/.exec(text)?.[1] ?? "";
  const lines = [...text.matchAll(/^npm (?:error|ERR!) (?!code |A complete log)(.*)$/gm)].map((m) => m[1]).filter((l) => l.trim());
  const network = /ENOTFOUND|EAI_AGAIN|ECONNREFUSED|ETIMEDOUT|ENETUNREACH|ECONNRESET|ENOTCACHED/.test(code + text);
  report({ file: "package.json", code, kind: network ? "network" : "npm", message: network ? "the packages of package.json could not be downloaded" : lines.slice(0, 6).join("\n") || "npm could not install the packages" });
  return null;
}

/** An error or a warning of esbuild's; its lines count from 1, its columns are bytes from 0. */
function esbuildMessage(m, severity) {
  const at = m.location && (!m.location.namespace || m.location.namespace === "file") ? m.location : null;
  const missing = /^Could not resolve "([^"]+)"/.exec(m.text)?.[1];
  const more = missing && !/^[./]/.test(missing) ? { kind: isBuiltin(missing) ? "node" : "module", name: missing } : {};
  report({ severity, message: m.text, unit: "byte", ...(at && { file: at.file, line: at.line, column: at.column + 1, endLine: at.line, endColumn: at.column + 1 + at.length }), ...more });
}

async function bundle(options, modules) {
  try {
    const result = await build({
      bundle: true,
      format: "esm",
      platform: "browser", // the web's APIs, without Node's modules
      conditions: ["worker"],
      target: "es2023",
      external: ["wasi:*"],
      absWorkingDir: app,
      nodePaths: [path.join(modules, "node_modules")],
      define: { "process.env.NODE_ENV": '"production"' },
      loader: { ".node": "empty", ".txt": "text", ".md": "text", ".html": "text", ".svg": "text", ".wasm": "binary" },
      sourcemap: "external",
      sourcesContent: false,
      write: false,
      metafile: true,
      outfile: path.join(app, "app.js"),
      logLevel: "silent",
      ...options,
    });
    return result;
  } catch (e) {
    if (!Array.isArray(e.errors)) throw e;
    console.log((await formatMessages(e.errors.slice(0, 200), { kind: "error" })).join("\n"));
    e.errors.slice(0, 1000).forEach((m) => esbuildMessage(m, "error"));
    return null;
  }
}

/** Where the function's code is that a line of an error of the engine's names. */
function mapStack(text, name, map) {
  for (const [, line, column] of text.matchAll(new RegExp(`${name.replace(".", "\\.")}:(\\d+):(\\d+)`, "g"))) {
    const found = map.findEntry(Number(line) - 1, Number(column) - 1);
    if (!found?.originalSource) continue;
    const file = path.relative(app, path.resolve(app, found.originalSource)).replaceAll(path.sep, "/");
    if (!file.startsWith("..") && !file.startsWith("node_modules/")) return { file, line: found.originalLine + 1, column: found.originalColumn + 1, unit: "utf16" };
  }
  return null;
}

async function main() {
  const modules = install();
  if (!modules) return 1;
  const source = path.join(app, entry).replaceAll(path.sep, "/");
  const first = await bundle({ entryPoints: [source] }, modules);
  if (!first) return 1;
  const warnings = first.warnings.slice(0, 200);
  console.log((await formatMessages(warnings, { kind: "warning" })).join("\n"));
  warnings.forEach((m) => esbuildMessage(m, "warning"));

  // Three ways to answer: handlers, an own listener for fetch, or wasi:http's incomingHandler.
  const names = Object.values(first.metafile.outputs).find((o) => o.entryPoint)?.exports ?? [];
  const code = first.outputFiles.find((f) => f.path.endsWith(".js")).text;
  const handlers = ["default", "fetch", "scheduled", "queue"].some((n) => names.includes(n));
  const own = names.includes("incomingHandler");
  if (!handlers && !own && !code.includes("addEventListener")) {
    console.log(`${entry} has no handler`);
    report({ file: entry, kind: "handler" });
    return 1;
  }
  const from = JSON.stringify(source);
  const runtime = JSON.stringify(path.join(run, "runtime.js").replaceAll(path.sep, "/"));
  const listens = !own && handlers;
  const contents = [
    `import { serve } from ${runtime};`,
    own ? `export { incomingHandler } from ${from};` : listens ? `import * as user from ${from};\nserve(user);` : `import ${from};`,
  ].join("\n");
  const whole = await bundle({ stdin: { contents, resolveDir: app, sourcefile: "kild-function.js" }, define: { "process.env.NODE_ENV": '"production"', KILD_HANDLERS: String(listens) } }, modules);
  if (!whole) return 1;

  // componentize-js shows the sandbox the folder that the bundle is in: it gets one of its own.
  const folder = fs.mkdtempSync(path.join(os.tmpdir(), "kild-js-"));
  const name = "function.js";
  const bundled = whole.outputFiles.find((f) => f.path.endsWith(".js")).text;
  fs.writeFileSync(path.join(folder, name), bundled);
  process.chdir(folder);
  try {
    const { component } = await componentize({ sourcePath: path.join(folder, name), sourceName: name, witPath: wit, worldName: "function" });
    fs.writeFileSync(env.KILD_WASM, component);
    return 0;
  } catch (e) {
    const text = String(e?.message ?? e);
    console.log(text);
    const map = new SourceMap(JSON.parse(whole.outputFiles.find((f) => f.path.endsWith(".map")).text));
    // The engine writes: Exception while evaluating top-level script / file:line:column Error: text / a stack.
    const said = /(?:^|\s)(?:(\w*(?:Error|Exception)): )(.*)$/m.exec(text.replace(/^Failed to initialize component.*$/m, "").replace(/^Exception while .*$/m, ""));
    const call = /unknown imported function: '([^']+)' '([^']+)'/.exec(text);
    const message = call ? `${call[1]} ${call[2]} was called while the function was compiled` : (said?.[2].replace(/:$/, "") ?? text.split("\n").slice(0, 8).join("\n"));
    report({ severity: "error", code: call ? "" : said?.[1], message, kind: "start", ...(mapStack(text, name, map) ?? { generated: true }) });
    return 1;
  }
}

process.exitCode = await main();
