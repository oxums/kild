// The Data entries the canvas adds to a database node's context menu (D32):
// Open data and Query first, then Pooling and Extensions for Postgres. Every
// entry is also in the palette and the panel's Data tab.
import { actionItem } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import type { MenuEntry } from "@/ui/menu-types";
import { guessEngine } from "./logic";

/** Entries for canvas id `id` (followed by a separator); empty unless it's a database. */
export function dataMenu(envId: string, id: string): MenuEntry[] {
  const r = queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources.find((x) => x.id === id);
  if (r?.kind !== "database") return [];
  const t = { targets: [id], envId };
  const pg = guessEngine(r) === "postgres";
  return [
    actionItem("data.open", t, "Open data"),
    actionItem("data.query", t, "Query…"),
    ...(pg ? [actionItem("data.pooling", t, "Pooling…"), actionItem("data.extensions", t, "Extensions…")] : []),
    { kind: "separator" },
  ];
}
