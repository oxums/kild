// The workflows of a project and their runs, for the page of a project and the
// panel of a service. Whoever draws it keeps the filters (the page in the
// address), so a link shows the same.
import { List, Workflow as FlowIcon, MoreHorizontal, X } from "lucide-react";
import { useEffect, useEffectEvent, useState } from "react";
import type { Environment, Resource } from "@/api/types";
import { cn } from "@/lib/cn";
import { useDebounced } from "@/lib/debounced";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { EnvSelect } from "@/traces/parts";
import { Button, IconButton } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import { SearchInput } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { useFlowUi } from "./dialogs";
import { EmptyFlows } from "./Empty";
import { Flows } from "./Flows";
import { MAX_QUERY, oneLine, showsRuns, sum, type FlowSearch, type RunTab } from "./logic";
import { appMenu, envMenu } from "./menus";
import { Notices, OffState } from "./parts";
import { useOverview, useWorkflowsLive } from "./queries";
import { HookSheet } from "./Hook";
import { LineSheet } from "./Line";
import { RunList } from "./RunList";
import { RunSheet } from "./RunSheet";

interface Props {
  projectId: string;
  envs: readonly Environment[];
  search: FlowSearch;
  /** replace: not a step of its own for Back. */
  onSearch(patch: Partial<FlowSearch>, replace: boolean): void;
  /** In the panel of a service: that one. Absent on the page. */
  resource?: Resource;
  /** What to choose a service from, on the page. */
  resources?: Resource[];
}

/** As wide as three digits also before the number is known, so the tabs keep their places. */
const count = (label: string, n: number | undefined) => `${label} ${(n === undefined ? "" : n > 999 ? "999+" : String(n)).padEnd(2, "\u2007")}`;

export function Workflows({ projectId, envs, search, onSearch, resource, resources = [] }: Props) {
  useWorkflowsLive(projectId);
  const q = useOverview(projectId);
  const v = q.data;
  const page = !resource;
  // The environment and service that were chosen before a card was opened: going back shows that again.
  const [before, setBefore] = useState<Pick<FlowSearch, "env" | "service">>();
  const choose = (patch: Partial<FlowSearch>) => {
    setBefore(undefined);
    onSearch(patch, true);
  };
  const { ui, dialogs } = useFlowUi(projectId, envs, {
    keys: true,
    open: (run) => onSearch({ run, line: undefined, hook: undefined }, false),
    show: (s) => {
      if (s.line || s.hook) return onSearch({ line: s.line, hook: s.hook, run: undefined }, false);
      setBefore({ env: search.env, service: search.service });
      onSearch({ view: "runs", status: undefined, q: undefined, deployment: undefined, per: undefined, workflow: undefined, line: undefined, hook: undefined, run: undefined, ...s, ...(!page && { env: search.env, service: search.service }) }, false);
    },
    start: search.start,
    started: () => onSearch({ start: undefined }, true),
  });
  const here = <T extends { environmentId: string; serviceId: string }>(l: readonly T[] | undefined) => (l ?? []).filter((x) => (!search.env || x.environmentId === search.env) && (!search.service || x.serviceId === search.service));
  const flows = here(v?.workflows);
  const apps = here(v?.apps);
  const list = showsRuns(search);
  // They are not counted by version or by customer.
  const counts = v && !search.per && !search.deployment ? sum(search.workflow ? flows.filter((w) => w.name === search.workflow) : flows) : undefined;
  const envIds = search.env ? [search.env] : [...new Set((v?.workflows ?? []).map((w) => w.environmentId))];
  // Nothing at all: one screen says what this is, without filters over nothing.
  const bare = !!v && !v.workflows.length && !v.versions.length && !v.hasRuns && !list;

  const go = (view: "flows" | "runs") => onSearch(view === "runs" ? { view } : { view: undefined, workflow: undefined, deployment: undefined, per: undefined, status: undefined, q: undefined, ...(page && before) }, false);
  const scope = (
    // Two in a row on a phone.
    <span className="contents @max-lg:[&>*]:w-[calc(50%-4px)]">
      {page && <EnvSelect envs={[...envs]} value={search.env} onChange={(e) => choose({ env: e === "all" ? undefined : e, service: undefined, deployment: undefined })} />}
      {page && <ServiceSelect search={search} apps={v?.apps ?? []} workflows={v?.workflows ?? []} resources={resources} onChange={(service) => choose({ service, deployment: undefined })} />}
    </span>
  );
  // What is about an environment or a service, when it is clear which.
  const envId = search.env ?? (envs.length === 1 ? envs[0]!.id : undefined);
  const app = apps.length === 1 ? apps[0] : undefined;
  const more = [...(envId ? envMenu(envId, v?.paused.find((p) => p.environmentId === envId), ui) : []), ...(app ? [...(envId ? [{ kind: "separator" as const }] : []), { kind: "label" as const, label: app.serviceName }, ...appMenu(app, ui)] : [])];

  const view = !bare && (
    <Segmented<"flows" | "runs">
      size="sm"
      aria-label="What to show"
      value={list ? "runs" : "flows"}
      onChange={go}
      // From the runs of one workflow back to all of them.
      items={[
        { value: "flows", label: "Workflows", icon: FlowIcon },
        { value: "runs", label: "Runs", icon: List },
      ]}
    />
  );
  return (
    <div className="@container flex min-h-0 flex-1 flex-col gap-2">
      {list ? (
        <RunList
          ui={ui}
          search={search}
          page={page}
          envs={envIds}
          onClear={() => onSearch({ view: "runs", workflow: undefined, deployment: undefined, per: undefined, status: undefined, q: undefined, ...(page && { env: undefined, service: undefined }) }, true)}
          filters={
            <>
              {view}
              <Segmented<RunTab | "all">
                size="sm"
                aria-label="Which runs"
                className="tabular"
                value={search.status ?? "all"}
                onChange={(s) => onSearch({ view: "runs", status: s === "all" ? undefined : s }, true)}
                items={[
                  { value: "all", label: "All" },
                  { value: "active", label: count("Active", counts && counts.running + counts.waiting), title: "Running, or waiting for a time, an event, another run or its turn" },
                  { value: "hold", label: count("On hold", counts && counts.paused + counts.stopped), title: "Paused or stopped: they wait for somebody" },
                  { value: "failed", label: count("Failed", counts?.failed) },
                  { value: "done", label: "Done" },
                ]}
              />
              <Search value={search.q} onChange={(s) => onSearch({ view: "runs", q: s }, true)} />
              {scope}
              <Select
                aria-label="Workflow"
                className="w-40 @max-lg:w-auto @max-lg:flex-1"
                value={search.workflow ?? "all"}
                onChange={(w) => onSearch({ view: "runs", per: undefined, workflow: w === "all" ? undefined : w }, true)}
                items={[{ value: "all", label: "All workflows" }, ...[...new Set([...flows.map((w) => w.name), ...(search.workflow ? [search.workflow] : [])])].sort().map((w) => ({ value: w, label: oneLine(w, 60) }))]}
              />
            </>
          }
        />
      ) : (
        <>
          {!bare && (
            <div className="flex shrink-0 flex-wrap items-center gap-2">
              {view}
              <span className="flex-1" />
              {scope}
              {!!more.length && <DropdownMenu align="end" trigger={<IconButton label="More" icon={MoreHorizontal} size="icon-sm" />} entries={more} />}
            </div>
          )}
          {v && !v.enabled && bare ? (
            <OffState projectId={projectId} />
          ) : (
            <Flows
              list={flows}
              versions={here(v?.versions)}
              ui={ui}
              place={page}
              pending={q.isPending}
              error={v ? null : q.error}
              onRetry={() => void q.refetch()}
              empty={
                v && !bare && !apps.length && (search.env || search.service) ? (
                  <div className={cn("grid flex-1 place-items-center text-[13px] text-fg-muted")}>
                    <span className="flex items-center gap-2">
                      No workflows here
                      {page && (
                        <Button size="xs" icon={X} onClick={() => onSearch({ env: undefined, service: undefined }, true)}>
                          Show all
                        </Button>
                      )}
                    </span>
                  </div>
                ) : (
                  <EmptyFlows ui={ui} envs={search.env ? envs.filter((e) => e.id === search.env) : envs} apps={apps} />
                )
              }
            />
          )}
        </>
      )}
      {(search.deployment || search.per) && list && (
        <div className="flex h-6 min-w-0 shrink-0 items-center gap-1 text-xs text-fg-muted">
          {search.per ? (
            <span className="min-w-0 truncate">
              Only runs of <span className="font-mono text-fg">{oneLine(search.per, 80)}</span>
            </span>
          ) : (
            "Only runs of one version"
          )}
          <IconButton label={search.per ? "Show the runs of all" : "Show every version"} icon={X} size="icon-sm" className="size-6" onClick={() => onSearch({ view: "runs", deployment: undefined, per: undefined }, true)} />
        </div>
      )}
      {v && <Notices v={v} env={search.env} service={search.service} ui={ui} off={!v.enabled && !bare} stale={q.isError && <>This may be old: the last read failed. {errText(q.error)}</>} />}
      <LineSheet ui={ui} id={search.run ? undefined : search.line} onClose={() => onSearch({ line: undefined }, true)} />
      <HookSheet ui={ui} id={search.run ? undefined : search.hook} onClose={() => onSearch({ hook: undefined }, true)} />
      <RunSheet ui={ui} id={search.run} onClose={() => onSearch({ run: undefined }, true)} />
      {dialogs}
    </div>
  );
}

/** Searches after a pause in typing. */
function Search({ value, onChange }: { value: string | undefined; onChange(v: string | undefined): void }) {
  const [q, setQ] = useState(value ?? "");
  const [seen, setSeen] = useState(value);
  if (seen !== value) {
    setSeen(value);
    // What they typed since is newer than the address.
    if (q.trim() !== (value ?? "")) setQ(value ?? "");
  }
  const settled = useDebounced(q, useSetting("ui.logs.search_debounce"));
  const say = useEffectEvent((s: string) => {
    if ((value ?? "") !== s) onChange(s || undefined);
  });
  useEffect(() => say(settled.trim()), [settled]);
  return <SearchInput value={q} onChange={setQ} maxLength={MAX_QUERY} placeholder="Run id or key" aria-label="Search by the beginning or the end of an id, or by a whole key" className="min-w-36 flex-1 @max-lg:basis-full" />;
}

/** The services with workflows, and whatever the address names. */
function ServiceSelect({ search, apps, workflows, resources, onChange }: { search: FlowSearch; apps: readonly { serviceId: string; serviceName: string; environmentId: string }[]; workflows: readonly { serviceId: string; serviceName: string; environmentId: string }[]; resources: Resource[]; onChange(v: string | undefined): void }) {
  const seen = new Map<string, string>();
  for (const a of [...apps, ...workflows]) if (!search.env || a.environmentId === search.env) seen.set(a.serviceId, a.serviceName);
  if (search.service && !seen.has(search.service)) seen.set(search.service, resources.find((r) => r.id === search.service)?.name ?? "This service");
  const icon = (id: string) => resources.find((r) => r.id === id)?.icon;
  return (
    <Select
      aria-label="Service"
      className="w-40"
      value={search.service ?? "all"}
      onChange={(s) => onChange(s === "all" ? undefined : s)}
      items={[{ value: "all", label: "All services" }, ...[...seen].sort((a, b) => a[1].localeCompare(b[1])).map(([value, label]) => ({ value, label, icon: icon(value) && <ResourceIcon icon={icon(value)!} size={14} name={label} /> }))]}
    />
  );
}
