// Runs a TypeScript project file for cmd/kild/iac_ts.go (D352). kild feeds it to node, bun or deno on standard input, so
// nothing is written into the project folder. It calls the file's function once per environment and writes one JSON
// answer to KILD_IAC_OUT; standard output stays the user's.
import { writeFileSync } from "node:fs";
import * as nodeModule from "node:module";

const { KILD_IAC_FILE: file, KILD_IAC_OUT: out, KILD_IAC_COMMAND: command, KILD_IAC_CLOCK: clock, KILD_IAC_SECRETS: secretNames } = process.env;
for (const k of Object.keys(process.env)) if (k.startsWith("KILD_IAC_")) delete process.env[k];

const PROJECT = Symbol.for("kild.project");
const RESOURCE = Symbol.for("kild.resource");

// Which variables the file reads, to find a secret that ends up in its result.
const real = process.env;
const read = new Set();
const secret = new Set((secretNames ?? "").split(",")); // the ones whose name says so
const wasRead = (name) => read.has(name.toUpperCase());
const seen = (key) => typeof key === "string" && read.add(key.toUpperCase()); // Windows ignores the case
const env = new Proxy(real, {
  get(target, key) {
    seen(key);
    return target[key];
  },
  set(target, key, value) {
    seen(key);
    target[key] = value;
    return true;
  },
});
for (const watch of [
  () => (process.env = env),
  () => nodeModule.syncBuiltinESMExports?.(),
  () => {
    const own = globalThis.Deno?.env;
    if (!own) return;
    const { get, toObject } = own;
    own.get = (key) => (seen(key), get.call(own, key));
    own.toObject = () => {
      const all = toObject.call(own);
      Object.keys(all).forEach(seen);
      return all;
    };
  },
]) {
  try {
    watch();
  } catch {
    // a runtime that does not allow it: long values under a secret's name are still found. The same goes for Bun.env, which cannot be replaced.
  }
}

// The second run of the determinism check lives on another day, so a date shows up as a difference every time.
if (clock) {
  const Real = Date;
  const now = () => Real.now() + Number(clock);
  globalThis.Date = new Proxy(Real, {
    construct: (target, args, self) => Reflect.construct(target, args.length ? args : [now()], self === globalThis.Date ? target : self),
    apply: () => new Real(now()).toString(),
    get: (target, key) => (key === "now" ? now : target[key]),
  });
  const format = Intl.DateTimeFormat.prototype;
  const { get } = Object.getOwnPropertyDescriptor(format, "format");
  Object.defineProperty(format, "format", { get() { const f = get.call(this); return (date = now()) => f(date); }, configurable: true }); // prettier-ignore
  const { formatToParts } = format;
  format.formatToParts = function (date = now()) { return formatToParts.call(this, date); }; // prettier-ignore
  const T = globalThis.Temporal?.Now;
  if (T) {
    const { instant, timeZoneId } = T;
    T.instant = () => instant.call(T).add({ milliseconds: Number(clock) });
    T.zonedDateTimeISO = (zone = timeZoneId.call(T)) => T.instant().toZonedDateTimeISO(zone);
    T.plainDateTimeISO = (zone) => T.zonedDateTimeISO(zone).toPlainDateTime();
    T.plainDateISO = (zone) => T.zonedDateTimeISO(zone).toPlainDate();
    T.plainTimeISO = (zone) => T.zonedDateTimeISO(zone).toPlainTime();
  }
}

function fail(message, fix, at) {
  throw Object.assign(new Error(message), { kildFix: fix, kildAt: at });
}

const pointer = (path) => path.map((p) => "/" + String(p).replaceAll("~", "~0").replaceAll("/", "~1")).join("");

/** A copy of value as plain JSON; anything JSON would drop or change without a word is an error that says where. */
function plain(value, path, at, parents = []) {
  const where = (path[0] === "environments" ? path.slice(1) : path).join(".");
  switch (typeof value) {
    case "string":
    case "boolean":
      return value;
    case "number":
      if (!Number.isFinite(value)) fail(`${where} is ${value}, which is not a number Kild can store.`, "Check the calculation that makes it.", at);
      return value;
    case "object":
      break;
    default:
      fail(`${where} is a ${typeof value}, not a value Kild can store.`, "Write text, a number, true, false, a list or an object.", at);
  }
  if (value === null) return null;
  if (value[RESOURCE]) fail(`${where} is the resource ${JSON.stringify(value.key)}, where a value is expected.`, 'Refer to one of its variables: .ref("NAME").', at);
  if (typeof value.then === "function") fail(`${where} is a promise.`, "Put await before it (the function given to defineProject may be async).", at);
  if (parents.includes(value)) fail(`${where} contains itself.`, "Build it without the loop.", at);
  if (typeof value.toJSON === "function") return plain(value.toJSON(), path, at, [...parents, value]);
  const inside = [...parents, value];
  if (Array.isArray(value)) {
    return Array.from(value, (v, i) => {
      if (v === undefined) fail(`${where} has an empty place at position ${i}.`, "Leave it out of the list.", at);
      return plain(v, [...path, i], at, inside);
    });
  }
  const proto = Object.getPrototypeOf(value);
  if (proto !== null && Object.getPrototypeOf(proto) !== null) fail(`${where} is a ${value.constructor?.name || "class"}, not a value Kild can store.`, "Write a plain object: Object.fromEntries(map), [...set].", at);
  const copy = Object.create(null);
  for (const [k, v] of Object.entries(value)) if (v !== undefined) copy[k] = plain(v, [...path, k], at, inside);
  return copy;
}

function strings(value, path, visit) {
  if (typeof value === "string") visit(value, path);
  else if (value && typeof value === "object") for (const [k, v] of Object.entries(value)) strings(v, [...path, k], visit);
}

const kindOf = (v) => (v === null ? "null" : Array.isArray(v) ? "a list" : typeof v === "object" ? "an object" : `a ${typeof v}`);

async function body(project, name, isPR, base, places) {
  const label = isPR ? "PR environments" : `environment ${name}`;
  project.used.clear();
  for (const [k, v] of outside) project.used.set(k, v);
  const made = await project.run(name, isPR, command);
  const example = "End it with: return [web, db];";
  if (made === undefined || made === null) fail(`The function given to defineProject returned nothing for ${label}.`, example, project.at);
  if (made[RESOURCE]) fail(`The function returned one resource for ${label}, not a list.`, example, project.at);
  if (typeof made !== "object") fail(`The function returned ${kindOf(made)} for ${label}.`, example, project.at);
  const { resources: list, ...rest } = Array.isArray(made) ? { resources: made } : made;
  if (list !== undefined && !Array.isArray(list)) fail(`resources is ${kindOf(list)} for ${label}, not a list.`, "Write resources: [web, db].", project.at);

  const all = [];
  for (const [i, item] of (list ?? []).entries()) {
    const r = await item;
    if (!r) continue; // env.is("production") && web
    if (!r[RESOURCE]) fail(`Item ${i + 1} the function returned for ${label} is ${kindOf(r)}, not a resource.`, "Return what service(), database() and the other helpers give you.", project.at);
    all.push(r, ...r[RESOURCE].extra);
  }
  const resources = Object.create(null);
  const lines = {};
  for (const r of all) {
    const { body, at } = r[RESOURCE];
    if (typeof r.key !== "string") fail(`A resource's key is ${kindOf(r.key)}, not text.`, 'Give it one: service("web", { ... }).', at);
    if (r.key in resources) {
      const first = lines[r.key];
      fail(`Two resources have the key ${JSON.stringify(r.key)} in ${label}${first === at ? "" : ` (the first is at ${short(first)})`}.`, "A key is a private hostname, so each needs its own. Rename one, or return it once.", at);
    }
    lines[r.key] = at;
    resources[r.key] = plain(body, [...base, "resources", r.key], at);
    places[pointer([...base, "resources", r.key])] = at;
  }
  places[pointer(base)] = project.at;

  const names = new Set(Object.values(resources).map((r) => String(r.name ?? "").toLowerCase()));
  const missing = (key) => project.used.has(key) && !(key in resources) && !names.has(key);
  const others = plain(rest, base, project.at);
  for (const [key, r] of [...Object.entries(resources), ...Object.entries(others)]) {
    const lost = (other) => fail(`${key} refers to ${other}, but the function did not return ${other} for ${label}.`, `Add it to the list the function returns, or drop the reference.`, lines[key] ?? project.at);
    for (const m of Array.isArray(r.volumes) ? r.volumes : []) if (missing(m?.volume)) lost(m.volume);
    strings(r, [], (s) => {
      for (const m of s.matchAll(/\$\{\{\s*([a-z0-9-]+)\./g)) if (missing(m[1])) lost(m[1]);
    });
  }
  return Object.assign(Object.create(null), { resources }, others);
}

const short = (at) => String(at).replace(/^.*[\\/]/, "");
let outside = [];

async function evaluate() {
  const project = (await import(file)).default;
  if (!project?.[PROJECT]) {
    fail("The file's default export is not a project.", 'End it with: export default defineProject({ environments: ["production"] }, (env) => { ... }), imported from "./kild.gen.ts".');
  }
  if (project[PROJECT] !== 1) fail("kild.gen.ts was written by a newer kild than this one.", "Update kild, or write the file again with this one: kild types", project.at);
  const { environments, pr, project: name, workspace, automations, ...other } = project.options ?? {};
  const unknown = Object.keys(other)[0];
  if (unknown) fail(`defineProject has no option ${JSON.stringify(unknown)}.`, "It takes project, workspace, environments, automations and pr.", project.at);
  if (!Array.isArray(environments) || !environments.length || environments.some((e) => typeof e !== "string")) {
    fail("The file manages no environments.", 'Name them: defineProject({ environments: ["production"] }, ...).', project.at);
  }
  const twice = environments.find((e, i) => environments.indexOf(e) !== i);
  if (twice !== undefined) fail(`The environment ${JSON.stringify(twice)} is listed twice.`, "Keep one of them.", project.at);
  if (environments.includes("default")) fail('An environment cannot be named "default" here: env.pick uses that word for every other environment.', "Rename the environment, or use a YAML project file.", project.at);
  if (pr && environments.includes("pr")) fail('An environment named "pr" and the pr option cannot be told apart.', "Rename the environment, or drop the option.", project.at);

  outside = [...project.used]; // resources made outside the function count for every environment
  const places = { "": project.at };
  const document = plain({ version: 1, project: name, workspace, automations }, [], project.at);
  document.environments = Object.create(null);
  for (const e of environments) document.environments[e] = await body(project, e, false, ["environments", e], places);
  if (pr) document.pr = await body(project, "pr", true, ["pr"], places);

  // Where the value of an environment variable went. Only names and places leave this process, never values.
  const fromEnv = new Set();
  strings(document, [], (s, path) => path.at(-1) === "fromEnv" && fromEnv.add(s));
  const found = [];
  const values = Object.entries(real).filter(([, v]) => v && v.length >= 3);
  strings(document, [], (s, path) => {
    if (path.at(-1) === "fromEnv") return; // a name, not a value
    for (const [name, v] of values) {
      const exact = s === v;
      if (!exact && (v.length < 6 || !(s.includes(v) || s.includes(encodeURIComponent(v))))) continue;
      found.push({ name, path: pointer(path), exact, length: v.length, telling: telling(v), read: wasRead(name), fromEnv: fromEnv.has(name) });
    }
  });
  return { document, places, env: found };
}

/** Whether a value is a secret by its looks: a URL with a password, or a long run of mixed letters and digits. A commit id is neither. */
function telling(v) {
  return /:\/\/[^/@\s]*:[^/@\s]+@/.test(v) || (v.match(/[A-Za-z0-9]{16,}/g) ?? []).some((run) => /[a-z]/.test(run) && /[A-Z]/.test(run) && /[0-9]/.test(run));
}

/** What went wrong, with the values of variables replaced by their names: every one the file read, and in Kild's own messages the secret ones. */
function describe(error) {
  const e = error?.errors?.[0] ?? error; // Bun reports every syntax error at once
  const p = e?.position;
  const hidden = Object.entries(real)
    .filter(([k, v]) => v?.length >= 6 && (secret.has(k) || (wasRead(k) && (!e?.kildFix || telling(v)))))
    .sort(([, a], [, b]) => b.length - a.length); // one may be part of another
  const hide = (text) => hidden.reduce((t, [k, v]) => t.replaceAll(v, () => `$${k}`), String(text ?? ""));
  return {
    message: hide(e?.message ?? e),
    code: String(e?.code ?? ""),
    fix: hide(e?.kildFix),
    at: e?.kildAt || (p?.file ? `${p.file}:${p.line}:${p.column}` : ""),
    stack: String(e?.stack ?? ""), // only read for its file and line, never shown
  };
}

let answer;
try {
  answer = await evaluate();
} catch (error) {
  answer = { error: describe(error) };
}
writeFileSync(out, JSON.stringify(answer));
// Leave even when the file left a timer or a connection open, once what it printed is out.
process.stdout.write("", () => process.stderr.write("", () => process.exit(0)));
