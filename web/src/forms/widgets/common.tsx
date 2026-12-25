// Small pieces shared by SchemaForm widgets: schema icons, docs links, the
// collapsible section header.
//
// Sections follow progressive disclosure (Nielsen Norman Group,
// "Progressive Disclosure", 2006): every section is one scannable header row
// (icon, title, one-line description, Docs) and folds away; fields that only
// matter after a choice (x-ui.showIf) appear when it is made.
import { ArrowUpRight, ChevronRight } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import type { Icon, SchemaGroupMeta } from "@/api/types";
import { NodeIcon } from "@/canvas/NodeIcon";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";

/** x-ui.icon: "svgl:github" for a brand tile, else a Lucide name ("git-branch" or "GitBranch"). */
export function iconOf(name: string | undefined): Icon | undefined {
  if (!name) return undefined;
  return name.startsWith("svgl:") ? { kind: "svgl", value: name.slice(5) } : { kind: "lucide", value: name };
}

export function SchemaIcon({ name, size = 14, className }: { name?: string; size?: number; className?: string }) {
  const icon = iconOf(name);
  return icon ? <NodeIcon icon={icon} name={name!} size={size} className={className} /> : null;
}

/** Absolute links pass through; relative ones resolve against ui.docs.base_url. */
export function useDocsHref(path: string | undefined): string | undefined {
  const base = useSetting("ui.docs.base_url");
  if (!path) return undefined;
  if (/^[a-z]+:\/\//i.test(path)) return path;
  try {
    return new URL(path, base).toString();
  } catch {
    return undefined;
  }
}

export function DocsLink({ href: path, children = "Docs", className }: { href?: string; children?: ReactNode; className?: string }) {
  const href = useDocsHref(path);
  if (!href) return null;
  return (
    <a
      href={href}
      target="_blank"
      rel="noreferrer"
      onClick={(e) => e.stopPropagation()}
      className={cn(
        "inline-flex items-center gap-0.5 whitespace-nowrap text-fg-muted underline decoration-fg-faint underline-offset-2 transition-colors duration-150 hover:text-fg hover:decoration-fg-subtle",
        className,
      )}
    >
      {children}
      <ArrowUpRight size={11} aria-hidden />
    </a>
  );
}

const STORE = "kild.forms.sections";

function stored(): Record<string, boolean> {
  try {
    return JSON.parse(localStorage.getItem(STORE) ?? "{}") as Record<string, boolean>;
  } catch {
    return {};
  }
}

/** Open or folded: what you left it at (ui.forms.sections.remember), else folded if ui.forms.sections.collapsed or the schema says so. */
export function initialOpen(name: string, meta: SchemaGroupMeta, folded: string, remembered: Record<string, boolean>, remember: boolean): boolean {
  if (remember && typeof remembered[name] === "boolean") return remembered[name];
  const names = folded.split(",").map((n) => n.trim().toLowerCase());
  return !(meta.collapsed || names.includes(name.toLowerCase()));
}

function useSectionOpen(name: string, meta: SchemaGroupMeta) {
  const remember = useSetting("ui.forms.sections.remember");
  const folded = useSetting("ui.forms.sections.collapsed");
  const [open, setOpen] = useState(() => initialOpen(name, meta, folded, stored(), remember));
  const toggle = () =>
    setOpen((o) => {
      if (remember) localStorage.setItem(STORE, JSON.stringify({ ...stored(), [name]: !o }));
      return !o;
    });
  return [open, toggle] as const;
}

/**
 * A collapsible form section. Folded: one row with the icon, title, chevron and (ui.forms.sections.summary)
 * the main values. Open: the description and Docs link slide in with the fields.
 */
export function Section({
  name,
  meta,
  summary,
  hasErrors,
  forceOpen,
  children,
}: {
  name: string;
  meta: SchemaGroupMeta;
  summary?: string;
  hasErrors?: boolean;
  /** Open while a link points at a field inside. */
  forceOpen?: boolean;
  children: ReactNode;
}) {
  const [open, toggle] = useSectionOpen(name, meta);
  const showSummary = useSetting("ui.forms.sections.summary");
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const shown = open || !!hasErrors || !!forceOpen;
  const id = `k-sec-${name.replace(/\W+/g, "-").toLowerCase()}`;
  return (
    <section aria-labelledby={`${id}-h`} className="flex flex-col">
      <button
        type="button"
        id={`${id}-h`}
        aria-expanded={shown}
        aria-controls={id}
        onClick={toggle}
        className="group/sec flex h-8 min-w-0 items-center gap-2.5 rounded-md pr-1.5 pl-1 text-left outline-none transition-[background-color,scale] duration-150 ease-out hover:bg-tint/[0.05] active:scale-[0.99] k-ring"
      >
        {/* concentric: the row's radius (md) = this radius (sm) + the 4px inset around it */}
        <span className="grid size-6 shrink-0 place-items-center rounded-sm bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
          <SchemaIcon name={meta.icon ?? "sliders-horizontal"} size={13} />
        </span>
        <span className="shrink-0 text-[13px] font-medium text-fg">{name}</span>
        <ChevronRight
          size={13}
          aria-hidden
          className={cn(
            "shrink-0 text-fg-subtle transition-[rotate,color] duration-[calc(240ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.4,0.64,1)] group-hover/sec:text-fg-muted",
            shown && "rotate-90",
          )}
        />
        {hasErrors && <span className="size-1.5 shrink-0 rounded-full bg-danger" aria-label="Has errors" />}
        <span
          aria-hidden={shown}
          className={cn(
            "ml-auto min-w-0 truncate font-mono text-2xs text-fg-subtle transition-[opacity] duration-150 ease-out",
            (shown || !showSummary || !summary) && "opacity-0",
          )}
        >
          {summary}
        </span>
      </button>
      <AnimatePresence initial={false}>
        {shown && (
          <motion.div
            key="body"
            id={id}
            initial={{ height: 0, opacity: 0, y: reduce ? 0 : -4 }}
            animate={{ height: "auto", opacity: 1, y: 0 }}
            exit={{ height: 0, opacity: 0, y: reduce ? 0 : -4 }}
            transition={spring}
            className="overflow-hidden"
          >
            <div className="flex flex-col gap-1 pr-px pl-[38px]">
              {(meta.description || meta.docs) && (
                <p className="mt-0.5 mb-2.5 text-2xs leading-4 text-fg-subtle">
                  {meta.description} <DocsLink href={meta.docs} />
                </p>
              )}
              {children}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </section>
  );
}

/** Height-animated presence for fields revealed by x-ui.showIf. */
export function Reveal({ show, children }: { show: boolean; children: ReactNode }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <AnimatePresence initial={false}>
      {show && (
        <motion.div
          initial={{ height: 0, opacity: 0, scale: reduce ? 1 : 0.98 }}
          animate={{ height: "auto", opacity: 1, scale: 1 }}
          exit={{ height: 0, opacity: 0, scale: reduce ? 1 : 0.98 }}
          transition={spring}
          style={{ transformOrigin: "top center" }}
          className="overflow-hidden"
        >
          {children}
        </motion.div>
      )}
    </AnimatePresence>
  );
}
