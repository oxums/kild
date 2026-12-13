// "Import .env…": paste or drop a .env, see each name before anything is
// staged (new, replaces, or already set and kept), choose which values to
// store sealed (secret-looking names start sealed), then import. Works for a
// service's variables and for the environment's shared variables.
import { Lock, LockOpen } from "lucide-react";
import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { ID } from "@/api/types";
import { cn } from "@/lib/cn";
import { useVarCatalog } from "@/panel/vars/catalog";
import { getSetting, useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { csv, envPreview, type EnvRow } from "./logic";
import { importEnv } from "./ops";
import { DropText } from "./parts";
import { openEnvImport, useEnvImport } from "./store";

/** Mounted once with the canvas; opened through openEnvImport. */
export function ImportEnvHost() {
  const t = useEnvImport();
  const [last, setLast] = useState(t);
  if (t && t !== last) setLast(t);
  const shown = t ?? last; // keeps the content while the dialog animates out
  return (
    <Dialog
      open={!!t}
      onOpenChange={(o) => !o && openEnvImport(null)}
      size="lg"
      title={shown?.resourceId ? "Import a .env file" : "Import a .env as shared variables"}
      description={shown?.resourceId ? "Each line becomes a variable of this service, staged until you deploy." : "Shared variables are offered to every service of this environment, staged until you deploy."}
    >
      {shown && <ImportEnvBody key={`${shown.envId}:${shown.resourceId ?? ""}`} envId={shown.envId} resourceId={shown.resourceId} initial={shown.text ?? ""} />}
    </Dialog>
  );
}

function useExisting(envId: ID, resourceId?: ID): string[] {
  const vars = useQuery({ queryKey: qk.variables(resourceId ?? ""), queryFn: () => api.variables(resourceId!), enabled: !!resourceId });
  const cat = useVarCatalog(envId);
  if (resourceId) return (vars.data ?? []).filter((v) => !v.platform && !v.shared).map((v) => v.name);
  return (cat.data?.shared ?? []).map((k) => k.name);
}

const STATE = {
  add: { label: "New", cls: "bg-live/15 text-live" },
  update: { label: "Replaces", cls: "bg-warning/15 text-warning" },
  skip: { label: "Kept as is", cls: "bg-white/[0.06] text-fg-subtle" },
} as const;

function ImportEnvBody({ envId, resourceId, initial }: { envId: ID; resourceId?: ID; initial: string }) {
  const [text, setText] = useState(initial);
  const [overwrite, setOverwrite] = useState(() => getSetting("ui.templates.env_overwrite"));
  const [seal, setSeal] = useState<Record<string, boolean>>({});
  const words = csv(useSetting("ui.templates.secret_names"));
  const existing = useExisting(envId, resourceId);
  const p = envPreview(text, existing, overwrite, words);
  const sealed = (r: EnvRow) => seal[r.name] ?? r.secret;
  const n = p.counts.add + p.counts.update;

  const submit = async () => {
    if (!n) return;
    const names = p.rows.filter((r) => r.state !== "skip" && sealed(r)).map((r) => r.name);
    await importEnv(envId, { content: text, resourceId, overwrite, sealed: names.length ? names : undefined });
    openEnvImport(null);
  };

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- ⌘/Ctrl+Enter imports from anywhere in the dialog
    <div
      className="flex flex-col gap-2"
      onKeyDown={(e) => {
        if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
          e.preventDefault();
          void submit().catch(() => {});
        }
      }}
    >
      <DropText
        aria-label=".env file"
        value={text}
        onChange={setText}
        rows={5}
        accept=".env,.txt,text/plain"
        placeholder={"# Paste a .env, or drop the file here\nDATABASE_URL=postgres://…\nAPI_KEY=sk_live_…"}
        footer="Comments, export, quotes and multi-line values work as in Compose. ⌘/Ctrl + Enter imports."
      />
      <div className="flex h-7 items-center gap-3 text-xs">
        <label htmlFor="k-env-overwrite" className="flex cursor-default items-center gap-2 text-fg-muted">
          <Switch id="k-env-overwrite" checked={overwrite} onCheckedChange={setOverwrite} aria-label="Overwrite variables that exist" />
          Overwrite variables that exist
        </label>
        <span className="ml-auto flex items-center gap-2 text-fg-subtle tabular">
          {p.rows.length > 0 && (
            <>
              <span>{p.counts.add} new</span>
              <span>·</span>
              <span className={cn(p.counts.update && "text-warning")}>{p.counts.update} replaced</span>
              <span>·</span>
              <span>{p.counts.skip} kept</span>
            </>
          )}
        </span>
      </div>
      {/* Fixed height: rows arriving never move the footer. */}
      <div className="h-56 overflow-y-auto overscroll-contain rounded-md bg-canvas/60 shadow-[0_0_0_1px_var(--color-line)]" aria-label="What will be imported" aria-live="polite">
        {p.errors.map((e) => (
          <p key={`${e.line}${e.message}`} className="border-b border-line px-3 py-1.5 text-2xs text-warning">
            Line {e.line}: {e.message}. That line is left out; fix it to import it.
          </p>
        ))}
        {p.rows.length === 0 ? (
          <p className="grid h-full place-items-center px-6 text-center text-xs text-pretty text-fg-subtle">Paste or drop a .env above to see what it adds.</p>
        ) : (
          <table className="w-full text-xs">
            <thead className="sticky top-0 bg-surface text-2xs text-fg-subtle">
              <tr>
                <th className="px-3 py-1.5 text-left font-medium">Name</th>
                <th className="px-2 py-1.5 text-left font-medium">Value</th>
                <th className="px-2 py-1.5 text-left font-medium">Result</th>
                <th className="w-14 px-3 py-1.5 text-right font-medium">Sealed</th>
              </tr>
            </thead>
            <tbody>
              {p.rows.map((r) => {
                const s = sealed(r);
                const off = r.state === "skip";
                return (
                  <tr key={r.name} className={cn("h-8 border-t border-line transition-opacity duration-150", off && "opacity-55")}>
                    <td className="max-w-48 truncate px-3 font-mono text-fg" title={r.name}>
                      {r.name}
                    </td>
                    <td className="max-w-56 truncate px-2 font-mono text-fg-subtle" title={s ? undefined : r.value}>
                      {s ? "••••••••" : r.value || <span className="italic">empty</span>}
                    </td>
                    <td className="px-2">
                      <span className={cn("rounded-full px-1.5 py-px text-2xs font-medium transition-colors duration-150", STATE[r.state].cls)}>{STATE[r.state].label}</span>
                    </td>
                    <td className="px-3 text-right">
                      <Tip content={s ? "Stored sealed: write-only, never shown again" : r.secret ? "Looks secret: consider sealing it" : "Stored as plain text"}>
                        <button
                          type="button"
                          disabled={off}
                          aria-pressed={s}
                          aria-label={`Seal ${r.name}`}
                          onClick={() => setSeal((m) => ({ ...m, [r.name]: !s }))}
                          className={cn(
                            "inline-grid size-6 place-items-center rounded-xs transition-[background-color,color,scale] duration-150 ease-out active:scale-90 k-ring disabled:opacity-40",
                            s ? "bg-accent/15 text-accent" : "text-fg-subtle hover:bg-white/[0.06] hover:text-fg",
                          )}
                        >
                          {s ? <Lock size={13} aria-hidden /> : <LockOpen size={13} aria-hidden />}
                        </button>
                      </Tip>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </div>
      <div className="mt-1 flex items-center justify-end gap-2">
        <Button variant="ghost" size="sm" onClick={() => openEnvImport(null)}>
          Cancel
        </Button>
        <Button variant="primary" size="sm" disabled={!n} onClick={() => submit().catch(() => {})}>
          {n ? `Import ${n} variable${n === 1 ? "" : "s"}` : "Import"}
        </Button>
      </div>
    </div>
  );
}
