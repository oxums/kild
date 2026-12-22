// What a connection string answers: the server's own list (never a copy of
// it here), folded away, grouped and searchable.
import { ChevronRight } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useState } from "react";
import type { Supported } from "@/gen/api/types.gen";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { SettingText } from "@/settings/SettingLink";
import { SearchInput } from "@/ui/input";
import { groupSupported, type CompatKind } from "./logic";

export function SupportedList({ kind, list }: { kind: CompatKind; list: readonly Supported[] }) {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const spring = useSpring("snappy");
  const id = useId();
  const what = kind === "kv" ? "commands" : "actions";
  const groups = groupSupported(list, query);
  return (
    <div className="flex flex-col">
      <button
        type="button"
        aria-expanded={open}
        aria-controls={id}
        onClick={() => setOpen(!open)}
        className="k-ring -mx-1 flex h-7 items-center gap-1.5 rounded-xs px-1 text-left text-xs font-medium text-fg-muted transition-[color,scale] duration-150 ease-out hover:text-fg active:scale-[0.99]"
      >
        <ChevronRight size={13} aria-hidden className={cn("text-fg-subtle transition-[rotate] duration-[calc(200ms*var(--k-dur,1))] ease-out", open && "rotate-90")} />
        Supported {what}
        <span className="font-mono text-2xs text-fg-subtle tabular">{list.length}</span>
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div id={id} key="list" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex flex-col gap-2 pt-1.5">
              <SearchInput value={query} onChange={setQuery} placeholder={kind === "kv" ? "SETNX, expire, counters" : "SendMessage, batch"} aria-label={`Search supported ${what}`} spellCheck={false} />
              {/* A fixed height: typing filters the list without moving the page. */}
              <div className="h-56 overflow-y-auto rounded-md bg-canvas px-3 py-2 shadow-[inset_0_0_0_1px_var(--color-line)] [scrollbar-width:thin]">
                {groups.map((g) => (
                  <section key={g.group} className="pb-2 last:pb-0">
                    <h5 className="text-2xs leading-5 text-fg-subtle">{g.group}</h5>
                    <ul>
                      {g.items.map((s) => (
                        <li key={s.name} className="flex gap-3 py-0.5 text-2xs leading-4">
                          <span className={cn("shrink-0 font-mono text-fg", kind === "kv" ? "w-28" : "w-44")}>{s.name}</span>
                          <span className="min-w-0 flex-1 text-pretty text-fg-muted">
                            <SettingText text={s.summary} />
                          </span>
                          {!s.write && kind === "kv" && <span className="shrink-0 text-fg-subtle">read</span>}
                        </li>
                      ))}
                    </ul>
                  </section>
                ))}
                {!groups.length && (
                  <p className="py-2 text-2xs text-pretty text-fg-subtle">
                    Nothing matches “{query.trim()}”, so a client that sends it gets an error saying what to use instead. {kind === "kv" ? "For lists, sets, hashes and scripts run a Redis database: Add › Database." : ""}
                  </p>
                )}
              </div>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
