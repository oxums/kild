// Everyone on the instance (instance admins): role, disable/enable and delete
// with the email typed. Nobody changes the owner or themselves here; only the
// owner makes or changes admins, so those controls say why they're off.
import { useQuery } from "@tanstack/react-query";
import { Copy, MoreHorizontal, Power, PowerOff, Shield, Trash2, UserCheck, UserCog } from "lucide-react";
import { useState } from "react";
import { sessionQuery } from "@/api/queries";
import type { UserFilter } from "@/app/router";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { copy } from "@/panel/ops";
import type { MainPerson } from "@/peers/signin/api";
import { useConnected } from "@/peers/signin/queries";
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
import { addressChecked, deleteUser, setUserDisabled, setUserRole } from "./ops";
import { card, Chip, Person, RoleSelect, Rows, Section, SkeletonRows } from "./parts";
import { useSsoOptions, useTeamUsers } from "./queries";

const grid = "grid grid-cols-[minmax(0,1fr)_128px_96px_44px_28px] items-center gap-3 max-[800px]:grid-cols-[minmax(0,1fr)_44px_28px] max-[800px]:gap-y-1.5";
const roleCell = "max-[800px]:col-start-1 max-[800px]:row-start-2 max-[800px]:ml-[38px]"; // below the name
const seenCell = "max-[800px]:col-span-2 max-[800px]:col-start-2 max-[800px]:row-start-2 max-[800px]:text-right";
/** show: which of them, none: everybody. It is in the address, so a page can point at the accounts to check. */
export function UsersTab({ show, onShow }: { show?: UserFilter; onShow: (f: UserFilter | undefined) => void }) {
  const q = useTeamUsers();
  const me = useQuery(sessionQuery).data?.user;
  const now = useNow();
  const [query, setQuery] = useState("");
  const all = q.data ?? [];
  const unchecked = all.filter((u) => u.addressUnchecked).length;
  const main = useSsoOptions().data?.main;
  const connected = new Map((useConnected(!!main).data ?? []).map((c) => [c.userId, c]));
  const list = all.filter((u) => matchesPerson(u, query) && (!show || (show === "admins" ? u.role !== "user" : show === "disabled" ? u.disabled : u.addressUnchecked)));

  return (
    <>
    <Section title="Users" icon={UserCog} blurb="Every account on this instance. Disabling signs someone out everywhere at once; deleting removes their account, sessions, tokens and memberships.">
      <div className="mb-2 flex items-center gap-2 max-[800px]:flex-wrap">
        <Segmented
          size="sm"
          value={show ?? "all"}
          onChange={(f) => onShow(f === "all" ? undefined : f)}
          aria-label="Filter users"
          items={[
            { value: "all", label: q.data ? `All ${all.length}` : "All" },
            { value: "admins", label: q.data ? `Admins ${all.filter((u) => u.role !== "user").length}` : "Admins" },
            { value: "disabled", label: q.data ? `Disabled ${all.filter((u) => u.disabled).length}` : "Disabled" },
            ...(unchecked || show === "unchecked" ? [{ value: "unchecked" as const, label: q.data ? `Unchecked ${unchecked}` : "Unchecked" }] : []),
          ]}
        />
        <span className="flex-1" />
        <SearchInput value={query} onChange={setQuery} placeholder="Search name or email" aria-label="Search users" className="w-60 max-[800px]:w-full" />
      </div>
      <div className={card}>
        <div className={cn(grid, "h-8 border-b border-line px-4 text-2xs text-fg-subtle max-[800px]:hidden")}>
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
          <p className="grid h-24 place-items-center text-xs text-fg-subtle">{query ? `Nobody matches “${query}”.` : show === "unchecked" ? "No account waits for a check." : "Nobody in this filter."}</p>
        ) : (
          <Rows items={list} keyOf={(u) => u.id}>
            {(u) => <UserRow u={u} me={me} now={now} main={main} there={connected.get(u.id)} />}
          </Rows>
        )}
      </div>
    </Section>
    {!q.isPending && <Leftovers /> /* below a list whose length is not known yet it would be pushed away */}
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
    ...(u.addressUnchecked ? [{ kind: "item" as const, label: "Mark as checked…", icon: UserCheck, disabled: lock, onSelect: () => void addressChecked(u) }, { kind: "separator" as const }] : []),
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

/** main: the main instance's name. there: their account on it, once it is connected. */
function UserRow({ u, me, now, main, there }: { u: TeamUser; me?: { id: string; role: string }; now: number; main?: string; there?: MainPerson }) {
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
            {u.addressUnchecked && (
              <Tip content="Somebody made this account when they came through the main instance. The name and the address are only what that instance said.">
                <span>
                  <Chip tone="warn">Address not checked</Chip>
                </span>
              </Tip>
            )}
            {main && there && (
              <Tip content={`Connected as ${there.email}. Last came in through ${main} ${ago(there.lastAt, now)}`}>
                <span>
                  <Chip>{main}</Chip>
                </span>
              </Tip>
            )}
          </>
        }
      />
      {u.role === "owner" ? (
        <Chip tone="accent" className={cn("w-fit", roleCell)}>
          owner
        </Chip>
      ) : (
        <Tip content={roleLock || undefined}>
          <span className={roleCell}>
            <RoleSelect roles={["admin", "user"]} value={u.role} onChange={(r) => void setUserRole(u, r as "admin" | "user")} disabled={!!roleLock} className="w-full" label={`Instance role of ${u.name || u.email}`} />
          </span>
        </Tip>
      )}
      <span className={cn("truncate text-xs text-fg-muted", seenCell)}>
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
