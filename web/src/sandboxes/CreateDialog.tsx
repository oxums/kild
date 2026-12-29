// New sandbox (D455): a name, what it starts from, its size and how long it
// lives. Everything shows the value it has without a choice (the environment's
// sandbox.* settings, or the snapshot's own), so the dialog is one click for the
// common case; the settings' names are behind the titles. The rest is folded,
// with its values in the fold's line. It answers at once (wait=false); the card
// boots in the list with the trace spinner.
import { Boxes, Camera, ChevronDown, Globe, Lock, Network, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { settingNode } from "@/settings/SettingLink";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Disclosure } from "@/ui/disclosure";
import { DropdownMenu } from "@/ui/dropdown";
import { Field, FieldTitle, HintMode, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { sandboxesApi, type Sandbox, type SandboxCreate, type SandboxSnapshot } from "./api";
import { atTimeoutWords, CPU, cpuLabel, MEMORY, memLabel, sizeItems, timeoutSeconds, type AtTimeout } from "./create-logic";
import { pickNode } from "@/nodes/logic";
import { NodePicker } from "@/nodes/NodePicker";
import { putSandbox, useSandboxDefaults } from "./queries";

type Source = "image" | "snapshot";
type Net = "default" | "isolated" | "private" | "none";
const title = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);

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
  /** undefined: not touched, so it follows the environment's. */
  const [minutes, setMinutes] = useState<string>();
  const [atTimeout, setAtTimeout] = useState<AtTimeout>("default");
  const [forever, setForever] = useState(false);
  const [filesOnly, setFilesOnly] = useState(false);
  const [pickedNode, setNode] = useState(wantedNode);
  const [failed, setFailed] = useState<{ text: string; at: string }>();
  const [more, setMore] = useState<boolean>();
  const sending = useRef(false);
  const spring = useSpring("snappy");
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
  // A choice that is what applies anyway is the default's own row in its list.
  const ownNet = picked?.network ?? d?.network;
  if (network === ownNet) setNetwork("default");
  if (Number(cpu) && Number(cpu) === (picked?.cpu ?? d?.cpu)) setCpu("0");
  if (Number(mem) && Number(mem) === (picked?.memoryBytes ?? d?.memoryBytes)) setMem("0");
  const netWhy = picked && (picked.network === "none" ? "Not with this snapshot: it was saved without network" : "Not with this snapshot: it was saved with network");

  // Only while there is more than one machine (D350). A snapshot runs on the node that has it.
  const nodes = d?.nodes;
  const node = pickNode(nodes, d?.node, "auto", pickedNode);

  const foreverOff = d?.runForever === false;
  const chosen = image.trim() || d?.image;
  const net = network !== "default" ? network : ownNet;
  // Folded, unless what is inside is why the dialog was opened or keeps it from working.
  const moreOpen = more ?? (!picked && (!!wantedNode || !!nodes?.some((n) => n.id === node.value && !n.usable)));
  const nodeName = picked ? picked.nodeName : nodes?.find((n) => n.id === node.value)?.name;

  // An error is about what it was sent with: any change takes it away, and so does closing.
  const form = JSON.stringify([source, name, image, snap, cpu, mem, network, minutes, atTimeout, forever, filesOnly, node.value]);
  const error = failed?.at === form ? failed.text : null;
  const setError = (text: string) => setFailed({ text, at: form });
  const close = () => {
    setFailed(undefined);
    onOpenChange(false);
  };

  const submit = async () => {
    if (sending.current) return; // Enter twice is still one sandbox
    setFailed(undefined);
    if (source === "snapshot" && !snap) return setError("Pick a snapshot to start from, or start from an image.");
    const seconds = minutes?.trim() ? timeoutSeconds(minutes) : undefined;
    if (!forever && minutes?.trim() && !seconds) return setError("The timeout is not a time. Give minutes above 0, such as 60, or switch Run forever on.");
    const body: SandboxCreate = {
      name: name.trim() || undefined,
      image: source === "image" ? image.trim() || undefined : undefined,
      snapshot: source === "snapshot" ? snap : undefined,
      filesOnly: (source === "snapshot" && filesOnly) || undefined,
      node: picked ? undefined : node.send,
      cpu: Number(cpu) || undefined,
      memoryBytes: Number(mem) || undefined,
      network: network === "default" ? undefined : network,
      timeoutSeconds: forever ? undefined : seconds,
      deleteOnTimeout: (!forever && atTimeout !== "default") || undefined,
      snapshotBeforeDelete: (!forever && atTimeout === "snapshot") || undefined,
      runForever: forever || undefined,
    };
    sending.current = true;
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
    sending.current = false;
  };

  const mark = picked ? "snapshot" : "default";
  const nets: { value: Exclude<Net, "default">; description: string; icon: ReactNode }[] = [
    { value: "isolated", description: "Internet under the project's egress policy", icon: <Globe size={14} /> },
    { value: "private", description: "Also reaches this environment's services", icon: <Network size={14} /> },
    { value: "none", description: "Loopback only", icon: <Lock size={14} /> },
  ];

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => (o ? onOpenChange(o) : close())}
      title="New sandbox"
      description="An isolated machine for untrusted or generated code."
      footer={
        <>
          {/* In the footer's empty half and up from there, or over the form's end when narrow: a message of any length moves nothing, and goes with the next change. */}
          <AnimatePresence>
            {error && (
              <motion.div
                key="error"
                role="alert"
                initial={{ y: 8, opacity: 0 }}
                animate={{ y: 0, opacity: 1 }}
                exit={{ y: 8, opacity: 0 }}
                transition={spring}
                className="absolute right-3 bottom-[calc(100%+8px)] left-3 flex min-h-10 items-center gap-1 rounded-md bg-surface-3 py-1 pr-1 pl-3 text-xs leading-4 text-pretty text-danger shadow-pop sm:right-46 sm:bottom-2"
              >
                <span className="min-w-0 flex-1 break-words">{settingNode(error)}</span>
                <IconButton label="Dismiss" icon={X} size="icon-sm" onClick={() => setFailed(undefined)} />
              </motion.div>
            )}
          </AnimatePresence>
          <Button size="sm" variant="ghost" onClick={close}>
            Cancel
          </Button>
          <Button size="sm" variant="primary" icon={Boxes} onClick={submit}>
            Create
          </Button>
        </>
      }
    >
      <HintMode value="tip">
        <form
          className="flex flex-col gap-4"
          onSubmit={(e) => {
            e.preventDefault();
            void submit();
          }}
        >
          <Field label="Name" htmlFor="sandbox-name" hint="Letters, digits, spaces, . _ and -. Without one it is called after its id.">
            <Input id="sandbox-name" aria-describedby="sandbox-name-hint" value={name} onChange={(e) => setName(e.target.value)} placeholder="Optional" maxLength={63} autoFocus />
          </Field>

          <div className="flex flex-col gap-1.5">
            <div className="flex items-center justify-between gap-3">
              <FieldTitle
                label="Start from"
                className="self-center text-xs font-medium text-fg-muted"
                hint={
                  source === "image"
                    ? "An image with a shell and coreutils. sandbox.image is the default, sandbox.image.presets the ones offered here."
                    : "Everything: its memory, programs and files as they were. Files only: its programs start from the beginning and any size fits, for one that cannot go on, such as after the machine got another kernel."
                }
              />
              <Segmented<Source>
                aria-label="Start from"
                size="sm"
                value={source}
                onChange={setSource}
                items={[
                  { value: "image", label: "Image", icon: Boxes },
                  { value: "snapshot", label: "Snapshot", icon: Camera, disabled: snapshots.length ? undefined : "No snapshots yet: snapshot a running sandbox first" },
                ]}
              />
            </div>
            {/* Both sources are a field and a row of chips: switching moves nothing below. */}
            <AnimatePresence initial={false} mode="popLayout">
              <motion.div key={source} initial={{ opacity: 0, x: source === "image" ? -10 : 10 }} animate={{ opacity: 1, x: 0 }} transition={spring} className="flex flex-col gap-2">
                {source === "image" ? (
                  <>
                    <Input mono aria-label="Image" value={image} onChange={(e) => setImage(e.target.value)} placeholder={d?.image ?? "cr.hf.co/lu2000luk/boxes:base-alpine"} />
                    {/* sandbox.image.presets: one click; the default one leaves the field empty so it follows the setting. */}
                    <fieldset aria-label="Image presets" className="-mx-1 -my-0.5 flex h-7 min-w-0 gap-1 overflow-x-auto px-1 py-0.5 [scrollbar-width:none]">
                      {(d?.presets ?? []).map((p) => (
                        <Chip key={p.image} title={p.image} on={chosen === p.image} onClick={() => setImage(p.image === d?.image ? "" : p.image)}>
                          {p.name}
                        </Chip>
                      ))}
                      {!!d?.morePresets?.length && (
                        <DropdownMenu
                          entries={d.morePresets.map((p) => ({
                            kind: "item" as const,
                            label: p.name,
                            checked: chosen === p.image,
                            onSelect: () => setImage(p.image === d.image ? "" : p.image),
                          }))}
                          trigger={
                            <button type="button" className={chip(d.morePresets.some((p) => chosen === p.image))}>
                              {d.morePresets.find((p) => chosen === p.image)?.name ?? "More"}
                              <ChevronDown size={12} />
                            </button>
                          }
                        />
                      )}
                    </fieldset>
                  </>
                ) : (
                  <>
                    <Select<string>
                      aria-label="Snapshot"
                      oneLine
                      className="w-full"
                      value={snap}
                      onChange={setSnap}
                      placeholder="Pick a snapshot"
                      items={snapshots.map((x) => ({ value: x.id, label: x.name, description: x.lost ? "Lost: its node was removed" : `${x.image} · ${bytes(x.sizeBytes)}${x.nodeName ? ` · on ${x.nodeName}` : ""}`, disabled: x.lost }))}
                    />
                    <fieldset aria-label="What it starts with" className="-mx-1 -my-0.5 flex h-7 gap-1 px-1 py-0.5">
                      <Chip on={!filesOnly} onClick={() => setFilesOnly(false)}>
                        Everything
                      </Chip>
                      <Tip content={noFiles ? "Not with this snapshot: c/gvisor restores memory and files together. Snapshots of microVMs (c/microvm) can." : undefined}>
                        <Chip on={filesOnly} disabled={noFiles} onClick={() => setFilesOnly(true)}>
                          Files only
                        </Chip>
                      </Tip>
                    </fieldset>
                  </>
                )}
              </motion.div>
            </AnimatePresence>
          </div>

          <div className="grid grid-cols-2 gap-x-3 gap-y-4">
            <Field label="CPU" hint="sandbox.cpu.default sets the default, sandbox.cpu.max the most.">
              <Select<string> aria-label="CPU" oneLine className="w-full" value={cpu} onChange={setCpu} items={sizeItems(CPU, picked?.cpu ?? d?.cpu, mark, cpuLabel, (c) => (cpuBlocked(c) ? "needs Files only" : undefined))} />
            </Field>
            <Field label="Memory" hint="sandbox.memory.default sets the default, sandbox.memory.max the most.">
              <Select<string>
                aria-label="Memory"
                oneLine
                className="w-full"
                value={mem}
                onChange={setMem}
                items={sizeItems(MEMORY, picked?.memoryBytes ?? d?.memoryBytes, mark, memLabel, (m) => (memBlocked(m) ? (vm ? "needs Files only" : "below snapshot") : undefined))}
              />
            </Field>
            <Field label="Timeout" htmlFor="sandbox-timeout" hint="How long it lives without activity. sandbox.timeout sets the default, sandbox.timeout_max the longest.">
              <div className="relative">
                <Input
                  id="sandbox-timeout"
                  inputMode="decimal"
                  autoComplete="off"
                  aria-describedby="sandbox-timeout-unit sandbox-timeout-hint"
                  disabled={forever}
                  className="pr-24"
                  value={forever ? "Never" : (minutes ?? (d ? String(+(d.timeoutSeconds / 60).toFixed(1)) : ""))}
                  onChange={(e) => setMinutes(e.target.value)}
                  onBlur={() => minutes?.trim() === "" && setMinutes(undefined)}
                />
                <span id="sandbox-timeout-unit" className={cn("pointer-events-none absolute inset-y-0 right-2.5 flex items-center gap-1.5 text-2xs text-fg-subtle transition-opacity duration-[calc(160ms*var(--k-dur,1))]", forever && "opacity-0")}>
                  {minutes === undefined && d && <span className="rounded-full bg-tint/[0.07] px-1.5 leading-4 font-medium text-fg-muted">default</span>}
                  minutes
                </span>
              </div>
            </Field>
            <div className="flex h-8 items-center justify-between gap-2 self-end">
              <FieldTitle
                label="Run forever"
                htmlFor="sandbox-forever"
                className={cn("self-center text-[13px]", foreverOff && "text-fg-subtle")}
                hint={foreverOff ? "Off here: an admin can allow it with sandbox.run_forever." : "No timeout pauses or deletes it, until you delete it."}
              />
              <Switch id="sandbox-forever" aria-describedby="sandbox-forever-hint" aria-label="Run forever" disabled={foreverOff} checked={forever} onCheckedChange={setForever} />
            </div>
          </div>

          <Disclosure
            label="More options"
            open={moreOpen}
            onOpenChange={setMore}
            summary={[net && `${title(net)} network`, !forever && `${atTimeoutWords(atTimeout, d?.timeoutAction)} at its timeout`, nodes?.length && nodeName && `on ${nodeName}`].filter(Boolean).join(" · ")}
          >
            <div className="grid grid-cols-2 gap-x-3 gap-y-4 pt-1.5">
              <Field label="Network" hint={picked ? "A snapshot saved with network needs one, and one saved without cannot get it, unless only its files are used." : "sandbox.network sets the default."}>
                <Select<Net>
                  aria-label="Network"
                  oneLine
                  className="w-full"
                  value={network}
                  onChange={setNetwork}
                  items={
                    ownNet
                      ? nets.map((n) =>
                          n.value === ownNet
                            ? { ...n, value: "default", label: title(n.value), badge: mark }
                            : { ...n, label: title(n.value), description: netBlocked(n.value) ? (netWhy ?? "") : n.description, disabled: netBlocked(n.value) },
                        )
                      : [{ value: "default", label: "Default", description: " " }]
                  }
                />
              </Field>
              <Field label="At its timeout" hint="sandbox.timeout_action sets the default. A paused one is deleted after sandbox.paused_retention.">
                <Select<AtTimeout>
                  aria-label="At its timeout"
                  oneLine
                  className="w-full"
                  disabled={forever}
                  placeholder="Nothing"
                  value={forever ? null : atTimeout}
                  onChange={setAtTimeout}
                  items={[
                    d?.timeoutAction === "delete"
                      ? { value: "default", label: "Delete", description: "Its memory and files are gone", badge: "default" }
                      : { value: "default", label: "Pause", description: "Resume it as it was. Deleted if it cannot pause", badge: "default" },
                    ...(d?.timeoutAction === "delete" ? [] : [{ value: "delete" as const, label: "Delete", description: "Its memory and files are gone" }]),
                    { value: "snapshot", label: "Snapshot, then delete", description: "Needs c/gvisor or c/microvm" },
                  ]}
                />
              </Field>
              {picked
                ? !!nodes?.length && (
                    <Field label="Node" hint="A snapshot runs on the machine it is saved on.">
                      <Input aria-label="Node" disabled value={picked.nodeName || "Server"} />
                    </Field>
                  )
                : source === "image" && <NodePicker nodes={nodes} auto oneLine value={node.value} onChange={setNode} hint="The machine it stays on. sandbox.node sets the default." />}
            </div>
          </Disclosure>
          <button type="submit" hidden aria-label="Create" />
        </form>
      </HintMode>
    </Dialog>
  );
}

const chip = (on: boolean) =>
  cn(
    "k-ring flex h-6 shrink-0 items-center gap-0.5 rounded-full px-2.5 text-2xs font-medium transition-[background-color,color,scale] duration-150 ease-out not-aria-disabled:active:scale-[0.96] aria-disabled:cursor-not-allowed aria-disabled:opacity-45",
    on ? "bg-accent/14 text-accent" : "bg-tint/[0.06] text-fg-muted not-aria-disabled:hover:bg-tint/[0.1] not-aria-disabled:hover:text-fg",
  );

/** disabled stays reachable, so its tooltip can say why. */
function Chip({ on, disabled, onClick, ...rest }: { on: boolean; title?: string; disabled?: boolean; onClick(): void; children: ReactNode }) {
  return <button type="button" aria-pressed={on} aria-disabled={disabled || undefined} {...rest} onClick={() => !disabled && onClick()} className={chip(on)} />;
}
