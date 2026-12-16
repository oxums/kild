// New sandbox: from an image or a snapshot, with its size, network and
// timeout. Empty fields take the environment's defaults (sandbox.* config),
// so the dialog is one click for the common case. It answers at once
// (wait=false); the card boots in the list with the trace spinner.
import { Boxes, Camera, Globe, Lock, Network } from "lucide-react";
import { useState } from "react";
import { bytes } from "@/lib/format";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { sandboxesApi, type Sandbox, type SandboxCreate, type SandboxSnapshot } from "./api";
import { putSandbox } from "./queries";

type Source = "image" | "snapshot";
type Net = "default" | "isolated" | "private" | "none";
const MEMORY = [0, 512 << 20, 1 << 30, 2 << 30, 4 << 30, 8 << 30];
const CPU = [0, 0.5, 1, 2, 4];

export function CreateDialog({
  envId,
  open,
  onOpenChange,
  snapshots,
  from,
  onCreated,
}: {
  envId: string;
  open: boolean;
  onOpenChange(o: boolean): void;
  snapshots: SandboxSnapshot[];
  /** Preselect this snapshot (its context menu's "New sandbox from it"). */
  from?: string;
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
  const [error, setError] = useState<string | null>(null);
  const [seenFrom, setSeenFrom] = useState(from);
  if (seenFrom !== from) {
    // opened again from another snapshot's menu (react.dev "adjusting state when a prop changes")
    setSeenFrom(from);
    if (from) {
      setSource("snapshot");
      setSnap(from);
    }
  }

  const submit = async () => {
    setError(null);
    const body: SandboxCreate = {
      name: name.trim() || undefined,
      image: source === "image" ? image.trim() || undefined : undefined,
      snapshot: source === "snapshot" ? snap : undefined,
      cpu: Number(cpu) || undefined,
      memoryBytes: Number(mem) || undefined,
      network: network === "default" ? undefined : network,
      timeoutSeconds: Number(minutes) > 0 ? Math.round(Number(minutes) * 60) : undefined,
    };
    if (source === "snapshot" && !snap) return setError("Pick a snapshot to start from, or start from an image.");
    try {
      const s = await sandboxesApi.create(envId, body, false);
      putSandbox(envId, s);
      onCreated(s);
      onOpenChange(false);
      setName("");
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
            <Input mono value={image} onChange={(e) => setImage(e.target.value)} placeholder="docker.io/library/ubuntu:24.04" />
          </Field>
        ) : (
          <Field label="Snapshot" hint="It starts exactly where the snapshot was taken: memory, processes and files.">
            <Select<string>
              value={snap}
              onChange={setSnap}
              placeholder="Pick a snapshot"
              items={snapshots.map((x) => ({ value: x.id, label: x.name, description: `${x.image} · ${bytes(x.sizeBytes)}` }))}
            />
          </Field>
        )}
        <div className="grid grid-cols-2 gap-3">
          <Field label="CPU">
            <Select<string> value={cpu} onChange={setCpu} items={CPU.map((c) => ({ value: String(c), label: c ? `${c} vCPU` : "Default" }))} />
          </Field>
          <Field label="Memory">
            <Select<string> value={mem} onChange={setMem} items={MEMORY.map((m) => ({ value: String(m), label: m ? bytes(m) : "Default" }))} />
          </Field>
          <Field label="Network">
            <Select<Net>
              value={network}
              onChange={setNetwork}
              items={[
                { value: "default", label: "Default", description: "sandbox.network" },
                { value: "isolated", label: "Isolated", description: "Internet under the project's egress policy", icon: <Globe size={14} /> },
                { value: "private", label: "Private", description: "Also reaches this environment's services", icon: <Network size={14} /> },
                { value: "none", label: "None", description: "Loopback only", icon: <Lock size={14} /> },
              ]}
            />
          </Field>
          <Field label="Timeout" hint="Minutes. Empty: sandbox.timeout.">
            <Input type="number" min={1} value={minutes} onChange={(e) => setMinutes(e.target.value)} placeholder="60" />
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
