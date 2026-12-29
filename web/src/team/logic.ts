// Pure logic of the team screens: roles, invite link parsing, safe SSO
// redirects, quota meter math and parsing, mapping validation. Tested in
// logic.test.ts.
import { bytes } from "@/lib/format";
import type { GroupMapping, InviteItem, InviteView, LeftoverUser, Member, Workspace } from "./api";

// ---------------------------------------------------------------- roles

export const WORKSPACE_ROLES = ["admin", "member", "deployer", "viewer"] as const;
export const PROJECT_ROLES = ["owner", "editor", "deployer", "viewer"] as const;
export type WorkspaceRole = (typeof WORKSPACE_ROLES)[number];
export type ProjectRole = (typeof PROJECT_ROLES)[number];

/** One line each, so a role select explains itself (docs/11-platform-core.md "Permissions"). */
export const ROLE_INFO: Record<string, { label: string; blurb: string }> = {
  admin: { label: "Admin", blurb: "Everything, including members, invites and settings" },
  member: { label: "Member", blurb: "Create projects and change what they can see" },
  deployer: { label: "Deployer", blurb: "Deploy, restart and roll back; no settings" },
  viewer: { label: "Viewer", blurb: "Read-only: canvas, logs and metrics" },
  owner: { label: "Owner", blurb: "Everything in the project, including members" },
  editor: { label: "Editor", blurb: "Change services, variables and settings" },
  user: { label: "User", blurb: "Signs in; access comes from workspaces and projects" },
};

export const roleLabel = (r?: string) => (r ? (ROLE_INFO[r]?.label ?? r.charAt(0).toUpperCase() + r.slice(1)) : "");

/** Workspace admins left if `userId` got `role` (or was removed, role undefined). The server refuses 0 (409 last_admin). */
export function adminsAfter(members: Pick<Member, "userId" | "role">[], userId: string, role?: string): number {
  return members.filter((m) => (m.userId === userId ? role === "admin" : m.role === "admin")).length;
}

// ---------------------------------------------------------------- people

export function initials(name: string, email: string): string {
  const src = name.trim() || email.split("@")[0] || "?";
  const parts = src.split(/[\s._-]+/).filter(Boolean);
  return ((parts[0]?.[0] ?? "?") + (parts.length > 1 ? (parts.at(-1)?.[0] ?? "") : "")).toUpperCase();
}

/** A stable hue per person, for avatars without a picture. */
export function hueOf(s: string): number {
  let h = 0;
  for (let i = 0; i < s.length; i++) h = (h * 31 + s.charCodeAt(i)) >>> 0;
  return h % 360;
}

export function matchesPerson(p: { name: string; email: string }, q: string): boolean {
  const s = q.trim().toLowerCase();
  return !s || p.name.toLowerCase().includes(s) || p.email.toLowerCase().includes(s);
}

// ---------------------------------------------------------------- invites

/**
 * The secret from a URL fragment (`#token=kild_inv_…`). Fragments never
 * reach the server, so the link stays out of logs and Referer headers.
 * Accepts a bare `#kild_inv_…` too (a link mangled by a chat app).
 */
function linkToken(hash: string, type: "inv" | "pwd"): string | null {
  const h = hash.replace(/^#/, "").trim();
  if (!h) return null;
  const token = h.includes("=") ? new URLSearchParams(h).get("token") : h;
  const t = token?.trim();
  return t && new RegExp(`^kild_${type}_[A-Za-z0-9_-]+$`).test(t) ? t : null;
}
export const parseInviteToken = (hash: string) => linkToken(hash, "inv");
/** Of a link that sets a new password (web/src/password). */
export const parsePasswordToken = (hash: string) => linkToken(hash, "pwd");

/** What an invite grants, in words: "Deployer in Acme · Viewer in Billing API". */
export function grantText(v: Pick<InviteView, "workspaceRole" | "workspaceName" | "workspaceId" | "projectRole" | "projectName" | "projectId" | "instanceRole">): string {
  const parts: string[] = [];
  if (v.workspaceRole) parts.push(`${roleLabel(v.workspaceRole)} in ${v.workspaceName || "a workspace"}`);
  if (v.projectRole) parts.push(`${roleLabel(v.projectRole)} on ${v.projectName || "a project"}`);
  if (v.instanceRole === "admin") parts.push("Instance admin");
  return parts.length ? parts.join(" · ") : "An account on this instance";
}

export type InviteState = InviteItem["state"];

/** Why a link no longer works, and what to do. */
export function goneText(state: string): { title: string; body: string } {
  switch (state) {
    case "accepted":
      return { title: "This invite was already used", body: "Each link works once. If it was you, just sign in. Otherwise ask the person who invited you for a new link." };
    case "revoked":
      return { title: "This invite was revoked", body: "Whoever sent it took it back. Ask them for a new link if you still need access." };
    case "expired":
      return { title: "This invite has expired", body: "Invite links only work for a limited time. Ask the person who invited you to send a new one." };
    default:
      return { title: "This invite no longer works", body: "Ask the person who invited you for a new link." };
  }
}

const KEY_PENDING = "kild.invite.pending";

/** Keeps the token across a full-page SSO round trip (the fragment is lost on the way). */
export function rememberInvite(token: string | null) {
  try {
    if (token) sessionStorage.setItem(KEY_PENDING, token);
    else sessionStorage.removeItem(KEY_PENDING);
  } catch {
    // private mode: the link has to be opened again after SSO
  }
}

export function pendingInvite(): string | null {
  try {
    return sessionStorage.getItem(KEY_PENDING);
  } catch {
    return null;
  }
}

// ---------------------------------------------------------------- SSO

/** A same-origin path only (the server checks too): no scheme, no `//host`, no backslash tricks. */
export function safeRedirect(path: string | null | undefined, fallback = "/"): string {
  if (!path || typeof path !== "string") return fallback;
  if (!path.startsWith("/") || path.startsWith("//") || path.startsWith("/\\") || /[\r\n\t]/.test(path)) return fallback;
  try {
    const u = new URL(path, "http://k.invalid");
    // "/.//host" is a path here, and what is left of it without the dot is another site.
    if (u.origin !== "http://k.invalid" || u.pathname.startsWith("//")) return fallback;
    return u.pathname + u.search;
  } catch {
    return fallback;
  }
}

/** Where `/signin?next=` leads: a path of this Kild, and never back to the sign-in or the setup. */
export function afterSignIn(next: string | null | undefined): string {
  const to = safeRedirect(next);
  if (/^\/(signin|setup)(\/|\?|$)/.test(to)) return "/";
  return to === safeRedirect(next, "") ? to + (/#.*$/.exec(next!)?.[0] ?? "") : to; // the fragment stays in this browser
}

/** Where a sign-in (or "Connect") button goes: a full page navigation to the server's flow. */
export function ssoStartUrl(providerId: string, redirect?: string, link = false): string {
  const q = new URLSearchParams();
  q.set("redirect", safeRedirect(redirect));
  if (link) q.set("link", "true");
  return `/v1/sso/${encodeURIComponent(providerId)}/start?${q}`;
}

export interface MappingErrors {
  group?: string;
  workspace?: string;
  role?: string;
}

/** Same rules as the server (core/sso validate), checked as the admin types. */
export function validateMappings(list: GroupMapping[], workspaces: Pick<Workspace, "id">[]): MappingErrors[] {
  const seen = new Map<string, number>();
  return list.map((m, i) => {
    const e: MappingErrors = {};
    const g = m.group.trim();
    const key = `${m.scope}|${m.workspaceId ?? ""}|${g}`;
    if (!g) e.group = "Enter the group name the provider sends";
    else if (seen.has(key)) e.group = `Same as mapping ${seen.get(key)! + 1}`;
    if (g) seen.set(key, seen.get(key) ?? i);
    if (m.scope === "instance" && m.role !== "admin" && m.role !== "user") e.role = "Instance roles are admin or user";
    if (m.scope === "workspace") {
      if (!m.workspaceId) e.workspace = "Pick a workspace";
      else if (!workspaces.some((w) => w.id === m.workspaceId)) e.workspace = "That workspace no longer exists";
      if (!(WORKSPACE_ROLES as readonly string[]).includes(m.role)) e.role = "Pick a workspace role";
    }
    return e;
  });
}

export const hasErrors = (es: MappingErrors[]) => es.some((e) => e.group || e.workspace || e.role);

/** "example.com, @acme.io" → ["example.com", "acme.io"], plus the entries that aren't domains. */
export function parseDomains(text: string): { domains: string[]; invalid: string[] } {
  const domains: string[] = [];
  const invalid: string[] = [];
  for (const raw of text.split(/[\s,;]+/)) {
    const d = raw.trim().toLowerCase().replace(/^@/, "");
    if (!d) continue;
    if (/^(?=.{1,253}$)([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$/.test(d)) {
      if (!domains.includes(d)) domains.push(d);
    } else invalid.push(raw.trim());
  }
  return { domains, invalid };
}

// ---------------------------------------------------------------- quotas

export type MeterTone = "ok" | "warn" | "over" | "unlimited";

/** Fill (0–1) and tone of a used/limit meter. 0 = unlimited. */
export function meter(used: number, limit: number, warnAt = 0.8): { fill: number; tone: MeterTone; pct: number } {
  if (!limit || limit <= 0) return { fill: 0, tone: "unlimited", pct: 0 };
  const ratio = Math.max(0, used) / limit;
  return { fill: Math.min(1, ratio), tone: ratio > 1 || (ratio === 1 && used > 0) ? "over" : ratio >= warnAt ? "warn" : "ok", pct: Math.round(ratio * 100) };
}

/** A dimension's value as people read it: bytes as 2gb, vCPU as 1.5, counts as integers. */
export function formatDim(v: number, unit?: string): string {
  if (unit === "bytes") return v > 0 ? bytes(v, 1) : "0";
  if (unit === "vCPU") return Number.isInteger(v) ? String(v) : v.toFixed(2).replace(/0+$/, "").replace(/\.$/, "");
  return String(Math.round(v));
}

const BYTE_UNITS: Record<string, number> = { b: 1, k: 1024, kb: 1024, kib: 1024, m: 1024 ** 2, mb: 1024 ** 2, mib: 1024 ** 2, g: 1024 ** 3, gb: 1024 ** 3, gib: 1024 ** 3, t: 1024 ** 4, tb: 1024 ** 4, tib: 1024 ** 4 };

/** Parses a limit as typed: "10gb", "512 MiB", "1.5", "500m" (millicores), "" or "0" = unlimited. null when it can't be read. */
export function parseDim(text: string, unit?: string): number | null {
  const s = text.trim().toLowerCase().replace(/\s+/g, "");
  if (!s || s === "unlimited" || s === "∞") return 0;
  if (unit === "bytes") {
    const m = /^(\d+(?:\.\d+)?)([a-z]*)$/.exec(s);
    if (!m) return null;
    const mult = m[2] ? BYTE_UNITS[m[2]] : 1024 ** 3; // a bare number means GB: nobody sets a byte quota in bytes
    return mult ? Math.round(Number(m[1]) * mult) : null;
  }
  if (unit === "vCPU") {
    const m = /^(\d+(?:\.\d+)?)(m)?$/.exec(s);
    if (!m) return null;
    return m[2] ? Number(m[1]) / 1000 : Number(m[1]);
  }
  return /^\d+$/.test(s) ? Number(s) : null;
}

/** The setting behind a dimension at a level. */
export const limitKey = (level: "workspace" | "project", dim: string) => `quota.${level}.${dim}`;

/** Owned data a user delete asks about (D309): one row per kind they have, none when the count is 0. Unknown counts (the count failed) keep every row. */
export interface OwnedRow {
  key: "gitCredentials" | "aiKeys";
  label: string;
  count?: number;
}
export function ownedRows(owned: { gitCredentials: number; aiKeys: number } | null): OwnedRow[] {
  const rows: OwnedRow[] = [
    { key: "gitCredentials", label: "Also delete their git credentials", count: owned?.gitCredentials },
    { key: "aiKeys", label: "Also delete their AI keys", count: owned?.aiKeys },
  ];
  return owned ? rows.filter((r) => (r.count ?? 0) > 0) : rows;
}

// ---------------------------------------------------------------- leftovers of deleted users (D311)

/** A former user's name: their name or email from the audit log, else their id. */
export const leftoverWho = (o: Pick<LeftoverUser, "userId" | "name" | "email">) => o.name || o.email || o.userId;

const plural = (n: number, one: string) => `${n} ${one}${n === 1 ? "" : "s"}`;

/** "2 git credentials · 1 AI key". */
export function leftoverSummary(o: Pick<LeftoverUser, "gitCredentials" | "aiKeys">): string {
  return [o.gitCredentials && plural(o.gitCredentials, "git credential"), o.aiKeys && plural(o.aiKeys, "AI key")].filter(Boolean).join(" · ");
}

/** The list without one record (recounted), or without the whole user when it was their last one or no record id is given. */
export function dropLeftover(list: LeftoverUser[], userId: string, recordId?: string): LeftoverUser[] {
  return list.flatMap((o) => {
    if (o.userId !== userId) return [o];
    const records = recordId ? o.records.filter((r) => r.id !== recordId) : [];
    if (!records.length) return [];
    return [{ ...o, records, gitCredentials: records.filter((r) => r.kind === "git_credential").length, aiKeys: records.filter((r) => r.kind === "ai_key").length }];
  });
}
