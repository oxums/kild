// "HA" on the card of a database that is a group (D360), for all the cards of
// its parts that are not drawn. Amber with a word in the tooltip while it is
// not well, so nobody has to open it to know. A click opens the section.
import { Crown } from "lucide-react";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";
import { StateDot } from "@/nodes/parts";
import { toneText } from "@/ui/status";
import { Tip } from "@/ui/tooltip";
import { healthTone, isWell, primaryOf } from "./ha-logic";
import { showAvailability, useHa } from "./ha-ops";

/** The status line of a group's card. Not well: the group's, because the database's own container can be down while another member serves, or run while nobody takes writes. */
export function HaStatus({ envId, id, children }: { envId: string; id: string; children: ReactNode }) {
  const s = useHa({ envId, id }).data;
  if (!s || isWell(s)) return children;
  const tone = healthTone[s.health ?? ""];
  return (
    <span title={s.detail} className={cn("k-rise flex min-w-0 items-center gap-1.5 text-xs", toneText[tone])}>
      <StateDot tone={tone} />
      <span className="truncate">{s.headline}</span>
    </span>
  );
}

export function HaBadge({ envId, id }: { envId: string; id: string }) {
  const s = useHa({ envId, id }).data;
  const well = isWell(s);
  const primary = primaryOf(s)?.name;
  const words = !s?.headline ? "High availability" : well && primary ? `${s.headline}. ${primary} is the primary` : s.headline;
  return (
    <Tip content={words}>
      <button
        type="button"
        aria-label={`High availability: ${words}`}
        data-nodrag
        onClick={(e) => {
          e.stopPropagation();
          showAvailability({ envId, id });
        }}
        onDoubleClick={(e) => e.stopPropagation()}
        className={cn(
          "k-ring inline-flex h-4 shrink-0 items-center gap-0.5 rounded-full px-1.5 text-[10px] leading-none font-medium outline-none transition-[background-color,color,scale] duration-200 ease-out active:scale-95",
          well ? "bg-accent/12 text-accent hover:bg-accent/20" : "bg-warning/14 text-warning hover:bg-warning/22",
        )}
      >
        <Crown size={9} strokeWidth={2.4} aria-hidden />
        HA
      </button>
    </Tip>
  );
}
