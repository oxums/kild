// Everyone on the instance (instance admins): role, disable/enable and delete
// with the email typed. Nobody changes the owner or themselves here; only the
// owner makes or changes admins, so those controls say why they're off.
import { useQuery } from "@tanstack/react-query";
import { Copy, MoreHorizontal, Power, PowerOff, Shield, Trash2, UserCog } from "lucide-react";
import { useState } from "react";
import { sessionQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { copy } from "@/panel/ops";
import { fullDate } from "@/tokens/logic";
import { ProblemCard, problemOf, useNow } from "@/tokens/parts";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { SearchInput } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import type { TeamUser } from "./api";
import { Leftovers } from "./Leftovers";
import { matchesPerson } from "./logic";
import { deleteUser, setUserDisabled, setUserRole } from "./ops";
import { card, Chip, Person, RoleSelect, Rows, Section, SkeletonRows } from "./parts";
import { useTeamUsers } from "./queries";

const grid = "grid grid-cols-[minmax(0,1fr)_112px_96px_44px_28px] items-center gap-3";
type Filter = "all" | "admins" | "disabled";

export function UsersTab() {
  const q = useTeamUsers();
  const me = useQuery(sessionQuery).data?.user;
  const now = useNow();
  const [query, setQuery] = useState("");
  const [filter, setFilter] = useState<Filter>("all");
  const all = q.data ?? [];
  const list = all.filter((u) => matchesPerson(u, query) && (filter === "all" || (filter === "admins" ? u.role !== "user" : u.disabled)));

  return (
    <>
    <Section title="Users" icon={UserCog} blurb="Every account on this instance. Disabling signs someone out everywhere at once; deleting removes their account, sessions, tokens and memberships.">
      <div className="mb-2 flex items-center gap-2">
        <Segmented
          size="sm"
          value={filter}
          onChange={setFilter}
          aria-label="Filter users"
          items={[
            { value: "all", label: q.data ? `All ${all.length}` : "All" },
            { value: "admins", label: q.data ? `Admins ${all.filter((u) => u.role !== "user").length}` : "Admins" },
            { value: "disabled", label: q.data ? `Disabled ${all.filter((u) => u.disabled).length}` : "Disabled" },
          ]}
        />
        <span className="flex-1" />
        <SearchInput value={query} onChange={setQuery} placeholder="Search name or email" aria-label="Search users" className="w-60" />
      </div>
      <div className={card}>
        <div className={cn(grid, "h-8 border-b border-line px-4 text-2xs text-fg-subtle")}>
          <span>Person</span>
          <span>Instance role</span>
          <span>Last seen</span>
          <span>Active</span>
          <span />
        </div>
        {q.isPending ? (
          <SkeletonRows />
        ) : q.isError ? (
          <div className="p-3">
            <ProblemCard problem={problemOf(q.error)} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />
          </div>
        ) : !list.length ? (
          <p className="grid h-24 place-items-center text-xs text-fg-subtle">{query ? `Nobody matches “${query}”.` : "Nobody in this filter."}</p>
        ) : (
          <Rows items={list} keyOf={(u) => u.id}>
            {(u) => <UserRow u={u} me={me} now={now} />}
          </Rows>
        )}
      </div>
    </Section>
    <Leftovers />
    </>
  );
}

/** Why a control is off for this user, or false. Mirrors the server (teams.UpdateUser). */
function lockOf(u: TeamUser, me?: { id: string; role: string }): string | false {
  if (u.id === me?.id) return "You can't change your own account here";
  if (u.role === "owner") return "The owner can't be changed";
  if (u.role === "admin" && me?.role !== "owner") return "Only the owner can change admins";
  return false;
}

function userMenu(u: TeamUser, lock: string | false, roleLock: string | false): MenuEntry[] {
  return [
    { kind: "item", label: "Copy email", icon: Copy, onSelect: () => void copy(u.email, "email") },
    { kind: "item", label: "Copy user id", icon: Copy, onSelect: () => void copy(u.id, "user id") },
    { kind: "separator" },
    {
      kind: "item",
      label: u.role === "admin" ? "Make user" : "Make admin…",
      icon: Shield,
      disabled: roleLock,
      onSelect: () => void setUserRole(u, u.role === "admin" ? "user" : "admin"),
    },
    { kind: "item", label: u.disabled ? "Enable" : "Disable…", icon: u.disabled ? Power : PowerOff, disabled: lock, onSelect: () => void setUserDisabled(u, !u.disabled) },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: lock, onSelect: () => void deleteUser(u) },
  ];
}

function UserRow({ u, me, now }: { u: TeamUser; me?: { id: string; role: string }; now: number }) {
  const lock = lockOf(u, me);
  const roleLock = lock || (me?.role !== "owner" ? "Only the owner makes or changes admins" : false);
  const menu = useContextMenu(() => userMenu(u, lock, roleLock));
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a control
    <div onContextMenu={menu} className={cn(grid, "group min-h-[52px] px-4 py-2 transition-opacity duration-300", u.disabled && "opacity-60")}>
      <Person
        name={u.name}
        email={u.email}
        url={u.avatarUrl}
        dim={u.disabled}
        badge={
          <>
            {u.id === me?.id && <Chip>you</Chip>}
            {!u.hasPassword && (
              <Tip content="Signs in only with single sign-on">
                <span>
                  <Chip>SSO</Chip>
                </span>
              </Tip>
            )}
          </>
        }
      />
      {u.role === "owner" ? (
        <Chip tone="accent" className="w-fit">
          owner
        </Chip>
      ) : (
        <Tip content={roleLock || undefined}>
          <span>
            <RoleSelect roles={["admin", "user"]} value={u.role} onChange={(r) => void setUserRole(u, r as "admin" | "user")} disabled={!!roleLock} className="w-full" label={`Instance role of ${u.name || u.email}`} />
          </span>
        </Tip>
      )}
      <span className="truncate text-xs text-fg-muted">
        {u.lastSeenAt ? (
          <Tip content={`${fullDate(u.lastSeenAt)} · joined ${fullDate(u.createdAt)}`}>
            <span className="tabular">{ago(u.lastSeenAt, now)}</span>
          </Tip>
        ) : (
          <span className="text-fg-faint">Never</span>
        )}
      </span>
      <Tip content={lock || (u.disabled ? "Enable" : "Disable")}>
        <span className="w-fit">
          <Switch checked={!u.disabled} onCheckedChange={(on) => void setUserDisabled(u, !on)} disabled={!!lock} aria-label={u.disabled ? `Enable ${u.email}` : `Disable ${u.email}`} />
        </span>
      </Tip>
      <IconButton label="More" icon={MoreHorizontal} size="icon-sm" onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, userMenu(u, lock, roleLock))} />
    </div>
  );
}
