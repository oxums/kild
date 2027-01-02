// Small pieces shared by the template UI: a text area that also takes a
// dropped or chosen file (the .env import and the Compose step's .env).
import { motion } from "motion/react";
import { FileInput, FileUp } from "lucide-react";
import { useRef, useState, type DragEvent, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { getSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Textarea } from "@/ui/input";
import { Tip } from "@/ui/tooltip";
import { openEnvImport } from "./store";

/** Reads a dropped or chosen text file, refusing ones over ui.templates.env_max_kib. */
export async function readText(file: File): Promise<{ text: string } | { error: string }> {
  const max = getSetting("ui.templates.env_max_kib");
  if (file.size > max * 1024)
    return { error: `${file.name} is ${Math.ceil(file.size / 1024)} KiB; the most is ${max} KiB (Settings › ui.templates.env_max_kib). Leave out what Kild doesn't need, or split it.` };
  const text = await file.text();
  // A NUL byte means it isn't text (an image, an archive): say so rather than import garbage.
  if (text.includes("\u0000")) return { error: `${file.name} isn't a text file. Drop the .env itself.` };
  return { text };
}

export function DropText({
  id,
  value,
  onChange,
  onFiles,
  placeholder,
  rows = 6,
  chooseLabel = "Choose file…",
  accept,
  className,
  footer,
  ...rest
}: {
  id?: string;
  value: string;
  onChange(v: string): void;
  /** Files dropped or chosen; default: the first one's text replaces the value. */
  onFiles?(files: File[]): void;
  placeholder?: string;
  rows?: number;
  chooseLabel?: string;
  accept?: string;
  className?: string;
  footer?: ReactNode;
  "data-back"?: string;
  "aria-label"?: string;
}) {
  const [over, setOver] = useState(false);
  const [problem, setProblem] = useState("");
  const pick = useRef<HTMLInputElement>(null);
  const spring = useSpring("bouncy");
  const take = async (files: File[]) => {
    setProblem("");
    if (!files.length) return;
    if (onFiles) return onFiles(files);
    const r = await readText(files[0]!);
    if ("error" in r) setProblem(r.error);
    else onChange(r.text);
  };
  const onDrop = (e: DragEvent) => {
    e.preventDefault();
    setOver(false);
    void take([...e.dataTransfer.files]);
  };
  return (
    <div className={cn("flex flex-col gap-1.5", className)}>
      <motion.div
        animate={{ scale: over ? 1.01 : 1 }}
        transition={spring}
        className="relative"
        onDragOver={(e) => {
          if (![...e.dataTransfer.types].includes("Files")) return;
          e.preventDefault();
          setOver(true);
        }}
        onDragLeave={() => setOver(false)}
        onDrop={onDrop}
      >
        <Textarea id={id} {...rest} mono spellCheck={false} rows={rows} value={value} placeholder={placeholder} onChange={(e) => onChange(e.target.value)} className="max-h-56 min-h-24 pr-28" />
        <div
          aria-hidden={!over}
          className={cn(
            "pointer-events-none absolute inset-0 grid place-items-center rounded-sm border border-dashed border-accent bg-accent/[0.08] text-xs text-accent transition-opacity duration-150 ease-out",
            over ? "opacity-100" : "opacity-0",
          )}
        >
          <span className="flex items-center gap-1.5">
            <FileUp size={14} aria-hidden /> Drop to read it
          </span>
        </div>
        <Button size="xs" variant="secondary" icon={FileUp} className="absolute top-1.5 right-1.5" onClick={() => pick.current?.click()}>
          {chooseLabel}
        </Button>
        <input
          ref={pick}
          type="file"
          multiple={!!onFiles}
          accept={accept}
          className="sr-only"
          tabIndex={-1}
          aria-hidden
          onChange={(e) => {
            void take([...(e.target.files ?? [])]);
            e.target.value = "";
          }}
        />
      </motion.div>
      <div className="relative h-4 text-2xs">
        <span role={problem ? "alert" : undefined} className={cn("absolute inset-0 truncate text-danger transition-opacity duration-150", problem ? "opacity-100" : "opacity-0")} title={problem}>
          {problem}
        </span>
        <span className={cn("absolute inset-0 truncate text-fg-subtle transition-opacity duration-150", problem ? "opacity-0" : "opacity-100")}>{footer}</span>
      </div>
    </div>
  );
}

/** "Import .env" in a toolbar (its @container): opens the import dialog for a service (or the shared variables). Only its icon where that is narrow. */
export function ImportEnvButton({ envId, resourceId }: { envId: string; resourceId?: string }) {
  return (
    <Tip content="Paste or drop a .env file: preview, seal secrets, import">
      <Button size="md" variant="outline" icon={FileInput} aria-label="Import .env" className="@max-[30rem]:w-8 @max-[30rem]:px-0" onClick={() => openEnvImport({ envId, resourceId })}>
        <span className="@max-[30rem]:hidden">Import .env</span>
      </Button>
    </Tip>
  );
}
