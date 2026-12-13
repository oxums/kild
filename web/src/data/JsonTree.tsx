// A collapsible JSON tree: documents, nested cells, JSON in Redis strings.
// Levels deeper than ui.data.json_open_depth start closed; children render
// only when opened, so large documents stay cheap.
import { ChevronRight } from "lucide-react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useSetting } from "@/settings/store";

const isObj = (v: unknown): v is Record<string, unknown> | unknown[] => typeof v === "object" && v !== null;

export function JsonTree({ value, depth: start = 0, className }: { value: unknown; depth?: number; className?: string }) {
  const open = useSetting("ui.data.json_open_depth");
  return (
    <div className={cn("font-mono text-[11px] leading-[18px]", className)}>
      <Node value={value} depth={start} openDepth={open} />
    </div>
  );
}

function Node({ name, value, depth, openDepth }: { name?: string; value: unknown; depth: number; openDepth: number }) {
  const [open, setOpen] = useState(depth < openDepth);
  if (!isObj(value))
    return (
      <div className="flex min-w-0 gap-1.5 pl-4">
        {name !== undefined && <span className="shrink-0 text-fg-muted">{name}:</span>}
        <Scalar v={value} />
      </div>
    );
  const entries = Array.isArray(value) ? value.map((v, i) => [String(i), v] as const) : Object.entries(value);
  const [l, r] = Array.isArray(value) ? ["[", "]"] : ["{", "}"];
  return (
    <div className="min-w-0">
      <button
        type="button"
        onClick={() => setOpen(!open)}
        className="group flex w-full min-w-0 items-center gap-0.5 rounded-[3px] text-left hover:bg-white/[0.04]"
      >
        <ChevronRight
          aria-hidden
          size={12}
          className={cn("shrink-0 text-fg-subtle transition-transform duration-[calc(160ms*var(--k-dur,1))] ease-out", open && "rotate-90")}
        />
        {name !== undefined && <span className="shrink-0 text-fg-muted">{name}:</span>}
        <span className="text-fg-subtle">
          {l}
          {!open && <span className="px-1 text-fg-faint">{entries.length ? `${entries.length} ${Array.isArray(value) ? "items" : "keys"}` : ""}</span>}
          {!open && r}
        </span>
      </button>
      {open && (
        <div className="ml-[5px] border-l border-line pl-1.5">
          {entries.map(([k, v]) => (
            <Node key={k} name={k} value={v} depth={depth + 1} openDepth={openDepth} />
          ))}
          <div className="pl-1 text-fg-subtle">{r}</div>
        </div>
      )}
    </div>
  );
}

function Scalar({ v }: { v: unknown }) {
  if (v === null || v === undefined) return <span className="text-fg-faint italic">null</span>;
  if (typeof v === "number") return <span className="text-cpu tabular">{v}</span>;
  if (typeof v === "boolean") return <span className="text-ram">{String(v)}</span>;
  return <span className="break-all whitespace-pre-wrap text-net-in">“{String(v)}”</span>;
}
