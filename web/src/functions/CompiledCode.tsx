// The editor of a function Kild compiles (f/wasm with a preset, D363), under the
// file list: the picked file with the compiler's problems underlined, the
// toolchain while it is not here, the result and the problems. Other functions
// keep their list alone and are edited in VS Code (D122).
import { FileCode2, Languages, PencilLine } from "lucide-react";
import { lazy, Suspense, useState } from "react";
import { Reveal } from "@/forms/widgets/common";
import { errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { EmptyState } from "@/ui/empty-state";
import { formatKeys } from "@/ui/kbd";
import { Skeleton } from "@/ui/skeleton";
import type { Spec } from "./api";
import { BinaryFile } from "./BinaryFile";
import { useContents } from "./code";
import { useCompileOnSave, type CompileState } from "./compile";
import { CompileBar, Problems, type CompileActions } from "./CompileBar";
import { wasmLanguages } from "./compile-logic";
import type { Diagnostic } from "./compile-stream";
import { isBinary, isRef, setContent } from "./logic";
import { LanguageRows, ToolchainNotice } from "./Toolchain";

const CodeEditor = lazy(() => import("./CodeEditor"));

export function CompiledCode({ id, spec, setSpec, path, jump, state, dimmed, actions }: { id: string; spec: Spec; setSpec(f: (s: Spec) => Spec): void; path: string; jump?: { to: Diagnostic; n: number }; state: CompileState | undefined; dimmed: boolean; actions: CompileActions }) {
  const height = useSetting("ui.functions.editor.height");
  const onSave = useCompileOnSave();
  const files = spec.files ?? [];
  const file = files.find((f) => f.path === path);
  // This is an open editor: the one place that loads the function's code (D455).
  const code = useContents(id, files, (f) => setSpec((s) => ({ ...s, files: f(s.files ?? []) })));
  return (
    <>
      <div style={{ height }} className="relative border-t border-line">
        {code.error ? (
          <EmptyState
            icon={FileCode2}
            title="Couldn't load the code"
            body={errorText(code.error)}
            action={
              <Button size="sm" onClick={() => code.refetch()}>
                Try again
              </Button>
            }
          />
        ) : file && isRef(file) ? (
          <Skeleton className="absolute inset-2 rounded-md" />
        ) : file && isBinary(file) ? (
          <BinaryFile id={id} file={file} />
        ) : file ? (
          <Suspense fallback={<Skeleton className="absolute inset-2 rounded-md" />}>
            {/* The tab's own Ctrl+S compiles or deploys. */}
            <CodeEditor className="h-full" path={file.path} value={file.content} onChange={(v) => setSpec((s) => setContent(s, file.path, v))} onSave={() => {}} compile={state} dimmed={dimmed} jump={jump} />
          </Suspense>
        ) : null}
      </div>
      <ToolchainNotice language={spec.preset!} />
      <CompileBar id={id} state={state} keys={onSave ? formatKeys(["mod", "s"]) : ""} actions={actions} />
      <Problems state={state} paths={files.map((f) => f.path)} dimmed={dimmed} actions={actions} />
    </>
  );
}

/** The other way to give a runner of components its code: files in a language, which Kild compiles. */
export function WriteHere({ languages, onWrite }: { languages: readonly string[] | null | undefined; onWrite(language: string): Promise<void> }) {
  const [open, setOpen] = useState(false);
  const [picked, setPicked] = useState("");
  if (!languages?.length) return null;
  const language = picked || (languages.includes("javascript") ? "javascript" : languages[0]!);
  return (
    <div>
      <Button size="sm" variant="ghost" icon={Languages} aria-expanded={open} onClick={() => setOpen((o) => !o)}>
        Write the code here instead
      </Button>
      <Reveal show={open}>
        <div className="flex flex-col gap-2 p-1">
          <LanguageRows languages={languages} value={language} onChange={setPicked} />
          <Button size="sm" variant="primary" icon={PencilLine} className="self-end" onClick={() => onWrite(language)}>
            Start in {wasmLanguages[language] ?? language}
          </Button>
        </div>
      </Reveal>
    </div>
  );
}
