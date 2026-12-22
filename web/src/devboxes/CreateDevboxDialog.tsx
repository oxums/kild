// New dev box: the repository (the GitHub repo picker, or owner/name or a URL
// pasted), branch, name, the environment it runs in, optional attach to that
// environment's network with a service's variables (needs deploy rights), and
// its size. Empty size fields take the devcontainer.json's hostRequirements,
// else the devbox.* defaults shown as placeholders. It answers at once; the
// box boots in the list.
import { useQuery } from "@tanstack/react-query";
import { Laptop, TriangleAlert } from "lucide-react";
import { useState } from "react";
import { envQuery, projectsQuery } from "@/api/queries";
import { useAppContext } from "@/app/context";
import { repoOf } from "@/coding/logic";
import { pickNode, serverOnly } from "@/nodes/logic";
import { NodePicker } from "@/nodes/NodePicker";
import { useSandboxDefaults } from "@/sandboxes/queries";
import { useRepoPicker } from "@/sources/RepoPicker";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { devboxesApi, type Devbox, type DevboxCreate, type DevboxLimits } from "./api";
import { branchOk, defaultName, fromGiB, nameOk, parsePositive, quotaBlock, quotaOf, toGiB } from "./logic";
import { putDevbox } from "./queries";

const LAST_REPO = "kild.devboxes.repository";
const NO_SERVICE = "-";

export function CreateDevboxDialog({
  projectId,
  open,
  onOpenChange,
  limits,
  items,
  me,
  onCreated,
}: {
  projectId: string;
  open: boolean;
  onOpenChange(o: boolean): void;
  limits?: DevboxLimits;
  items: Devbox[];
  me: string;
  onCreated(b: Devbox): void;
}) {
  const ctx = useAppContext();
  const envs = useQuery({ ...projectsQuery, select: (d) => d.environments.filter((e) => e.projectId === projectId) }).data ?? [];
  const [repo, setRepo] = useState(() => localStorage.getItem(LAST_REPO) ?? "");
  const [defBranch, setDefBranch] = useState("");
  const [branch, setBranch] = useState("");
  const [name, setName] = useState("");
  const [pickedEnv, setEnv] = useState<string | null>(null);
  const envId = pickedEnv ?? (envs.some((e) => e.id === ctx.envId) ? ctx.envId! : (envs[0]?.id ?? ""));
  const env = envs.find((e) => e.id === envId);
  const [attach, setAttach] = useState(false);
  const [service, setService] = useState(NO_SERVICE);
  const [cpu, setCpu] = useState("");
  const [mem, setMem] = useState("");
  const [disk, setDisk] = useState("");
  const [pickedNode, setNode] = useState<string>();
  const [error, setError] = useState<string | null>(null);
  const [pending, setPending] = useState(false);
  const view = useQuery({ ...envQuery(envId), enabled: attach && !!envId });
  const services = (attach ? (view.data?.resources ?? []) : []).filter((r) => r.kind === "service");
  const picker = useRepoPicker({ enabled: open, value: repo, projectId, onPick: (r) => (setRepo(r.fullName), setDefBranch(r.defaultBranch)) });

  // Only while there is more than one machine (D350); unlike a sandbox it defaults to the server.
  const defaults = useSandboxDefaults(envId, open && !!envId).data;
  const nodes = attach ? serverOnly(defaults?.nodes, "Attached dev boxes run on the server for now") : defaults?.nodes;
  const node = pickNode(nodes, defaults?.node, "server", pickedNode);

  const repository = repoOf(repo);
  const branchPh = defBranch || "Default branch";
  const diskMaxG = limits?.diskMax ? toGiB(limits.diskMax) : 0;
  const nums = { cpu: parsePositive(cpu), mem: parsePositive(mem), disk: parsePositive(disk) };
  const fieldErr = {
    branch: branchOk(branch.trim()) ? undefined : "Letters, digits, . _ / - only, without ..",
    name: nameOk(name.trim()) ? undefined : "Start with a letter or digit; then letters, digits, spaces, . _ -; at most 63.",
    cpu: nums.cpu === "bad" ? "A number above 0, like 2 or 0.5" : undefined,
    mem: nums.mem === "bad" ? "GiB above 0, like 4" : undefined,
    disk: nums.disk === "bad" ? "GiB above 0, like 20" : typeof nums.disk === "number" && diskMaxG && nums.disk > diskMaxG ? `At most ${diskMaxG} GiB here (devbox.disk.max)` : undefined,
  };
  const block = limits ? quotaBlock(quotaOf(items, me), limits) : null;

  const submit = async () => {
    setError(null);
    if (!repository.includes("/")) return setError("Give the repository as owner/name, for example acme/web (a URL works too).");
    if (Object.values(fieldErr).some(Boolean)) return setError("Fix the fields marked above first.");
    if (!envId) return setError("This project has no environment. Dev boxes run in one: add an environment first.");
    const body: DevboxCreate = {
      repository,
      branch: branch.trim() || undefined,
      name: name.trim() || undefined,
      environmentId: envId,
      attach: attach || undefined,
      service: attach && service !== NO_SERVICE ? service : undefined,
      node: node.send,
      cpu: typeof nums.cpu === "number" ? nums.cpu : undefined,
      memoryBytes: typeof nums.mem === "number" ? fromGiB(nums.mem) : undefined,
      diskBytes: typeof nums.disk === "number" ? fromGiB(nums.disk) : undefined,
    };
    setPending(true);
    try {
      const b = await devboxesApi.create(projectId, body);
      localStorage.setItem(LAST_REPO, repository);
      putDevbox(b);
      onCreated(b);
      onOpenChange(false);
      setName("");
      setBranch("");
    } catch (e) {
      setError(errText(e));
    } finally {
      setPending(false);
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      size="md"
      title="New dev box"
      description="Your own environment: the repository checked out in a sandbox and set up from its devcontainer.json, with a browser editor, a shell and SSH. Only you open it."
      footer={
        <>
          <Button size="sm" variant="ghost" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button size="sm" variant="primary" icon={Laptop} pending={pending} onClick={submit}>
            Create
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        {block && (
          <output className="flex items-start gap-2 rounded-md bg-warning/10 px-3 py-2 text-[13px] text-pretty text-warning">
            <TriangleAlert size={14} className="mt-0.5 shrink-0" />
            {block}
          </output>
        )}
        <Field label="Repository" htmlFor="k-devbox-repo" hint="Type to search your GitHub repositories, or paste owner/name or a URL.">
          <Input
            id="k-devbox-repo"
            autoFocus
            {...picker.inputProps}
            mono
            spellCheck={false}
            autoComplete="off"
            value={repo}
            placeholder="acme/web"
            onChange={(e) => (setRepo(e.target.value), setDefBranch(""))}
          />
        </Field>
        {picker.element}
        <div className="grid grid-cols-2 gap-3">
          <Field label="Branch" htmlFor="k-devbox-branch" error={fieldErr.branch} hint="Empty: the default branch.">
            <Input id="k-devbox-branch" mono spellCheck={false} value={branch} placeholder={branchPh} onChange={(e) => setBranch(e.target.value)} />
          </Field>
          <Field label="Name" htmlFor="k-devbox-name" error={fieldErr.name} hint="Empty: repository and branch.">
            <Input id="k-devbox-name" value={name} placeholder={defaultName(repository, branch.trim()) || "web main"} onChange={(e) => setName(e.target.value)} />
          </Field>
        </div>
        <Field label="Environment" hint="Its sandbox runs there, and prebuilds made there speed up its start.">
          <Select
            aria-label="Environment"
            value={envId || null}
            onChange={(v) => (setEnv(v), setService(NO_SERVICE))}
            items={envs.map((e) => ({ value: e.id, label: e.name, badge: e.protected ? "Protected" : undefined, badgeTone: "warn" as const }))}
            placeholder="No environments"
          />
        </Field>
        <div className="flex flex-col gap-2 rounded-md bg-surface-2 px-3 py-2.5">
          <div className="flex items-start justify-between gap-4">
            <span className="flex flex-col gap-0.5">
              <span className="text-[13px] font-medium text-fg">Attach to {env?.name ?? "the environment"}</span>
              <span className="text-2xs text-pretty text-fg-subtle">
                Joins its private network, so it reaches its services by name. It can then reach its databases and read secrets, so it needs the right to deploy to {env?.name ?? "it"}
                {env?.protected ? " (this one is protected: its grant)" : ""}.
              </span>
            </span>
            <Switch checked={attach} onCheckedChange={(v) => {
                setAttach(v);
                if (!v) setService(NO_SERVICE);
              }} aria-label="Attach to the environment" />
          </div>
          {/* Always laid out, hidden until attached: switching never moves the size fields below. */}
          <div className={attach ? "" : "pointer-events-none opacity-40"} aria-hidden={!attach}>
            <Field label="Variables of" hint="The service's running deployment's variables go into the dev box.">
              <Select
                aria-label="Service whose variables it gets"
                disabled={!attach}
                value={service}
                onChange={setService}
                items={[{ value: NO_SERVICE, label: "No service" }, ...services.map((r) => ({ value: r.id, label: r.name }))]}
              />
            </Field>
          </div>
        </div>
        <NodePicker nodes={nodes} value={node.value} onChange={setNode} hint="Shells, SSH, files, git and forwarded ports work on every node. The browser editor, Dockerfile builds and prebuilds need the server for now." />
        <div className="grid grid-cols-3 gap-3">
          <Field label="CPU" htmlFor="k-devbox-cpu" error={fieldErr.cpu} hint="Cores.">
            <Input id="k-devbox-cpu" inputMode="decimal" className="tabular-nums" value={cpu} placeholder={limits ? String(limits.cpu) : "2"} onChange={(e) => setCpu(e.target.value)} />
          </Field>
          <Field label="Memory" htmlFor="k-devbox-mem" error={fieldErr.mem} hint="GiB.">
            <Input id="k-devbox-mem" inputMode="decimal" className="tabular-nums" value={mem} placeholder={limits ? String(toGiB(limits.memoryBytes)) : "4"} onChange={(e) => setMem(e.target.value)} />
          </Field>
          <Field label="Disk" htmlFor="k-devbox-disk" error={fieldErr.disk} hint={diskMaxG ? `GiB, up to ${diskMaxG}.` : "GiB."}>
            <Input id="k-devbox-disk" inputMode="decimal" className="tabular-nums" value={disk} placeholder={limits ? String(toGiB(limits.diskDefault)) : "20"} onChange={(e) => setDisk(e.target.value)} />
          </Field>
        </div>
        {/* One line kept for the error: showing it never moves the form. */}
        <div role="alert" className="min-h-4 text-2xs leading-4 text-pretty text-danger">
          {error}
        </div>
        <button type="submit" hidden aria-label="Create" />
      </form>
    </Dialog>
  );
}
