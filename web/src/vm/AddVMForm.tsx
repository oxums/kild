// The Add picker's "Virtual machine" form: the system by its logo, its size on
// sliders beside what this server has, the SSH keys of your profile, already
// checked, and cloud-init folded away. A machine nobody could sign in to is
// said, not refused (Hetzner's console can't add a key later either, so the
// choice belongs here).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Check, KeyRound, Plus, TriangleAlert, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import type { FormProps } from "@/canvas/add/StepForm";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { SERVER } from "@/nodes/api";
import { useIsAdmin, useNodeList } from "@/nodes/queries";
import { errorText } from "@/panel/ops";
import { shellApi } from "@/shell-tab/api";
import { Button, IconButton } from "@/ui/button";
import { Disclosure } from "@/ui/disclosure";
import { Field, Input, Textarea } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { Slider } from "@/ui/slider";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { stopsOf, useVmSetting } from "./config";
import { cloudInitError, GIB, groupSystems, GUIDE, keyError, loginUser, sameKey, stopIndex, usual } from "./logic";
import { Reveal } from "./parts";
import { noWayIn, vmDraftOf, vmName, type VMDraft } from "./plan";
import { isUnavailable, useVMImages } from "./queries";
import { SystemPicker } from "./SystemPicker";

const SSH = ["shell", "ssh"];

export function AddVMForm({ envId, view, draft, set }: FormProps) {
  const v = vmDraftOf(draft);
  const setVM = (patch: Partial<VMDraft>) => set({ vm: { ...v, ...patch } });
  const images = useVMImages(envId);
  // The keys are the person's own, whatever machine they are for.
  const mine = useQuery({ queryKey: [...SSH, "me"], queryFn: () => shellApi.ssh(), staleTime: 60_000 });

  // The usual choices are made already: the first system's newest release, and every key of the profile.
  useEffect(() => {
    const system = v.image ? undefined : groupSystems(images.data ?? []).cloud[0];
    const first = system && usual(system);
    const keys = v.keys ?? (mine.isPending ? undefined : (mine.data?.keys ?? []).map((k) => k.line));
    if (first || keys !== v.keys) setVM({ ...(first && { image: first.alias, cloud: true, download: first.sizeBytes }), keys });
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- only when an answer arrives
  }, [images.data, mine.isPending]);

  // Without a system nothing below can be chosen for one.
  const none = isUnavailable(images.error) || (!images.isPending && !images.data?.length);
  const name = vmName(draft, (view?.resources ?? []).map((r) => r.name));
  return (
    <div className="mb-3 flex flex-col gap-5">
      <SystemPicker envId={envId} value={v.image} onChange={(i) => setVM({ image: i.alias, cloud: i.cloudInit, download: i.sizeBytes })} />
      {!none && (
        <>
          <Size v={v} setVM={setVM} />
          {v.cloud ? (
            <Keys v={v} setVM={setVM} mine={mine.data?.keys.map((k) => k.line)} error={mine.error} />
          ) : null}
          <div>
            {v.cloud && (
              <Disclosure label="Cloud-init: packages, users and commands">
                <CloudInit v={v} setVM={setVM} />
              </Disclosure>
            )}
            {/* Last, so nothing jumps under the fields it is about. */}
            <Reveal show={!mine.isPending && !!v.image && noWayIn(v)} className="-mx-1 px-1">
              {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a block of text, not a form's result */}
              <p role="status" className="mt-3 flex gap-2 rounded-md bg-warning/[0.08] px-3 py-2 text-xs text-pretty text-fg-muted shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_24%,transparent)]">
                <TriangleAlert size={13} className="mt-0.5 shrink-0 text-warning" aria-hidden />
                <span className="min-w-0">
                  <span className="font-medium text-warning">Nobody can sign in to this machine yet. </span>
                  {v.cloud ? "These systems come without a password. Add an SSH key above, or make a user with cloud-init. " : "This system takes no SSH keys and comes without a password. "}
                  Later you can set one from a terminal: <code className="font-mono text-[0.95em] break-all text-fg select-all">kild exec -s {name} -- sh -c &quot;echo &apos;root:NEW-PASSWORD&apos; | chpasswd&quot;</code>
                </span>
              </p>
            </Reveal>
          </div>
        </>
      )}
    </div>
  );
}

function Section({ title, aside, children }: { title: string; aside?: ReactNode; children: ReactNode }) {
  return (
    <section>
      <div className="mb-1.5 flex h-4 items-center justify-between gap-3 text-xs">
        <h3 className="font-medium text-fg-muted">{title}</h3>
        <span className="min-w-0 truncate text-2xs text-fg-subtle">{aside}</span>
      </div>
      {children}
    </section>
  );
}

/** Three sliders over fixed stops: equal steps feel equal where the range spans a thousandfold. */
function Size({ v, setVM }: { v: VMDraft; setVM(p: Partial<VMDraft>): void }) {
  // What this server has; only admins may read it, and an old server may not say.
  const host = useNodeList(useIsAdmin() === true).data?.nodes.find((n) => n.id === SERVER)?.usage;
  const cpus = stopsOf(useVmSetting("ui.vm.cpu_sizes"));
  const memory = stopsOf(useVmSetting("ui.vm.memory_sizes"));
  const disk = stopsOf(useVmSetting("ui.vm.disk_sizes"));
  return (
    <Section title="Size" aside={host ? "Processors and memory can change later. A disk only grows" : "You can change it later, but a disk only grows"}>
      <div className="flex flex-col rounded-lg bg-tint/[0.02] px-3 py-1.5 shadow-[0_0_0_1px_var(--color-line)]">
        <Stops label="Processors" stops={cpus} value={v.cpu} show={(n) => `${n} vCPU`} onChange={(cpu) => setVM({ cpu })} has={host?.cpuCores ? { of: `of ${host.cpuCores} here`, over: v.cpu > host.cpuCores ? "More than this server has" : undefined } : undefined} />
        <Stops label="Memory" stops={memory} value={v.memory / GIB} show={(n) => bytes(n * GIB)} onChange={(n) => setVM({ memory: Math.round(n * GIB) })} has={host?.memoryAvailable ? { of: `${bytes(host.memoryAvailable)} free here`, over: v.memory > host.memoryAvailable ? `Only ${bytes(host.memoryAvailable)} free here` : undefined } : undefined} />
        <Stops label="Disk" stops={disk} value={v.disk / GIB} show={(n) => bytes(n * GIB)} onChange={(n) => setVM({ disk: Math.round(n * GIB) })} has={host?.diskFree ? { of: `${bytes(host.diskFree)} free here`, over: v.disk > host.diskFree ? `Only ${bytes(host.diskFree)} free here` : undefined } : undefined} />
      </div>
    </Section>
  );
}

function Stops({ label, stops, value, show, onChange, has }: { label: string; stops: number[]; value: number; show(n: number): string; onChange(n: number): void; has?: { of: string; over?: string } }) {
  return (
    <div className="grid h-9 grid-cols-[5.5rem_1fr_4rem_8.5rem] items-center gap-3 max-sm:grid-cols-[5rem_1fr_3.5rem]">
      <span className="text-xs text-fg-muted">{label}</span>
      {/* The slider's own number is a stop's index: ours says the size. */}
      <Slider aria-label={label} min={0} max={stops.length - 1} value={stopIndex(stops, value)} onChange={(i) => onChange(stops[i]!)} valueText={(i) => show(stops[i] ?? value)} className="[&>span:last-child]:hidden" />
      <span className="text-right font-mono text-xs text-fg tabular">{show(value)}</span>
      <span className={cn("truncate text-2xs transition-colors duration-200 max-sm:hidden", has?.over ? "text-warning" : "text-fg-subtle")} title={has?.over}>
        {has?.over ?? has?.of}
      </span>
    </div>
  );
}

function Keys({ v, setVM, mine, error }: { v: VMDraft; setVM(p: Partial<VMDraft>): void; mine: string[] | undefined; error: Error | null }) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const [added, setAdded] = useState<string[]>([]);
  const [text, setText] = useState<string | null>(null);
  const [keep, setKeep] = useState(true);
  const profile = mine ?? [];
  const all = [...profile, ...added.filter((a) => !profile.some((p) => sameKey(p, a)))];
  const on = v.keys ?? [];
  // Without a key the field is open from the start; it is the one thing left to do.
  const open = text !== null || (!!mine && !all.length);
  const bad = keyError(text ?? "");
  const toggle = (line: string) => setVM({ keys: on.includes(line) ? on.filter((k) => k !== line) : [...on, line] });

  const add = async () => {
    const line = (text ?? "").trim();
    if (!line || bad) return;
    const known = all.find((k) => sameKey(k, line));
    if (!known) setAdded((a) => [...a, line]);
    if (!on.some((k) => sameKey(k, line))) setVM({ keys: [...on, known ?? line] });
    setText(null);
    if (!keep || known) return;
    try {
      // This replaces every key, so the list is read again: it may be from an hour ago, or was never there.
      const now = (await shellApi.ssh()).keys.map((k) => k.line);
      if (!now.some((k) => sameKey(k, line))) await shellApi.setSshKeys([...now, line].join("\n"));
      void qc.invalidateQueries({ queryKey: SSH });
    } catch (e) {
      toast({ title: "The key is on this machine, but not in your profile", description: errorText(e), tone: "danger" });
    }
  };

  return (
    <Section title="SSH keys" aside={`Who may sign in as ${loginUser(v.image) ?? "the system's own user"}`}>
      <div className="flex flex-col rounded-lg p-1 shadow-[0_0_0_1px_var(--color-line)]">
        {!mine && !error ? (
          <Skeleton className="m-1 h-7 rounded-md" />
        ) : (
          <AnimatePresence initial={false}>
            {all.map((line) => {
              const [type = "", body = "", ...comment] = line.split(/\s+/);
              const is = on.includes(line);
              return (
                <motion.label
                  key={line}
                  initial={{ height: 0, opacity: 0 }}
                  animate={{ height: 32, opacity: 1 }}
                  exit={{ height: 0, opacity: 0 }}
                  transition={spring}
                  className="flex cursor-default items-center gap-2.5 overflow-hidden rounded-sm px-2 text-[13px] hover:bg-tint/[0.03]"
                >
                  <input type="checkbox" className="peer sr-only" checked={is} onChange={() => toggle(line)} />
                  <span
                    className={cn(
                      "grid size-4 shrink-0 place-items-center rounded-[5px] shadow-[0_0_0_1px_var(--color-line-strong)] transition-[background-color,scale] duration-150 ease-out peer-focus-visible:ring-2 peer-focus-visible:ring-accent/70 peer-active:scale-90",
                      is && "bg-accent shadow-none",
                    )}
                  >
                    <Check size={11} strokeWidth={3} className={cn("text-on-accent transition-[opacity,scale] duration-150", is ? "scale-100 opacity-100" : "scale-50 opacity-0")} />
                  </span>
                  <span className={cn("min-w-0 truncate transition-colors duration-150", is ? "text-fg" : "text-fg-subtle")}>{comment.join(" ") || "Key without a name"}</span>
                  <span className="ml-auto shrink-0 font-mono text-2xs text-fg-subtle">
                    {type.replace(/^ssh-|^sk-|@openssh\.com$/g, "")} …{body.slice(-8)}
                  </span>
                </motion.label>
              );
            })}
          </AnimatePresence>
        )}
        {error && <p className="px-2 py-1.5 text-xs text-pretty text-fg-muted">Couldn't read the keys of your profile: {errorText(error)} You can still paste one here.</p>}
        <Reveal show={open}>
          <div className="flex flex-col gap-1.5 p-1.5">
            <div className="flex items-center gap-1.5">
              <Input
                mono
                aria-label="Public SSH key"
                aria-invalid={!!bad || undefined}
                spellCheck={false}
                autoComplete="off"
                autoFocus={text !== null}
                value={text ?? ""}
                placeholder="Paste a public key: ssh-ed25519 AAAA… you@laptop"
                onChange={(e) => setText(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && text?.trim()) {
                    e.preventDefault();
                    e.stopPropagation();
                    void add();
                  }
                  if (e.key === "Escape" && text !== null) {
                    e.preventDefault();
                    e.stopPropagation();
                    setText(null);
                  }
                }}
              />
              <Button size="md" disabled={!text?.trim() || !!bad} onClick={add}>
                Add key
              </Button>
              {all.length > 0 && <IconButton label="Never mind" icon={X} size="icon-sm" onClick={() => setText(null)} />}
            </div>
            <div className="flex min-h-4 items-start justify-between gap-3 text-2xs text-pretty text-fg-subtle">
              <span className={cn(bad && "text-danger")}>{bad ?? "The line in ~/.ssh/id_ed25519.pub on your computer. Never the private key."}</span>
              {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the switch is inside */}
              <label className="flex shrink-0 items-center gap-1.5">
                <Switch checked={keep} onCheckedChange={setKeep} aria-label="Keep it in your profile" className="origin-right scale-[0.8]" />
                Keep in my profile
              </label>
            </div>
          </div>
        </Reveal>
        {!open && (
          <button type="button" onClick={() => setText("")} className="k-ring flex h-8 items-center gap-2.5 rounded-sm px-2 text-left text-[13px] text-fg-muted transition-[background-color,color,scale] duration-150 hover:bg-tint/[0.04] hover:text-fg active:scale-[0.99]">
            <span className="grid size-4 place-items-center">{all.length ? <Plus size={13} aria-hidden /> : <KeyRound size={13} aria-hidden />}</span>
            Add another key
          </button>
        )}
      </div>
    </Section>
  );
}

function CloudInit({ v, setVM }: { v: VMDraft; setVM(p: Partial<VMDraft>): void }) {
  const bad = cloudInitError(v.cloudInit);
  return (
    <div className="flex flex-col gap-1 pt-1">
      <Field
        error={bad}
        hint={
          bad ? undefined : (
            <>
              Runs once, at the first start. Everyone who can see the environment can read it: no passwords or tokens. <DocsLink href={`${GUIDE}#cloud-init`}>Guide</DocsLink>
            </>
          )
        }
      >
        <Textarea
          mono
          aria-label="Cloud-init"
          aria-invalid={!!bad || undefined}
          spellCheck={false}
          rows={6}
          value={v.cloudInit}
          placeholder={"#cloud-config\npackages:\n  - nginx\nruncmd:\n  - systemctl enable --now nginx"}
          onChange={(e) => setVM({ cloudInit: e.target.value })}
          className="max-h-60 min-h-28"
        />
      </Field>
      {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the switch is inside */}
      <label className="flex items-center gap-2.5 text-xs text-fg-muted">
        <Switch checked={v.staticAddress} onCheckedChange={(staticAddress) => setVM({ staticAddress })} aria-label="Static address" />
        <span>
          Static address <span className="text-fg-subtle">· only for a system that never asks for one (DHCP)</span>
        </span>
      </label>
    </div>
  );
}
