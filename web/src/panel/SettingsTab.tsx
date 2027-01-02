// Settings tab: the service's config rendered from its JSON Schema, in
// Railway-like sections (Source, Build, Deploy, …), with the network name
// (hostname → private address) at the top of the Networking section. Edits collect in a draft;
// "Stage" (or ⌘S) puts them in the changeset together. When every edit needs
// nothing to take effect (x-kild-impact "none", D74) and the server applies
// such changes at once, the button says "Apply" instead.
//
// Hostname validation follows "reward early, punish late" (Mihael Konjević,
// "Inline validation in forms", 2014; Wroblewski, "Inline Validation in Web
// Forms", A List Apart 2009): a valid label is confirmed at once, a mistake
// that can't be fixed by typing on (a "." or "/", too long) shows at once, and
// one you may still be fixing (empty, a trailing "-") waits for a pause of
// ui.forms.error_delay. The message line is always reserved (Field), so
// nothing shifts.
//
// An empty hostname is automatic (derived from the name, follows renames): the
// field is then empty with the derived value as its placeholder and an "Auto"
// badge; typing overrides it, clearing it returns to auto (stages "").
//
// An isolate function (f/deno, f/workerd, f/wasm) has no network attachment, so no
// <name>.internal: the section says so and gives its invoke path instead.
//
// Services, databases and cron jobs pick their container backend at the top of
// Deploy (BackendPicker, D136); it is part of the same draft.
import { useQuery } from "@tanstack/react-query";
import { Check, Info, KeyRound, Sparkles } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useMemo, useState } from "react";
import { backendsQuery, qk, useChangeset, useEnvironmentView } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { useRouterState } from "@tanstack/react-router";
import { decodeHash } from "@/settings/links";
import type { Resource, SchemaGroupMeta } from "@/api/types";
import { SchemaForm } from "@/forms/SchemaForm";
import { onlyOn } from "@/nodes/placement-logic";
import { openedOn } from "@/ports/logic";
import { changedKeys, rebaseDraft, validateAll } from "@/forms/validate";
import { deriveKind, switchKind, withoutServiceSource, withSourceSwitch, type SourceKind } from "./source-kind";
import { FunctionSourceSection } from "@/functions/SourceSection";
import { useFunction, useRunners } from "@/functions/queries";
import { DNS_LABEL_MAX, dnsLabelError, normalizeLabel, slugLabel } from "@/lib/dns";
import { useReduce, useSpring } from "@/lib/motion";
import { DependsOnField } from "@/gates/DependsOnField";
import { configImpact, maxImpact } from "@/lib/impact";
import { getSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { runAction } from "@/actions/registry";
import { useIsAdmin } from "@/nodes/queries";
import { modelPort } from "@/settings/ai/from-service";
import { Field, HintMode, Input } from "@/ui/input";
import { Kbd } from "@/ui/kbd";
import { showSuperuser } from "@/superuser/logic";
import { setSuperuserHidden, useSuperuserHidden } from "@/superuser/seen";
import { SwapLabel } from "@/ui/swap-label";
import { toast } from "@/ui/toast";
import { GroupNote, Held } from "@/data/ha/PartBanner";
import { HELD_CONFIG, SET_BY_GROUP, isPart } from "@/data/ha/parts";
import { ImageSection } from "@/data/ImageSection";
import { PlatformNote } from "@/images/PlatformNote";
import { useEnvironmentImages, withArchitectures } from "@/images/platforms";
import { useMadeOnce } from "@/vm/MadeOnce";
import { CopyButton } from "./CopyButton";
import { stage } from "./ops";
import { BackendPicker, DriverPicker } from "./BackendPicker";
import { ManagedNote } from "@/iac/ManagedNote";
import { CiSetupCard } from "@/forgebuild/CiSetupCard";
import { BuildLimitLine } from "@/buildlimits/BuildLimitLine";
import { cannotPauseOn, DEFAULT as DEFAULT_BACKEND, driverAfter, withPause } from "./backend-logic";

/** The Networking section when the schema doesn't describe one (databases): the hostname lives there too. */
const NETWORKING: SchemaGroupMeta = { icon: "globe", description: "Private hostname other services reach it at.", docs: "20-service-settings.md#networking", order: 7 };

/** A database's Image section (data/ImageSection): what it runs, switching it, changing the type. */
const IMAGE: SchemaGroupMeta = { icon: "box", description: "The image it runs: switch it within the engine, or change the database type.", docs: "08-data-and-storage.md#image-and-type", order: 0 };

/** Databases have no Deploy section in their schema: the backend picker brings one. */
const DEPLOY: SchemaGroupMeta = { icon: "rocket", description: "Where it runs.", docs: "20-service-settings.md#container-backend", order: 3.5 };

/** Errors the user may be about to fix by typing on. */
const settling = (s: string) => !s || s.endsWith("-");

/** The stored hostname: "" while it is automatic. */
const storedHost = (r: Resource) => (r.hostnameAuto ? "" : r.hostname);

// The Source fields live on resource.source (what deploys read), not in config; the form edits them side by side.
const SOURCE_KEYS = ["repo", "branch", "image"];

export function SettingsTab({ envId, resource }: { envId: string; resource: Resource }) {
  const src = resource.source;
  const deployed = !!resource.status;
  const saved: Record<string, unknown> = useMemo(() => {
    const v = { ...resource.config, repo: src?.repo, branch: src?.branch, image: src?.image };
    return { ...v, sourceKind: deriveKind(v, deployed) }; // the Source switch: form-only, never saved
  }, [resource.config, src, deployed]);
  const savedHost = storedHost(resource);
  const [draft, setDraft] = useState(saved);
  const [base, setBase] = useState(saved);
  const [host, setHost] = useState(savedHost);
  const [hostBase, setHostBase] = useState(savedHost);
  const [settled, setSettled] = useState(savedHost);
  const savedBackend = resource.bindings?.backend || DEFAULT_BACKEND;
  const [backend, setBackend] = useState(savedBackend);
  const [backendBase, setBackendBase] = useState(savedBackend);
  const savedDriver = resource.bindings?.volumeDriver || DEFAULT_BACKEND;
  const [driver, setDriver] = useState(savedDriver);
  const [driverBase, setDriverBase] = useState(savedDriver);
  const [tried, setTried] = useState(false);
  const field = decodeHash(useRouterState({ select: (s) => s.location.hash })); // "Change its GPU…" points at the setting
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const superuserHidden = useSuperuserHidden(resource.id);
  const staged = (useChangeset(envId)?.changes ?? []).filter((c) => c.resourceId === resource.id && (c.path.startsWith("config") || c.path.startsWith("source") || c.path === "hostname" || c.path.startsWith("bindings."))).length;
  const portsWait = !!useChangeset(envId)?.changes.some((c) => c.resourceId === resource.id && c.path === "config.domains");
  const envView = useEnvironmentView(envId).data;
  const others = envView?.resources;
  const clash = host ? others?.find((r) => r.id !== resource.id && r.hostname === host) : undefined;

  // Follow server-side changes, keeping only the keys the user is editing.
  if (saved !== base) {
    setBase(saved);
    setDraft(rebaseDraft(base, draft, saved));
  }
  if (savedHost !== hostBase) {
    setHostBase(savedHost);
    if (host === hostBase) setHost(savedHost);
  }
  if (savedBackend !== backendBase) {
    setBackendBase(savedBackend);
    if (backend === backendBase) setBackend(savedBackend);
  }
  if (savedDriver !== driverBase) {
    setDriverBase(savedDriver);
    if (driver === driverBase) setDriver(savedDriver);
  }

  useEffect(() => {
    const t = setTimeout(() => setSettled(host), getSetting("ui.forms.error_delay"));
    return () => clearTimeout(t);
  }, [host]);

  const admin = useIsAdmin() === true;
  const hasSchema = !!resource.configSchema?.properties && Object.keys(resource.configSchema.properties).length > 0;
  const dirty = changedKeys(saved, draft).filter((k) => k !== "sourceKind");
  const fn = resource.kind === "function"; // a function's Source is its own (functions/SourceSection.tsx, D121)
  const fnView = useFunction(resource.id, fn).data;
  const runner = useRunners(fn).data?.find((r) => r.id === fnView?.runner);
  const isolate = fn && (runner?.tier || fnView?.spec.tier) === "isolate";
  const invokePath = fnView?.invokePath ?? `/v1/functions/${resource.id}/invoke/`;
  const architectures = useEnvironmentImages(envId, !!resource.configSchema?.properties?.architecture).data?.architectures;
  const runsOnBackend = resource.kind === "service" || resource.kind === "database" || resource.kind === "cron";
  const backends = useQuery({ ...backendsQuery(resource.id), enabled: runsOnBackend }).data;
  const noPause = runsOnBackend ? cannotPauseOn(backends, backend) : undefined;
  const pauses = !!(draft.pauseWhenSleeping || saved.pauseWhenSleeping); // set all the same: shown, to turn it off
  const schema = useMemo(() => {
    const s = resource.configSchema && withArchitectures(fn ? withoutServiceSource(resource.configSchema) : withSourceSwitch(resource.configSchema, draft.sourceKind as SourceKind), architectures);
    return s && withPause(s, !noPause || pauses);
  }, [resource.configSchema, draft.sourceKind, fn, architectures, noPause, pauses]);
  const errors = hasSchema ? validateAll(resource.configSchema!, draft) : {};
  const hostDirty = host !== savedHost;
  const auto = !host;
  // The server's derived name while auto; a best guess (no -2 suffix) when the user just cleared an override.
  const autoHost = resource.hostnameAuto ? resource.hostname : slugLabel(resource.name);
  const shownHost = host || autoHost;
  const hostError = auto ? null : (dnsLabelError(host) ?? (clash ? `${host}.internal is used by “${clash.name}”` : null));
  const showHostError = hostError && (tried || !settling(host) || settled === host) ? hostError : null;
  const noProcess = resource.kind === "queue" || resource.kind === "kv"; // nothing runs: no hostname, no start order (queues/SettingsTab adds its Connection section)
  const backendDirty = runsOnBackend && backend !== savedBackend;
  const driverDirty = runsOnBackend && driver !== savedDriver;
  const bound = backendDirty || driverDirty;
  const count = dirty.length + (hostDirty ? 1 : 0) + (backendDirty ? 1 : 0) + (driverDirty ? 1 : 0);
  // Source fields always deploy; a hostname moves the network alias (restart); another backend redeploys.
  const impact = maxImpact([
    ...dirty.map((k) => (SOURCE_KEYS.includes(k) ? "deploy" : configImpact(resource.configSchema, k))),
    hostDirty ? "restart" : undefined,
    bound ? "deploy" : undefined,
  ]);
  const instant = !!envView?.instantApply && count > 0 && impact === "none";

  const save = async () => {
    setTried(true);
    if (Object.keys(errors).length || (hostDirty && hostError) || !count) return;
    const { repo, branch, image, sourceKind: _kind, ...config } = draft as { repo?: string; branch?: string; image?: string; sourceKind?: string };
    for (const k of dirty) if (!SOURCE_KEYS.includes(k)) (config as Record<string, unknown>)[k] ??= null; // the server merges: only null takes a setting away
    const source = repo ? { repo, ...(branch ? { branch } : {}) } : image ? { image } : {};
    const patch = {
      ...(dirty.some((k) => !SOURCE_KEYS.includes(k)) ? { config } : {}),
      ...(dirty.some((k) => SOURCE_KEYS.includes(k)) ? { source } : {}),
      ...(hostDirty ? { hostname: host } : {}),
      ...(bound
        ? { bindings: { ...(backendDirty ? { backend: backend === DEFAULT_BACKEND ? null : backend } : {}), ...(driverDirty ? { volumeDriver: driver === DEFAULT_BACKEND ? null : driver } : {}) } }
        : {}),
    };
    const only = hostDirty && !dirty.length && !bound ? "hostname" : bound && !dirty.length && !hostDirty ? (backendDirty ? "container backend" : "volume driver") : "settings";
    const cs = await stage(envId, resource.id, patch, only);
    setTried(false);
    if (cs !== null && instant) toast({ title: "Applied", description: "Nothing needed a restart, so it took effect at once.", tone: "success", duration: 2500 });
  };
  const revert = () => {
    setDraft(saved);
    setHost(savedHost);
    setBackend(savedBackend);
    setDriver(savedDriver);
    setTried(false);
  };

  const publicCount = Array.isArray(draft.domains) ? draft.domains.length : 0;
  const netSummary = isolate ? (publicCount ? `${publicCount} public` : "No private hostname yet") : `${shownHost}.internal${publicCount ? ` · ${publicCount} public` : ""}`;
  const network = isolate ? (
    <div className="mb-3 flex min-h-7 items-center gap-2 text-xs">
      <Info size={13} className="shrink-0 text-fg-subtle" aria-hidden />
      <span className="min-w-0 flex-1 text-fg-subtle">
        Isolate functions have no private hostname yet: call the public domain or <span className="font-mono text-[11px] break-all text-fg-muted select-all">{invokePath}</span>.
      </span>
      <CopyButton text={invokePath} what="invoke path" />
    </div>
  ) : (
    <div className="mb-3 flex flex-col gap-1">
      <Field
        label="Hostname"
        htmlFor="svc-hostname"
        error={showHostError}
        hint={
          resource.ha
            ? "The members of its high-availability group find each other by this name, so it stays."
            : hostDirty && !hostError
            ? auto
              ? `Back to automatic: follows the name (${shownHost}.internal)`
              : `Other services will reach it at ${host}.internal`
            : auto
              ? "Follows the service name. Type to set your own."
              : "Lowercase letters, digits and “-”. Unique in this environment. Clear it to follow the name."
        }
      >
        <div className="relative">
          <Input
            id="svc-hostname"
            mono
            value={host}
            disabled={!!resource.ha}
            placeholder={autoHost}
            maxLength={DNS_LABEL_MAX + 8}
            spellCheck={false}
            autoComplete="off"
            aria-invalid={!!showHostError}
            onChange={(e) => setHost(normalizeLabel(e.target.value))}
            onBlur={() => setSettled(host)}
            className={auto ? "pr-36" : "pr-24"}
          />
          <span className="pointer-events-none absolute top-1/2 right-2.5 flex -translate-y-1/2 items-center gap-1.5 font-mono text-xs text-fg-faint">
            <AnimatePresence initial={false}>
              {auto && (
                <motion.span
                  key="auto"
                  initial={{ opacity: 0, scale: reduce ? 1 : 0.6, filter: "blur(2px)" }}
                  animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
                  exit={{ opacity: 0, scale: reduce ? 1 : 0.6, filter: "blur(2px)", transition: { duration: 0.12 } }}
                  transition={spring}
                  style={{ transformOrigin: "right center" }}
                  className="absolute right-full mr-1.5 rounded-full bg-accent/12 px-1.5 font-sans text-2xs leading-4 font-medium text-accent"
                >
                  Auto
                </motion.span>
              )}
            </AnimatePresence>
            .internal
            <span className="grid size-3.5 place-items-center">
              <AnimatePresence initial={false}>
                {hostDirty && !hostError && (
                  <motion.span
                    key="ok"
                    initial={{ opacity: 0, scale: reduce ? 1 : 0.4 }}
                    animate={{ opacity: 1, scale: 1 }}
                    exit={{ opacity: 0, scale: reduce ? 1 : 0.4, transition: { duration: 0.12 } }}
                    transition={spring}
                    className="grid place-items-center text-live"
                  >
                    <Check size={13} strokeWidth={2.5} aria-label="Valid hostname" />
                  </motion.span>
                )}
              </AnimatePresence>
            </span>
          </span>
        </div>
      </Field>
      <div className="flex h-7 items-center gap-2 text-xs">
        <span className="shrink-0 text-fg-subtle">Private address</span>
        <span className="min-w-0 flex-1 truncate text-right font-mono text-[11px] text-fg-muted" title={resource.internalHost}>
          {resource.internalHost}
        </span>
        <CopyButton text={resource.internalHost} what="private address" />
      </div>
      {admin && modelPort(resource) && (
        <Button size="xs" icon={Sparkles} className="self-start" onClick={() => runAction("service.assistant", { targets: [resource.id], envId })}>
          Use as Kild's assistant
        </Button>
      )}
    </div>
  );

  const vm = useMadeOnce(envId, resource); // what a machine read once, when it was made
  const part = isPart(resource); // of a high-availability group (D360): everything is the group's
  const pickBackend = (v: string) => {
    setBackend(v);
    setDriver(v === savedBackend ? savedDriver : driverAfter(queryClient.getQueryData(qk.backends(resource.id)), v, driver));
  };
  const backendPicker = part ? null : (
    <>
      <BackendPicker resourceId={resource.id} value={backend} saved={savedBackend} onChange={pickBackend} />
      {resource.volumes.length > 0 && <DriverPicker resourceId={resource.id} backend={backend} value={driver} saved={savedDriver} onChange={setDriver} />}
    </>
  );

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- ⌘S shortcut; the Stage button does the same
    <form
      className="relative flex min-h-full flex-col"
      onSubmit={(e) => {
        e.preventDefault();
        void save();
      }}
      onKeyDown={(e) => {
        if (e.key === "s" && (e.metaKey || e.ctrlKey)) {
          e.preventDefault();
          void save();
        }
      }}
    >
      <GroupNote envId={envId} resource={resource} />
      <ManagedNote envId={envId} id={resource.id} className="pb-3" />
      {staged > 0 && (
        <p className="mb-3 rounded-sm bg-staged/[0.08] px-2.5 py-1.5 text-xs text-staged">
          {staged} staged {staged === 1 ? "setting" : "settings"} · applied with the next deploy
        </p>
      )}

      {hasSchema ? (
        // Hints sit behind each field's title (click it): the tab is dense, and they are reference text.
        <HintMode value="tip">
        <SchemaForm
          schema={schema!}
          value={draft}
          onChange={(v) => setDraft(v.sourceKind !== draft.sourceKind ? switchKind(v, v.sourceKind as SourceKind) : v)}
          showErrors={tried}
          focus={field || undefined}
          readOnly={part}
          locked={resource.ha ? { keys: HELD_CONFIG, why: SET_BY_GROUP } : vm.locked}
          context={{
            name: resource.name,
            httpPort: resource.httpPort,
            routeErrors: resource.routeErrors,
            routePorts: resource.routePorts,
            ports: {
              moving: resource.portSwitch,
              data: resource.volumes.length > 0,
              staged: portsWait,
              runOn: resource.kind === "service" ? (to) => setDraft((d) => ({ ...d, ...onlyOn(d.placement, to) })) : undefined,
              opened: (kind, port, to) => setDraft((d) => ({ ...d, domains: openedOn(d.domains, kind, port, to) ?? d.domains })),
            },
            applied: resource.appliedDomains ?? [],
            resourceId: resource.id,
            envId,
            builder: draft.builder,
            ...(fn ? { target: "function" as const, runner: runner?.component, isolate, streams: runner?.streams } : {}),
          }}
          slots={{
            ...(noProcess ? {} : { Networking: { meta: NETWORKING, node: network, summary: netSummary } }),
            ...vm.slots,
            ...(fn ? { Source: { node: <FunctionSourceSection resource={resource} /> } } : resource.kind === "service" ? { Source: { node: <PlatformNote envId={envId} image={draft.repo ? "" : String(draft.image ?? "")} architecture={String(draft.architecture ?? "")} resource={resource} onPick={(architecture) => setDraft((d) => ({ ...d, architecture }))} />, end: true } } : {}),
            ...(resource.kind === "database" ? { Image: { meta: IMAGE, node: resource.ha ? <Held value={src?.image ?? ""} what="the image">{SET_BY_GROUP}. To upgrade Postgres, go back to a single one first.</Held> : <ImageSection envId={envId} resource={resource} />, summary: src?.image } } : {}),
            ...(runsOnBackend && !part ? { Deploy: { ...(resource.kind === "database" ? { meta: DEPLOY } : {}), node: backendPicker } } : {}),
            ...(noPause && draft.pauseWhenSleeping && schema?.properties?.pauseWhenSleeping
              ? { Resources: { node: <p className="mb-3 text-2xs text-warning">Pause when sleeping does nothing on {noPause.name}: Kild cannot pause a container there.</p>, end: true } }
              : {}),
            ...(schema?.properties?.builder ? { Build: { node: <><CiSetupCard builder={draft.builder} value={draft} /><BuildLimitLine builder={draft.builder} projectId={envView?.environment.projectId} environmentId={envId} /></>, end: true } } : {}),
          }}
        />
        </HintMode>
      ) : (
        <>
          {!noProcess && network}
          {runsOnBackend && backendPicker}
          <p className="text-xs text-fg-subtle">This service's components don't have other options yet.</p>
        </>
      )}
      {!noProcess && !part && <DependsOnField envId={envId} resource={resource} />}
      {superuserHidden && showSuperuser(resource) && (
        <Button size="sm" variant="secondary" icon={KeyRound} className="mt-4 self-start" onClick={() => setSuperuserHidden(resource.id, false)}>
          Show superuser info
        </Button>
      )}
      <div className="h-16" />
      <AnimatePresence>
        {count > 0 && (
          <motion.div
            initial={{ opacity: 0, y: reduce ? 0 : 16, scale: 0.98 }}
            animate={{ opacity: 1, y: 0, scale: 1 }}
            exit={{ opacity: 0, y: reduce ? 0 : 12, transition: { duration: 0.15 } }}
            transition={spring}
            className="sticky bottom-2 mt-auto flex items-center gap-2 rounded-full bg-surface-2 py-1.5 pr-1.5 pl-4 shadow-float"
          >
            <span className="flex-1 text-xs text-fg-muted">
              <span className="tabular">{count}</span> unsaved {count === 1 ? "change" : "changes"}
            </span>
            <Button size="sm" variant="ghost" className="rounded-full" onClick={revert}>
              Revert
            </Button>
            <Button size="sm" variant="primary" type="submit" className="rounded-full">
              <SwapLabel active={instant ? "apply" : "stage"} items={{ stage: "Stage", apply: "Apply" }} /> <Kbd keys={["mod", "s"]} className="text-bg/60" />
            </Button>
          </motion.div>
        )}
      </AnimatePresence>
    </form>
  );
}
