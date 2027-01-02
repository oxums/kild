// What the delete confirmation adds for machines: their disks are kept for a
// while (vm.delete_grace), so a machine deleted by mistake can come back.
import type { EnvironmentView } from "@/api/types";

/** Deleted machines among the draft's changes (`only`: of these resources), by name; " " first, "" for none. */
export function machinesKept(v: EnvironmentView | undefined, only?: string[]): string {
  const names = (v?.changeset?.changes ?? []).filter((c) => c.op === "delete" && (!only || only.includes(c.resourceId)) && (c.before as { kind?: string } | undefined)?.kind === "vm").map((c) => c.resourceName);
  if (!names.length) return "";
  return ` The ${names.length === 1 ? "disk" : "disks"} of ${names.join(", ")} ${names.length === 1 ? "is" : "are"} the exception: kept for as long as vm.delete_grace says (7 days by default), and History › Revert brings the machine back with it.`;
}
