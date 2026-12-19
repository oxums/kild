// Token and trust-rule operations shared by buttons, context menus and the
// palette. Dangerous ones confirm first (typed name, GitHub's pattern) and
// every failure toasts what / why / fix.
import { queryClient } from "@/app/queryClient";
import { copy } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { tokensApi } from "./api";
import { bindingLabel, type Directory } from "./logic";
import { problemOf } from "./parts";
import { dropTrust, putTokens, putTrust } from "./queries";
import type { Token, Trust, TrustInput } from "./types";

const fail = (title: string, err: unknown) => {
  const p = problemOf(err);
  toast({ title, description: `${p.what}: ${p.why} ${p.fix}`, tone: "danger", duration: 9000 });
};

export const copyId = (id: string) => copy(id, "id");

/** Revoke after typing the token's name. Anything using it fails on its next request. */
export async function revokeToken(t: Token, dir?: Directory): Promise<boolean> {
  const ok = await confirm({
    title: `Revoke “${t.name}”?`,
    body: `The token ending ${t.hint} (${bindingLabel(t, dir)}) stops working immediately. Scripts and CI using it fail on their next request until you give them a new token. This can't be undone.`,
    confirmLabel: "Revoke token",
    danger: true,
    typeToConfirm: t.name,
  });
  if (!ok) return false;
  const before = t;
  putTokens(queryClient, { ...t, revokedAt: new Date().toISOString() });
  try {
    await tokensApi.revoke(t.id);
    toast({ title: `Revoked “${t.name}”`, description: "It no longer works anywhere.", tone: "success" });
    return true;
  } catch (err) {
    putTokens(queryClient, before);
    fail(`Couldn't revoke “${t.name}”`, err);
    return false;
  }
}

/** Renames a token in place (the list shows the new name at once) and rolls back if the server refuses. */
export async function renameToken(t: Token, name: string): Promise<boolean> {
  const n = name.trim();
  if (!n || n === t.name) return n === t.name;
  putTokens(queryClient, { ...t, name: n });
  try {
    putTokens(queryClient, await tokensApi.rename(t.id, n));
    return true;
  } catch (err) {
    putTokens(queryClient, t);
    fail(`Couldn't rename “${t.name}”`, err);
    return false;
  }
}

/** A saved rule as the input the API takes (PUT replaces every setting). */
export function inputOf(t: Trust): TrustInput {
  return {
    name: t.name,
    provider: t.provider || undefined,
    issuer: t.issuer,
    audience: t.audience,
    subject: t.subject,
    claims: t.claims ?? undefined,
    environmentId: t.environmentId || undefined,
    scopes: t.scopes ?? undefined,
    ttlSeconds: t.ttlSeconds,
    disabled: t.disabled,
  };
}

/** Turns a rule off or on. Saving makes you its owner, so the toast says so when that changes. */
export async function toggleTrust(t: Trust, meId?: string) {
  const next = { ...t, disabled: !t.disabled };
  putTrust(queryClient, next);
  try {
    const saved = await tokensApi.updateTrust(t.projectId, t.id, { ...inputOf(t), disabled: !t.disabled });
    putTrust(queryClient, saved);
    toast({
      title: saved.disabled ? `Turned off “${t.name}”` : `Turned on “${t.name}”`,
      description: saved.disabled ? "CI can't exchange tokens with it until you turn it back on. Tokens it issued expire on their own." : meId && t.ownerId !== meId ? "Tokens it issues now act as you (whoever saves a rule owns it)." : "CI can exchange tokens with it again.",
      tone: "success",
    });
  } catch (err) {
    putTrust(queryClient, t);
    fail(`Couldn't ${t.disabled ? "turn on" : "turn off"} “${t.name}”`, err);
  }
}

export async function deleteTrust(t: Trust): Promise<boolean> {
  const ok = await confirm({
    title: `Delete trust rule “${t.name}”?`,
    body: `CI that uses it can no longer get Kild tokens, so its deploys fail at the exchange step. Tokens it already issued expire on their own within ${Math.round(t.ttlSeconds / 60)} minutes. This can't be undone.`,
    confirmLabel: "Delete rule",
    danger: true,
    typeToConfirm: t.name,
  });
  if (!ok) return false;
  dropTrust(queryClient, t.projectId, t.id);
  try {
    await tokensApi.deleteTrust(t.projectId, t.id, t.name);
    toast({ title: `Deleted “${t.name}”`, tone: "success" });
    return true;
  } catch (err) {
    putTrust(queryClient, t);
    fail(`Couldn't delete “${t.name}”`, err);
    return false;
  }
}
