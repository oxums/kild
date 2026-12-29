// Members of a workspace or one of its projects: role selects that explain
// themselves, last seen, and a context menu per row (change role, copy email,
// remove or leave). Adding an existing account picks from the instance's users.
import { useQuery } from "@tanstack/react-query";
import { Copy, LogOut, MoreHorizontal, Shield, UserMinus, UserPlus, Users } from "lucide-react";
import { useState } from "react";
import { projectsQuery, sessionQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { copy } from "@/panel/ops";
import { fullDate } from "@/tokens/logic";
import { ProblemCard, problemOf, useNow } from "@/tokens/parts";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Select } from "@/ui/select";
import { Tip } from "@/ui/tooltip";
import { ago } from "@/lib/format";
import type { Member, MemberScope, TeamUser } from "./api";
import { adminsAfter, matchesPerson, PROJECT_ROLES, roleLabel, ROLE_INFO, WORKSPACE_ROLES } from "./logic";
import { addMember, removeMember, setRole } from "./ops";
import { card, Chip, Person, RoleSelect, Rows, Section, SkeletonRows } from "./parts";
import { useMembers, useTeamUsers } from "./queries";

const grid = "grid grid-cols-[minmax(0,1fr)_200px_96px_28px] items-center gap-3 max-[800px]:grid-cols-[minmax(0,1fr)_64px_28px] max-[800px]:gap-y-1.5";

export function MembersTab({ workspaceId, workspaceName, isAdmin, onInvite }: { workspaceId: string; workspaceName: string; isAdmin: boolean; onInvite(): void }) {
  const projects = (useQuery(projectsQuery).data?.projects ?? []).filter((p) => p.workspaceId === workspaceId);
  const [projectId, setProjectId] = useState("");
  const project = projects.find((p) => p.id === projectId);
  const scope: MemberScope = project ? "project" : "workspace";
  const scopeId = project?.id ?? workspaceId;
  const scopeName = project?.name ?? workspaceName;
  const roles = scope === "workspace" ? WORKSPACE_ROLES : PROJECT_ROLES;
  const q = useMembers(scope, scopeId);
  const me = useQuery(sessionQuery).data?.user;
  const now = useNow();
  const [query, setQuery] = useState("");
  const [adding, setAdding] = useState(false);
  const list = (q.data ?? []).filter((m) => matchesPerson(m, query)).toSorted((a, b) => roles.indexOf(a.role as never) - roles.indexOf(b.role as never) || (a.name || a.email).localeCompare(b.name || b.email));
  const myRole = q.data?.find((m) => m.userId === me?.id)?.role;
  const canManage = isAdmin || myRole === "admin" || myRole === "owner";

  return (
    <Section
      title="Members"
      icon={Users}
      headless
    >
      <div className="mb-2 flex items-center gap-2 max-[800px]:flex-wrap">
        <span className="min-w-20 text-xs text-fg-subtle tabular">{q.data ? `${q.data.length} ${q.data.length === 1 ? "member" : "members"}` : " "}</span>
        <span className="flex-1" />
        <SearchInput value={query} onChange={setQuery} placeholder="Search name or email" aria-label="Search members" className="w-60 max-[800px]:order-last max-[800px]:w-full" />
          <Select
            value={projectId}
            onChange={setProjectId}
            aria-label="Members of"
            className="h-7 min-w-40"
            items={[{ value: "", label: "Whole workspace" }, ...projects.map((p) => ({ value: p.id, label: p.name }))]}
          />
          <Tip content={isAdmin ? undefined : "Only instance admins can see every account. Invite people by link instead."}>
            <span>
              <Button size="sm" icon={UserPlus} onClick={() => setAdding(true)} disabled={!isAdmin || !canManage}>
                Add people
              </Button>
            </span>
          </Tip>
          <Button size="sm" variant="primary" onClick={onInvite} disabled={!canManage}>
            Invite
          </Button>
      </div>
      <div className={card}>
        <div className={cn(grid, "h-8 border-b border-line px-4 text-2xs text-fg-subtle max-[800px]:hidden")}>
          <span>Person</span>
          <span>Role</span>
          <span>Last seen</span>
          <span />
        </div>
        {q.isPending ? (
          <SkeletonRows />
        ) : q.isError ? (
          <div className="p-3">
            <ProblemCard problem={problemOf(q.error)} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />
          </div>
        ) : !q.data.length ? (
          <EmptyState icon={Users} title="Nobody here yet" body="Invite people with a link, or add accounts that already exist." action={<Button size="sm" variant="primary" onClick={onInvite}>Invite someone</Button>} />
        ) : !list.length ? (
          <div className="flex h-24 flex-col items-center justify-center gap-1.5 text-xs text-fg-subtle">
            No members match “{query}”.
            <Button size="xs" variant="ghost" onClick={() => setQuery("")}>
              Clear search
            </Button>
          </div>
        ) : (
          <Rows items={list} keyOf={(m) => m.userId}>
            {(m) => <MemberRow m={m} all={q.data} scope={scope} scopeId={scopeId} scopeName={scopeName} roles={roles} isMe={m.userId === me?.id} canManage={canManage} now={now} />}
          </Rows>
        )}
      </div>
      <AddPeopleDialog key={`${scope}:${scopeId}:${String(adding)}`} open={adding} onClose={() => setAdding(false)} scope={scope} scopeId={scopeId} scopeName={scopeName} roles={roles} existing={q.data ?? []} />
    </Section>
  );
}

function memberMenu(m: Member, o: { roles: readonly string[]; canManage: boolean; isMe: boolean; lastAdmin: (r?: string) => boolean; onRole(r: string): void; onRemove(): void }): MenuEntry[] {
  const noManage = o.canManage ? false : "You need manage rights here";
  return [
    { kind: "item", label: "Copy email", icon: Copy, onSelect: () => void copy(m.email, "email") },
    { kind: "item", label: "Copy user id", icon: Copy, onSelect: () => void copy(m.userId, "user id") },
    { kind: "separator" },
    {
      kind: "submenu",
      label: "Change role",
      icon: Shield,
      disabled: noManage,
      items: o.roles.map((r) => ({
        kind: "item" as const,
        label: roleLabel(r),
        checked: m.role === r,
        disabled: o.lastAdmin(r) ? "The workspace needs another admin first" : false,
        onSelect: () => o.onRole(r),
      })),
    },
    { kind: "separator" },
    o.isMe
      ? { kind: "item", label: "Leave…", icon: LogOut, danger: true, disabled: o.lastAdmin() ? "Make someone else admin first" : false, onSelect: o.onRemove }
      : { kind: "item", label: "Remove…", icon: UserMinus, danger: true, disabled: noManage || (o.lastAdmin() ? "The only admin can't be removed" : false), onSelect: o.onRemove },
  ];
}

function MemberRow({ m, all, scope, scopeId, scopeName, roles, isMe, canManage, now }: { m: Member; all: Member[]; scope: MemberScope; scopeId: string; scopeName: string; roles: readonly string[]; isMe: boolean; canManage: boolean; now: number }) {
  const lastAdmin = (r?: string) => scope === "workspace" && m.role === "admin" && r !== "admin" && adminsAfter(all, m.userId, r) === 0;
  const menuOf = () => memberMenu(m, { roles, canManage, isMe, lastAdmin, onRole: (r) => void setRole(scope, scopeId, m, r), onRemove: () => void removeMember(scope, scopeId, m, scopeName, isMe) });
  const menu = useContextMenu(menuOf);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a control
    <div onContextMenu={menu} className={cn(grid, "group min-h-[52px] px-4 py-2")}>
      <div className="min-w-0 max-[800px]:col-span-2">
        <Person
          name={m.name}
          email={m.email}
          url={m.avatarUrl}
          dim={m.disabled}
          badge={
            <>
              {isMe && <Chip>you</Chip>}
              {m.instanceRole === "owner" && <Chip tone="accent">owner</Chip>}
              {m.instanceRole === "admin" && <Chip tone="accent">instance admin</Chip>}
              {m.disabled && <Chip tone="danger">disabled</Chip>}
            </>
          }
        />
      </div>
      <Tip content={lastAdmin("member") ? "The only admin: promote someone else first" : ROLE_INFO[m.role]?.blurb}>
        <span className="max-[800px]:col-start-1 max-[800px]:row-start-2 max-[800px]:ml-[38px]">
          <RoleSelect roles={roles} value={m.role} onChange={(r) => (lastAdmin(r) ? undefined : void setRole(scope, scopeId, m, r))} disabled={!canManage} className="w-full" label={`Role of ${m.name || m.email}`} />
        </span>
      </Tip>
      <span className="truncate text-xs text-fg-muted max-[800px]:col-span-2 max-[800px]:col-start-2 max-[800px]:row-start-2 max-[800px]:text-right">
        {m.lastSeenAt ? (
          <Tip content={`${fullDate(m.lastSeenAt)} · member since ${fullDate(m.since)}`}>
            <span className="tabular">{ago(m.lastSeenAt, now)}</span>
          </Tip>
        ) : (
          <span className="text-fg-faint">Never</span>
        )}
      </span>
      <IconButton label="More" icon={MoreHorizontal} size="icon-sm" onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, menuOf())} />
    </div>
  );
}

function AddPeopleDialog({ open, onClose, scope, scopeId, scopeName, roles, existing }: { open: boolean; onClose(): void; scope: MemberScope; scopeId: string; scopeName: string; roles: readonly string[]; existing: Member[] }) {
  const users = useTeamUsers(open);
  const [query, setQuery] = useState("");
  const [picked, setPicked] = useState<TeamUser | null>(null);
  const [role, setRoleV] = useState<string>(scope === "workspace" ? "member" : "editor");
  const have = new Set(existing.map((m) => m.userId));
  const list = (users.data ?? []).filter((u) => !have.has(u.id) && !u.disabled && matchesPerson(u, query)).slice(0, 50);
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={`Add people to ${scopeName}`}
      description="Accounts that already exist on this instance. For anyone new, send an invite link."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" disabled={!picked} onClick={async () => picked && (await addMember(scope, scopeId, picked, role, scopeName)) && onClose()}>
            Add {picked ? picked.name || picked.email : ""}
          </Button>
        </>
      }
    >
      <SearchInput value={query} onChange={setQuery} placeholder="Search name or email" aria-label="Search accounts" className="mb-2" />
      <div className="h-64 overflow-y-auto rounded-md bg-bg/50 p-1 shadow-[0_0_0_1px_var(--color-line)]">
        {users.isPending ? (
          <SkeletonRows n={4} height={44} />
        ) : users.isError ? (
          <ProblemCard problem={problemOf(users.error)} />
        ) : !list.length ? (
          <p className="grid h-full place-items-center text-xs text-fg-subtle">{query ? `Nobody matches “${query}”.` : "Everyone is already a member."}</p>
        ) : (
          list.map((u) => (
            <button
              key={u.id}
              type="button"
              onClick={() => setPicked(u)}
              onDoubleClick={async () => (await addMember(scope, scopeId, u, role, scopeName)) && onClose()}
              aria-pressed={picked?.id === u.id}
              className={cn("k-ring flex h-11 w-full items-center rounded-sm px-2 text-left transition-colors duration-150", picked?.id === u.id ? "bg-tint/[0.09]" : "hover:bg-tint/[0.04]")}
            >
              <Person name={u.name} email={u.email} url={u.avatarUrl} />
            </button>
          ))
        )}
      </div>
      <div className="mt-3 flex items-center gap-3">
        <span className="text-xs text-fg-muted">Role</span>
        <RoleSelect roles={roles} value={role} onChange={setRoleV} className="w-44" />
        <span className="truncate text-2xs text-fg-subtle">{ROLE_INFO[role]?.blurb}</span>
      </div>
    </Dialog>
  );
}
