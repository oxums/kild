// The in-browser audit backend (?mock=1): a few hundred deterministic entries
// over the last weeks, filtered with the same rules as the server (logic.ts
// matches), paged newest first by seq. The export is generated in the browser.
// Try: /audit?mock=1&action=member.* ; Verify integrity reports a broken chain
// when the URL has &brokenAudit=1.
import type { AuditEntry, VerifyResult, Workspace } from "@/gen/api/types.gen";
import type { AuditApi, Person } from "./api";
import { AUDIT_UI, matches, type AuditFilter } from "./logic";

const PEOPLE: Person[] = [
  { id: "usr_ada", name: "Ada Lovelace", email: "ada@example.com" },
  { id: "usr_grace", name: "Grace Hopper", email: "grace@example.com" },
  { id: "usr_linus", name: "Linus T.", email: "linus@example.com" },
];
const WORKSPACES: Workspace[] = [
  { id: "wsp_personal", name: "Ada's workspace", slug: "ada", personal: true, createdAt: "2026-01-01T00:00:00Z", updatedAt: "2026-01-01T00:00:00Z" },
  { id: "wsp_acme", name: "Acme", slug: "acme", personal: false, createdAt: "2026-02-01T00:00:00Z", updatedAt: "2026-02-01T00:00:00Z" },
];

type Make = (i: number) => Partial<AuditEntry> & { action: string };
const KINDS: Make[] = [
  (i) => ({ action: "member.added", targetKind: "user", targetId: PEOPLE[i % 3]!.id, targetName: PEOPLE[i % 3]!.email, workspaceId: "wsp_acme", after: { role: "member" } }),
  (i) => ({ action: "member.role_changed", targetKind: "user", targetId: PEOPLE[i % 3]!.id, targetName: PEOPLE[i % 3]!.email, workspaceId: "wsp_acme", before: { role: "member" }, after: { role: "admin" } }),
  (i) => ({ action: "member.removed", targetKind: "user", targetId: PEOPLE[(i + 1) % 3]!.id, targetName: PEOPLE[(i + 1) % 3]!.email, workspaceId: "wsp_acme", before: { role: "member", joinedAt: "2026-03-02T10:00:00Z" } }),
  (i) => ({ action: "invite.created", targetKind: "invite", targetId: `inv_${i}`, targetName: `new${i}@example.com`, workspaceId: "wsp_acme", after: { role: "member", expiresIn: "7d" } }),
  (i) => ({ action: "invite.accepted", targetKind: "invite", targetId: `inv_${i - 1}`, targetName: `new${i - 1}@example.com`, workspaceId: "wsp_acme" }),
  () => ({ action: "auth.sso_signed_in", targetKind: "user", targetId: "usr_grace", targetName: "grace@example.com", meta: { provider: "okta", method: "oidc" } }),
  () => ({ action: "sso.provider_updated", targetKind: "sso_provider", targetId: "sso_okta", targetName: "Okta", before: { clientId: "0oa1", scopes: ["openid", "email"] }, after: { clientId: "0oa1", scopes: ["openid", "email", "groups"], clientSecret: "[redacted]" } }),
  (i) => ({ action: "component.grants_changed", targetKind: "component", targetId: "cmp_victoria", targetName: "victoria-metrics", before: { grants: ["telemetry.read"] }, after: { grants: ["telemetry.read", i % 2 ? "telemetry.write" : "logs.read"] } }),
  () => ({ action: "backup.download", targetKind: "backup", targetId: "bkp_7", targetName: "postgres · nightly", projectId: "prj_example", meta: { decrypt: false, bytes: 48_211_002 } }),
  () => ({ action: "volume.deleted", targetKind: "volume", targetId: "vol_cache", targetName: "redis-cache", projectId: "prj_sidequest", before: { sizeGroup: "small", bytes: 1_073_741_824 } }),
  () => ({ action: "instance.export_created", targetKind: "instance_export", targetId: "exp_3", targetName: "kild-2026-12-01.kildx" }),
  () => ({ action: "audit.exported", targetKind: "audit", meta: { format: "csv", filter: { Action: "member.*" } } }),
];

const H = 3_600_000;
const hex = (n: number) => (Math.imul(n ^ 0x9e3779b9, 0x85ebca6b) >>> 0).toString(16).padStart(8, "0").repeat(8);

function build(): AuditEntry[] {
  const now = Date.now();
  const out: AuditEntry[] = [];
  let t = now - 2 * 60_000;
  for (let seq = 480; seq >= 1; seq--) {
    t -= ((seq * 7919) % 11) * 0.27 * H + 60_000;
    const k = KINDS[(seq * 31) % KINDS.length]!(seq);
    const who = seq % 9 === 0 ? null : PEOPLE[seq % 3]!;
    const token = seq % 5 === 0 && who;
    const main = seq % 7 === 0 && who; // came through the main instance
    out.push({
      id: `aud_${seq.toString(36).padStart(6, "0")}`,
      seq,
      time: new Date(t).toISOString(),
      actorKind: who ? (main ? "main" : token ? "token" : "user") : "system",
      actorId: who?.id,
      actorName: who?.email,
      tokenId: token ? `tok_${seq % 4}` : undefined,
      ip: who ? `203.0.113.${(seq * 13) % 254}` : undefined,
      userAgent: who ? (token ? "kild-cli/0.9.2" : "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_5) Safari/605.1.15") : undefined,
      prevHash: hex(seq - 1),
      hash: hex(seq),
      ...k,
    });
  }
  return out;
}

let entries: AuditEntry[] | null = null;
const all = () => (entries ??= build());
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

export function mockAudit(): AuditApi {
  return {
    async list(f: AuditFilter, after?: string) {
      await sleep(220);
      const before = after ? Number(after) : Infinity;
      const hits = all().filter((e) => e.seq < before && matches(e, f));
      const items = hits.slice(0, AUDIT_UI.pageSize);
      return { items, next: hits.length > items.length ? String(items.at(-1)!.seq) : undefined };
    },
    async verify(): Promise<VerifyResult> {
      await sleep(900);
      const n = all().length;
      if (new URLSearchParams(location.search).has("brokenAudit")) return { checked: 212, ok: false, brokenAt: 212, reason: "hash does not match the entry's content" };
      return { checked: n, ok: true };
    },
    download(f, format) {
      const rows = all().filter((e) => matches(e, f));
      const csvCell = (v: unknown) => {
        const s = v == null ? "" : typeof v === "string" ? v : JSON.stringify(v);
        return /[",\n]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s;
      };
      const cols = ["seq", "id", "time", "actorId", "actorKind", "actorName", "ip", "action", "targetKind", "targetId", "targetName", "workspaceId", "projectId", "before", "after", "meta", "hash"] as const;
      const body =
        format === "csv" ? [cols.join(","), ...rows.map((e) => cols.map((c) => csvCell(e[c])).join(","))].join("\n") : rows.map((e) => JSON.stringify(e)).join("\n");
      const url = URL.createObjectURL(new Blob([body], { type: format === "csv" ? "text/csv" : "application/x-ndjson" }));
      Object.assign(document.createElement("a"), { href: url, download: `kild-audit-mock.${format}` }).click();
      setTimeout(() => URL.revokeObjectURL(url));
    },
    users: async () => PEOPLE,
    workspaces: async () => WORKSPACES,
  };
}
