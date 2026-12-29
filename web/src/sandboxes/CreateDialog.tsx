// New sandbox: from an image or a snapshot, with its size, network and
// timeout. Empty fields take the environment's defaults (sandbox.* config),
// so the dialog is one click for the common case. It answers at once
// (wait=false); the card boots in the list with the trace spinner.
import { Boxes, Camera, ChevronDown, Globe, Lock, Network } from "lucide-react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { sandboxesApi, type Sandbox, type SandboxCreate, type SandboxSnapshot } from "./api";
import { pickNode } from "@/nodes/logic";
import { NodePicker } from "@/nodes/NodePicker";
import { putSandbox, useSandboxDefaults } from "./queries";

type Source = "image" | "snapshot";
type Net = "default" | "isolated" | "private" | "none";
// Multiplied, not shifted: `<<` is 32-bit in JS, so 2 << 30 is negative and 4 << 30 is 0.
const MiB = 2 ** 20;
const MEMORY = [0, 512 * MiB, 1024 * MiB, 2048 * MiB, 4096 * MiB, 8192 * MiB];
const memLabel = (m: number) => (m < 1024 * MiB ? `${m / MiB} MiB` : `${m / (1024 * MiB)} GiB`);
/** "Default (1 GiB)" once the environment's default is known. */
const dflt = (v: string | undefined) => (v ? `Default (${v})` : "Default");
const CPU = [0, 0.5, 1, 2, 4];

export function CreateDialog({
  envId,
  open,
  onOpenChange,
  snapshots,
  from,
  node: wantedNode,
  onCreated,
}: {
  envId: string;
  open: boolean;
  onOpenChange(o: boolean): void;
  snapshots: SandboxSnapshot[];
  /** Preselect this snapshot (its context menu's "New sandbox from it"). */
  from?: string;
  /** Preselect this node (Settings, Nodes: New sandbox here). */
  node?: string;
  onCreated(s: Sandbox): void;
}) {
  const [source, setSource] = useState<Source>(from ? "snapshot" : "image");
  const [name, setName] = useState("");
  const [image, setImage] = useState("");
  const [snap, setSnap] = useState<string | undefined>(from);
  const [cpu, setCpu] = useState("0");
  const [mem, setMem] = useState("0");
  const [network, setNetwork] = useState<Net>("default");
  const [minutes, setMinutes] = useState("");
  const [delOnTimeout, setDelOnTimeout] = useState(false);
  const [snapFirst, setSnapFirst] = useState(false);
  const [forever, setForever] = useState(false);
  const [filesOnly, setFilesOnly] = useState(false);
  const [pickedNode, setNode] = useState(wantedNode);
  const [error, setError] = useState<string | null>(null);
  const [seenFrom, setSeenFrom] = useState(from);
  const [seenNode, setSeenNode] = useState(wantedNode);
  const d = useSandboxDefaults(envId, open).data;
  if (seenFrom !== from) {
    // opened again from another snapshot's menu (react.dev "adjusting state when a prop changes")
    setSeenFrom(from);
    setFilesOnly(false);
    if (from) {
      setSource("snapshot");
      setSnap(from);
    }
  }
  if (seenNode !== wantedNode) {
    setSeenNode(wantedNode);
    if (wantedNode) {
      setSource("image"); // a snapshot runs where it is saved
      setNode(wantedNode);
    }
  }
  // gVisor restores only into the same mounts and at least the saved memory:
  // choices a snapshot cannot take are disabled, and dropped when it is picked.
  // A microVM's memory fits only the size it was saved with; its files alone start with any.
  const picked = source === "snapshot" ? snapshots.find((x) => x.id === snap) : undefined;
  const vm = /microvm/.test(picked?.backend ?? "");
  const noFiles = /gvisor/.test(picked?.backend ?? "");
  if (noFiles && filesOnly) setFilesOnly(false);
  const cpuBlocked = (c: number) => vm && !filesOnly && c > 0 && c !== picked!.cpu;
  const netBlocked = (n: Net) => !!picked && !filesOnly && n !== "default" && (n === "none") !== (picked.network === "none");
  const memBlocked = (m: number) => !!picked && !filesOnly && m > 0 && (vm ? m !== picked.memoryBytes : m < picked.memoryBytes);
  if (netBlocked(network)) setNetwork("default");
  if (memBlocked(Number(mem))) setMem("0");
  if (cpuBlocked(Number(cpu))) setCpu("0");
  const netWhy = picked && (picked.network === "none" ? "Not with this snapshot: it was saved without network" : "Not with this snapshot: it was saved with network");

  // Only while there is more than one machine (D350). A snapshot runs on the node that has it.
  const nodes = d?.nodes;
  const node = pickNode(nodes, d?.node, "auto", pickedNode);

  const submit = async () => {
    setError(null);
    const body: SandboxCreate = {
      name: name.trim() || undefined,
      image: source === "image" ? image.trim() || undefined : undefined,
      snapshot: source === "snapshot" ? snap : undefined,
      filesOnly: (source === "snapshot" && filesOnly) || undefined,
      node: picked ? undefined : node.send,
      cpu: Number(cpu) || undefined,
      memoryBytes: Number(mem) || undefined,
      network: network === "default" ? undefined : network,
      timeoutSeconds: !forever && Number(minutes) > 0 ? Math.round(Number(minutes) * 60) : undefined,
      deleteOnTimeout: (!forever && delOnTimeout) || undefined,
      snapshotBeforeDelete: (!forever && snapFirst) || undefined,
      runForever: forever || undefined,
    };
    if (source === "snapshot" && !snap) return setError("Pick a snapshot to start from, or start from an image.");
    try {
      const s = await sandboxesApi.create(envId, body, false);
      putSandbox(envId, s);
      onCreated(s);
      onOpenChange(false);
      setName("");
      setFilesOnly(false); // the next one keeps its memory unless asked again
      setForever(false); // and has a timeout
    } catch (e) {
      setError(errText(e));
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title="New sandbox"
      description="An isolated machine for running untrusted or generated code. It pauses or is deleted at its timeout."
      footer={
        <>
          <Button size="sm" variant="ghost" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button size="sm" variant="primary" icon={Boxes} onClick={submit}>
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
        <Field label="Name" hint="Optional. Letters, digits, spaces, . _ and -.">
          <Input value={name} onChange={(e) => setName(e.target.value)} placeholder="agent-run-42" maxLength={63} autoFocus />
        </Field>
        <Segmented<Source>
          aria-label="Start from"
          value={source}
          onChange={setSource}
          items={[
            { value: "image", label: "Image", icon: Boxes },
            { value: "snapshot", label: "Snapshot", icon: Camera, disabled: snapshots.length ? undefined : "No snapshots yet: snapshot a running sandbox first" },
          ]}
        />
        {source === "image" ? (
          <Field label="Image" hint="Empty: the environment's default (sandbox.image). It needs a shell and coreutils.">
            <div className="flex flex-col gap-1.5">
              <Input mono value={image} onChange={(e) => setImage(e.target.value)} placeholder={d?.image ?? "cr.hf.co/lu2000luk/boxes:base-alpine"} />
              {/* sandbox.image.presets: one click; the default one leaves the field empty so it follows the setting. */}
              <fieldset aria-label="Image presets" className="flex h-6 min-w-0 flex-wrap gap-1 overflow-hidden">
                {(d?.presets ?? []).map((p) => {
                  const on = (image.trim() || d?.image) === p.image;
                  return (
                    <button
                      key={p.image}
                      type="button"
                      title={p.image}
                      aria-pressed={on}
                      onClick={() => setImage(p.image === d?.image ? "" : p.image)}
                      className={cn(
                        "h-6 rounded-full px-2.5 text-2xs font-medium transition-[background-color,color,scale] duration-150 ease-out active:scale-[0.96]",
                        on ? "bg-accent/14 text-accent" : "bg-tint/[0.06] text-fg-muted hover:bg-tint/[0.1] hover:text-fg",
                      )}
                    >
                      {p.name}
                      {p.image === d?.image && <span className="ml-1 opacity-60">· default</span>}
                    </button>
                  );
                })}
                {!!d?.morePresets?.length && (
                  <DropdownMenu
                    entries={d.morePresets.map((p) => ({
                      kind: "item" as const,
                      label: p.name,
                      checked: (image.trim() || d.image) === p.image,
                      onSelect: () => setImage(p.image === d.image ? "" : p.image),
                    }))}
                    trigger={
                      <button
                        type="button"
                        className={cn(
                          "flex h-6 items-center gap-0.5 rounded-full px-2.5 text-2xs font-medium transition-[background-color,color,scale] duration-150 ease-out active:scale-[0.96]",
                          d.morePresets.some((p) => (image.trim() || d.image) === p.image) ? "bg-accent/14 text-accent" : "text-fg-muted hover:bg-tint/[0.06] hover:text-fg",
                        )}
                      >
                        {d.morePresets.find((p) => (image.trim() || d.image) === p.image)?.name ?? "View other presets"}
                        <ChevronDown size={12} />
                      </button>
                    }
                  />
                )}
              </fieldset>
            </div>
          </Field>
        ) : (
          <Field label="Snapshot" hint={filesOnly ? "It starts with the snapshot's files, and its programs from the beginning." : "It starts exactly where the snapshot was taken: memory, processes and files."}>
            <Select<string>
              value={snap}
              onChange={setSnap}
              placeholder="Pick a snapshot"
              items={snapshots.map((x) => ({ value: x.id, label: x.name, description: x.lost ? "Lost: its node was removed" : `${x.image} · ${bytes(x.sizeBytes)}${x.nodeName ? ` · on ${x.nodeName}` : ""}`, disabled: x.lost }))}
            />
          </Field>
        )}
        <div className="grid grid-cols-2 gap-3">
          <Field label="CPU">
            <Select<string>
              value={cpu}
              onChange={setCpu}
              items={CPU.map((c) => ({
                value: String(c),
                label: c ? `${c} vCPU` : picked ? `Snapshot's (${picked.cpu} vCPU)` : dflt(d && `${d.cpu} vCPU`),
                disabled: cpuBlocked(c),
                hint: cpuBlocked(c) ? "needs Files only" : undefined,
              }))}
            />
          </Field>
          <Field label="Memory">
            <Select<string>
              value={mem}
              onChange={setMem}
              items={MEMORY.map((m) => ({
                value: String(m),
                label: m ? memLabel(m) : picked ? `Snapshot's (${bytes(picked.memoryBytes)})` : dflt(d && memLabel(d.memoryBytes)),
                disabled: memBlocked(m),
                hint: memBlocked(m) ? (vm ? "needs Files only" : "below snapshot") : undefined, // a description would make the select two-line and move the form
              }))}
            />
          </Field>
          <Field label="Network">
            <Select<Net>
              value={network}
              onChange={setNetwork}
              items={[
                picked
                  ? { value: "default", label: `Snapshot's (${picked.network.charAt(0).toUpperCase() + picked.network.slice(1)})`, description: "As it was saved" }
                  : { value: "default", label: dflt(d?.network && d.network.charAt(0).toUpperCase() + d.network.slice(1)), description: "sandbox.network" },
                { value: "isolated", label: "Isolated", description: netBlocked("isolated") ? netWhy : "Internet under the project's egress policy", icon: <Globe size={14} />, disabled: netBlocked("isolated") },
                { value: "private", label: "Private", description: netBlocked("private") ? netWhy : "Also reaches this environment's services", icon: <Network size={14} />, disabled: netBlocked("private") },
                { value: "none", label: "None", description: netBlocked("none") ? netWhy : "Loopback only", icon: <Lock size={14} />, disabled: netBlocked("none") },
              ]}
            />
          </Field>
          <Field label="Timeout" hint="Minutes. Empty: sandbox.timeout.">
            <Input type="number" min={1} disabled={forever} value={forever ? "" : minutes} onChange={(e) => setMinutes(e.target.value)} placeholder={forever ? "Never" : String(d ? Math.round(d.timeoutSeconds / 60) : 60)} />
          </Field>
        </div>
        <Toggle
          label="Run forever"
          hint={d?.runForever === false ? "Off here: an admin can allow it with sandbox.run_forever." : "No timeout pauses or deletes it, until you delete it."}
          disabled={d?.runForever === false}
          checked={forever}
          onChange={setForever}
        />
        {source === "image" ? (
          <NodePicker nodes={nodes} auto value={node.value} onChange={setNode} hint="The machine it stays on." />
        ) : (
          picked && !!d?.nodes?.length && <p className="text-2xs text-fg-subtle">It runs on {picked.nodeName || "the server"}, where the snapshot is saved.</p>
        )}
        {source === "snapshot" && (
          <Toggle
            label="Files only"
            hint={noFiles ? "Not with this snapshot: c/gvisor restores its memory and files together. Only for snapshots of microVMs (c/microvm)." : "Leave its memory out, for one that cannot go on, such as after the machine got another kernel. Then any size fits. Only for snapshots of microVMs (c/microvm)."}
            disabled={noFiles}
            checked={filesOnly}
            onChange={setFilesOnly}
          />
        )}
        <Toggle label="Delete at timeout" hint="Instead of what sandbox.timeout_action says (pause, by default)." disabled={forever} checked={!forever && delOnTimeout} onChange={setDelOnTimeout} />
        <Toggle label="Snapshot before deleting" hint="When its timeout deletes it, save a snapshot first. Needs a backend that checkpoints (c/gvisor or c/microvm)." disabled={forever} checked={!forever && snapFirst} onChange={setSnapFirst} />
        {/* One line kept for the error: showing it never moves the form. */}
        <div role="alert" className="min-h-4 text-2xs leading-4 text-pretty text-danger">
          {error}
        </div>
        <button type="submit" hidden aria-label="Create" />
      </form>
    </Dialog>
  );
}

function Toggle({ label, hint, checked, disabled, onChange }: { label: string; hint: string; checked: boolean; disabled?: boolean; onChange(v: boolean): void }) {
  return (
    <div className="flex items-center justify-between gap-4 text-[13px]">
      <span>
        {label}
        <span className="block text-2xs text-pretty text-fg-subtle">{hint}</span>
      </span>
      <Switch checked={checked} disabled={disabled} onCheckedChange={onChange} aria-label={label} />
    </div>
  );
}
