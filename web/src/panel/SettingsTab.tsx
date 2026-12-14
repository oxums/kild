// Settings tab: the service's config rendered from its JSON Schema, in
// Railway-like sections (Source, Build, Deploy, …), with the network name
// (hostname → private address) at the top of the Networking section. Edits collect in a draft;
// "Stage" (or ⌘S) puts them in the changeset together.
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
import { Check } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useMemo, useState } from "react";
import { useChangeset, useEnvironmentView } from "@/api/queries";
import type { Resource, SchemaGroupMeta } from "@/api/types";
import { SchemaForm } from "@/forms/SchemaForm";
import { changedKeys, validateAll } from "@/forms/validate";
import { DNS_LABEL_MAX, dnsLabelError, normalizeLabel, slugLabel } from "@/lib/dns";
import { useReduce, useSpring } from "@/lib/motion";
import { DependsOnField } from "@/gates/DependsOnField";
import { getSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { Kbd } from "@/ui/kbd";
import { CopyButton } from "./CopyButton";
import { stage } from "./ops";

/** The Networking section when the schema doesn't describe one (databases): the hostname lives there too. */
const NETWORKING: SchemaGroupMeta = { icon: "globe", description: "Private hostname other services reach it at.", docs: "20-service-settings.md#networking", order: 7 };

/** Errors the user may be about to fix by typing on. */
const settling = (s: string) => !s || s.endsWith("-");

/** The stored hostname: "" while it is automatic. */
const storedHost = (r: Resource) => (r.hostnameAuto ? "" : r.hostname);

// The Source fields live on resource.source (what deploys read), not in config; the form edits them side by side.
const SOURCE_KEYS = ["repo", "branch", "image"];

export function SettingsTab({ envId, resource }: { envId: string; resource: Resource }) {
  const src = resource.source;
  const saved: Record<string, unknown> = useMemo(() => ({ ...resource.config, repo: src?.repo, branch: src?.branch, image: src?.image }), [resource.config, src]);
  const savedHost = storedHost(resource);
  const [draft, setDraft] = useState(saved);
  const [base, setBase] = useState(saved);
  const [host, setHost] = useState(savedHost);
  const [hostBase, setHostBase] = useState(savedHost);
  const [settled, setSettled] = useState(savedHost);
  const [tried, setTried] = useState(false);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const staged = (useChangeset(envId)?.changes ?? []).filter((c) => c.resourceId === resource.id && (c.path.startsWith("config") || c.path.startsWith("source") || c.path === "hostname")).length;
  const others = useEnvironmentView(envId).data?.resources;
  const clash = host ? others?.find((r) => r.id !== resource.id && r.hostname === host) : undefined;

  // Follow server-side changes while the user has nothing pending.
  if (saved !== base) {
    setBase(saved);
    if (!changedKeys(base, draft).length) setDraft(saved);
  }
  if (savedHost !== hostBase) {
    setHostBase(savedHost);
    if (host === hostBase) setHost(savedHost);
  }

  useEffect(() => {
    const t = setTimeout(() => setSettled(host), getSetting("ui.forms.error_delay"));
    return () => clearTimeout(t);
  }, [host]);

  const hasSchema = !!resource.configSchema?.properties && Object.keys(resource.configSchema.properties).length > 0;
  const dirty = changedKeys(saved, draft);
  const errors = hasSchema ? validateAll(resource.configSchema!, draft) : {};
  const hostDirty = host !== savedHost;
  const auto = !host;
  // The server's derived name while auto; a best guess (no -2 suffix) when the user just cleared an override.
  const autoHost = resource.hostnameAuto ? resource.hostname : slugLabel(resource.name);
  const shownHost = host || autoHost;
  const hostError = auto ? null : (dnsLabelError(host) ?? (clash ? `${host}.internal is used by “${clash.name}”` : null));
  const showHostError = hostError && (tried || !settling(host) || settled === host) ? hostError : null;
  const count = dirty.length + (hostDirty ? 1 : 0);

  const save = async () => {
    setTried(true);
    if (Object.keys(errors).length || (hostDirty && hostError) || !count) return;
    const { repo, branch, image, ...config } = draft as { repo?: string; branch?: string; image?: string };
    const source = repo ? { repo, ...(branch ? { branch } : {}) } : image ? { image } : {};
    const patch = {
      ...(dirty.some((k) => !SOURCE_KEYS.includes(k)) ? { config } : {}),
      ...(dirty.some((k) => SOURCE_KEYS.includes(k)) ? { source } : {}),
      ...(hostDirty ? { hostname: host } : {}),
    };
    await stage(envId, resource.id, patch, hostDirty && !dirty.length ? "hostname" : "settings");
    setTried(false);
  };
  const revert = () => {
    setDraft(saved);
    setHost(savedHost);
    setTried(false);
  };

  const publicCount = Array.isArray(draft.domains) ? draft.domains.length : 0;
  const netSummary = `${shownHost}.internal${publicCount ? ` · ${publicCount} public` : ""}`;
  const network = (
    <div className="mb-3 flex flex-col gap-1">
      <Field
        label="Hostname"
        htmlFor="svc-hostname"
        error={showHostError}
        hint={
          hostDirty && !hostError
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
    </div>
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
      {staged > 0 && (
        <p className="mb-3 rounded-sm bg-staged/[0.08] px-2.5 py-1.5 text-xs text-staged">
          {staged} staged {staged === 1 ? "setting" : "settings"} · applied with the next deploy
        </p>
      )}

      {hasSchema ? (
        <SchemaForm
          schema={resource.configSchema!}
          value={draft}
          onChange={setDraft}
          showErrors={tried}
          context={{ name: resource.name }}
          slots={{ Networking: { meta: NETWORKING, node: network, summary: netSummary } }}
        />
      ) : (
        <>
          {network}
          <p className="text-xs text-fg-subtle">This service's components don't have other options yet.</p>
        </>
      )}
      <DependsOnField envId={envId} resource={resource} />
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
            <Button size="sm" variant="ghost" onClick={revert}>
              Revert
            </Button>
            <Button size="sm" variant="primary" type="submit" className="rounded-full">
              Stage <Kbd keys={["mod", "s"]} className="text-bg/60" />
            </Button>
          </motion.div>
        )}
      </AnimatePresence>
    </form>
  );
}
