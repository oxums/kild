// A service's Webhooks tab (D210): which paths it records (config.capture,
// staged like every setting), then the recorded requests and answers
// (Captures). Recording is a managed router rule in front of the service: the
// router sends matching paths through Kild, which records and passes them on,
// and falls through to the service when Kild is down. Turning it on is one
// path in one field; the tab says when nothing records yet and why.
import { CircleSlash, Link2, MoreHorizontal, Plus, Trash2, Webhook } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type FormEvent } from "react";
import { runAction } from "@/actions/registry";
import type { Resource } from "@/api/types";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { useDebounced } from "@/templates/queries";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Tip } from "@/ui/tooltip";
import { Captures, type Filter } from "./Captures";
import { rulePathError } from "./logic";
import { clearService, recordPath, rulesOf, stopRecording } from "./ops";
import { listInfo, useInspectorLive, useServiceCaptures } from "./queries";
import { ReplayDialog } from "./ReplayDialog";
import type { CaptureRule } from "./types";

/** The address a copied curl command points at: the public domain, else the private one. */
export const curlBaseOf = (r: Resource) => (r.url ? r.url.replace(/\/+$/, "") : `http://${r.internalHost}${r.httpPort ? `:${r.httpPort}` : ""}`);

export function WebhooksTab({ envId, resource }: { envId: string; resource: Resource }) {
  useInspectorLive(envId);
  const wait = useSetting("ui.inspector.filter_debounce");
  const [filter, setFilter] = useState<Filter>({ status: "", q: "" });
  const q = useDebounced(filter.q, wait);
  const list = useServiceCaptures(resource.id, { status: filter.status, q });
  const info = listInfo(list.data);
  const staged = rulesOf(resource);
  const rules = info?.rules ?? [];
  const canEdit = info?.canEdit ?? false;

  if (info && !info.enabled)
    return (
      <EmptyState
        icon={CircleSlash}
        title="The webhook inspector is off"
        body="Turn it on for this project or the whole server with flags.inspector (Feature flags), then record a path here."
      />
    );

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-3">
      <RulesBar envId={envId} resource={resource} applied={rules} staged={staged} canEdit={canEdit} onClear={() => void clearService(resource.id, resource.name)} />
      <Captures
        envId={envId}
        q={list}
        filter={filter}
        onFilter={setFilter}
        canEdit={canEdit}
        canSend={info?.canSend ?? false}
        curlBase={curlBaseOf(resource)}
        dropped={info?.dropped ?? 0}
        empty={
          <EmptyState
            icon={Webhook}
            title={rules.length ? "Nothing recorded yet" : "Record the webhooks this service gets"}
            body={
              rules.length
                ? `Requests to ${rules.map((r) => r.path).join(", ")} show up here as they arrive. Send a test event from the provider's dashboard.`
                : "Add a path above (for example /webhooks/stripe or /hooks/*) and deploy: requests to it are recorded with their answers, secrets masked, and can be replayed."
            }
          />
        }
      />
      <ReplayDialog />
    </div>
  );
}

/** The recorded paths as chips, staged ones marked, and the field to add one. */
function RulesBar({ envId, resource, applied, staged, canEdit, onClear }: { envId: string; resource: Resource; applied: CaptureRule[]; staged: CaptureRule[]; canEdit: boolean; onClear(): void }) {
  const [path, setPath] = useState("");
  const [error, setError] = useState<string | null>(null);
  const live = new Set(applied.map((r) => r.path));
  const add = async (e: FormEvent) => {
    e.preventDefault();
    const p = path.trim();
    const why = rulePathError(p);
    setError(why);
    if (why) return;
    if (await recordPath(envId, resource, { path: p })) setPath("");
  };
  const more = (e: { clientX: number; clientY: number }) =>
    openContextMenu(e, (): MenuEntry[] => [
      { kind: "item", label: "Stop recording every path…", icon: CircleSlash, disabled: staged.length ? false : "No path is recorded", onSelect: () => void stopRecording(envId, resource) },
      {
        kind: "item",
        label: "Capture URLs…",
        icon: Link2,
        onSelect: () => void runAction("nav.captureUrls"),
      },
      { kind: "separator" },
      { kind: "item", label: "Delete every recording…", icon: Trash2, danger: true, disabled: canEdit ? false : "Needs Edit on this environment", onSelect: onClear },
    ]);
  return (
    <div className="flex flex-col gap-1">
      <form onSubmit={add} className="flex min-h-8 flex-wrap items-center gap-1.5">
        <span className="mr-1 text-xs font-medium text-fg-muted">Recording</span>
        <AnimatePresence initial={false} mode="popLayout">
          {staged.map((r) => (
            <RuleChip key={r.path} envId={envId} resource={resource} rule={r} pending={!live.has(r.path)} />
          ))}
          {[...live]
            .filter((p) => !staged.some((r) => r.path === p))
            .map((p) => (
              <RuleChip key={`gone-${p}`} envId={envId} resource={resource} rule={{ path: p }} removing />
            ))}
        </AnimatePresence>
        <Input
          mono
          aria-label="Path to record"
          placeholder={staged.length ? "Another path…" : "/webhooks/*"}
          value={path}
          onChange={(e) => {
            setPath(e.target.value);
            setError(null);
          }}
          className="h-7 w-40 text-xs"
        />
        <Button type="submit" size="xs" variant="secondary" icon={Plus} disabled={!path.trim()}>
          Record
        </Button>
        <span className="flex-1" />
        <IconButton label="More" icon={MoreHorizontal} size="icon-sm" onClick={(e) => more(e)} />
      </form>
      {/* Always one line high: the error, or what staging means. */}
      <p className={error ? "min-h-4 text-2xs text-danger" : "min-h-4 text-2xs text-fg-subtle"}>
        {error ?? (staged.some((r) => !live.has(r.path)) || [...live].some((p) => !staged.some((r) => r.path === p)) ? "Staged: deploy (or apply) to change what is recorded." : "")}
      </p>
    </div>
  );
}

function RuleChip({ envId, resource, rule, pending, removing }: { envId: string; resource: Resource; rule: CaptureRule; pending?: boolean; removing?: boolean }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const menu = useContextMenu(() => [
    { kind: "item", label: `Stop recording ${rule.path}`, icon: CircleSlash, disabled: removing ? "Already staged to stop" : false, onSelect: () => void stopRecording(envId, resource, rule.path) },
  ]);
  return (
    <motion.span
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, scale: reduce ? 1 : 0.9 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: reduce ? 1 : 0.95, transition: { duration: 0.12 } }}
      transition={spring}
      onContextMenu={menu}
      className={
        "inline-flex h-6 items-center gap-1 rounded-full px-2 font-mono text-[11px] " +
        (removing ? "bg-danger/10 text-fg-subtle line-through" : pending ? "bg-warning/12 text-fg" : "bg-accent/[0.1] text-fg")
      }
    >
      <Tip content={removing ? "Staged to stop: deploy to apply" : pending ? "Staged: deploy to start recording" : `Recorded; keeps ${rule.keepCount ? `the last ${rule.keepCount}` : "inspector.keep.count"}`}>
        <span>{rule.path}</span>
      </Tip>
      {!removing && (
        <button type="button" aria-label={`Stop recording ${rule.path}`} className="-mr-1 grid size-4 place-items-center rounded-full text-fg-subtle hover:bg-tint/[0.08] hover:text-fg" onClick={() => void stopRecording(envId, resource, rule.path)}>
          ×
        </button>
      )}
    </motion.span>
  );
}
