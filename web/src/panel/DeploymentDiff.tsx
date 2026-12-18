// The deployment page's Diff tab (docs/18-ui-design.md "Deployment page", 12-ui-ux.md #9):
// what changed against the previous deployment, or against the one live now: commit,
// image digest, components used, then config and variables as a YAML-like text diff
// (the review sheet's ChangeDiff, so both diffs look and behave the same). Specs come
// from the revision each deployment ran (KildApi.deploymentSpec) and never change, so
// they are cached forever.
import { useQuery } from "@tanstack/react-query";
import { ArrowRight, ArrowUpRight, Eye, EyeOff, GitCompareArrows, RotateCw } from "lucide-react";
import { useState, type ReactNode } from "react";
import { api, type DeploymentSpec } from "@/api/api";
import { qk, useEnvironmentView } from "@/api/queries";
import type { Deployment, JsonSchema } from "@/api/types";
import { resourceDoc } from "@/screens/diff";
import { ChangeDiff } from "@/screens/ReviewSheet";
import { Button } from "@/ui/button";
import { EmptyState } from "@/ui/empty-state";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { errorText } from "./ops";

export type DiffBase = "previous" | "live";

const LIVE = new Set(["active", "sleeping", "paused"]);

/** The deployment `d` is compared with: the one created just before it, or the live one. */
export function diffBase(d: Deployment, all: readonly Deployment[], base: DiffBase): Deployment | undefined {
  if (base === "live") return all.find((x) => x.id !== d.id && LIVE.has(x.state));
  const t = Date.parse(d.createdAt);
  return all.filter((x) => x.id !== d.id && Date.parse(x.createdAt) < t).toSorted((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt))[0];
}

function useSpec(id: string | undefined) {
  return useQuery({ queryKey: qk.deploymentSpec(id ?? ""), queryFn: () => api.deploymentSpec(id!), enabled: !!id, staleTime: Infinity });
}

export function DeploymentDiff({ d, all, initialBase = "previous" }: { d: Deployment; all: readonly Deployment[]; initialBase?: DiffBase }) {
  const hasLive = all.some((x) => x.id !== d.id && LIVE.has(x.state));
  const [base, setBase] = useState<DiffBase>(initialBase === "live" && hasLive ? "live" : "previous");
  const [reveal, setReveal] = useState(false);
  const other = diffBase(d, all, base);
  const mine = useSpec(d.id);
  const theirs = useSpec(other?.id);
  const schema = useEnvironmentView(d.environmentId).data?.resources.find((r) => r.id === d.resourceId)?.configSchema as JsonSchema | undefined;

  const error = mine.error ?? theirs.error;
  const pending = mine.isPending || (!!other && theirs.isPending);
  const doc = (s: DeploymentSpec) => resourceDoc({ ...s, kind: s.kind as never, configSchema: schema }, { reveal, human: true });
  const before = other && theirs.data ? doc(theirs.data) : null;
  const after = mine.data ? doc(mine.data) : null;

  return (
    <div className="flex flex-col gap-3">
      <div className="flex items-center gap-2">
        <Segmented
          size="sm"
          aria-label="Compare with"
          value={base}
          onChange={setBase}
          items={[
            { value: "previous", label: "Previous deployment" },
            { value: "live", label: "Live", disabled: hasLive ? undefined : "Nothing else is live for this service" },
          ]}
        />
        <span className="flex-1" />
        <Button size="xs" variant="ghost" icon={reveal ? EyeOff : Eye} onClick={() => setReveal((r) => !r)}>
          {reveal ? "Hide values" : "Show values"}
        </Button>
      </div>

      {error ? (
        <EmptyState
          icon={GitCompareArrows}
          title="Couldn't load the diff"
          body={errorText(error)}
          action={
            <Button size="sm" icon={RotateCw} onClick={() => void Promise.all([mine.refetch(), theirs.refetch()])}>
              Try again
            </Button>
          }
        />
      ) : pending ? (
        <div className="flex flex-col gap-2">
          <Skeleton className="h-[52px] rounded-md" />
          <Skeleton className="h-[220px] rounded-md" />
        </div>
      ) : !mine.data ? (
        <EmptyState
          icon={GitCompareArrows}
          title="No record of what this deployment ran"
          body="Its revision isn't kept anymore, so there is nothing to compare. Redeploy to get a deployment with a full record."
        />
      ) : (
        <>
          <Summary d={d} other={other} a={theirs.data ?? null} b={mine.data} />
          {before === after ? (
            <p className="rounded-md bg-surface px-3 py-2.5 text-[13px] text-fg-muted">
              Config and variables are the same as {base === "live" ? "the live deployment" : "the previous deployment"}.
            </p>
          ) : (
            <ChangeDiff key={`${other?.id}:${reveal}`} before={before} after={after} name={`${d.id}.yaml`} />
          )}
        </>
      )}
    </div>
  );
}

function Summary({ d, other, a, b }: { d: Deployment; other?: Deployment; a: DeploymentSpec | null; b: DeploymentSpec }) {
  const rows: { k: string; v: ReactNode }[] = [];
  rows.push({ k: "Revision", v: <Change from={other ? `#${other.revision}` : undefined} to={`#${d.revision}`} /> });
  if (d.commitSha || other?.commitSha) {
    const compare = d.repoUrl && other?.commitSha && d.commitSha && other.commitSha !== d.commitSha ? `${d.repoUrl}/compare/${other.commitSha}...${d.commitSha}` : undefined;
    rows.push({
      k: "Commit",
      v: (
        <span className="inline-flex items-center gap-2">
          <Change from={other?.commitSha?.slice(0, 7)} to={d.commitSha?.slice(0, 7)} />
          {compare && (
            <a href={compare} target="_blank" rel="noreferrer" className="inline-flex items-center gap-0.5 text-2xs text-fg-muted transition-colors hover:text-fg">
              Compare on GitHub <ArrowUpRight size={11} />
            </a>
          )}
        </span>
      ),
    });
  }
  if (d.imageDigest || other?.imageDigest) rows.push({ k: "Image", v: <Change from={other?.imageDigest?.slice(7, 19)} to={d.imageDigest?.slice(7, 19)} /> });
  const kinds = [...new Set([...Object.keys(a?.bindings ?? {}), ...Object.keys(b.bindings)])].toSorted();
  for (const k of kinds) rows.push({ k: `Uses (${k})`, v: <Change from={a?.bindings[k] ?? (a ? "default" : undefined)} to={b.bindings[k] ?? "default"} /> });
  return (
    <dl className="grid grid-cols-[auto_1fr] gap-x-6 gap-y-1.5 rounded-md bg-surface px-3 py-2.5 text-[13px]">
      {rows.map((r) => (
        <div key={r.k} className="contents">
          <dt className="text-fg-subtle">{r.k}</dt>
          <dd className="min-w-0 font-mono text-xs">{r.v}</dd>
        </div>
      ))}
    </dl>
  );
}

/** `old → new`, or just the value when it didn't change. */
function Change({ from, to }: { from?: string; to?: string }) {
  if (from === to) return <span className="text-fg-muted">{to ?? "—"}</span>;
  return (
    <span className="inline-flex items-center gap-1.5">
      <span className="text-danger line-through decoration-danger/50">{from ?? "—"}</span>
      <ArrowRight size={11} className="text-fg-subtle" />
      <span className="text-live">{to ?? "—"}</span>
    </span>
  );
}
