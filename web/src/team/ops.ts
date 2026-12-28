// Team operations shared by buttons, context menus and the palette. Dangerous
// ones confirm first (typed confirmation where access is lost or SSO-only is
// switched on), writes patch the cache optimistically and roll back, and
// every failure toasts the server's title, detail and fix.
import { createElement } from "react";
import { queryClient as qc } from "@/app/queryClient";
import { getSetting } from "@/settings/store";
import { problemOf } from "@/tokens/parts";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { teamApi, type InviteItem, type LeftoverRecord, type LeftoverUser, type Member, type MemberScope, type SsoProviderView, type Subject, type TeamUser, type UserPatch } from "./api";
import { dropLeftover, leftoverSummary, leftoverWho, ownedRows, roleLabel } from "./logic";
import { OwnedChoices, type OwnedChoice } from "./OwnedChoices";
import { drop, tm, upsert } from "./queries";

export function fail(title: string, err: unknown) {
  const p = problemOf(err);
  toast({ title, description: [p.what !== title ? `${p.what}.` : "", p.why, p.fix].filter(Boolean).join(" "), tone: "danger", duration: 10_000 });
}

const who = (m: { name: string; email: string }) => m.name || m.email;

export async function setRole(scope: MemberScope, scopeId: string, m: Member, role: string) {
  if (role === m.role) return;
  const key = tm.members(scope, scopeId);
  const same = (x: Member) => x.userId === m.userId;
  upsert(qc, key, { ...m, role }, same);
  try {
    await teamApi.setMember(scope, scopeId, m.userId, role);
    toast({ title: `${who(m)} is now ${roleLabel(role).toLowerCase()}`, tone: "success", duration: 2400 });
  } catch (err) {
    upsert(qc, key, m, same);
    fail(`Couldn't change ${who(m)}'s role`, err);
  }
}

export async function addMember(scope: MemberScope, scopeId: string, user: { id: string; name: string; email: string; avatarUrl?: string }, role: string, scopeName: string) {
  try {
    await teamApi.setMember(scope, scopeId, user.id, role);
    await qc.invalidateQueries({ queryKey: tm.members(scope, scopeId) });
    toast({ title: `Added ${who(user)} to ${scopeName}`, description: `As ${roleLabel(role).toLowerCase()}.`, tone: "success" });
    return true;
  } catch (err) {
    fail(`Couldn't add ${who(user)}`, err);
    return false;
  }
}

/** Removing someone (or leaving) needs their name typed: they lose access at once. */
export async function removeMember(scope: MemberScope, scopeId: string, m: Member, scopeName: string, isMe: boolean) {
  const ok = await confirm({
    title: isMe ? `Leave ${scopeName}?` : `Remove ${who(m)} from ${scopeName}?`,
    body: isMe
      ? `You lose access to ${scopeName} at once${scope === "workspace" ? ", including your roles in its projects" : ""}. Someone with manage rights has to add you again.`
      : `${who(m)} loses access at once${scope === "workspace" ? ", including their roles in its projects" : ""}. Their account stays; add them again any time.`,
    confirmLabel: isMe ? "Leave" : "Remove",
    danger: true,
    typeToConfirm: isMe ? scopeName : m.email,
  });
  if (!ok) return false;
  const key = tm.members(scope, scopeId);
  drop<Member>(qc, key, (x) => x.userId === m.userId);
  try {
    await teamApi.removeMember(scope, scopeId, m.userId);
    toast({ title: isMe ? `You left ${scopeName}` : `Removed ${who(m)}`, tone: "success" });
    return true;
  } catch (err) {
    void qc.invalidateQueries({ queryKey: key });
    fail(isMe ? `Couldn't leave ${scopeName}` : `Couldn't remove ${who(m)}`, err);
    return false;
  }
}

export async function revokeInvite(inv: InviteItem) {
  const ok = await confirm({
    title: `Revoke the invite${inv.email ? ` for ${inv.email}` : ` ending ${inv.hint}`}?`,
    body: "The link stops working at once. Anyone who opens it sees that it was revoked. You can create a new one any time.",
    confirmLabel: "Revoke invite",
    danger: true,
  });
  if (!ok) return;
  const key = tm.invites(inv.workspaceId ?? "");
  const same = (x: InviteItem) => x.id === inv.id;
  upsert(qc, key, { ...inv, state: "revoked" as const, revokedAt: new Date().toISOString() }, same);
  try {
    await teamApi.revokeInvite(inv.id);
    toast({ title: "Invite revoked", tone: "success", duration: 2400 });
  } catch (err) {
    upsert(qc, key, inv, same);
    fail("Couldn't revoke the invite", err);
  }
}

export async function setUserRole(u: TeamUser, role: "admin" | "user") {
  if (role === u.role) return;
  if (role === "admin") {
    const ok = await confirm({ title: `Make ${who(u)} an instance admin?`, body: "Admins manage every user, workspace, component and setting on this instance.", confirmLabel: "Make admin" });
    if (!ok) return;
  }
  await patchUser(u, { role }, `${who(u)} is now ${role === "admin" ? "an admin" : "a user"}`);
}

export async function setUserDisabled(u: TeamUser, disabled: boolean) {
  if (disabled) {
    const ok = await confirm({
      title: `Disable ${who(u)}?`,
      body: "They are signed out everywhere at once and can't sign in or use their API tokens until you enable them again. Nothing is deleted.",
      confirmLabel: "Disable",
      danger: true,
    });
    if (!ok) return;
  }
  await patchUser(u, { disabled }, disabled ? `Disabled ${who(u)}` : `Enabled ${who(u)}`);
}

/** For an account that somebody made themselves on their way in through the main instance (D388). */
export async function addressChecked(u: TeamUser) {
  const ok = await confirm({
    title: `Did ${u.email} make this account?`,
    body: "Ask them. The name and the address are only what the main instance said. If somebody else made it, delete it: they know its password.",
    confirmLabel: "Yes, they did",
  });
  if (!ok) return;
  await patchUser(u, { addressChecked: true }, `The account of ${who(u)} is checked`);
}

async function patchUser(u: TeamUser, patch: UserPatch, done: string) {
  const same = (x: TeamUser) => x.id === u.id;
  const { addressChecked: checked, ...rest } = patch;
  upsert(qc, tm.users, { ...u, ...rest, addressUnchecked: u.addressUnchecked && !checked }, same);
  try {
    const saved = await teamApi.updateUser(u.id, patch);
    upsert(qc, tm.users, saved, same);
    toast({ title: done, tone: "success", duration: 2400 });
  } catch (err) {
    upsert(qc, tm.users, u, same);
    fail(`Couldn't change ${who(u)}`, err);
  }
}

export async function deleteUser(u: TeamUser) {
  // Counted before the dialog opens, so its rows never pop in under the cursor. A failed count, or one slower than
  // ui.feedback.spinner_delay (so the dialog never waits behind a spinner), shows every row without numbers.
  const owned = await Promise.race([
    qc.fetchQuery({ queryKey: tm.owned(u.id), queryFn: () => teamApi.userOwned(u.id), staleTime: 5_000 }).catch(() => null),
    new Promise<null>((r) => setTimeout(() => r(null), getSetting("ui.feedback.spinner_delay"))),
  ]);
  const rows = ownedRows(owned);
  const choice: OwnedChoice = { gitCredentials: true, aiKeys: true };
  const ok = await confirm({
    title: `Delete ${who(u)}?`,
    body: createElement(
      "div",
      null,
      "Their account, sessions, API tokens and memberships are deleted. Their personal workspace stays for you to clean up. This can't be undone.",
      createElement(OwnedChoices, { rows, choice }),
    ),
    confirmLabel: "Delete user",
    danger: true,
    typeToConfirm: u.email,
  });
  if (!ok) return;
  drop<TeamUser>(qc, tm.users, (x) => x.id === u.id);
  qc.removeQueries({ queryKey: tm.owned(u.id) });
  try {
    await teamApi.deleteUser(u.id, u.email, { gitCredentials: !choice.gitCredentials || undefined, aiKeys: !choice.aiKeys || undefined });
    toast({ title: `Deleted ${who(u)}`, tone: "success" });
    if (!choice.gitCredentials || !choice.aiKeys) void qc.invalidateQueries({ queryKey: tm.leftovers });
  } catch (err) {
    void qc.invalidateQueries({ queryKey: tm.users });
    fail(`Couldn't delete ${who(u)}`, err);
  }
}

// Leftovers of deleted users (D311): nothing can use them, so deleting loses nothing but is still final.
const leftoverKind = (r: LeftoverRecord) => (r.kind === "git_credential" ? "git credential" : "AI key");

export async function deleteLeftover(o: LeftoverUser, r: LeftoverRecord) {
  const ok = await confirm({
    title: `Delete ${leftoverWho(o)}'s ${leftoverKind(r)} for ${r.label}?`,
    body: "Their account is gone, so nothing uses it. The sealed secret is erased for good.",
    confirmLabel: `Delete ${leftoverKind(r)}`,
    danger: true,
  });
  if (!ok) return;
  qc.setQueryData<LeftoverUser[]>(tm.leftovers, (l) => l && dropLeftover(l, o.userId, r.id));
  try {
    await teamApi.deleteLeftover(o.userId, r.kind, r.id);
    toast({ title: `Deleted the ${leftoverKind(r)} for ${r.label}`, tone: "success" });
  } catch (err) {
    fail(`Couldn't delete the ${leftoverKind(r)} for ${r.label}`, err);
  } finally {
    void qc.invalidateQueries({ queryKey: tm.leftovers });
  }
}

export async function deleteLeftovers(o: LeftoverUser) {
  const ok = await confirm({
    title: `Delete everything ${leftoverWho(o)} left?`,
    body: `${leftoverSummary(o)}. Their account is gone, so nothing uses them. The sealed secrets are erased for good.`,
    confirmLabel: "Delete all",
    danger: true,
  });
  if (!ok) return;
  qc.setQueryData<LeftoverUser[]>(tm.leftovers, (l) => l && dropLeftover(l, o.userId));
  try {
    await teamApi.deleteLeftovers(o.userId);
    toast({ title: `Deleted what ${leftoverWho(o)} left`, tone: "success" });
  } catch (err) {
    fail(`Couldn't delete what ${leftoverWho(o)} left`, err);
  } finally {
    void qc.invalidateQueries({ queryKey: tm.leftovers });
  }
}

export async function deleteProvider(p: SsoProviderView) {
  const ok = await confirm({
    title: `Remove “${p.name}”?`,
    body: `People linked through it can no longer sign in with it, and every linked identity is forgotten. People without a password then need an invite or a password reset. While SSO-only is on, the last enabled provider can't be removed.`,
    confirmLabel: "Remove provider",
    danger: true,
  });
  if (!ok) return;
  drop<SsoProviderView>(qc, tm.providers, (x) => x.id === p.id);
  try {
    await teamApi.deleteProvider(p.id);
    void qc.invalidateQueries({ queryKey: tm.ssoOptions });
    toast({ title: `Removed “${p.name}”`, tone: "success" });
  } catch (err) {
    void qc.invalidateQueries({ queryKey: tm.providers });
    fail(`Couldn't remove “${p.name}”`, err);
  }
}

export async function toggleProvider(p: SsoProviderView) {
  if (p.kind === "github" && !p.enabled) {
    const ok = await confirm({
      title: "Allow sign-in with GitHub?",
      body: "People can then sign in with their GitHub account: a linked account, or one whose verified email matches theirs" +
        (p.autoCreate ? ", and new people get an account automatically." : ".") +
        " Linking GitHub for repository access keeps working either way. Turn it off again any time.",
      confirmLabel: "Allow sign-in",
    });
    if (!ok) return;
  }
  const same = (x: SsoProviderView) => x.id === p.id;
  upsert(qc, tm.providers, { ...p, enabled: !p.enabled }, same);
  try {
    const saved = await teamApi.updateProvider(p.id, { ...bodyOf(p), enabled: !p.enabled });
    upsert(qc, tm.providers, saved, same);
    void qc.invalidateQueries({ queryKey: tm.ssoOptions });
  } catch (err) {
    upsert(qc, tm.providers, p, same);
    fail(`Couldn't turn ${p.enabled ? "off" : "on"} “${p.name}”`, err);
  }
}

/** A saved provider as the body PUT takes (an empty clientSecret keeps the stored one). */
export function bodyOf(p: SsoProviderView) {
  return {
    kind: p.kind as "oidc" | "github",
    name: p.name,
    issuer: p.issuer,
    clientId: p.clientId,
    sourceInstanceId: p.sourceInstanceId,
    scopes: p.scopes ?? [],
    groupsClaim: p.groupsClaim,
    mappings: p.mappings ?? [],
    syncRemove: p.syncRemove,
    allowedDomains: p.allowedDomains ?? [],
    autoCreate: p.autoCreate,
    enabled: p.enabled,
  };
}

/** SSO-only: on asks for a typed confirmation and explains the break-glass path. */
export async function setSsoOnly(on: boolean) {
  if (on) {
    const ok = await confirm({
      title: "Turn on SSO-only sign-in?",
      body: "Everyone except the owner loses password sign-in and must use an identity provider. The owner keeps an emergency password sign-in (every use is audited). If the provider goes down, run `kild sso unlock` on the server to turn this off. Kild only allows this from a browser session that signed in through SSO, which proves the provider works.",
      confirmLabel: "Turn on SSO-only",
      danger: true,
      typeToConfirm: "sso only",
    });
    if (!ok) return;
  }
  try {
    const pol = await teamApi.setPolicy(on);
    qc.setQueryData(tm.policy, pol);
    void qc.invalidateQueries({ queryKey: tm.ssoOptions });
    toast({ title: on ? "SSO-only is on" : "Password sign-in is back", description: on ? "Password sign-in is refused for everyone but the owner." : undefined, tone: "success" });
  } catch (err) {
    fail(on ? "Couldn't turn on SSO-only" : "Couldn't turn off SSO-only", err);
  }
}

export async function unlinkIdentity(providerId: string, name: string) {
  const ok = await confirm({
    title: `Unlink ${name}?`,
    body: `You won't be able to sign in with ${name} until you connect it again. Kild also forgets the GitHub access it kept for the repository picker, if any. Refused when it's your only way to sign in.`,
    confirmLabel: "Unlink",
    danger: true,
  });
  if (!ok) return;
  try {
    await teamApi.unlink(providerId);
    await qc.invalidateQueries({ queryKey: tm.identities });
    toast({ title: `Unlinked ${name}`, tone: "success" });
  } catch (err) {
    fail(`Couldn't unlink ${name}`, err);
  }
}

export async function saveGrants(componentId: string, subjects: Subject[]) {
  try {
    const list = await teamApi.setGrants(componentId, subjects);
    qc.setQueryData(tm.grants(componentId), list);
    toast({ title: subjects.length ? `Access limited to ${subjects.length} ${subjects.length === 1 ? "entry" : "entries"}` : "Everyone can use it again", tone: "success" });
    return true;
  } catch (err) {
    fail("Couldn't save access", err);
    return false;
  }
}
