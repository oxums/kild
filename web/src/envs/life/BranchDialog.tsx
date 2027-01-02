// "Branch this database into environment X" (Neon branches, PlanetScale data
// branches): pick the source environment, see per database whether it is an
// instant copy-on-write clone or a dump restored as a staged restore (and why),
// type the target's name, go. Snapshot copies land in your draft; dump copies
// arrive as staged restores you swap in.
import { useQuery } from "@tanstack/react-query";
import { ArrowRight, Database, GitFork, Zap } from "lucide-react";
import { useMemo, useState } from "react";
import { useProjects } from "@/api/queries";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { openReview } from "../review";
import { Checkbox, ErrorNote } from "../parts";
import { lifeApi, lifeKeys, type BranchItem, type BranchPlan } from "./api";
import { Pill, TypeToConfirm } from "./parts";

const methodPill = {
  snapshot: { tone: "live", text: "Instant clone" },
  dump: { tone: "warn", text: "Dump and restore" },
  unavailable: { tone: "danger", text: "Not possible" },
} as const;

export function BranchDialog({
  envId,
  from: initialFrom,
  open,
  onClose,
}: {
  envId: string;
  from?: string;
  open: boolean;
  onClose: () => void;
}) {
  const { data: projects } = useProjects();
  const env = projects?.environments.find((e) => e.id === envId);
  const others = useMemo(
    () =>
      (projects?.environments ?? []).filter(
        (e) => e.projectId === env?.projectId && e.id !== envId,
      ),
    [projects, env, envId],
  );
  const [from, setFrom] = useState(initialFrom ?? others[0]?.id ?? "");
  const plan = useQuery({
    queryKey: lifeKeys.branchPlan(envId, from),
    queryFn: () => lifeApi.branchPlan(envId, from),
    enabled: open && !!from,
    staleTime: 0,
    meta: { asks: true },
  });
  const [skip, setSkip] = useState<Set<string>>(new Set());
  const [typed, setTyped] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [result, setResult] = useState<BranchPlan | null>(null);
  const picked = (plan.data?.databases ?? []).filter(
    (d) => d.method !== "unavailable" && !skip.has(d.name),
  );
  const name = env?.name ?? "";

  const run = async () => {
    setError(null);
    try {
      const r = await lifeApi.branch(
        envId,
        from,
        picked.map((d) => d.name),
        typed,
      );
      setResult(r);
    } catch (e) {
      setError(errorText(e));
    }
  };

  const staged = result?.databases.some((d) => d.volume);
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title={result ? "Branching started" : `Branch databases into “${name}”`}
      description={
        result
          ? "Snapshot copies are in your draft; deploy to use them. Dump copies become staged restores to swap in. Passwords are rotated and hooks run once each copy is up."
          : "Its databases start over as copies of another environment's. Copies are copy-on-write where the volume driver allows, so they are instant and cost space only as they change."
      }
      footer={
        result ? (
          <>
            <Button variant="ghost" onClick={onClose}>
              Done
            </Button>
            {staged && (
              <Button
                variant="primary"
                iconRight={ArrowRight}
                onClick={() => {
                  onClose();
                  openReview(envId);
                }}
              >
                Review and deploy
              </Button>
            )}
          </>
        ) : (
          <>
            <Button variant="ghost" onClick={onClose}>
              Cancel
            </Button>
            <Button
              variant="danger"
              icon={GitFork}
              disabled={!picked.length || typed !== name}
              onClick={run}
            >
              Branch {picked.length || ""} database
              {picked.length === 1 ? "" : "s"}
            </Button>
          </>
        )
      }
    >
      {result ? (
        <ul className="flex flex-col gap-1">
          {result.databases.map((d, i) => (
            <Row key={d.name} d={d} i={i} done />
          ))}
        </ul>
      ) : (
        <div className="flex flex-col gap-3">
          <Field label="Copy from">
            <Select
              aria-label="Copy from"
              value={from}
              onChange={setFrom}
              items={others.map((e) => ({ value: e.id, label: e.name }))}
              placeholder="Pick an environment"
            />
          </Field>
          <ul className="flex min-h-24 flex-col gap-1">
            {plan.isLoading && (
              <li className="list-none">
                <Skeleton className="h-16" />
              </li>
            )}
            {plan.data && plan.data.databases.length === 0 && (
              <li className="list-none py-4 text-center text-pretty text-fg-muted">
                No database with data has the same name in both environments.
                Branching pairs databases by name, like sync.
              </li>
            )}
            {plan.data?.databases.map((d, i) => (
              <Row
                key={d.name}
                d={d}
                i={i}
                checked={d.method !== "unavailable" && !skip.has(d.name)}
                onChange={(on) =>
                  setSkip((s) => {
                    const n = new Set(s);
                    if (on) n.delete(d.name);
                    else n.add(d.name);
                    return n;
                  })
                }
              />
            ))}
          </ul>
          <TypeToConfirm
            name={name}
            value={typed}
            onChange={setTyped}
            verb="replace its databases' data"
          />
          <ErrorNote
            text={error ?? (plan.error ? errorText(plan.error) : null)}
          />
        </div>
      )}
    </Dialog>
  );
}

function Row({
  d,
  i,
  checked,
  onChange,
  done,
}: {
  d: BranchItem;
  i: number;
  checked?: boolean;
  onChange?: (v: boolean) => void;
  done?: boolean;
}) {
  const m = methodPill[d.method];
  return (
    <li
      className="k-rise flex list-none items-start gap-2.5 rounded-md bg-surface-2/60 px-2.5 py-2"
      style={{ animationDelay: `${Math.min(i, 8) * 24}ms` }}
    >
      {onChange ? (
        <span className="mt-0.5 flex">
          <Checkbox
            checked={!!checked}
            onChange={onChange}
            label={`Branch ${d.name}`}
            disabled={d.method === "unavailable"}
          />
        </span>
      ) : (
        <Database
          size={14}
          className="mt-0.5 shrink-0 text-fg-subtle"
          aria-hidden
        />
      )}
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2">
          <span className="truncate font-medium text-fg">{d.name}</span>
          <Pill tone={m.tone}>
            {d.method === "snapshot" && (
              <Zap size={10} className="mr-0.5" aria-hidden />
            )}
            {m.text}
          </Pill>
          {d.rotate && <Pill>new passwords</Pill>}
          {d.hook && <Pill>hook</Pill>}
        </div>
        {d.reason && (
          <p className="mt-0.5 text-2xs text-pretty text-fg-muted">
            {d.reason}
          </p>
        )}
        {done && d.volume && (
          <p className="mt-0.5 text-2xs text-live">
            Staged as a new volume in your draft.
          </p>
        )}
        {done && d.backupId && (
          <p className="mt-0.5 text-2xs text-fg-muted">
            Backing up the source ({d.backupId}); a staged restore follows.
          </p>
        )}
      </div>
    </li>
  );
}
