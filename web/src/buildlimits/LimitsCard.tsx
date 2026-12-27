// Settings, Builds: what one build may use here, in one sentence with where it
// comes from, then the settings that decide it as the screen's own rows (their
// source, reset and context menu included). The same card is at the whole
// server's scope and at a project's (?scope=project:<id>).
//
// The sentence comes first because the values below are inherited: what counts
// is the nearest one, up to the server's bound and the machine's size, which no
// single row shows (the "effective value" of macOS profiles and Grafana's
// inherited defaults).
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { FolderKanban, Gauge, Info, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { projectsQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { allows, parseScope } from "@/settings/links";
import { SettingText } from "@/settings/SettingLink";
import { useSettingDef } from "@/settings/store";
import type { SettingDef } from "@/settings/types";
import { Button } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { useBuildLimits, useLimitsFollowSettings } from "./api";
import { chainOf, LIMIT_KEYS, LIMIT_MEMORY, machineText, summary } from "./logic";

const ring = "shadow-[inset_0_0_0_2px_color-mix(in_oklab,var(--color-accent),transparent_60%)]";

export function BuildLimitsCard({
  scope,
  focus,
  row,
}: {
  scope?: string;
  focus?: ReadonlySet<string>;
  /** Draws a setting's row (the Settings screen's own). */
  row: (def: SettingDef) => ReactNode;
}) {
  useLimitsFollowSettings();
  const spring = useSpring("bouncy");
  const navigate = useNavigate(); // with the hash: a project has fewer sections, so the page would stand somewhere below
  const at = parseScope(scope)?.scope;
  const q = useBuildLimits(chainOf(scope));
  const p = useQuery(projectsQuery).data;
  const l = q.data;
  const text = l && (summary(l) ?? "no limit");
  const projects: MenuEntry[] = (p?.projects ?? []).map((x) => ({ kind: "item", label: x.name, icon: FolderKanban, onSelect: () => void navigate({ to: "/settings", search: { scope: `project:${x.id}` }, hash: LIMIT_MEMORY }) }));
  return (
    <div className="flex flex-col">
      <div className="flex min-h-16 items-center gap-3 px-4 py-3">
        <span aria-hidden className="grid size-8 shrink-0 place-items-center rounded-[9px] bg-accent/12 text-accent">
          <Gauge size={16} strokeWidth={2} />
        </span>
        <div className="min-w-0 flex-1">
          {q.isError ? (
            <p className="text-xs text-danger">Couldn't load what a build may use. {errorText(q.error)}</p>
          ) : !l ? (
            <div aria-busy className="flex flex-col gap-1.5">
              <Skeleton className="h-4 w-56" />
              <Skeleton className="h-3 w-40" />
            </div>
          ) : (
            <>
              <p className="relative flex flex-wrap gap-x-1 text-[13px] text-fg">
                <span>One build gets</span>
                <AnimatePresence initial={false} mode="popLayout">
                  <motion.span key={text} initial={{ opacity: 0, y: 6, filter: "blur(2px)" }} animate={{ opacity: 1, y: 0, filter: "blur(0px)" }} exit={{ opacity: 0, y: -6, filter: "blur(2px)" }} transition={spring} className="font-medium tabular">
                    {summary(l) ? `at most ${text}` : text}
                  </motion.span>
                </AnimatePresence>
              </p>
              <p className="mt-0.5 text-xs text-fg-subtle">{[machineText(l), l.microvm ? "Builds here run in microVMs, which get exactly this much." : ""].filter(Boolean).join(" ") || "How much this machine has is not known."}</p>
            </>
          )}
        </div>
        {(!at || at === "instance") && (
          <DropdownMenu
            align="end"
            entries={projects.length ? projects : [{ kind: "item", label: "No projects yet", disabled: "Create a project first", onSelect: () => {} }]}
            trigger={
              <Button size="xs" icon={FolderKanban} className="shrink-0">
                Set for a project…
              </Button>
            }
          />
        )}
      </div>
      {l?.problem && summary(l) && <Note tone="danger">Builds with a limit fail on this server: <SettingText text={l.problem} scope={scope} />.</Note>}
      {l?.problem && !summary(l) && <Note tone="warning">A limit would make builds fail on this server: <SettingText text={l.problem} scope={scope} />.</Note>}
      {LIMIT_KEYS.map((k) => (
        <LimitRow key={k} k={k} at={at} row={row} focus={focus} />
      ))}
      {/* Below the rows: above them, one that comes while a slider is dragged would move it from under the pointer. */}
      {!!l?.notes.length && (
        <div className="border-t border-line pt-3">
          {l.notes.map((n) => (
            <Note key={n} tone="warning">
              <SettingText text={n} scope={scope} />.
            </Note>
          ))}
        </div>
      )}
      <p className="flex gap-2 border-t border-line px-4 py-2.5 text-xs text-pretty text-fg-subtle">
        <Info size={13} aria-hidden className="mt-0.5 shrink-0" />
        GitHub Actions, GitLab CI and Forgejo build on machines of their own, so no limit from here counts for them.
      </p>
    </div>
  );
}

function Note({ tone, children }: { tone: "warning" | "danger"; children: ReactNode }) {
  return (
    <output className={cn("k-rise mx-4 mb-3 flex gap-2 rounded-md px-2.5 py-2 text-xs text-pretty", tone === "danger" ? "bg-danger/10 text-danger" : "bg-warning/10 text-warning")}>
      <TriangleAlert size={13} aria-hidden className="mt-0.5 shrink-0" />
      <p className="min-w-0 flex-1">{children}</p>
    </output>
  );
}

/** A limit's row where it can be set: the server's bounds only show for the whole server. */
function LimitRow({ k, at, row, focus }: { k: string; at?: Parameters<typeof allows>[1]; row: (def: SettingDef) => ReactNode; focus?: ReadonlySet<string> }) {
  const def = useSettingDef(k);
  if (!def || (at && !allows(def, at))) return null;
  return <div className={cn("border-t border-line transition-shadow duration-500", focus?.has(k) && ring)}>{row(def)}</div>;
}
