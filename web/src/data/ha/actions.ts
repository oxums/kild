// High availability in the palette, the canvas menus and the member rows
// (data.*, D360). A part of a group stands for its group here, so every one of
// these works from a member's card too.
import { ArrowRightLeft, Copy, Crown, ShieldCheck, Sparkles, Undo2 } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { canvasHandle } from "@/canvas/handle";
import { copyText } from "@/panel/CopyButton";
import { toast } from "@/ui/toast";
import { guessEngine } from "../logic";
import { cannotArrange, cannotPromote, cannotRevert, cannotSwitch, cannotSwitchTo } from "./ha-logic";
import { cachedHa, goBackToSingle, showAvailability, startHa, type Target } from "./ha-ops";
import { groupOf, isGroup } from "./parts";

const envOf = (c: ActionCtx) => c.envId ?? canvasHandle.get()?.envId ?? "";
const listOf = (c: ActionCtx) => queryClient.getQueryData<EnvironmentView>(qk.env(envOf(c)))?.resources ?? [];
/** The Postgres this is about: the target, or the database of the group it is in. */
const dbOf = (c: ActionCtx): Resource | undefined => {
  const all = listOf(c);
  const r = c.targets.length === 1 ? all.find((x) => x.id === c.targets[0]) : undefined;
  const db = r && all.find((x) => x.id === groupOf(r));
  return db?.kind === "database" && guessEngine(db) === "postgres" ? db : undefined;
};
const targetOf = (c: ActionCtx): Target => ({ envId: envOf(c), id: dbOf(c)!.id });
const stateOf = (c: ActionCtx) => cachedHa(dbOf(c)?.id ?? "");
/** The member it was asked on or for: one by id in the subject, or the target itself. */
const memberOf = (c: ActionCtx) => {
  const id = c.subject?.to ?? c.targets[0];
  const m = stateOf(c)?.members.find((x) => x.id === id);
  // The database is a member too, but on its card the question is about the group.
  return m && (c.subject?.to || id !== dbOf(c)?.id) ? m : undefined;
};

const need = (c: ActionCtx) => (dbOf(c) ? false : c.targets.length === 1 ? "Postgres only" : "Select a single database");
const needGroup = (c: ActionCtx) => need(c) || (isGroup(dbOf(c)) || stateOf(c)?.group ? false : "It is a single Postgres: make it highly available first");
const group = (c: ActionCtx) => !needGroup(c);
const quoted = (c: ActionCtx) => (dbOf(c) ? ` “${dbOf(c)!.name}”` : "");

function copyAddress(c: ActionCtx, which: "writeAddress" | "readAddress") {
  const address = stateOf(c)?.[which] || (which === "writeAddress" ? `${dbOf(c)!.internalHost}:5432` : "");
  if (!address) return showAvailability(targetOf(c)); // not read yet: it is there in a moment, with its own copy button
  return copyText(address, "the address").then((ok) => ok && toast({ title: "Address copied", description: address, tone: "success" }));
}

registerActions([
  {
    id: "data.availability",
    title: (c) => `Availability of${quoted(c) || " a database"}`,
    group: "Data",
    icon: ShieldCheck,
    keywords: ["high availability", "ha", "replica", "failover", "primary", "voters", "patroni", "cluster", "postgres"],
    when: (c) => !!dbOf(c),
    disabled: need,
    run: (c) => showAvailability(targetOf(c)),
  },
  {
    id: "data.ha_convert",
    title: (c) => (group(c) ? `Arrange${quoted(c)} again…` : `Make${quoted(c) || " a database"} highly available…`),
    group: "Data",
    icon: Sparkles,
    keywords: ["high availability", "ha", "replica", "failover", "cluster", "convert", "machines", "postgres"],
    when: (c) => !!dbOf(c),
    // Without its state yet the wizard opens, and says there what is in the way.
    disabled: (c) => need(c) || (stateOf(c) ? cannotArrange(stateOf(c)) : false),
    run: (c) => startHa(targetOf(c), "wizard"),
  },
  {
    id: "data.switchover",
    title: (c) => (memberOf(c) ? `Switch over to ${memberOf(c)!.name}…` : `Switch${quoted(c)} over…`),
    group: "Data",
    icon: ArrowRightLeft,
    keywords: ["primary", "replica", "failover", "high availability", "maintenance"],
    when: group,
    disabled: (c) => needGroup(c) || (memberOf(c) ? cannotSwitchTo(stateOf(c), memberOf(c)) : cannotSwitch(stateOf(c))),
    run: (c) => startHa(targetOf(c), "switchover", memberOf(c)?.id),
  },
  {
    id: "data.promote",
    title: (c) => (memberOf(c) ? `Promote ${memberOf(c)!.name}…` : `Promote a member of${quoted(c)}…`),
    group: "Data",
    icon: Crown,
    danger: true,
    keywords: ["primary", "failover", "high availability", "emergency", "down"],
    when: (c) => group(c) && !cannotPromote(stateOf(c)),
    disabled: (c) => needGroup(c) || cannotPromote(stateOf(c)),
    run: (c) => startHa(targetOf(c), "promote", memberOf(c)?.id),
  },
  {
    id: "data.copy_write",
    title: "Copy write address",
    group: "Data",
    icon: Copy,
    keywords: ["host", "primary", "connect", "address"],
    when: group,
    disabled: needGroup,
    run: (c) => copyAddress(c, "writeAddress"),
  },
  {
    id: "data.copy_read",
    title: "Copy read-only address",
    group: "Data",
    icon: Copy,
    keywords: ["host", "replica", "connect", "address", "read"],
    when: group,
    disabled: needGroup,
    run: (c) => copyAddress(c, "readAddress"),
  },
  {
    id: "data.ha_revert",
    title: "Go back to a single Postgres…",
    group: "Data",
    icon: Undo2,
    danger: true,
    keywords: ["revert", "undo", "high availability", "group", "single"],
    when: group,
    disabled: (c) => needGroup(c) || (stateOf(c) ? cannotRevert(stateOf(c)) : false),
    run: (c) => goBackToSingle(targetOf(c)),
  },
]);
