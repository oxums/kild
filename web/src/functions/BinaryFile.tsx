// A binary file of a function (D121: a .wasm module, data): never in the text
// editor. It shows what the code gets when it imports the file, its size and
// Download; in Manual mode also Replace (an upload over it). Patterns: the
// GitHub and VS Code "binary file not shown" pane, with its size and a
// download, instead of a garbled editor.
import { Binary, Download, FileUp } from "lucide-react";
import { motion } from "motion/react";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import type { FnFile } from "./api";
import { withFile } from "./code";
import { fileBytes, fileSize } from "./logic";

/** Saves bytes as the browser downloads a file. */
export function saveBlob(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  Object.assign(document.createElement("a"), { href: url, download: name }).click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export function downloadFnFile(f: FnFile) {
  saveBlob(new Blob([fileBytes(f)], { type: "application/octet-stream" }), f.path.split("/").pop() || f.path);
}

export function BinaryFile({ id, file, onReplace }: { id: string; file: FnFile; onReplace?: () => void }) {
  const spring = useSpring("bouncy");
  const wasm = file.path.endsWith(".wasm");
  return (
    <div className="absolute inset-0 grid place-items-center p-6 text-center">
      <motion.div key={file.path} initial={{ opacity: 0, scale: 0.96 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className="flex max-w-sm flex-col items-center gap-2">
        <span className="grid size-10 place-items-center rounded-[10px] bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
          <Binary size={18} aria-hidden />
        </span>
        <p className="font-mono text-xs text-fg">
          {file.path} <span className="text-fg-subtle tabular">· {bytes(fileSize(file), 1)}</span>
        </p>
        <p className="text-xs text-fg-subtle">
          {wasm ? (
            <>
              A WebAssembly module: <code className="font-mono">import mod from "./{file.path}"</code> gives a <code className="font-mono">WebAssembly.Module</code> to instantiate.
            </>
          ) : (
            <>
              A binary file: <code className="font-mono">import data from "./{file.path}"</code> gives its bytes as an <code className="font-mono">ArrayBuffer</code>.
            </>
          )}{" "}
          Binary files aren't edited here.
        </p>
        <div className="mt-1 flex gap-2">
          <Button size="sm" icon={Download} onClick={() => void withFile(id, file, downloadFnFile)}>
            Download
          </Button>
          {onReplace && (
            <Button size="sm" variant="secondary" icon={FileUp} onClick={onReplace}>
              Replace…
            </Button>
          )}
        </div>
      </motion.div>
    </div>
  );
}
