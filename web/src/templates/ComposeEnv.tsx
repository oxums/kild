// The Compose step's environment files: a .env (pasted or dropped) feeds
// ${VAR} interpolation, and each env_file the Compose file names can be
// attached by dropping it; the ones still missing are listed by name.
import { AnimatePresence, motion } from "motion/react";
import { Check, ChevronRight, FileText, X } from "lucide-react";
import { useState } from "react";
import type { Draft } from "@/canvas/add/plan";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { envFileRefs } from "./logic";
import { DropText, readText } from "./parts";

const base = (p: string) => p.split(/[\\/]/).pop() ?? p;
export const DOKPLOY = "template.toml";

export function ComposeEnv({ draft, set }: { draft: Draft; set(patch: Partial<Draft>): void }) {
  const spring = useSpring("snappy");
  const refs = envFileRefs(draft.text);
  const files = draft.envFiles;
  const [open, setOpen] = useState(() => Object.keys(files).length > 0);
  const [problem, setProblem] = useState("");
  const has = (ref: string) => ref in files || base(ref) in files;
  const missing = refs.filter((r) => !has(r));
  const others = Object.keys(files).filter((k) => k !== ".env");
  const put = (name: string, text: string | undefined) => {
    const next = { ...files };
    if (text === undefined || (name === ".env" && !text)) delete next[name];
    else next[name] = text;
    set({ envFiles: next });
  };
  const onFiles = async (list: File[]) => {
    setProblem("");
    const next = { ...files };
    for (const f of list) {
      const r = await readText(f);
      if ("error" in r) {
        setProblem(r.error);
        continue;
      }
      // A file the Compose file names keeps that name, a Dokploy template.toml
      // is sent as its config (picker.ts); anything else is the .env.
      const ref = refs.find((x) => base(x) === f.name);
      next[ref ?? (f.name === ".env" || f.name === DOKPLOY ? f.name : !refs.length ? ".env" : f.name)] = r.text;
    }
    set({ envFiles: next });
  };
  const count = Object.keys(files).length;
  return (
    <div className="mb-3">
      <button type="button" aria-expanded={open} onClick={() => setOpen((o) => !o)} className="flex h-7 w-full cursor-default items-center gap-1.5 rounded-sm text-xs text-fg-muted hover:text-fg k-ring">
        <ChevronRight size={13} className={cn("transition-transform duration-200 ease-[cubic-bezier(0.34,1.4,0.64,1)]", open && "rotate-90")} aria-hidden />
        Environment files
        <span className="text-fg-subtle">{count ? `· ${count} attached` : "· a .env for ${VAR} values"}</span>
        {missing.length > 0 && <span className="ml-auto text-2xs text-warning">{missing.length} named but missing</span>}
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div key="env" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="pt-1.5">
              <DropText
                aria-label=".env for the Compose file"
                value={files[".env"] ?? ""}
                onChange={(v) => put(".env", v)}
                onFiles={(l) => void onFiles(l)}
                rows={3}
                chooseLabel="Add files…"
                placeholder={"# .env: fills ${VAR} in the file\nPOSTGRES_VERSION=17"}
                footer={problem || "Drop the .env, any env_file the Compose file names, or a Dokploy template.toml; they're read for this import only. Coolify templates are recognised on their own."}
              />
              {(refs.length > 0 || others.length > 0) && (
                <ul className="flex flex-wrap gap-1.5" aria-label="Environment files">
                  {[...new Set([...refs, ...others])].map((r) => {
                    const ok = has(r);
                    const key = r in files ? r : base(r);
                    return (
                      <li key={r} className={cn("flex h-6 items-center gap-1.5 rounded-full pr-1 pl-2 text-2xs shadow-[0_0_0_1px_var(--color-line)]", ok ? "text-fg-muted" : "text-warning")}>
                        {ok ? <Check size={11} aria-hidden /> : <FileText size={11} aria-hidden />}
                        <span className="font-mono">{r}</span>
                        {ok ? (
                          <button type="button" aria-label={`Remove ${r}`} onClick={() => put(key, undefined)} className="grid size-4 place-items-center rounded-full hover:bg-white/10 active:scale-90">
                            <X size={10} />
                          </button>
                        ) : (
                          <span className="pr-1 text-fg-subtle">drop it above</span>
                        )}
                      </li>
                    );
                  })}
                </ul>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
