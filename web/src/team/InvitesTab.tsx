// Invites of a workspace: a create dialog that shows the link once (big copy
// button, "won't be shown again"), and the list with state, an expiry
// countdown and a context menu (copy hint, revoke).
import { useQuery } from "@tanstack/react-query";
import { Ban, Copy, Hash, Link2, MailPlus, MoreHorizontal, Plus } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { projectsQuery, sessionQuery } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { countdown, DAY, fullDate, humanDuration, parsePresets } from "@/tokens/logic";
import { CopyPill, ProblemCard, problemOf, useNow } from "@/tokens/parts";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input, Textarea } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { teamApi, type InviteInput, type InviteItem, type InviteOutBody } from "./api";
import { grantText, PROJECT_ROLES, ROLE_INFO, WORKSPACE_ROLES } from "./logic";
import { revokeInvite } from "./ops";
import { card, Chip, RoleSelect, Rows, Section, SkeletonRows } from "./parts";
import { tm, upsert, useInvites } from "./queries";

const grid = "grid grid-cols-[minmax(0,1fr)_minmax(0,180px)_84px_88px_28px] items-center gap-3 max-[800px]:grid-cols-[minmax(0,1fr)_60px_40px_28px] max-[800px]:gap-y-1";
const STATE_TONE = { pending: "live", accepted: "accent", revoked: "danger", expired: "neutral" } as const;

export function InvitesTab({ workspaceId, workspaceName, creating, onCreating }: { workspaceId: string; workspaceName: string; creating: boolean; onCreating(open: boolean): void }) {
  const q = useInvites(workspaceId);
  const projects = useQuery(projectsQuery).data?.projects ?? [];
  const me = useQuery(sessionQuery).data?.user;
  const now = useNow();
  const [filter, setFilter] = useState<"pending" | "all">("pending");
  const [seq, setSeq] = useState(0);
  const all = q.data ?? [];
  const list = filter === "pending" ? all.filter((i) => i.state === "pending") : all;
  const pending = all.filter((i) => i.state === "pending").length;
  const open = () => {
    setSeq((n) => n + 1);
    onCreating(true);
  };

  return (
    <Section
      title="Invites"
      icon={MailPlus}
      blurb="Each invite is a single-use link that expires. It carries its roles, so whoever opens it gets exactly those. Kild keeps only a hash of the link."
      action={
        <Button size="sm" variant="primary" icon={Plus} onClick={open}>
          New invite
        </Button>
      }
    >
      <div className="mb-2 flex items-center gap-2">
        <Segmented
          size="sm"
          value={filter}
          onChange={setFilter}
          aria-label="Filter invites"
          items={[
            { value: "pending", label: q.data ? `Pending ${pending}` : "Pending" },
            { value: "all", label: q.data ? `All ${all.length}` : "All" },
          ]}
        />
      </div>
      <div className={card}>
        <div className={cn(grid, "h-8 border-b border-line px-4 text-2xs text-fg-subtle max-[800px]:hidden")}>
          <span>For</span>
          <span>Grants</span>
          <span>State</span>
          <span>Expires</span>
          <span />
        </div>
        {q.isPending ? (
          <SkeletonRows />
        ) : q.isError ? (
          <div className="p-3">
            <ProblemCard problem={problemOf(q.error)} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />
          </div>
        ) : !list.length ? (
          <EmptyState
            icon={Link2}
            title={filter === "pending" && all.length ? "No pending invites" : "No invites yet"}
            body={filter === "pending" && all.length ? "Used, revoked and expired ones are under All." : "Create a link and send it however you like. It works once."}
            action={
              <Button size="sm" variant="primary" icon={Plus} onClick={open}>
                New invite
              </Button>
            }
          />
        ) : (
          <Rows items={list} keyOf={(i) => i.id}>
            {(i) => <InviteRow inv={i} now={now} mine={i.createdBy === me?.id} projectName={projects.find((p) => p.id === i.projectId)?.name} workspaceName={workspaceName} />}
          </Rows>
        )}
      </div>
      <CreateInviteDialog key={seq} open={creating} onClose={() => onCreating(false)} workspaceId={workspaceId} workspaceName={workspaceName} />
    </Section>
  );
}

function inviteMenu(inv: InviteItem): MenuEntry[] {
  return [
    { kind: "item", label: "Copy hint", icon: Copy, onSelect: () => void copy(inv.hint, "hint") },
    { kind: "item", label: "Copy id", icon: Hash, onSelect: () => void copy(inv.id, "invite id") },
    ...(inv.email ? [{ kind: "item" as const, label: "Copy email", icon: Copy, onSelect: () => void copy(inv.email!, "email") }] : []),
    { kind: "separator" },
    { kind: "item", label: "Revoke…", icon: Ban, danger: true, disabled: inv.state !== "pending" ? `Already ${inv.state}` : false, onSelect: () => void revokeInvite(inv) },
  ];
}

function InviteRow({ inv, now, mine, projectName, workspaceName }: { inv: InviteItem; now: number; mine: boolean; projectName?: string; workspaceName: string }) {
  const menu = useContextMenu(() => inviteMenu(inv));
  const left = Date.parse(inv.expiresAt) - now;
  const grants = grantText({ ...inv, workspaceName, projectName });
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a control
    <div onContextMenu={menu} className={cn(grid, "group min-h-[52px] px-4 py-2 transition-opacity duration-300", inv.state !== "pending" && "opacity-55")}>
      <div className="min-w-0 max-[800px]:col-span-3">
        <div className="flex items-center gap-2 text-[13px] text-fg">
          <span className="truncate">{inv.email || "Anyone with the link"}</span>
          <span className="shrink-0 font-mono text-2xs text-fg-subtle">…{inv.hint}</span>
        </div>
        <div className="truncate text-2xs text-fg-subtle" title={inv.note}>
          {mine ? "By you" : "By another admin"} · {fullDate(inv.createdAt)}
          {inv.note ? ` · “${inv.note}”` : ""}
        </div>
      </div>
      <span className="truncate text-xs text-fg-muted max-[800px]:col-start-1 max-[800px]:row-start-2" title={grants}>
        {grants}
      </span>
      <span className="max-[800px]:col-start-2 max-[800px]:row-start-2">
        <Chip tone={STATE_TONE[inv.state]}>{inv.state}</Chip>
      </span>
      <span className="truncate max-[800px]:col-span-2 max-[800px]:col-start-3 max-[800px]:row-start-2 max-[800px]:text-right">
        {inv.state === "pending" ? (
          <Tip content={`Expires ${fullDate(inv.expiresAt)}`}>
            <span className={cn("font-mono text-xs tabular transition-colors duration-300", left < DAY ? "text-warning" : "text-fg-muted")}>{countdown(inv.expiresAt, now)}</span>
          </Tip>
        ) : (
          <span className="text-xs text-fg-faint">—</span>
        )}
      </span>
      <IconButton label="More" icon={MoreHorizontal} size="icon-sm" onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, inviteMenu(inv))} />
    </div>
  );
}

// ---------------------------------------------------------------- create


function CreateInviteDialog({ open, onClose, workspaceId, workspaceName }: { open: boolean; onClose(): void; workspaceId: string; workspaceName: string }) {
  const projects = (useQuery(projectsQuery).data?.projects ?? []).filter((p) => p.workspaceId === workspaceId);
  const isAdmin = ["owner", "admin"].includes(useQuery(sessionQuery).data?.user.role ?? "");
  const [email, setEmail] = useState("");
  const [projectId, setProjectId] = useState("");
  const [role, setRole] = useState<string>("member");
  const [expiry, setExpiry] = useState(""); // ms, "" = teams.invite.ttl
  const presets = useSetting("ui.team.invite_presets");
  const expiryItems = [
    { value: "", label: "Default", description: "teams.invite.ttl on this instance" },
    ...parsePresets(presets).map((ms) => ({ value: String(ms), label: humanDuration(ms) })), // the server caps at teams.invite.max_ttl
  ];
  const [note, setNote] = useState("");
  const [admin, setAdmin] = useState(false);
  const [error, setError] = useState<ReturnType<typeof problemOf> | null>(null);
  const [made, setMade] = useState<InviteOutBody | null>(null);
  const spring = useSpring("bouncy");
  const emailBad = email.trim() !== "" && !/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email.trim());
  const roles = projectId ? PROJECT_ROLES : WORKSPACE_ROLES;

  const pickTarget = (id: string) => {
    setProjectId(id);
    setRole(id ? "editor" : "member");
  };

  const submit = async () => {
    if (emailBad) return;
    const input: InviteInput = {
      email: email.trim() || undefined,
      note: note.trim() || undefined,
      instanceRole: admin ? "admin" : undefined,
      expiresAt: expiry ? new Date(Date.now() + Number(expiry)).toISOString() : undefined,
      ...(projectId ? { projectId, projectRole: role as InviteInput["projectRole"] } : { workspaceId, workspaceRole: role as InviteInput["workspaceRole"] }),
    };
    try {
      const out = await teamApi.createInvite(input);
      setError(null);
      setMade(out);
      upsert(queryClient, tm.invites(workspaceId), out.invite, (x) => x.id === out.invite.id, true);
    } catch (err) {
      setError(problemOf(err));
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={made ? "Invite link ready" : `Invite to ${workspaceName}`}
      description={made ? undefined : "The link works once and expires. Send it however you like; Kild doesn't email it yet."}
      footer={
        made ? (
          <>
            <Button variant="ghost" onClick={() => setMade(null)}>
              Invite someone else
            </Button>
            <Button variant="primary" onClick={onClose}>
              Done
            </Button>
          </>
        ) : (
          <>
            <Button variant="ghost" onClick={onClose}>
              Cancel
            </Button>
            <Button variant="primary" onClick={submit} disabled={emailBad}>
              Create link
            </Button>
          </>
        )
      }
    >
      <AnimatePresence mode="popLayout" initial={false}>
        {made ? (
          <motion.div key="made" initial={{ opacity: 0, scale: 0.96, y: 8 }} animate={{ opacity: 1, scale: 1, y: 0 }} transition={spring} className="flex flex-col gap-3">
            <p className="text-[13px] text-fg-muted">
              {made.invite.email ? `Only ${made.invite.email} can use it.` : "Anyone with the link can use it, once."} It grants <span className="text-fg">{grantText({ ...made.invite, workspaceName, projectName: projects.find((p) => p.id === made.invite.projectId)?.name })}</span> and expires{" "}
              {fullDate(made.invite.expiresAt)}.
            </p>
            <div className="flex items-center gap-2 rounded-md bg-bg/70 p-2 shadow-[0_0_0_1px_var(--color-line)]">
              <code className="min-w-0 flex-1 truncate px-1 font-mono text-[12px] text-fg select-all">{made.url}</code>
              <CopyPill text={made.url} what="invite link" primary />
            </div>
            {made.emailed && <p className="text-xs text-live">Emailed to {made.invite.email}.</p>}
            {made.emailError && <p className="text-xs text-fg-muted">Couldn't email it ({made.emailError}). The invite works: send the link yourself.</p>}
            <p className="flex items-center gap-1.5 text-xs text-warning">
              <span className="inline-block size-1.5 rounded-full bg-warning" aria-hidden />
              Copy it now: Kild keeps only a hash, so this link won't be shown again. Lost it? Revoke it and create a new one.
            </p>
          </motion.div>
        ) : (
          <motion.div key="form" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring} className="flex flex-col gap-1">
            {error && <ProblemCard problem={error} className="mb-3" />}
            <Field label="Email (optional)" htmlFor="inv-email" hint="Set it to make the link work only for that address." error={emailBad ? "That doesn't look like an email address" : undefined}>
              <Input id="inv-email" type="email" inputMode="email" autoComplete="off" spellCheck={false} placeholder="grace@example.com" value={email} onChange={(e) => setEmail(e.target.value)} onKeyDown={(e) => e.key === "Enter" && void submit()} />
            </Field>
            <div className="grid grid-cols-2 gap-3">
              <Field label="Access to">
                <Select value={projectId} onChange={pickTarget} aria-label="Access to" items={[{ value: "", label: "Whole workspace", description: workspaceName }, ...projects.map((p) => ({ value: p.id, label: p.name, description: "Only this project" }))]} />
              </Field>
              <Field label="Role" hint={ROLE_INFO[role]?.blurb}>
                <RoleSelect roles={roles} value={role} onChange={setRole} className="w-full" />
              </Field>
            </div>
            <div className="grid grid-cols-2 gap-3">
              <Field label="Expires">
                <Select value={expiry} onChange={setExpiry} aria-label="Expires" items={expiryItems} />
              </Field>
              <Field label="Instance admin" hint={isAdmin ? "Admins manage everything" : "Only instance admins can grant this"}>
                <div className="flex h-8 items-center">
                  <Switch checked={admin} onCheckedChange={setAdmin} disabled={!isAdmin} aria-label="Make them an instance admin" />
                </div>
              </Field>
            </div>
            <Field label="Note (optional)" htmlFor="inv-note" hint="Shown to them when they open the link.">
              <Textarea id="inv-note" rows={2} maxLength={500} value={note} onChange={(e) => setNote(e.target.value)} placeholder="Welcome aboard! You'll deploy the billing API." />
            </Field>
          </motion.div>
        )}
      </AnimatePresence>
    </Dialog>
  );
}
