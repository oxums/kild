// The Code tab of a function that is one compiled WebAssembly component
// (f/wasm): what runs now (name, size, digest, where it came from), and one box
// that is the drop target and then, in the same place, the upload. Sending a
// file deploys it, like the tab's Deploy; a rollback brings the old one back.
// While another runner is picked but not deployed, a file joins the unsaved
// edits instead, and Deploy sends it with that runner.
//
// Patterns: name, size and hash as what identifies a package, with a download of
// the deployed one (Fastly Compute package metadata,
// https://www.fastly.com/documentation/reference/api/services/package/; AWS
// Lambda's Code tab for .zip functions,
// https://docs.aws.amazon.com/lambda/latest/dg/configuration-function-zip.html);
// a drop zone that is a button too, names both ways in and marks its border
// while a file is over it (Carbon file uploader,
// https://carbondesignsystem.com/components/file-uploader/usage/).
import { CircleAlert, Copy, Download, FileCode2, FileUp, Package, Settings2, Terminal, TriangleAlert, Undo2, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useLayoutEffect, useRef, useState, type DragEvent, type ReactNode, type RefObject } from "react";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { getPanel } from "@/panel/panel-store";
import { settingNode } from "@/settings/SettingLink";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Field, Input } from "@/ui/input";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { functionsApi, type FnArtifact, type FunctionRunnerView, type FunctionView, type Spec } from "./api";
import { uploadLine, useUpload, type Upload } from "./artifact";
import { saveBlob } from "./BinaryFile";
import { WriteHere } from "./CompiledCode";
import { ImportsPanel, type Uses } from "./ImportsPanel";
import { originLabel, sourceErrors, sourceKind } from "./logic";

/** The file name of the component a new function starts with (core/api starterArtifact). */
const STARTER = "starter.wasm";

export async function downloadComponent(fn: FunctionView, a: FnArtifact, deployment?: string) {
  try {
    saveBlob(await functionsApi.artifact(fn.id, deployment), a.name || `${fn.name}.wasm`);
  } catch (e) {
    toast({ title: "Couldn't download the component", description: errorText(e), tone: "danger" });
  }
}

/** Takes one dropped file. Spread `drop` on the target; `over` while a file hovers it. */
function useFileDrop(onFile: (f: File) => void) {
  const [over, setOver] = useState(false);
  const drop = {
    onDragOver: (e: DragEvent) => {
      if (!e.dataTransfer.types.includes("Files")) return;
      e.preventDefault(); // else the browser would open the file and leave Kild
      setOver(true);
    },
    onDragLeave: (e: DragEvent) => {
      if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setOver(false);
    },
    onDrop: (e: DragEvent) => {
      const files = e.dataTransfer.files;
      if (!files.length) return;
      e.preventDefault();
      setOver(false);
      if (files.length > 1) toast({ title: "Drop one .wasm file", description: "A function is one component. To run several together, join them into one file first: wac plug app.wasm --plug dependency.wasm -o joined.wasm", tone: "info" });
      else onFile(files[0]!);
    },
  };
  return { over, drop };
}

/** The dashed box: drop a component on it, or click it to pick one. `over` set: its parent takes the drops. */
export function ComponentDrop({ title, hint, picked, over, onFile, input }: { title: string; hint: string; picked?: boolean; over?: boolean; onFile(f: File): void; input?: RefObject<HTMLInputElement | null> }) {
  const own = useRef<HTMLInputElement>(null);
  const file = input ?? own;
  const self = useFileDrop(onFile);
  const hot = over ?? self.over;
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <>
      <motion.button
        type="button"
        {...(over === undefined ? self.drop : {})}
        onClick={() => file.current?.click()}
        animate={{ scale: hot && !reduce ? 1.015 : 1 }}
        transition={spring}
        className={cn(
          "k-ring flex h-16 w-full items-center gap-3 rounded-md border border-dashed px-4 text-left transition-colors duration-150",
          hot ? "border-accent bg-accent/[0.06]" : "border-line-strong hover:bg-tint/[0.03]",
        )}
      >
        {picked ? <Package size={18} className="shrink-0 text-accent" aria-hidden /> : <FileUp size={18} className={cn("shrink-0 transition-colors duration-150", hot ? "text-accent" : "text-fg-subtle")} aria-hidden />}
        <span className="min-w-0 flex-1">
          <span className={cn("block truncate text-[13px] text-fg", picked ? "font-mono text-xs" : "font-medium")}>{title}</span>
          <span className="line-clamp-2 text-2xs text-pretty text-fg-subtle">{hint}</span>
        </span>
      </motion.button>
      <input
        ref={file}
        type="file"
        accept=".wasm,.cwasm,application/wasm"
        hidden
        onChange={(e) => {
          const f = e.target.files?.[0];
          e.target.value = ""; // so picking the same file again counts
          if (f) onFile(f);
        }}
      />
    </>
  );
}

/** The drop target, or the upload that runs in its place (same height, so nothing moves). */
function UploadBox({ upload, children }: { upload: Upload | undefined; children: ReactNode }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const running = upload && upload.state !== "failed" ? upload : undefined;
  const saving = running?.state === "saving";
  const doing = running?.runner ? "Checking it" : "Checking and deploying it";
  const total = running?.file.size ?? 0;
  const part = total ? (running?.sent ?? 0) / total : 0;
  const swap = { initial: { opacity: 0, scale: reduce ? 1 : 0.98 }, animate: { opacity: 1, scale: 1 }, exit: { opacity: 0, scale: reduce ? 1 : 0.98, transition: { duration: 0.12 } }, transition: spring };
  return (
    <div className="relative h-16">
      <AnimatePresence initial={false}>
        {running ? (
          <motion.div key="run" {...swap} className="absolute inset-0 flex flex-col justify-center gap-1.5 rounded-md bg-tint/[0.03] pr-2 pl-4 shadow-[0_0_0_1px_var(--color-line)]">
            <div className="flex items-center gap-2 text-xs">
              <span className="min-w-0 flex-1 truncate font-mono text-fg">{running.file.name}</span>
              <span className="shrink-0 text-2xs text-fg-subtle tabular">{saving ? `${doing}…` : `${bytes(running.sent, 1)} of ${bytes(total, 1)}`}</span>
              <IconButton label={saving ? `It has arrived. ${doing}…` : "Cancel the upload"} icon={X} size="icon-sm" disabled={saving} onClick={running.cancel} />
            </div>
            {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a bar that springs with a transform; <progress> can't */}
            <div role="progressbar" aria-label={`Uploading ${running.file.name}`} aria-valuemin={0} aria-valuemax={100} aria-valuenow={saving ? undefined : Math.round(part * 100)} className="relative mr-2 h-1 overflow-hidden rounded-full bg-tint/[0.08] text-accent">
              {saving ? <span className="k-indeterminate" /> : <motion.div className="h-full origin-left rounded-full bg-accent" initial={{ scaleX: 0 }} animate={{ scaleX: part }} transition={spring} />}
            </div>
          </motion.div>
        ) : (
          <motion.div key="drop" {...swap} className="absolute inset-0">
            {children}
          </motion.div>
        )}
      </AnimatePresence>
      <output className="sr-only">{running ? (saving ? `${running.file.name} arrived. ${doing}…` : `Uploading ${running.file.name}`) : ""}</output>
    </div>
  );
}

/** The box, the upload that runs in its place, and why the last one failed. joins: the picked runner isn't deployed, so what arrives joins the draft (onKept) instead of going live. */
function UploadArea({ id, title, max, joins, over, input, onFile, onKept }: { id: string; title: string; max?: number; joins: boolean; over?: boolean; input?: RefObject<HTMLInputElement | null>; onFile(f: File): void; onKept(a: FnArtifact): void }) {
  const upload = useUpload(id);
  // Before paint, so one that arrived while the tab was closed doesn't show the box first.
  useLayoutEffect(() => {
    if (!upload?.artifact) return;
    onKept(upload.artifact);
    upload.cancel();
  });
  return (
    <>
      <UploadBox upload={upload}>
        <ComponentDrop input={input} over={over} onFile={onFile} title={title} hint={`Drop a .wasm or click to pick one · ${max ? `up to ${bytes(max)} · ` : ""}${joins ? "goes live when you deploy" : "deploys at once"}`} />
      </UploadBox>
      <Reveal show={upload?.state === "failed"}>
        <div role="alert" className="mt-2 flex items-start gap-2 rounded-md bg-danger/10 py-1.5 pr-1.5 pl-3 text-xs text-danger">
          <CircleAlert size={13} aria-hidden className="mt-1.5 shrink-0" />
          <p className="min-w-0 flex-1 py-1 text-pretty break-words">{settingNode(upload?.error)}</p>
          {upload && !upload.badFile && (
            <Button size="sm" onClick={() => onFile(upload.file)}>
              Try again
            </Button>
          )}
          <IconButton label="Dismiss" icon={X} size="icon-sm" onClick={upload?.cancel} />
        </div>
      </Reveal>
    </>
  );
}

/** One component: its name, size, digest (click copies it whole) and where it came from. */
export function ComponentRow({ artifact: a, from }: { artifact: FnArtifact; from: ReactNode }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    // A new digest is a new component: it pops in.
    <motion.div key={a.digest} initial={{ opacity: 0, scale: reduce ? 1 : 0.97 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className="flex h-16 items-center gap-3 px-3">
      <span className="grid size-10 shrink-0 place-items-center rounded-[10px] bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
        <Package size={18} aria-hidden />
      </span>
      <div className="min-w-0 flex-1">
        <p className="truncate font-mono text-xs text-fg" title={a.name}>
          {a.name || "component.wasm"}
        </p>
        <div className="mt-0.5 flex min-w-0 items-center gap-1.5 text-2xs text-fg-subtle">
          <span className="shrink-0 tabular">{bytes(a.size ?? 0, 1)}</span>
          <span aria-hidden>·</span>
          <Tip content="Copy the whole digest">
            <button
              type="button"
              aria-label="Copy digest"
              onClick={() => void copy(a.digest, "digest")}
              className="k-ring -mx-1 shrink-0 rounded-xs px-1 font-mono transition-[background-color,color,scale] duration-150 hover:bg-tint/[0.06] hover:text-fg active:scale-[0.97]"
            >
              {a.digest.slice(0, "sha256:".length + 12)}
            </button>
          </Tip>
          <span aria-hidden>·</span>
          <span className="min-w-0 truncate" title={typeof from === "string" ? from : undefined}>
            {from}
          </span>
        </div>
      </div>
    </motion.div>
  );
}

/** Manual source: the component in the function, and the box that replaces it. joins, onKept: see UploadArea. onWrite: start with source files instead. uses: what the deployed component asks for, when that is the one shown. children: the check and deploy bar. */
export function ArtifactCard({ fn, spec, runner, joins, onFile, onKept, onKeep, onWrite, uses, children }: { fn: FunctionView; spec: Spec; runner: FunctionRunnerView | undefined; joins: boolean; onFile(f: File): void; onKept(a: FnArtifact): void; onKeep(): void; onWrite(language: string): Promise<void>; uses?: Uses; children: ReactNode }) {
  const a = spec.artifact;
  const files = spec.files?.length ?? 0;
  const accepts = runner?.interfaces?.join(", ");
  const upload = useUpload(fn.id);
  const input = useRef<HTMLInputElement>(null);
  const { over, drop } = useFileDrop(onFile);
  const starter = a?.name === STARTER;
  const kept = a && a.digest === fn.code?.artifact?.digest ? fn.code : undefined;
  const noGet = !a ? "Nothing uploaded yet" : !kept && a.digest !== fn.spec.artifact?.digest && "Deploy it first";
  const line = () => void copy(uploadLine(fn.id, location.origin, starter ? undefined : a?.name), "upload command");
  // The one-call upload is for functions saved on such a runner, with their source on Manual.
  const noLine = joins ? "Deploy once on this runner first" : sourceKind(fn.spec.source) !== "manual" && "Deploy once with the source on Manual first";
  const get = () => (a ? downloadComponent(fn, a, kept?.deploymentId) : undefined);
  const onContextMenu = useContextMenu(() => [
    { kind: "item", label: a ? "Replace…" : "Upload…", icon: FileUp, disabled: upload && upload.state !== "failed" ? "An upload is running" : false, onSelect: () => input.current?.click() },
    { kind: "item", label: "Download", icon: Download, disabled: noGet, onSelect: () => void get() },
    { kind: "separator" },
    { kind: "item", label: "Copy digest", icon: Copy, disabled: a ? false : "Nothing uploaded yet", onSelect: () => a && void copy(a.digest, "digest") },
    { kind: "item", label: "Copy the upload command", icon: Terminal, disabled: noLine, onSelect: line },
    { kind: "separator" },
    { kind: "item", label: "Source settings", icon: Settings2, onSelect: () => getPanel()?.setTab("settings") },
  ]);

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- dropping on the card is a shortcut; the box inside is a button, and the menu repeats the actions
    <section onContextMenu={onContextMenu} {...drop} className="overflow-hidden rounded-[12px] bg-surface shadow-[0_0_0_1px_var(--color-line)]" aria-label="Component">
      <div className="flex h-9 items-center gap-1.5 border-b border-line pr-1.5 pl-3">
        <span className="text-xs font-medium text-fg">Component</span>
        {accepts && (
          <Tip content={`What a component exports to run here: ${accepts}`}>
            <span className="min-w-0 truncate font-mono text-2xs text-fg-subtle">{accepts}</span>
          </Tip>
        )}
        <span className="flex-1" />
        <Tip content={noLine || "Copy the command that uploads and deploys from CI"}>
          <IconButton label="Copy the upload command" icon={Terminal} size="icon-sm" disabled={!!noLine} onClick={line} />
        </Tip>
        <IconButton label="Download" icon={Download} size="icon-sm" disabled={!!noGet} onClick={get} />
      </div>
      {a && !files ? (
        <ComponentRow artifact={a} from={kept ? `from ${originLabel(kept.origin)}` : noGet ? "uploaded, not deployed yet" : starter ? "the starter: it answers JSON" : "uploaded"} />
      ) : (
        <div className="flex min-h-16 items-center gap-3 px-3 py-2 text-xs text-fg-subtle">
          {files ? <TriangleAlert size={18} aria-hidden className="shrink-0 text-warning" /> : <Package size={18} aria-hidden className="shrink-0" />}
          <p className="min-w-0 flex-1 text-pretty">
            {files
              ? `This runner runs one compiled component, and the function has ${files} source ${files === 1 ? "file" : "files"}. Upload a component to put it in their place, or pick a runner for source files above.`
              : "No component yet. Upload the .wasm file your build wrote."}
          </p>
          {fn.spec.artifact && (
            <Button size="sm" icon={Undo2} onClick={onKeep}>
              Keep the component
            </Button>
          )}
        </div>
      )}
      {uses && <ImportsPanel uses={uses} empty="Deploy it to see it" />}
      <div className={cn("flex flex-col gap-1 px-2 pb-2", uses && "border-t border-line pt-2")}>
        <UploadArea id={fn.id} title={a && !starter ? "Replace it with a new build" : "Upload your component"} max={runner?.maxArtifactBytes} joins={joins} over={over} input={input} onFile={onFile} onKept={onKept} />
        <WriteHere languages={runner?.presets} onWrite={onWrite} />
      </div>
      {children}
    </section>
  );
}

/** The way back while the switch that made the misfit isn't deployed. */
export interface Back {
  name: string;
  onBack(): void;
}

function Misfit({ title, body, children }: { title: string; body: string; children: ReactNode }) {
  return (
    <section aria-label="Code" className="flex gap-3 rounded-[12px] bg-surface p-4 shadow-[0_0_0_1px_var(--color-line)]">
      <TriangleAlert size={18} aria-hidden className="mt-0.5 shrink-0 text-warning" />
      <div className="flex min-w-0 flex-1 flex-col gap-2">
        <h3 className="text-[13px] font-medium text-fg">{title}</h3>
        <p className="text-xs text-pretty text-fg-subtle">{body}</p>
        {children}
      </div>
    </section>
  );
}

const BackButton = ({ back }: { back: Back }) => (
  <Button size="sm" icon={Undo2} onClick={back.onBack}>
    Back to {back.name}
  </Button>
);

/** Source files, and a runner of components was picked: an upload or a reference takes their place in the draft. edited: some of the code was never deployed. */
export function FilesMisfit({ id, runner, edited, back, onFile, onKept, onRef, onWrite }: { id: string; runner: FunctionRunnerView | undefined; edited: boolean; back?: Back; onFile(f: File): void; onKept(a: FnArtifact): void; onRef(ref: string): void; onWrite(language: string): Promise<void> }) {
  const [ref, setRef] = useState("");
  const [tried, setTried] = useState(false);
  const error = sourceErrors({ kind: "oci", ref }).ref;
  return (
    <Misfit
      title={`${runner?.name ?? "This runner"} runs one compiled component, not source files`}
      body={`Upload one, or name one in a registry, to move this function there. It takes the place of the files when you deploy, and a rollback brings them back.${edited ? " Code edits you never deployed are not in a rollback: go back and deploy them first to keep them." : ""}`}
    >
      <div>
        <UploadArea id={id} title="Upload your component" max={runner?.maxArtifactBytes} joins onFile={onFile} onKept={onKept} />
      </div>
      <form
        className="flex items-start gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          setTried(true);
          if (!error) onRef(ref.trim());
        }}
      >
        <Field className="min-w-0 flex-1" error={tried && error}>
          <Input mono spellCheck={false} autoComplete="off" aria-label="Component reference" aria-invalid={tried && !!error} placeholder="ghcr.io/acme/hello:1.0" value={ref} onChange={(e) => setRef(e.target.value)} />
        </Field>
        <Button type="submit">Use it</Button>
      </form>
      <WriteHere languages={runner?.presets} onWrite={onWrite} />
      {back && (
        <div>
          <BackButton back={back} />
        </div>
      )}
    </Misfit>
  );
}

/** A component, and a runner of source files was picked. */
export function ComponentMisfit({ runner, back, onStart }: { runner: string; back?: Back; onStart?: () => void }) {
  return (
    <Misfit
      title={`${runner} runs source files, not a compiled component`}
      body={onStart ? "Start with a file and write the function again (a rollback brings the component back), or pick a runner that takes components." : "Pick a runner that takes components, or make a new function for this one."}
    >
      <div className="flex flex-wrap gap-2">
        {back && <BackButton back={back} />}
        {onStart && (
          <Button size="sm" icon={FileCode2} onClick={onStart}>
            Start with a file
          </Button>
        )}
      </div>
    </Misfit>
  );
}
