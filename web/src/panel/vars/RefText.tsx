// A variable value for reading: references become chips in their service's
// colour; hovering one shows what it resolves to (sealed parts masked).
// Unknown references and cycles are red with the reason.
import { TriangleAlert } from "lucide-react";
import type { ID } from "@/api/types";
import { useSetting } from "@/settings/store";
import { Tip } from "@/ui/tooltip";
import { useBrandColors } from "@/canvas/brand";
import { refColor, wash } from "./colors";
import { analyze, problemsOf, type CatalogIndex } from "./refs";
import "./vars.css";

export function RefText({ value, idx, selfId, selfKey }: { value: string; idx: CatalogIndex | null; selfId: ID; selfKey?: string }) {
  const on = useSetting("ui.vars.highlight");
  const depth = useSetting("ui.vars.preview_depth");
  const color = useBrandColors();
  if (!on || !idx || !value.includes("${{")) return <>{value}</>;
  return (
    <>
      {analyze(idx, selfId, value, selfKey, depth).map((a) => {
        if (a.token.kind === "text") return <span key={a.token.start}>{a.token.text}</span>;
        const c = refColor(a, selfId, color);
        const label = a.token.raw.slice(3, -2).trim();
        return (
          <Tip
            key={a.token.start}
            content={
              <span className="flex max-w-80 flex-col gap-0.5">
                {a.problem ? <span className="text-danger">{a.problem}</span> : <span className="text-fg-subtle">{a.target?.key.description ?? (a.token.kind === "fn" ? "Template function" : "Reference")}</span>}
                {a.preview !== undefined && <span className="font-mono break-all text-fg">{a.preview || "empty"}</span>}
              </span>
            }
          >
            <span
              className={`mx-px inline-flex h-4 items-center gap-1 rounded-[4px] px-1 align-middle text-[11px] leading-none ${a.problem ? "underline decoration-wavy decoration-1 underline-offset-2" : ""}`}
              style={{ color: c, background: wash(c), textDecorationColor: a.problem ? c : undefined }}
            >
              <span className="size-1 shrink-0 rounded-full" style={{ background: c }} />
              {label}
            </span>
          </Tip>
        );
      })}
    </>
  );
}

/** A small always-visible warning for values with unknown references or cycles. */
export function RefProblems({ value, idx, selfId, selfKey }: { value: string | undefined; idx: CatalogIndex | null; selfId: ID; selfKey?: string }) {
  if (!idx || !value?.includes("${{")) return null;
  const problems = problemsOf(analyze(idx, selfId, value, selfKey, 1));
  if (!problems.length) return null;
  return (
    <Tip content={<span className="flex flex-col gap-0.5">{problems.map((p) => <span key={p}>{p}</span>)}</span>}>
      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- an icon with a spoken label */}
      <span role="img" aria-label={problems.join(". ")} className="k-ref-pop grid size-6 shrink-0 place-items-center text-danger">
        <TriangleAlert size={13} />
      </span>
    </Tip>
  );
}
