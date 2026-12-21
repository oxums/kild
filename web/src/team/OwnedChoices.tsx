// The delete-user confirmation's "also delete" rows (D309): one checkbox per
// kind of data the person owns, checked by default, with a Deleted/Kept word
// that swaps on the spring in a cell sized for the wider word, so nothing
// moves. The choice is written into `choice`, which the caller reads once the
// dialog resolves.
import { useState } from "react";
import { Checkbox } from "@/envs/parts";
import { SwapLabel } from "@/ui/swap-label";
import type { OwnedRow } from "./logic";

export type OwnedChoice = Record<OwnedRow["key"], boolean>;

export function OwnedChoices({ rows, choice }: { rows: OwnedRow[]; choice: OwnedChoice }) {
  const [on, setOn] = useState<OwnedChoice>({ ...choice });
  if (!rows.length) return null;
  return (
    <div className="-mx-2 mt-1 flex flex-col">
      {rows.map((r) => (
        <label key={r.key} className="flex h-9 cursor-default items-center gap-2.5 rounded-sm px-2 text-[13px] hover:bg-surface-2">
          <Checkbox
            checked={on[r.key]}
            label={r.label}
            onChange={(v) => {
              choice[r.key] = v;
              setOn((o) => ({ ...o, [r.key]: v }));
            }}
          />
          <span className="min-w-0 flex-1 truncate text-fg">
            {r.label}
            {r.count != null && <span className="text-fg-muted tabular-nums"> ({r.count})</span>}
          </span>
          <span className="text-2xs font-medium">
            <SwapLabel active={on[r.key] ? "del" : "keep"} items={{ del: <span className="text-danger">Deleted</span>, keep: <span className="text-fg-muted">Kept</span> }} />
          </span>
        </label>
      ))}
    </div>
  );
}
