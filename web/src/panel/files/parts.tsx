// Small pieces shared by the file panel and the Files tab.
import { FileCode, FileLock, FileUp, Share2, Variable } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type DragEvent, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { envQuery } from "@/api/queries";
import type { EnvironmentView, FileView } from "@/api/types";
import { canvasHandle } from "@/canvas/handle";
import { NodeIcon } from "@/canvas/NodeIcon";
import { useSpring } from "@/lib/motion";

const icons = { text: FileCode, upload: FileUp, variable: Variable, shared: Share2 } as const;

export function FileIcon({ file, size = 14, className }: { file: Pick<FileView, "source" | "sealed">; size?: number; className?: string }) {
  const Icon = file.sealed ? FileLock : icons[file.source];
  return <Icon size={size} strokeWidth={1.8} aria-hidden className={className} />;
}

/** The services that mount a shared file, as chips; a click selects the service. */
export function MountedBy({ envId, ids, empty = "Not mounted anywhere" }: { envId: string; ids: string[]; empty?: string }) {
  const list = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => ids.map((id) => v.resources.find((r) => r.id === id)).filter((r) => !!r) }).data ?? [];
  if (!list.length) return <span className="text-2xs text-fg-subtle">{empty}</span>;
  return (
    <span className="flex flex-wrap gap-1">
      {list.map((r) => (
        <button
          key={r.id}
          type="button"
          title={`Select ${r.name}`}
          onClick={() => canvasHandle.get()?.select([r.id])}
          className="inline-flex h-5 items-center gap-1 rounded-full bg-surface-2 pr-2 pl-1 text-2xs text-fg-muted shadow-[0_0_0_1px_var(--color-line)] transition-[background-color,scale] duration-150 ease-out hover:bg-surface-3 hover:text-fg active:scale-95"
        >
          <NodeIcon icon={r.icon} name={r.name} size={12} />
          {r.name}
        </button>
      ))}
    </span>
  );
}

const hasFiles = (e: DragEvent) => e.dataTransfer.types.includes("Files");

/** A drop target for desktop files with a floating overlay (nothing underneath moves). */
export function DropArea({ label, onFiles, children, className }: { label: string; onFiles(files: File[]): void; children: ReactNode; className?: string }) {
  const [depth, setDepth] = useState(0);
  const spring = useSpring("bouncy");
  return (
    <div
      className={`relative ${className ?? ""}`}
      onDragEnter={(e) => hasFiles(e) && setDepth((n) => n + 1)}
      onDragLeave={(e) => hasFiles(e) && setDepth((n) => Math.max(0, n - 1))}
      onDragOver={(e) => {
        if (!hasFiles(e)) return;
        e.preventDefault();
        e.dataTransfer.dropEffect = "copy";
      }}
      onDrop={(e) => {
        if (!hasFiles(e)) return;
        e.preventDefault();
        setDepth(0);
        const files = [...e.dataTransfer.items].filter((i) => i.kind === "file" && !i.webkitGetAsEntry()?.isDirectory).map((i) => i.getAsFile()).filter((f): f is File => !!f);
        if (files.length) onFiles(files);
      }}
    >
      {children}
      <AnimatePresence>
        {depth > 0 && (
          <motion.div
            key="drop"
            className="pointer-events-none absolute inset-0 z-20 grid place-items-center rounded-lg bg-overlay/85 text-sm text-fg shadow-[inset_0_0_0_2px_var(--color-accent)] backdrop-blur-sm"
            initial={{ opacity: 0, scale: 0.98 }}
            animate={{ opacity: 1, scale: 1 }}
            exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.12 } }}
            transition={spring}
          >
            <span className="flex items-center gap-2">
              <FileUp size={16} aria-hidden />
              {label}
            </span>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
