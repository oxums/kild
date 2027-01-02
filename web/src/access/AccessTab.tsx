// The Access tab of a service (D199): "Who can open this service?" Public or
// Protected, the ways in as cards, where it asks, the session length, the
// service's password and machine tokens, "Sign everyone out" and the service's
// share links. The defaults of the project, workspace and instance are edited
// in Settings (DefaultsCard); this tab only names the one that applies (D313).
//
// A database has the same tab for its TCP addresses (D327): no share links,
// domains, paths or sign-in page, which only web pages have.
//
// The policy is service config (config.access): edits build a local draft and
// "Stage" puts it in the environment's draft changeset like every setting.
// It needs no restart (D74), so where such changes apply at once the button
// says "Apply". A service without its own policy shows the default it follows,
// named in a badge; editing it makes the service's own copy.
// References: Cloudflare Access applications and login methods, Vercel
// Deployment Protection, Netlify password protection, Tailscale Funnel's
// prerequisite checklist (cited in the commit).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Globe, Layers, LockKeyhole, LogOut, ShieldAlert, Undo2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { projectsQuery, useEnvironmentView } from "@/api/queries";
import type { Resource } from "@/api/types";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { errorText, stage } from "@/panel/ops";
import { SettingText } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { SwapLabel } from "@/ui/swap-label";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { accessApi, accessKey, useAccessLive, useDefaultsLive, useDurationSetting, type AccessPolicy, type AccessView } from "./api";
import { canonical, defaultNote, policyErrors, PUBLIC, scopeName, scopeText } from "./logic";
import { PolicyEditor } from "./PolicyEditor";
import { PasswordControl, TokensControl } from "./ServiceSecrets";
import { SharesList } from "./SharesList";

const ownOf = (r: Resource): AccessPolicy | null => {
  const a = r.config?.access;
  return a && typeof a === "object" ? (a as AccessPolicy) : null;
};

/** The part of a policy a TCP address follows, so a copied web default leaves no domains or paths behind. */
const tcpPart = ({ protected: on, methods, sessionSeconds }: AccessPolicy): AccessPolicy => ({ protected: on, methods, sessionSeconds });

export function AccessTab({ envId, resource }: { envId: string; resource: Resource }) {
  useAccessLive(envId);
  const q = useQuery({ queryKey: accessKey.view(resource.id), queryFn: () => accessApi.view(resource.id) });
  const env = useEnvironmentView(envId).data;
  const projectId = env?.environment.projectId;
  const workspaceId = useQuery({ ...projectsQuery, select: (d) => d.projects.find((p) => p.id === projectId)?.workspaceId }).data;
  useDefaultsLive(projectId, workspaceId);
  const v = q.data;
  const defaultSession = useDurationSetting("access.session.max_age", 86_400);

  if (q.isError)
    return (
      <p role="alert" className="rounded-md bg-danger/10 px-2.5 py-2 text-[13px] text-danger">
        <SettingText text={`Couldn't load the access settings: ${errorText(q.error)}`} />
      </p>
    );
  if (!v)
    return (
      <div className="flex flex-col gap-3">
        <Skeleton className="h-[74px] w-full rounded-[12px]" />
        <Skeleton className="h-40 w-full rounded-[12px]" />
      </div>
    );
  return <Editor envId={envId} resource={resource} view={v} instant={!!env?.instantApply} projectId={projectId} defaultSession={defaultSession} />;
}

function Editor({ envId, resource, view, instant, projectId, defaultSession }: { envId: string; resource: Resource; view: AccessView; instant: boolean; projectId?: string; defaultSession: number }) {
  const own = ownOf(resource);
  // Staged edits (resource.config) win over the applied view; no policy of its own: the default, else public.
  const tcp = resource.kind === "database";
  const policy: AccessPolicy = own ?? (view.fromDefault ? view.policy : PUBLIC);
  const saved = tcp ? tcpPart(policy) : policy;
  const savedKey = canonical(saved);
  const [draft, setDraft] = useState<AccessPolicy>(saved);
  const [seenKey, setSeenKey] = useState(savedKey);
  // A change staged elsewhere (another tab, the IaC file, a teammate) lands here unless you are editing.
  if (savedKey !== seenKey) {
    setSeenKey(savedKey);
    if (canonical(draft) === seenKey) setDraft(saved);
  }
  const dirty = canonical(draft) !== savedKey;
  const inherited = !own && view.fromDefault && !!view.defaultFrom && !dirty;
  const readOnly = view.canEdit ? false : "You need deploy rights on this environment to change who can open it.";
  const invalid = Object.keys(policyErrors(draft)).length > 0;
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const qc = useQueryClient();
  const navigate = useNavigate();
  const from = view.default ? view.defaultFrom : undefined;
  // At the scope that sets the default; with none, at this project, where one can be set.
  const openDefaults = () => void navigate({ to: "/settings", search: { section: "Access", scope: from ? scopeText(from) : projectId ? `project:${projectId}` : undefined } });
  const hosts = (resource.appliedDomains ?? []).map((d) => d.host);

  const save = () => stage(envId, resource.id, { config: { ...resource.config, access: draft } }, "access policy");
  const followDefault = () => stage(envId, resource.id, { config: { ...resource.config, access: null } }, "access policy");

  const signOutAll = async () => {
    if (
      !(await confirm({
        title: `Sign everyone out of ${resource.name}?`,
        body: `${tcp ? "Everyone signs in again at their next connection" : "Every visitor signs in again at their next request"}. Machine tokens and allowed addresses keep working.`,
        confirmLabel: "Sign everyone out",
        danger: true,
      }))
    )
      return;
    try {
      qc.setQueryData(accessKey.view(resource.id), await accessApi.signOutAll(resource.id));
      toast({ tone: "success", title: "Everyone is signed out", description: `${resource.name} asks again at the next ${tcp ? "connection" : "request"}.` });
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't sign everyone out", description: errorText(e) });
    }
  };
  const headMenu = useContextMenu(() => [
    { kind: "item", label: "Make it public", icon: Globe, disabled: readOnly || (!draft.protected && "Already public"), onSelect: () => setDraft({ ...draft, protected: false }) },
    { kind: "item", label: "Protect it", icon: LockKeyhole, disabled: readOnly || (draft.protected && "Already protected"), onSelect: () => setDraft({ ...draft, protected: true }) },
    { kind: "separator" },
    {
      kind: "item",
      label: "Follow the default",
      icon: Undo2,
      disabled: readOnly || (!own ? "It already follows it" : !view.default ? "No default is set; open the defaults to set one" : false),
      onSelect: () => void followDefault(),
    },
    { kind: "item", label: "Open the defaults in Settings", icon: Layers, onSelect: openDefaults },
    { kind: "item", label: "Sign everyone out…", icon: LogOut, danger: true, disabled: readOnly || false, onSelect: () => void signOutAll() },
  ]);


  return (
    <div className="flex flex-col gap-5 pb-24">
      {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: every entry is also a control in the tab */}
      <section aria-labelledby="who-h" onContextMenu={headMenu} className="flex flex-col gap-2 rounded-[12px] bg-surface-2 px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
        <div className="flex items-center gap-3">
          <motion.span
            key={draft.protected ? "lock" : "globe"}
            initial={{ scale: reduce ? 1 : 0.7, opacity: 0, rotate: reduce ? 0 : draft.protected ? -15 : 15 }}
            animate={{ scale: 1, opacity: 1, rotate: 0 }}
            transition={spring}
            className={cn("grid size-8 shrink-0 place-items-center rounded-md", draft.protected ? "bg-accent/15 text-accent" : "bg-surface-3 text-fg-muted")}
          >
            {draft.protected ? <LockKeyhole size={15} /> : <Globe size={15} />}
          </motion.span>
          <div className="min-w-0 flex-1">
            <div className="flex items-center gap-1.5">
              <h3 id="who-h" className="text-sm font-semibold">
                {tcp ? "Who can connect over HTTP?" : "Who can open this service?"}
              </h3>
              <AnimatePresence>
                {inherited && (
                  <motion.span initial={{ opacity: 0, scale: 0.9 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.9 }} transition={spring} className="flex">
                    <Tip content={`This service sets no policy of its own, so the default of ${scopeName(from!)} applies. Change anything here to give it its own, or click to open the default.`}>
                      <button
                        type="button"
                        onClick={openDefaults}
                        className="k-ring rounded-full bg-accent/12 px-1.5 py-px text-2xs text-accent outline-none first-letter:uppercase transition-[background-color,scale] duration-150 ease-out hover:bg-accent/20 active:scale-95"
                      >
                        {from!.kind} default
                      </button>
                    </Tip>
                  </motion.span>
                )}
              </AnimatePresence>
            </div>
            {/* Both lines share one cell, so switching never changes the card's height. */}
            <p className="grid text-xs text-fg-muted">
              <span className={cn("col-start-1 row-start-1 truncate transition-opacity duration-150", draft.protected && "opacity-0")}>Anyone with the address.</span>
              <span className={cn("col-start-1 row-start-1 truncate transition-opacity duration-150", !draft.protected && "opacity-0")}>
                {tcp ? "People sign in first" : "Visitors sign in first"}
                {view.signIn && !tcp ? (
                  <>
                    {" "}
                    at{" "}
                    <a href={view.signIn} target="_blank" rel="noreferrer" className="font-mono text-[11px] underline decoration-dotted underline-offset-2 hover:text-fg">
                      {new URL(view.signIn, location.href).pathname}
                    </a>
                  </>
                ) : (
                  "."
                )}
              </span>
            </p>
          </div>
          <Segmented
            size="sm"
            aria-label={tcp ? "Who can connect over HTTP" : "Who can open this service"}
            value={draft.protected ? "protected" : "public"}
            onChange={(val) => !readOnly && setDraft({ ...draft, protected: val === "protected" })}
            items={[
              { value: "public", label: "Public", icon: Globe, disabled: readOnly || undefined },
              { value: "protected", label: "Protected", icon: LockKeyhole, disabled: readOnly || undefined },
            ]}
          />
        </div>
        {tcp && <p className="text-xs text-pretty text-fg-muted">This policy guards the HTTP addresses of its TCP ports, not the public port itself, which stays reachable directly.</p>}
        <p className="flex min-h-5 items-center gap-1.5 border-t border-line pt-2 text-2xs text-fg-subtle">
          <Layers size={11} className="shrink-0" aria-hidden />
          <span className="min-w-0 flex-1 truncate">{defaultNote(view, !!own)}</span>
          <button type="button" onClick={openDefaults} className="k-ring shrink-0 rounded-[4px] text-fg-muted underline decoration-line-strong underline-offset-2 outline-none transition-colors duration-150 hover:text-fg">
            Open in Settings
          </button>
        </p>
        {!view.ready.routers && draft.protected && !tcp && (
          <p className="flex items-start gap-1.5 text-2xs leading-4 text-warning">
            <ShieldAlert size={12} className="mt-0.5 shrink-0" aria-hidden />
            <span>A router of this instance can't run access checks yet, so a protected policy can't be staged. Update it in Settings › Components, or serve this service through one that can.</span>
          </p>
        )}
      </section>

      <AnimatePresence initial={false}>
        {draft.protected && (
          <motion.div
            key="editor"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0, transition: { duration: 0.18 } }}
            transition={spring}
            className="-mx-1 overflow-hidden px-1"
          >
            <div className="flex flex-col gap-5 pt-px pb-1">
              <PolicyEditor
                value={draft}
                onChange={setDraft}
                ready={view.ready}
                suggest={view.suggest}
                hosts={hosts}
                readOnly={readOnly}
                defaultSession={defaultSession}
                tcp={tcp}
                extras={{
                  password: <PasswordControl resourceId={resource.id} view={view} readOnly={readOnly} />,
                  tokens: <TokensControl resourceId={resource.id} view={view} readOnly={readOnly} tcp={tcp} />,
                }}
              />
              <div className="flex items-center gap-3">
                <div className="min-w-0 flex-1 text-xs text-fg-muted">
                  {view.status.signedOutAt ? `Everyone was signed out ${ago(view.status.signedOutAt)}.` : "Ends every visitor's session now; they sign in again."}
                </div>
                <Button size="sm" variant="outline" icon={LogOut} disabled={!!readOnly} onClick={signOutAll}>
                  Sign everyone out…
                </Button>
              </div>
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      {!tcp && <SharesList envId={envId} resourceId={resource.id} canShare={view.canEdit} />}

      {/* The stage bar is always rendered and slides, so the tab never shifts when the draft becomes dirty. */}
      <motion.div
        initial={false}
        animate={{ y: dirty ? 0 : 80, opacity: dirty ? 1 : 0 }}
        transition={spring}
        aria-hidden={!dirty}
        className="pointer-events-none sticky bottom-3 z-10 flex justify-center"
      >
        <div className={cn("flex items-center gap-2 rounded-full bg-surface-2 py-1.5 pr-1.5 pl-4 shadow-pop", dirty && "pointer-events-auto")}>
          <span className="text-xs text-fg-muted">{invalid ? `Fix the marked fields to ${instant ? "apply" : "stage"} it` : `Access policy, not ${instant ? "applied" : "staged"} yet`}</span>
          <Button size="sm" variant="ghost" className="rounded-full" icon={Undo2} onClick={() => setDraft(saved)} tabIndex={dirty ? 0 : -1}>
            Discard
          </Button>
          <Button size="sm" variant="primary" className="rounded-full" onClick={save} disabled={invalid} tabIndex={dirty ? 0 : -1}>
            <SwapLabel active={instant ? "apply" : "stage"} items={{ stage: "Stage", apply: "Apply" }} />
          </Button>
        </div>
      </motion.div>
    </div>
  );
}
