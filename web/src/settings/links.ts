// Setting links (docs/18-ui-design.md "Setting links"): every setting has one
// address, /settings#<key>, the way VS Code has "Copy Setting URL"
// (code.visualstudio.com/docs/configure/settings) and macOS System Settings opens
// a pane at an anchor (x-apple.systempreferences:<pane>?<anchor>). A component
// instance's config field is "<instance>:<field>" (cmp_docker:socket, or the
// component name, c/container:socket, for its default instance) and the same
// /settings#… link forwards to /components/<id>#<field>. ?scope=project:<id>
// edits at a scope below the instance.
import type { SettingDef, SettingScope } from "./types";

export interface ScopeRef {
  scope: SettingScope;
  id?: string;
}

const SCOPES: SettingScope[] = ["instance", "workspace", "project", "environment", "user"];

/** "project:prj_1" → {scope, id}; "instance" and "user" need no id. Anything else is ignored. */
export function parseScope(s: string | undefined): ScopeRef | undefined {
  if (!s) return undefined;
  const [scope, id] = s.split(":", 2) as [SettingScope, string | undefined];
  if (!SCOPES.includes(scope)) return undefined;
  if (scope === "instance" || scope === "user") return { scope };
  return id ? { scope, id } : undefined;
}

export function formatScope(r: ScopeRef | undefined): string | undefined {
  return r ? (r.id ? `${r.scope}:${r.id}` : r.scope) : undefined;
}

export function allows(def: SettingDef, scope: SettingScope): boolean {
  return scope === "instance" || !!def.scopes?.includes(scope);
}

/** Where a change to def lands: the linked scope when the setting allows it, else your own, else the instance's. */
export function targetOf(def: SettingDef, scope: ScopeRef | undefined): ScopeRef {
  if (scope && allows(def, scope.scope)) return scope;
  return allows(def, "user") ? { scope: "user" } : { scope: "instance" };
}

/** The path (and search) of a setting's link; prefix location.origin to share it. */
export function settingPath(key: string, scope?: string): string {
  return `/settings${scope ? `?scope=${encodeURIComponent(scope)}` : ""}#${encodeURI(key)}`;
}

/** A URL hash as text; a malformed escape stays as typed. */
export function decodeHash(h: string): string {
  try {
    return decodeURIComponent(h.replace(/^#/, ""));
  } catch {
    return h.replace(/^#/, "");
  }
}

/** "cmp_docker:socket" → {instance, field}; plain setting keys have no colon. */
export function parseComponentKey(key: string): { instance: string; field: string } | undefined {
  const i = key.lastIndexOf(":");
  if (i <= 0 || i === key.length - 1) return undefined;
  return { instance: key.slice(0, i), field: key.slice(i + 1) };
}

/** An instance by id, or by component name (its default instance first). */
export function resolveInstance<T extends { id: string; component: string; isDefault: boolean }>(list: T[], ref: string): T | undefined {
  return list.find((c) => c.id === ref) ?? list.filter((c) => c.component === ref).sort((a, b) => Number(b.isDefault) - Number(a.isDefault))[0];
}

/** Dotted words that could be keys; the caller keeps only the ones it knows (the loaded defs), so no guessing. */
const CANDIDATE = /[a-z0-9_]+(?:\.[a-z0-9_]+)+/g;

/** Splits text into plain runs and known setting keys. */
export function findSettingKeys(text: string, known: (key: string) => boolean): (string | { key: string })[] {
  const out: (string | { key: string })[] = [];
  let last = 0;
  for (const m of text.matchAll(CANDIDATE)) {
    const at = m.index;
    // Part of a longer word (a URL path, an e-mail, a file name): not a key.
    const before = text[at - 1];
    if (before && /[\w./@-]/.test(before)) continue;
    if (!known(m[0])) continue;
    if (at > last) out.push(text.slice(last, at));
    out.push({ key: m[0] });
    last = at + m[0].length;
  }
  if (last < text.length) out.push(text.slice(last));
  return out;
}
