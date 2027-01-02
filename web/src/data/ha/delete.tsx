// What deleting a database takes with it when it is a high-availability group
// (D360): shown in the confirmation of the deploy that deletes it.
import type { ReactNode } from "react";
import type { EnvironmentView } from "@/api/types";
import { groupDeletion, type GroupDeletion } from "./parts";

const Names = ({ what, names }: { what: string; names: string[] }) =>
  names.length ? (
    <li className="flex gap-2">
      <span className="w-16 shrink-0 text-fg-subtle">{what}</span>
      <span className="min-w-0 break-words text-fg">{names.join(", ")}</span>
    </li>
  ) : null;

const One = ({ g }: { g: GroupDeletion }) => (
  <div className="rounded-md bg-surface-2 p-2.5 text-xs">
    <p className="font-medium text-fg">All of {g.name}'s group goes with it</p>
    <ul aria-label={`Deleted with ${g.name}`} className="mt-1.5 flex max-h-40 flex-col gap-1 overflow-y-auto">
      <Names what="Copies" names={g.members} />
      <Names what="Voters" names={g.voters} />
      <Names what="Volumes" names={g.volumes} />
    </ul>
    {g.keeps && <p className="mt-1.5 text-pretty">Only the volume {g.keeps} stays in the project, with the data of the last primary. Delete it by hand when you don't need it.</p>}
  </div>
);

/** `text` as it is, and under it what the groups among the draft's deletes take along. */
export function withGroups(text: string, v: EnvironmentView | undefined, only?: string[]): ReactNode {
  const ids = (v?.changeset?.changes ?? []).filter((c) => c.op === "delete" && (!only || only.includes(c.resourceId))).map((c) => c.resourceId);
  const groups = groupDeletion(v?.resources ?? [], ids);
  if (!groups.length) return text;
  return (
    <div className="flex flex-col gap-2.5">
      <p>{text}</p>
      {groups.map((g) => (
        <One key={g.name} g={g} />
      ))}
    </div>
  );
}
