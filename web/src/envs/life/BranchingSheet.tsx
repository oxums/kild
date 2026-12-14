// Project › Database branching: per database, whether new PR environments
// start with a copy of it (off by default, like Supabase), from which
// environment, how old a snapshot may be reused, a scrub hook, and password
// rotation (default on, PlanetScale-style branch-scoped passwords).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Database } from "lucide-react";
import { useId, useState } from "react";
import { useProjects } from "@/api/queries";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { Field, Textarea } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { ErrorNote } from "../parts";
import { lifeApi, lifeKeys, type BranchPolicy } from "./api";

export function BranchingSheet({
  projectId,
  open,
  onClose,
}: {
  projectId: string;
  open: boolean;
  onClose: () => void;
}) {
  const q = useQuery({
    queryKey: lifeKeys.branching(projectId),
    queryFn: () => lifeApi.branching(projectId),
    enabled: open,
  });
  const { data: projects } = useProjects();
  const envs = (projects?.environments ?? []).filter(
    (e) => e.projectId === projectId,
  );
  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="Database branching"
      description="Turned on, every new PR environment (never from forks) starts with a copy of the database. Instant on v/btrfs and v/zfs; other drivers restore a backup you swap in."
    >
      {!q.data ? (
        <div className="flex flex-col gap-2">
          <Skeleton className="h-14" />
          <Skeleton className="h-14" />
        </div>
      ) : q.data.databases.length === 0 ? (
        <p className="py-8 text-center text-pretty text-fg-muted">
          No database with a volume in this project yet. Add one from the
          canvas, deploy it, then come back.
        </p>
      ) : (
        <ul className="flex flex-col gap-2">
          {q.data.databases.map((d, i) => (
            <PolicyRow
              key={d.name}
              i={i}
              projectId={projectId}
              database={d.name}
              envs={envs.map((e) => ({ id: e.id, name: e.name }))}
              policy={q.data.policies.find(
                (p) => p.database.toLowerCase() === d.name.toLowerCase(),
              )}
            />
          ))}
        </ul>
      )}
    </Sheet>
  );
}

const ages = [
  { value: "0", label: "Always a fresh snapshot" },
  { value: "60", label: "Reuse one up to 1 hour old" },
  { value: "360", label: "Reuse one up to 6 hours old" },
  { value: "1440", label: "Reuse one up to 1 day old" },
  { value: "10080", label: "Reuse one up to 1 week old" },
];

function PolicyRow({
  projectId,
  database,
  policy,
  envs,
  i,
}: {
  projectId: string;
  database: string;
  policy?: BranchPolicy;
  envs: { id: string; name: string }[];
  i: number;
}) {
  const qc = useQueryClient();
  const init = () => ({
    enabled: policy?.enabled ?? false,
    source: policy?.sourceEnvironmentId ?? "",
    age: String(policy?.maxSnapshotAgeMinutes ?? 0),
    hook: policy?.hook ?? "",
    rotate: policy?.rotateCredentials ?? true,
  });
  const [f, setF] = useState(init);
  const rotateId = useId();
  const [error, setError] = useState<string | null>(null);
  // A live update from someone else resets the row, during render (no effect).
  const [base, setBase] = useState(init);
  const [seen, setSeen] = useState(policy);
  if (policy !== seen) {
    setSeen(policy);
    const next = init();
    if (JSON.stringify(next) !== JSON.stringify(base)) {
      setBase(next);
      setF(next);
    }
  }
  const dirty = JSON.stringify(f) !== JSON.stringify(base);

  const save = async (next = f) => {
    setError(null);
    try {
      const v = await lifeApi.setPolicy(projectId, {
        database,
        enabled: next.enabled,
        sourceEnvironmentId: next.source || undefined,
        maxSnapshotAgeMinutes: Number(next.age),
        hook: next.hook,
        rotateCredentials: next.rotate,
      });
      qc.setQueryData(lifeKeys.branching(projectId), v);
      setBase(next);
      toast({
        title: next.enabled
          ? `PR environments get a copy of ${database}`
          : `PR environments start ${database} empty`,
        tone: "success",
      });
    } catch (e) {
      setError(errorText(e));
    }
  };

  return (
    <li
      className="k-rise flex flex-col gap-3 rounded-md bg-surface-2/60 p-3"
      style={{ animationDelay: `${Math.min(i, 8) * 24}ms` }}
    >
      <div className="flex items-center gap-2.5">
        <Database size={15} className="shrink-0 text-fg-subtle" aria-hidden />
        <span className="flex-1 truncate font-medium text-fg">{database}</span>
        <Switch
          checked={f.enabled}
          aria-label={`Branch ${database} into new PR environments`}
          onCheckedChange={(enabled) => {
            const next = { ...f, enabled };
            setF(next);
            void save(next); // the switch acts at once, like iOS settings; the details below save with their button
          }}
        />
      </div>
      {/* Details stay laid out (faded when off) so toggling never shifts the rows below. */}
      <fieldset
        disabled={!f.enabled}
        className="grid grid-cols-2 gap-x-3 transition-opacity duration-[calc(160ms*var(--k-dur,1))] ease-out disabled:opacity-40"
      >
        <Field label="Copy from">
          <Select
            aria-label="Copy from"
            value={f.source}
            onChange={(source) => setF({ ...f, source })}
            items={[
              { value: "", label: "The PR's base environment" },
              ...envs.map((e) => ({ value: e.id, label: e.name })),
            ]}
          />
        </Field>
        <Field label="Snapshot">
          <Select
            aria-label="Snapshot age"
            value={f.age}
            onChange={(age) => setF({ ...f, age })}
            items={ages}
          />
        </Field>
        <Field
          label="After copying, run (inside the copy)"
          hint="e.g. scrub personal data. Runs once the copy is up."
          className="col-span-2"
        >
          <Textarea
            rows={2}
            mono
            value={f.hook}
            placeholder={`psql -U postgres -c "UPDATE users SET email = id || '@example.test'"`}
            onChange={(e) => setF({ ...f, hook: e.target.value })}
          />
        </Field>
        <label
          htmlFor={rotateId}
          className="col-span-2 flex items-center justify-between gap-3"
        >
          <span>
            <span className="text-fg">New passwords for the copy</span>
            <span className="block text-2xs text-fg-subtle">
              The source's passwords never work on a preview.
            </span>
          </span>
          <Switch
            id={rotateId}
            checked={f.rotate}
            onCheckedChange={(rotate) => setF({ ...f, rotate })}
            aria-label="Rotate passwords"
          />
        </label>
      </fieldset>
      <div className="flex min-h-7 items-center justify-end gap-2">
        <ErrorNote text={error} />
        <Button
          size="sm"
          variant="primary"
          disabled={!dirty}
          onClick={() => save()}
        >
          Save
        </Button>
      </div>
    </li>
  );
}
