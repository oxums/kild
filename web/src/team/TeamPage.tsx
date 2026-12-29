// /team — people on this instance (docs/25-teams.md): members and roles per
// workspace or project, invites, instance users, quotas, single sign-on and
// your linked accounts. Same look as /tokens: inset cards of rows, every row
// with a context menu carrying the same actions as its controls. The tab and
// workspace live in the URL (?section=, ?ws=) so every view can be linked.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowLeft, Gauge, KeyRound, Link2, MailPlus, UserCog, Users } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect } from "react";
import { projectsQuery, sessionQuery } from "@/api/queries";
import { setAppContext, useAppContext } from "@/app/context";
import { teamRoute, type TeamTab, type UserFilter } from "@/app/router";
import { useReduce, useSpring } from "@/lib/motion";
import { dialog } from "@/password/logic";
import { ProblemCard, problemOf } from "@/tokens/parts";
import { Button, IconButton } from "@/ui/button";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Tabs, type TabItem } from "@/ui/tabs";
import { InvitesTab } from "./InvitesTab";
import { LinkedAccounts } from "./LinkedAccounts";
import { MembersTab } from "./MembersTab";
import { QuotasTab } from "./QuotasTab";
import { useTeamLive, useWorkspaces } from "./queries";
import { SsoTab } from "./SsoTab";
import { UsersTab } from "./UsersTab";

const LAST_WS = "kild.team.workspace";

function remembered(): string | null {
  try {
    return localStorage.getItem(LAST_WS);
  } catch {
    return null;
  }
}

export function TeamPage() {
  const search = teamRoute.useSearch();
  const navigate = useNavigate({ from: teamRoute.fullPath });
  const qc = useQueryClient();
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);
  const me = useQuery(sessionQuery).data?.user;
  const isAdmin = me?.role === "owner" || me?.role === "admin";
  const ws = useWorkspaces();
  const dir = useQuery(projectsQuery).data;
  const ctx = useAppContext();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const wantsPassword = search.password;
  useEffect(() => {
    if (!wantsPassword) return;
    dialog.open();
    void navigate({ search: (cur) => ({ ...cur, password: undefined }), replace: true }); // a reload does not ask again
  }, [wantsPassword, navigate]);

  const list = ws.data ?? [];
  const valid = (id: string | null | undefined) => (id && list.some((w) => w.id === id) ? id : undefined);
  const ctxWs = dir?.projects.find((p) => p.id === ctx.projectId)?.workspaceId;
  const workspaceId = valid(search.ws) ?? valid(remembered()) ?? valid(ctxWs) ?? valid((me as { personalWorkspaceId?: string } | undefined)?.personalWorkspaceId) ?? list[0]?.id ?? "";
  const workspace = list.find((w) => w.id === workspaceId);
  useTeamLive(qc, workspaceId || undefined);

  const tabs: TabItem<TeamTab>[] = [
    { value: "members", label: "Members", icon: Users },
    { value: "invites", label: "Invites", icon: MailPlus },
    { value: "users", label: "Users", icon: UserCog, disabled: isAdmin ? undefined : "Instance admins only" },
    { value: "quotas", label: "Quotas", icon: Gauge },
    { value: "sso", label: "Single sign-on", icon: KeyRound, disabled: isAdmin ? undefined : "Instance admins only" },
    { value: "account", label: "Linked accounts", icon: Link2 },
  ];
  const wanted = search.section ?? "members";
  const tab = tabs.find((t) => t.value === wanted && !t.disabled)?.value ?? "members";
  const needsWs = tab === "members" || tab === "invites" || tab === "quotas";
  const go = (s: { section?: TeamTab; ws?: string; new?: "invite"; show?: UserFilter }) => void navigate({ search: (cur) => ({ ...cur, ...s }), replace: true });
  const pickWs = (id: string) => {
    try {
      localStorage.setItem(LAST_WS, id);
    } catch {
      // private mode: remembering is best-effort
    }
    go({ ws: id });
  };

  let body;
  if (needsWs && ws.isPending) body = <Skeleton className="h-64 rounded-lg" />;
  else if (needsWs && ws.isError) body = <ProblemCard problem={problemOf(ws.error)} actions={<Button size="sm" onClick={() => ws.refetch()}>Retry</Button>} />;
  else if (needsWs && !workspace) body = <p className="text-xs text-fg-subtle">You aren't in any workspace yet. Ask an admin to invite you.</p>;
  else if (tab === "members") body = <MembersTab workspaceId={workspaceId} workspaceName={workspace!.name} isAdmin={isAdmin} onInvite={() => go({ section: "invites", new: "invite" })} />;
  else if (tab === "invites") body = <InvitesTab workspaceId={workspaceId} workspaceName={workspace!.name} creating={search.new === "invite"} onCreating={(o) => go({ new: o ? "invite" : undefined })} />;
  else if (tab === "users") body = <UsersTab show={search.show} onShow={(show) => go({ show })} />;
  else if (tab === "quotas") body = <QuotasTab workspaceId={workspaceId} workspaceName={workspace!.name} isAdmin={isAdmin} />;
  else if (tab === "sso") body = <SsoTab workspaces={list} />;
  else body = <LinkedAccounts />;

  return (
    // On a phone it is as wide as the screen, though the shell is wider (D30): the lists below have two lines in a row there.
    <div className="mx-auto h-full max-w-4xl overflow-y-auto px-2 pt-4 pb-24 max-[800px]:mx-0 max-[800px]:max-w-[calc(100vw-2.5rem)]" style={{ scrollbarGutter: "stable" }}>
      <div className="mb-4 flex items-center gap-3">
        <IconButton label="Back to settings" icon={ArrowLeft} onClick={() => navigate({ to: "/settings" })} />
        <h1 className="font-display text-2xl font-semibold">Team</h1>
        <span className="flex-1" />
        {/* Always rendered (invisible when unused) so switching tabs never shifts the header. */}
        <div className={needsWs ? undefined : "pointer-events-none invisible"} aria-hidden={!needsWs || undefined}>
          <Select value={workspaceId} onChange={pickWs} aria-label="Workspace" className="min-w-48" placeholder={ws.isPending ? "Loading…" : "No workspaces"} items={list.map((w) => ({ value: w.id, label: w.name, description: w.personal ? "Personal workspace" : undefined }))} />
        </div>
      </div>
      <Tabs value={tab} onChange={(t) => go({ section: t, new: undefined, show: undefined })} items={tabs} aria-label="Team sections" className="mb-6 [scrollbar-width:none] max-[800px]:overflow-x-auto max-[800px]:overflow-y-hidden max-[800px]:pb-px" />
      <AnimatePresence mode="wait" initial={false}>
        <motion.div key={tab} initial={{ opacity: 0, y: reduce ? 0 : 6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={spring}>
          {body}
        </motion.div>
      </AnimatePresence>
    </div>
  );
}
