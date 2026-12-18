// Settings › Networking › Publishing (D126): where Generate makes new names by
// default (net.publish.via) and where sandbox ports get theirs
// (net.publish.sandbox_ports). Picking a domain's or a port's publisher stays
// a choice at add time (the Generate split button, the Ports tab); this card
// sets the defaults, sets up Cloudflare Tunnel or Tailscale, checks them and
// moves old generated domains to the new base.
//
// Research it follows:
// - Apple HIG "Segmented controls": a few closely related, mutually exclusive
//   choices, equal-weight labels; the pill slides with a spring (ui/segmented).
// - Vercel's domain configuration panel and Cloudflare's tunnel "published
//   application" form: one inline checklist, each row's state, what is wrong
//   and the exact record or setting to fix it, rechecked on demand.
// - NN/g "Split Buttons" and Vercel Geist split button: the default action on
//   the label, the variants (other publishers) behind the chevron.
// - Coolify's and Dokploy's Cloudflare Tunnel guides: one * route and one
//   proxied * CNAME; deeper wildcards need an advanced certificate.
// - Tailscale Services (kb/1552): tagged host, autoApprovers, 50 certificates
//   a week per tailnet, so the budget is shown before it runs out.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowRight, Check, Copy, ExternalLink, Info, MoveRight, Plus, RotateCw, Undo2, Activity } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useState, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { projectsQuery, sessionQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { CopyButton } from "@/panel/CopyButton";
import { componentsQuery } from "@/settings/components-card";
import { parseScope, targetOf, type ScopeRef } from "@/settings/links";
import { writeSetting } from "@/settings/screen-write";
import { putResolved, settingDef, useResolvedSetting, useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { publishingApi, publishingKeys, type PublishCheck, type PublishCheckBody, type PublisherView, type PublishingView, type PublishSetBody } from "./api";
import { CheckList } from "./Checks";
import { usePublishing } from "./hooks";
import { budgetOf, certificateUnknown, chainOf, dnsRecordOf, foreignRecord, KIND_LABEL, publisherOf, wildcardBase, wildcardError, type PublisherKind } from "./logic";
import { KIND_ICON } from "./PublisherChip";

/** The settings this card edits in place (GroupMeta.covers). */
export const PUBLISH_KEYS = ["net.publish.via", "net.publish.sandbox_ports"] as const;

export interface PublishingCardProps {
  scope?: string;
  onScopeChange(scope: string | undefined): void;
  focus?: ReadonlySet<string>;
}

const NEW = "new";
type TsAuth = "oauth" | "key";

/** Where each default can be set from this scope: net.publish.via at the instance or a workspace, sandbox ports also per project or environment. */
function scopesOf(ref: ScopeRef | undefined) {
  const at = (s: ScopeRef | undefined) => (s?.id ? { scope: s.scope as "workspace" | "project" | "environment", scopeId: s.id } : { scope: "instance" as const });
  return {
    via: ref && ref.scope !== "workspace" && ref.scope !== "instance" && ref.scope !== "user" ? null : at(ref?.scope === "workspace" ? ref : undefined),
    sandbox: at(ref && ref.scope !== "instance" && ref.scope !== "user" ? ref : undefined),
  };
}

/** Says what went wrong with a publishing call: the server's what, why and fix. */
const fail = (title: string, e: unknown) => toast({ title, description: errorText(e), tone: "danger" });

export function PublishingCard({ scope, onScopeChange, focus }: PublishingCardProps) {
  const ref = parseScope(scope);
  const chain = chainOf(scope);
  const q = usePublishing(chain);
  const qc = useQueryClient();
  const role = useQuery(sessionQuery).data?.user.role;
  const admin = role === "owner" || role === "admin";
  const comps = useQuery({ ...componentsQuery, enabled: admin });
  const spring = useSpring("snappy");
  const reduce = useReduce();

  const v = q.data;
  const def = publisherOf(v, v?.via);
  const [tabPick, setTabPick] = useState<PublisherKind | undefined>(undefined);
  const tab: PublisherKind = tabPick ?? def?.kind ?? "router";
  const of = (k: PublisherKind) => (v?.publishers ?? []).filter((p) => p.kind === k);
  // The instance picked per kind ("new": the inline form); the default's own, else the first, else new.
  const [pick, setPick] = useState<Partial<Record<"cf" | "ts", string>>>({});
  const selOf = (k: "cf" | "ts") => pick[k] ?? (def?.kind === k ? def.via : (of(k)[0]?.via ?? NEW));
  const sel = tab === "router" ? "router" : selOf(tab);
  const shown = tab === "router" ? of("router")[0] : publisherOf(v, sel);
  // The new-instance forms and the wildcard edit of an existing tunnel.
  const [cfNew, setCfNew] = useState({ token: "", zone: "", wildcard: "" });
  const [wildEdit, setWildEdit] = useState<Record<string, string>>({});
  const [haveCert, setHaveCert] = useState(false);
  const [tsAuth, setTsAuth] = useState<TsAuth>("oauth");
  const [tsNew, setTsNew] = useState({ clientId: "", secret: "", apiKey: "", tailnet: "" });
  const zoneOf = (p?: PublisherView) => (p ? (comps.data?.find((c) => c.id === p.via)?.config?.zone as string | undefined) : cfNew.zone.trim().toLowerCase() || undefined);
  const zone = tab === "cf" ? zoneOf(shown) : undefined;
  // The wildcard's base (after "*."), as typed; an existing tunnel's own until edited.
  const wild = tab !== "cf" ? "" : sel === NEW ? cfNew.wildcard : (wildEdit[sel] ?? wildcardBase(shown?.wildcard));
  const fullWild = (() => {
    const w = wild.trim().toLowerCase().replace(/\.$/, "");
    return !zone || !w ? w : w === zone || w.endsWith(`.${zone}`) ? w : `${w}.${zone}`;
  })();
  const wildChanged = tab === "cf" && sel !== NEW && fullWild !== wildcardBase(shown?.wildcard);

  /** What Check (and Use it) send for the shown choice. */
  const checkBody = (): PublishCheckBody => {
    if (tab === "router") return { via: "router" };
    if (tab === "cf")
      return sel === NEW
        ? { create: { component: "n/cf", config: { apiToken: cfNew.token.trim(), zone: cfNew.zone.trim().toLowerCase(), wildcard: `*.${fullWild}`, haveCertificate: haveCert || undefined } }, haveCertificate: haveCert || undefined }
        : { via: sel, ...(wildChanged && { wildcard: fullWild ? `*.${fullWild}` : "" }), haveCertificate: haveCert || undefined };
    return sel === NEW ? { create: { component: "n/ts", config: tsConfig() } } : { via: sel };
  };
  const tsConfig = () =>
    tsAuth === "oauth"
      ? { oauthClientId: tsNew.clientId.trim(), oauthClientSecret: tsNew.secret.trim(), ...(tsNew.tailnet.trim() && { tailnet: tsNew.tailnet.trim() }) }
      : { apiKey: tsNew.apiKey.trim(), ...(tsNew.tailnet.trim() && { tailnet: tsNew.tailnet.trim() }) };
  const bodyKey = JSON.stringify(checkBody());

  // The last checks and what they were for: a change of choice or input hides them (they'd describe something else).
  const [checks, setChecks] = useState<{ key: string; list: PublishCheck[] } | null>(null);
  const shownChecks = checks?.key === bodyKey ? checks.list : undefined;
  const runCheck = async () => {
    const key = bodyKey;
    try {
      const r = await publishingApi.check(checkBody());
      setChecks({ key, list: r.checks });
    } catch (e) {
      fail("Couldn't run the checks", e);
    }
  };

  const scopes = scopesOf(ref);
  const putView = (p: PublishingView) => qc.setQueryData(publishingKeys.view(chain), p);
  const set = async (body: PublishSetBody, done: string) => {
    try {
      const r = await publishingApi.set(body);
      putView(r.publishing);
      void qc.invalidateQueries({ queryKey: publishingKeys.all });
      if (r.checks.length) setChecks({ key: JSON.stringify(checkBody()), list: r.checks });
      toast({ title: done, tone: "success" });
      return r;
    } catch (e) {
      fail("Couldn't change how names are published", e);
      // A refused change names the failing check (409): show the whole list so the row with the fix is in view.
      if (e instanceof ApiError && e.status === 409) void runCheck();
    }
  };

  const nameOf = (via: string) => publisherOf(v, via)?.name ?? via;
  const useIt = async () => {
    if (!scopes.via) return;
    const at = scopes.via;
    if (tab === "router") return set({ ...at, via: "router" }, "New names are made under the router's base");
    if (sel === NEW) {
      const body = checkBody();
      const r = await set({ ...at, via: NEW, create: body.create }, `${KIND_LABEL[tab]} is set up and publishes new names`);
      if (r) setPick((x) => ({ ...x, [tab]: r.publishing.via }));
      return;
    }
    return set(
      { ...at, via: sel, ...(tab === "cf" && (wildChanged || haveCert) && { exposure: { id: sel, ...(wildChanged && { wildcard: fullWild ? `*.${fullWild}` : "" }), ...(haveCert && { haveCertificate: true }) } }) },
      `New names are published through ${nameOf(sel)}`,
    );
  };

  const replaceRecord = async (c: PublishCheck) => {
    const ok = await confirm({
      title: "Replace this DNS record?",
      body: (
        <span className="flex flex-col gap-2">
          <span>Kild didn't make this record. Replacing it points every name under the wildcard at the tunnel; anything it served now stops answering there.</span>
          <code className="block rounded-sm bg-bg/70 px-2.5 py-2 font-mono text-xs break-all text-fg">{c.what}</code>
          {c.why && <span className="text-xs text-fg-subtle">{c.why}</span>}
        </span>
      ),
      confirmLabel: "Replace record",
      danger: true,
    });
    if (ok) await set({ exposure: { id: sel, replaceWildcardRecord: true }, confirm: true }, "The * record now points at the tunnel");
  };

  const [moving, setMoving] = useState(false);
  const sandboxRaw = useResolvedSetting("net.publish.sandbox_ports");
  const sandboxSetting = typeof sandboxRaw?.value === "string" ? sandboxRaw.value : "";
  const setSandbox = async (via: string) => {
    const r = await set({ ...scopes.sandbox, sandboxVia: via }, via ? `Sandbox ports are published through ${nameOf(via)}` : "Sandbox ports follow the default again");
    if (r) putResolved({ key: "net.publish.sandbox_ports", value: via, source: "override", ref: scopes.sandbox.scope === "instance" ? { scope: "instance" } : { scope: scopes.sandbox.scope, id: scopes.sandbox.scopeId } });
  };

  const notAdmin = admin ? false : "Only admins can change how names are published";
  const record = dnsRecordOf(shown, { tunnelId: comps.data?.find((c) => c.id === shown?.via)?.config?.tunnelId as string | undefined });
  const menu = useContextMenu((): MenuEntry[] => [
    { kind: "item", label: "Check again", icon: Activity, disabled: notAdmin || (tab !== "router" && sel === NEW && !newReady() ? "Fill in the form first" : false), onSelect: () => void runCheck() },
    {
      kind: "item",
      label: "Open zone in Cloudflare",
      icon: ExternalLink,
      disabled: tab !== "cf" ? "Pick Cloudflare Tunnel first" : !zone ? "The zone isn't known yet" : false,
      onSelect: () => window.open("https://dash.cloudflare.com/", "_blank", "noopener"),
    },
    { kind: "item", label: "Copy DNS record", icon: Copy, disabled: "text" in record ? false : record.why, onSelect: () => "text" in record && void copy(record.text, "DNS record") },
    { kind: "separator" },
    {
      kind: "item",
      label: "Move generated domains…",
      icon: MoveRight,
      disabled: !chain.projectId && !chain.environmentId ? "Edit these settings for a project or environment to move its domains" : !v?.stale?.count ? "Every generated domain is already on the default base" : false,
      onSelect: () => setMoving(true),
    },
    {
      kind: "item",
      label: "Reset to router",
      icon: Undo2,
      disabled: notAdmin || (!scopes.via ? "The default is set per workspace or for the whole instance" : v?.via === "router" ? "The router is the default already" : false),
      onSelect: () => void set({ ...scopes.via!, via: "router" }, "New names are made under the router's base"),
    },
  ]);

  function newReady(): boolean {
    if (tab === "cf") return !!cfNew.token.trim() && !!cfNew.zone.trim() && !wildcardError(fullWild, zone);
    if (tab === "ts") return tsAuth === "oauth" ? !!tsNew.clientId.trim() && !!tsNew.secret.trim() : !!tsNew.apiKey.trim();
    return true;
  }

  if (q.isPending)
    return (
      <div className="flex flex-col gap-2 px-4 py-3" aria-busy>
        <Skeleton className="h-7 w-80" />
        <Skeleton className="h-24 w-full" />
        <Skeleton className="h-8 w-full" />
      </div>
    );
  if (q.error || !v)
    return (
      <div className="flex items-center gap-3 px-4 py-3">
        <p className="flex-1 text-xs text-pretty text-fg-subtle">Couldn't load how names are published. {errorText(q.error)}</p>
        <Button size="xs" icon={RotateCw} onClick={() => q.refetch()}>
          Retry
        </Button>
      </div>
    );

  const isDefault = tab === "router" ? v.via === "router" : sel !== NEW && v.via === sel;
  const ready = tab === "router" || sel !== NEW ? !(tab === "cf" && wildcardError(fullWild, zone)) : newReady();
  const failed = shownChecks?.some((c) => c.state === "error");
  const useWhy = notAdmin || (!scopes.via ? "The default is set per workspace or for the whole instance; here you can set sandbox ports" : !ready ? "Fill in the form first" : failed ? "A check failed: fix it, then check again" : isDefault && !wildChanged && !haveCert ? `${shown?.name ?? "It"} is the default already` : false);
  const certAsk = tab === "cf" && certificateUnknown(shownChecks ?? [], sel === NEW ? undefined : shown);
  const foreign = tab === "cf" && sel !== NEW ? foreignRecord(shownChecks ?? []) : undefined;
  const example = shown?.base ? (shown.example ?? `https://web-ab12.${shown.base}`) : tab === "cf" && fullWild && !wildcardError(fullWild, zone) ? `https://web-ab12.${fullWild}` : undefined;

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a control on the card
    <div onContextMenu={menu} className="flex flex-col gap-3 px-4 py-3">
      <div className="flex flex-wrap items-center gap-2">
        <h3 className="text-xs font-medium text-fg-muted">New names</h3>
        <ScopeLine ref_={ref} onScopeChange={onScopeChange} />
        <span className="flex-1" />
        <div data-setting="net.publish.via" className={cn("rounded-full transition-shadow duration-500", focus?.has("net.publish.via") && "shadow-[0_0_0_3px_color-mix(in_oklab,var(--color-accent),transparent_70%)]")}>
          <Segmented<PublisherKind>
            aria-label="Publish new names through"
            size="sm"
            value={tab}
            onChange={setTabPick}
            items={(["router", "cf", "ts"] as const).map((k) => ({ value: k, label: KIND_LABEL[k], icon: KIND_ICON[k], title: k === def?.kind ? "The default now" : undefined }))}
          />
        </div>
      </div>

      <AnimatePresence initial={false} mode="popLayout">
        <motion.div
          key={tab}
          initial={{ opacity: 0, y: reduce ? 0 : 6, filter: "blur(2px)" }}
          animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
          exit={{ opacity: 0, y: reduce ? 0 : -6, filter: "blur(2px)", pointerEvents: "none", transition: { duration: 0.12 } }}
          transition={spring}
          className="flex flex-col gap-2.5"
        >
          {tab === "router" && <RouterPanel p={shown} scope={ref} admin={admin} record={record} />}
          {tab !== "router" && (
            <InstancePicker kind={tab} list={of(tab)} value={sel} def={v.via} admin={admin} onChange={(x) => setPick((s) => ({ ...s, [tab]: x }))} />
          )}
          {tab === "cf" && (
            <CloudflarePanel
              p={sel === NEW ? undefined : shown}
              isNew={sel === NEW}
              form={cfNew}
              onForm={setCfNew}
              wild={wild}
              onWild={(w) => (sel === NEW ? setCfNew((f) => ({ ...f, wildcard: w })) : setWildEdit((m) => ({ ...m, [sel]: w })))}
              zone={zone}
              wildError={wild ? wildcardError(fullWild, zone) : null}
              admin={admin}
            />
          )}
          {tab === "ts" && <TailscalePanel p={sel === NEW ? undefined : shown} isNew={sel === NEW} auth={tsAuth} onAuth={setTsAuth} form={tsNew} onForm={setTsNew} admin={admin} />}

          {!!(shownChecks?.length || shown?.problems?.length) && (
            <CheckList label={`Checks of ${shown?.name ?? KIND_LABEL[tab]}`} checks={shownChecks} problems={shownChecks ? undefined : (shown?.problems ?? undefined)} />
          )}
          {shown?.unreachable && (
            <p className="flex items-start gap-1.5 rounded-sm bg-warning/[0.07] px-2 py-1 text-xs text-fg">
              <Info size={13} className="mt-px shrink-0 text-warning" aria-hidden />
              <span className="min-w-0">Kild couldn't ask {shown.name}: {shown.unreachable}</span>
            </p>
          )}
          <AnimatePresence initial={false}>
            {certAsk && (
              <motion.label key="cert" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="flex items-center gap-2 overflow-hidden text-xs text-fg-muted">
                <Switch checked={haveCert} onCheckedChange={setHaveCert} disabled={!admin} aria-label="I have a certificate for this wildcard" />
                <span>
                  I have a certificate for *.{fullWild || "…"} <span className="text-fg-subtle">(Advanced Certificate Manager or Total TLS: Kild can't read certificates with this token)</span>
                </span>
              </motion.label>
            )}
          </AnimatePresence>

          <div className="flex h-7 items-center gap-2">
            <p className="min-w-0 flex-1 truncate text-xs text-fg-subtle" title={example}>
              {example ? (
                <>
                  {isDefault ? "New services get" : "With it, new services get"} <span className="font-mono text-fg-muted">{example}</span>
                </>
              ) : (
                (shown?.why ?? (tab === "cf" ? "Set a wildcard to see the names it makes." : "Set it up to see the names it makes."))
              )}
            </p>
            {foreign && (
              <Button size="xs" variant="ghost" disabled={!admin} onClick={() => replaceRecord(foreign)}>
                Replace record…
              </Button>
            )}
            <Tip content={admin ? "Ask Cloudflare or Tailscale now; changes nothing" : notAdmin || undefined}>
              <Button size="xs" icon={Activity} disabled={!admin || !ready} onClick={runCheck}>
                Check
              </Button>
            </Tip>
            <Tip content={useWhy || undefined}>
              <Button size="xs" variant="primary" icon={isDefault && !wildChanged && !haveCert ? Check : sel === NEW && tab !== "router" ? Plus : undefined} disabled={!!useWhy} onClick={useIt}>
                {isDefault && !wildChanged && !haveCert ? "In use" : sel === NEW && tab !== "router" ? "Set up and use it" : wildChanged ? "Save and use it" : "Use it"}
              </Button>
            </Tip>
          </div>
        </motion.div>
      </AnimatePresence>

      <div className="h-px bg-line" />
      <SandboxRow v={v} value={sandboxSetting} onChange={setSandbox} admin={admin} focused={!!focus?.has("net.publish.sandbox_ports")} />

      <AnimatePresence initial={false}>
        {!!v.stale?.count && (
          <motion.div key="stale" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex items-center gap-2 rounded-sm bg-accent/[0.08] px-2.5 py-1.5 text-xs text-accent">
              <Info size={13} className="shrink-0" aria-hidden />
              <span className="min-w-0 flex-1">
                {v.stale.count} generated {v.stale.count === 1 ? "domain is" : "domains are"} still on {(v.stale.from ?? []).join(", ") || "another base"}. They keep working there.
              </span>
              <Button size="xs" variant="ghost" icon={MoveRight} onClick={() => setMoving(true)} className="-my-0.5 text-accent">
                Move…
              </Button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
      <MoveDialog open={moving} onOpenChange={setMoving} chain={chain} base={v.stale?.base ?? def?.base ?? ""} onStaged={() => void qc.invalidateQueries({ queryKey: publishingKeys.all })} />
    </div>
  );
}

/** Where the defaults set here apply, like the AI card's scope line. */
function ScopeLine({ ref_, onScopeChange }: { ref_?: ScopeRef; onScopeChange(s: string | undefined): void }) {
  const p = useQuery(projectsQuery).data;
  const name = ref_?.scope === "project" ? p?.projects.find((x) => x.id === ref_.id)?.name : ref_?.scope === "environment" ? p?.environments.find((x) => x.id === ref_.id)?.name : undefined;
  const at = !ref_ || ref_.scope === "instance" || ref_.scope === "user" ? "the whole instance" : `${ref_.scope} ${name ?? ref_.id}`;
  return (
    <Tip content={`The defaults here apply to ${at}. A domain or a port can still pick another publisher when it is added.${ref_?.id ? "" : " Open these settings for a project to set its sandbox ports."}`}>
      <span className="inline-flex h-5 items-center rounded-full bg-tint/[0.06] px-2 text-2xs text-fg-subtle">
        Default for {at}
        {ref_?.id && (
          <button type="button" className="ml-1 rounded-full text-fg-muted hover:text-fg k-ring" onClick={() => onScopeChange(undefined)} aria-label="Back to the instance's defaults">
            ×
          </button>
        )}
      </span>
    </Tip>
  );
}

function InstancePicker({ kind, list, value, def, admin, onChange }: { kind: "cf" | "ts"; list: PublisherView[]; value: string; def: string; admin: boolean; onChange(v: string): void }) {
  const Icon = KIND_ICON[kind];
  return (
    <div className="flex items-center gap-2">
      <span className="w-20 shrink-0 text-xs text-fg-muted">{kind === "cf" ? "Tunnel" : "Tailnet"}</span>
      <div className="w-72 max-w-full">
        <Select<string>
          aria-label={kind === "cf" ? "Cloudflare Tunnel" : "Tailscale"}
          value={value}
          onChange={onChange}
          items={[
            ...list.map((p) => ({
              value: p.via,
              label: p.name,
              icon: <Icon size={13} aria-hidden />,
              description: p.base ? `Names under ${p.base}` : (p.why ?? "Can't make names yet"),
              badge: p.via === def ? "default" : !p.enabled ? "off" : undefined,
              badgeTone: p.via === def ? ("accent" as const) : ("neutral" as const),
            })),
            { value: NEW, label: kind === "cf" ? "New tunnel…" : "New Tailscale…", icon: <Plus size={13} aria-hidden />, description: admin ? "Set one up here" : "Admins can set one up", disabled: !admin },
          ]}
        />
      </div>
    </div>
  );
}

function Field({ label, children, hint }: { label: string; children: ReactNode; hint?: ReactNode }) {
  return (
    <div className="flex items-start gap-2">
      <span className="w-20 shrink-0 pt-1.5 text-xs text-fg-muted">{label}</span>
      <div className="flex min-w-0 flex-1 flex-col gap-0.5">
        {children}
        {/* One line kept for the hint or error, so nothing below jumps when it changes. */}
        <p className="min-h-4 text-2xs text-pretty text-fg-subtle">{hint}</p>
      </div>
    </div>
  );
}

function RouterPanel({ p, scope, admin, record }: { p?: PublisherView; scope?: ScopeRef; admin: boolean; record: { text: string } | { why: string } }) {
  const saved = useSetting("ui.forms.domains.base");
  const [draft, setDraft] = useState<string | null>(null);
  const value = draft ?? saved;
  const def = settingDef("ui.forms.domains.base");
  const err = value.trim() && !/^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/.test(value.trim().toLowerCase()) ? "Use a domain like apps.example.com" : null;
  const save = async () => {
    const v = value.trim().toLowerCase().replace(/\.$/, "");
    if (draft === null || err || v === saved) return setDraft(null);
    if (await writeSetting("ui.forms.domains.base", v, undefined, def ? targetOf(def, scope) : { scope: "instance" })) toast({ title: `Router names are now made under ${v || "nothing"}`, tone: "success" });
    setDraft(null);
  };
  return (
    <>
      <Field label="Base" hint={err ?? (p?.base ? `Names look like web-ab12.${p.base}. ui.forms.domains.base` : (p?.why ?? "Empty: the router makes no names."))}>
        <Input
          mono
          aria-label="Generated domain base (ui.forms.domains.base)"
          aria-invalid={!!err || undefined}
          value={value}
          placeholder="apps.example.com"
          disabled={!admin && !def?.scopes?.includes("user")}
          onChange={(e) => setDraft(e.target.value)}
          onBlur={() => void save()}
          onKeyDown={(e) => {
            if (e.key === "Enter") void save();
            if (e.key === "Escape") setDraft(null);
          }}
          className="w-72 max-w-full"
        />
      </Field>
      <Field label="DNS" hint={"text" in record ? "Point it at this server once; every generated name then works." : undefined}>
        {"text" in record ? (
          <span className="flex h-7 items-center gap-1 rounded-xs bg-bg/60 pr-0.5 pl-2">
            <code className="min-w-0 flex-1 truncate font-mono text-2xs text-fg-muted">{record.text}</code>
            <CopyButton text={record.text} what="DNS record" />
          </span>
        ) : (
          <p className="pt-1.5 text-xs text-fg-subtle">{record.why}</p>
        )}
      </Field>
    </>
  );
}

/** A wildcard: a fixed "*." in front, the zone as a ghost after what is typed (it is added when missing). */
function WildcardInput({ value, onChange, zone, invalid, disabled }: { value: string; onChange(v: string): void; zone?: string; invalid?: boolean; disabled?: boolean }) {
  const ghost = zone && value && !(value === zone || value.endsWith(`.${zone}`)) ? `.${zone}` : "";
  return (
    <div className="relative w-72 max-w-full">
      <span className="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2 font-mono text-xs text-fg-subtle">*.</span>
      <Input mono aria-label="Wildcard" aria-invalid={invalid || undefined} spellCheck={false} autoComplete="off" value={value} placeholder={zone ? `apps.${zone}` : "apps.example.com"} disabled={disabled} onChange={(e) => onChange(e.target.value.trim().toLowerCase().replace(/^\*\./, ""))} className="w-full pl-6" />
      {ghost && (
        <span aria-hidden className="pointer-events-none absolute top-1/2 left-6 -translate-y-1/2 truncate font-mono text-xs whitespace-pre">
          <span className="invisible">{value}</span>
          <span className="text-fg-faint">{ghost}</span>
        </span>
      )}
    </div>
  );
}

function CloudflarePanel({
  p,
  isNew,
  form,
  onForm,
  wild,
  onWild,
  zone,
  wildError,
  admin,
}: {
  p?: PublisherView;
  isNew: boolean;
  form: { token: string; zone: string; wildcard: string };
  onForm(f: (x: { token: string; zone: string; wildcard: string }) => { token: string; zone: string; wildcard: string }): void;
  wild: string;
  onWild(w: string): void;
  zone?: string;
  wildError: string | null;
  admin: boolean;
}) {
  const id = useId();
  const cert = p?.certificate;
  return (
    <>
      {isNew && (
        <>
          <Field label="API token" hint="Zone › DNS › Edit, Zone › SSL and Certificates › Read, Account › Cloudflare Tunnel › Edit (dash.cloudflare.com › My Profile › API Tokens).">
            <Input id={`${id}-t`} type="password" autoComplete="off" spellCheck={false} aria-label="Cloudflare API token" value={form.token} disabled={!admin} onChange={(e) => onForm((f) => ({ ...f, token: e.target.value }))} className="w-72 max-w-full" />
          </Field>
          <Field label="Zone" hint="The domain in your Cloudflare account, like example.com.">
            <Input mono aria-label="Cloudflare zone" spellCheck={false} placeholder="example.com" value={form.zone} disabled={!admin} onChange={(e) => onForm((f) => ({ ...f, zone: e.target.value.trim().toLowerCase() }))} className="w-72 max-w-full" />
          </Field>
        </>
      )}
      <Field
        label="Wildcard"
        hint={
          wildError ??
          (zone && wild && wild !== zone ? "Deeper than the zone: Cloudflare needs an advanced certificate for it (Universal SSL covers one level)." : "One DNS record and one tunnel rule for every name under it.")
        }
      >
        <WildcardInput value={wild} onChange={onWild} zone={zone} invalid={!!wildError} disabled={!admin} />
      </Field>
      {p && (
        <div className="flex flex-wrap gap-x-4 gap-y-1 pl-[5.5rem] text-2xs text-fg-subtle">
          {cert && (
            <span className={cn(cert === "ok" || cert === "override" ? "text-live" : cert === "missing" ? "text-danger" : "text-warning")}>
              {cert === "ok" ? "Certificate verified" : cert === "override" ? "Certificate: you said you have one" : cert === "missing" ? "No certificate covers it" : "Certificate unknown"}
            </span>
          )}
          {!!p.dnsRecords && (
            <Tip content="Free zones hold 200 records; records other Cloudflare products make count too.">
              <span className="tabular">
                {p.dnsRecords} DNS records in the zone{p.dnsRecordsKild ? ` (${p.dnsRecordsKild} Kild's)` : ""}
              </span>
            </Tip>
          )}
        </div>
      )}
    </>
  );
}

function TailscalePanel({
  p,
  isNew,
  auth,
  onAuth,
  form,
  onForm,
  admin,
}: {
  p?: PublisherView;
  isNew: boolean;
  auth: TsAuth;
  onAuth(a: TsAuth): void;
  form: { clientId: string; secret: string; apiKey: string; tailnet: string };
  onForm(f: (x: { clientId: string; secret: string; apiKey: string; tailnet: string }) => { clientId: string; secret: string; apiKey: string; tailnet: string }): void;
  admin: boolean;
}) {
  const spring = useSpring("gentle");
  const budget = p ? budgetOf(p) : undefined;
  if (isNew)
    return (
      <>
        <Field label="Sign in with" hint={auth === "oauth" ? "Preferred: it doesn't expire. Admin console › Settings › Trust credentials, scope services (write)." : "An API access token (tskey-api-…) expires after 1 to 90 days; Kild stops defining Services then."}>
          <Segmented<TsAuth>
            aria-label="Tailscale credentials"
            size="sm"
            value={auth}
            onChange={onAuth}
            items={[
              { value: "oauth", label: "OAuth client" },
              { value: "key", label: "API key" },
            ]}
          />
        </Field>
        {auth === "oauth" ? (
          <>
            <Field label="Client ID">
              <Input mono aria-label="OAuth client ID" spellCheck={false} value={form.clientId} disabled={!admin} onChange={(e) => onForm((f) => ({ ...f, clientId: e.target.value }))} className="w-72 max-w-full" />
            </Field>
            <Field label="Secret">
              <Input type="password" autoComplete="off" aria-label="OAuth client secret" value={form.secret} disabled={!admin} onChange={(e) => onForm((f) => ({ ...f, secret: e.target.value }))} className="w-72 max-w-full" />
            </Field>
          </>
        ) : (
          <Field label="API key">
            <Input type="password" autoComplete="off" aria-label="Tailscale API access token" placeholder="tskey-api-…" value={form.apiKey} disabled={!admin} onChange={(e) => onForm((f) => ({ ...f, apiKey: e.target.value }))} className="w-72 max-w-full" />
          </Field>
        )}
        <Field label="Tailnet ID" hint="Empty: the tailnet the credentials belong to. Set it only for a credential that reaches several.">
          <Input mono aria-label="Tailnet ID" placeholder="-" value={form.tailnet} disabled={!admin} onChange={(e) => onForm((f) => ({ ...f, tailnet: e.target.value }))} className="w-40" />
        </Field>
      </>
    );
  return (
    <>
      <Field label="Tailnet" hint={p?.base ? "Each name is a Tailscale Service, reachable only on your tailnet (never Funnel)." : undefined}>
        <p className="pt-1.5 font-mono text-xs text-fg">{p?.base || <span className="font-sans text-fg-subtle">{p?.why ?? "Not known yet"}</span>}</p>
      </Field>
      {budget && (
        <Field label="Certificates" hint={budget.text}>
          <div className="flex h-7 items-center gap-2">
            <meter className="sr-only" aria-label="Certificates used this week" min={0} max={budget.limit} value={budget.used} />
            <div aria-hidden className="h-1.5 w-40 overflow-hidden rounded-full bg-tint/[0.07]">
              <motion.div
                className={cn("h-full w-full origin-left rounded-full transition-colors duration-300", budget.tone === "full" ? "bg-danger" : budget.tone === "warn" ? "bg-warning" : "bg-accent")}
                initial={{ scaleX: 0 }}
                animate={{ scaleX: budget.frac }}
                transition={spring}
              />
            </div>
            <span className="text-2xs text-fg-subtle tabular">
              {budget.used} / {budget.limit} this week
            </span>
          </div>
        </Field>
      )}
    </>
  );
}

function SandboxRow({ v, value, onChange, admin, focused }: { v: PublishingView; value: string; onChange(v: string): void; admin: boolean; focused: boolean }) {
  const def = publisherOf(v, v.via);
  return (
    <div data-setting="net.publish.sandbox_ports" className={cn("flex items-center gap-3 rounded-sm transition-shadow duration-500", focused && "shadow-[0_0_0_3px_color-mix(in_oklab,var(--color-accent),transparent_70%)]")}>
      <div className="min-w-0 flex-1">
        <p className="text-[13px] text-fg">Sandbox ports</p>
        <p className="text-xs text-pretty text-fg-subtle">Where a sandbox's exposed ports get their names, unless the port picks another. Private ports always need the access token.</p>
      </div>
      <div className="w-56 shrink-0">
        <Select<string>
          aria-label="Publish sandbox ports through"
          value={value}
          disabled={!admin}
          onChange={onChange}
          items={[
            { value: "", label: `Same as the default${def ? ` (${def.name})` : ""}` },
            ...(v.publishers ?? []).map((p) => {
              const Icon = KIND_ICON[p.kind];
              return {
                value: p.via,
                label: p.name,
                icon: <Icon size={13} aria-hidden />,
                description: p.base ? `Names under ${p.base}` : p.kind === "cf" ? "Needs a wildcard first" : (p.why ?? "Can't make names yet"),
                disabled: !p.base,
              };
            }),
          ]}
        />
      </div>
    </div>
  );
}

/** Move generated domains to the default's base: a dry-run diff first, then staging in each environment's draft. */
function MoveDialog({ open, onOpenChange, chain, base, onStaged }: { open: boolean; onOpenChange(o: boolean): void; chain: { projectId?: string; environmentId?: string }; base: string; onStaged(): void }) {
  const body = { ...(chain.environmentId ? { environmentId: chain.environmentId } : { projectId: chain.projectId }) };
  const dry = useQuery({ queryKey: ["publishing", "migrate", body], queryFn: () => publishingApi.migrate({ ...body, dryRun: true }), enabled: open && !!(chain.environmentId || chain.projectId), staleTime: 0, gcTime: 0, retry: false });
  const spring = useSpring("bouncy");
  const moveStagger = useSetting("ui.publishing.check_stagger");
  const n = dry.data?.changes.length ?? 0;
  const stage = async () => {
    try {
      const r = await publishingApi.migrate({ ...body, dryRun: false });
      onStaged();
      onOpenChange(false);
      toast({
        title: `${r.changes.length} ${r.changes.length === 1 ? "domain" : "domains"} staged`,
        description: `In your draft of ${r.staged.length} ${r.staged.length === 1 ? "environment" : "environments"}: review and deploy the change there. The old names answer until then.`,
        tone: "success",
      });
    } catch (e) {
      fail("Couldn't stage the moves", e);
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title="Move generated domains"
      description={`Each keeps its first label and moves under ${base || "the default's base"}. Nothing changes until you deploy the staged change; the old names stop answering then.`}
      footer={
        <>
          <Button size="sm" variant="ghost" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button size="sm" variant="primary" icon={MoveRight} disabled={!n} onClick={stage}>
            {n ? `Stage ${n} ${n === 1 ? "move" : "moves"}` : "Nothing to move"}
          </Button>
        </>
      }
    >
      <div className="min-h-24">
        {dry.isPending ? (
          <div className="flex flex-col gap-1.5">
            <Skeleton className="h-6 w-full" />
            <Skeleton className="h-6 w-full" />
          </div>
        ) : dry.error ? (
          <p className="text-xs text-danger">Couldn't list them: {errorText(dry.error)}</p>
        ) : n === 0 ? (
          <p className="text-xs text-fg-subtle">Every generated domain is already under {base}.</p>
        ) : (
          <ul className="flex flex-col gap-1" aria-label="Domains to move">
            {dry.data!.changes.map((c, i) => (
              <motion.li key={`${c.resourceId}:${c.from}`} initial={{ opacity: 0, y: -4 }} animate={{ opacity: 1, y: 0, transition: { ...spring, delay: (i * moveStagger) / 1000 } }} className="grid grid-cols-[6rem_1fr_auto_1fr] items-center gap-2 text-xs">
                <span className="truncate text-fg-muted">{c.resourceName}</span>
                <span className="truncate font-mono text-2xs text-fg-subtle line-through decoration-danger/50">{c.from}</span>
                <ArrowRight size={11} className="text-fg-faint" aria-hidden />
                <span className="truncate font-mono text-2xs text-live">{c.to}</span>
              </motion.li>
            ))}
          </ul>
        )}
      </div>
    </Dialog>
  );
}
