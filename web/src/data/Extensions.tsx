// Postgres extensions: a searchable list with a switch each. Turning one on
// runs CREATE EXTENSION, or, when the image lacks it, stages a switch to an
// image that has it (confirmed first). Turning one off asks for its name typed
// (DROP EXTENSION), with Cascade explained.
import { useQueryClient } from "@tanstack/react-query";
import { Blocks, RefreshCw } from "lucide-react";
import { AnimatePresence } from "motion/react";
import { useDeferredValue, useState } from "react";
import { qk } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useSetting } from "@/settings/store";
import { IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { db } from "./api";
import { sortExtensions } from "./logic";
import { Problem, StagedNote, Toolbar } from "./parts";
import { dk, useExtensions } from "./queries";
import type { Extension } from "./types";

export function Extensions({ envId, resourceId, dbName }: { envId: string; resourceId: string; dbName: string }) {
  const qc = useQueryClient();
  const first = useSetting("ui.data.extensions_installed_first");
  const list = useExtensions(resourceId, true);
  const [q, setQ] = useState("");
  const dq = useDeferredValue(q);
  const [busy, setBusy] = useState<string | null>(null);
  const [errors, setErrors] = useState<Record<string, unknown>>({});
  const [staged, setStaged] = useState<{ name: string; image: string } | null>(null);
  const shown = sortExtensions(list.data ?? [], dq, first);

  const set = async (x: Extension, on: boolean) => {
    let cascade = false;
    if (on && !x.available) {
      const ok = await confirm({
        title: `Switch the image to ${x.image}?`,
        body: `${x.title ?? x.name} isn't in ${dbName}'s current image. Your data stays; the database restarts on deploy. After the deploy, turn ${x.name} on here again to create it.`,
        confirmLabel: "Stage image switch",
      });
      if (!ok) return;
    }
    if (!on) {
      const ok = await confirm({
        title: `Turn off ${x.name}?`,
        body: (
          <div className="flex flex-col gap-2.5">
            <span>DROP EXTENSION removes its types, functions and operators from {dbName}. Columns or indexes that use them make it fail, unless you cascade.</span>
            <CascadeBox onChange={(v) => (cascade = v)} />
          </div>
        ),
        confirmLabel: "Turn off",
        danger: true,
        typeToConfirm: x.name,
      });
      if (!ok) return;
    }
    setBusy(x.name);
    try {
      const out = await db.setExtension(resourceId, x.name, { enabled: on, cascade: cascade || undefined, confirm: on ? undefined : x.name });
      setErrors((e) => Object.fromEntries(Object.entries(e).filter(([k]) => k !== x.name)));
      if (out.state === "staged") {
        setStaged({ name: x.name, image: out.image ?? x.image ?? "" });
        void qc.invalidateQueries({ queryKey: qk.env(envId) });
      } else toast({ title: on ? `${x.name} is on` : `${x.name} is off`, description: on ? `CREATE EXTENSION ran on ${dbName}.` : `DROP EXTENSION${cascade ? " … CASCADE" : ""} ran on ${dbName}.`, tone: "success" });
      await qc.invalidateQueries({ queryKey: dk.extensions(resourceId) });
    } catch (err) {
      setErrors((e) => ({ ...e, [x.name]: err }));
    } finally {
      setBusy(null);
    }
  };

  return (
    <div className="flex flex-col gap-2">
      <Toolbar>
        <SearchInput value={q} onChange={setQ} placeholder="Search extensions" aria-label="Search extensions" className="min-w-0 flex-1 [&_input]:h-7" />
        <IconButton label="Refresh" icon={RefreshCw} size="icon-sm" onClick={() => list.refetch()} />
      </Toolbar>
      <AnimatePresence initial={false}>
        {staged && (
          <StagedNote key="staged" envId={envId}>
            Image switch to <span className="font-mono text-fg">{staged.image}</span> staged. Deploy it, then turn {staged.name} on.
          </StagedNote>
        )}
      </AnimatePresence>
      {list.isPending ? (
        Array.from({ length: 7 }, (_, i) => (
          <div key={i} className="flex h-12 items-center gap-3 px-1">
            <div className="flex flex-1 flex-col gap-1.5">
              <Skeleton className="h-3 w-28" />
              <Skeleton className="h-2.5 w-48" />
            </div>
            <Skeleton className="h-[18px] w-[30px] rounded-full" />
          </div>
        ))
      ) : list.isError ? (
        <Problem error={list.error} onRetry={() => list.refetch()} />
      ) : shown.length ? (
        <ul className="flex flex-col">
          {shown.map((x) => (
            <li key={x.name} className="border-b border-line/60 py-2 last:border-0">
              <div className="flex min-h-8 items-center gap-3 px-1">
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-1.5">
                    <span className="truncate font-mono text-xs text-fg">{x.name}</span>
                    {(x.installedVersion || x.defaultVersion) && <span className="font-mono text-2xs text-fg-subtle tabular">{x.installedVersion || x.defaultVersion}</span>}
                    {!x.available && x.image && (
                      <Tip content={`Turning it on stages a switch to ${x.image}`}>
                        <span className="truncate rounded-full bg-building/14 px-1.5 font-mono text-[10px] leading-4 text-building">Needs {x.image}</span>
                      </Tip>
                    )}
                  </div>
                  {(x.title || x.comment) && <p className="truncate text-2xs text-fg-subtle" title={x.comment}>{x.title ? `${x.title}${x.comment ? ` · ${x.comment}` : ""}` : x.comment}</p>}
                </div>
                <Switch
                  aria-label={`${x.name} ${x.installedVersion ? "on" : "off"}`}
                  checked={!!x.installedVersion}
                  disabled={busy === x.name || (!x.available && !x.image)}
                  onCheckedChange={(on) => void set(x, on)}
                  className={cn(busy === x.name && "animate-pulse")}
                />
              </div>
              {errors[x.name] !== undefined && <Problem error={errors[x.name]} className="mt-1.5" />}
            </li>
          ))}
        </ul>
      ) : (
        <EmptyState icon={Blocks} title={q ? `No extension matches “${q}”` : "No extensions"} body={q ? "Try another name." : "This image ships none."} />
      )}
    </div>
  );
}

/** The Cascade checkbox inside the turn-off confirmation; reports to the caller's variable. */
function CascadeBox({ onChange }: { onChange(v: boolean): void }) {
  const [on, setOn] = useState(false);
  return (
    <label className="flex items-start gap-2 text-xs text-fg-muted">
      <input
        type="checkbox"
        checked={on}
        onChange={(e) => {
          setOn(e.target.checked);
          onChange(e.target.checked);
        }}
        className="mt-0.5 accent-danger"
      />
      <span>
        <span className="font-medium text-fg">Cascade</span>: also drop everything built on it (columns of its types, indexes, views). That data is gone for good.
      </span>
    </label>
  );
}
