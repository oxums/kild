// What a machine is for (D413): running services, building images, or both. The
// same three choices on the machine's own page and in Add a node; the menu has
// them as well. What somebody has to know first, such as that a machine that builds
// sees the source code and the secrets, is asked in the server's words, and the
// choice springs back when the answer is no.
//
// Research: the build servers of Coolify and Dokploy (a machine is marked as one and
// builds for the others). Here it is one choice with a line on what each means, as a
// machine can also be both. Option cards and native radios as in ./AddNodeSheet.
// On the machine's page a choice counts at once, so there the arrow keys only walk,
// and Space or Enter picks, as with radios in a toolbar:
// https://www.w3.org/WAI/ARIA/apg/patterns/radio/
import { useId, useState, type KeyboardEvent } from "react";
import { cn } from "@/lib/cn";
import { Choice } from "@/ui/choice";
import type { Node, Role } from "./api";
import { ROLES } from "./logic";
import * as ops from "./ops";

const STEPS: Record<string, number> = { ArrowDown: 1, ArrowRight: 1, ArrowUp: -1, ArrowLeft: -1 };

function walk(e: KeyboardEvent<HTMLElement>) {
  const all = [...e.currentTarget.querySelectorAll("input")];
  const at = all.indexOf(e.target as HTMLInputElement);
  const step = STEPS[e.key];
  if (!step && e.key !== "Enter") return;
  e.preventDefault();
  if (step) all[(at + step + all.length) % all.length]!.focus();
  else all[at]!.click();
}

export function Roles({ on, server, className, inert, atOnce, onPick }: { on: Node["role"]; server?: boolean; className?: string; inert?: boolean; /** Picking one takes effect at once. */ atOnce?: boolean; onPick(role: Role): void }) {
  const group = useId();
  return (
    <div role="radiogroup" tabIndex={-1} aria-label="What it is for" className={cn("grid gap-2 transition-opacity duration-200", inert && "opacity-40", className)} inert={inert} onKeyDown={atOnce ? walk : undefined}>
      {ROLES.map((r) => (
        <Choice key={r.role} group={group} on={on === r.role} title={r.title} text={server ? r.server : r.text} onPick={() => onPick(r.role)} />
      ))}
    </div>
  );
}

export function Purpose({ n }: { n: Node }) {
  /** What was just clicked: it shows at once, also while the question is open. */
  const [picked, setPicked] = useState<Role>();
  const pick = async (role: Role) => {
    if (picked) return;
    setPicked(role);
    await ops.setRole(n, role);
    setPicked(undefined);
  };
  return <Roles atOnce on={picked ?? n.role} server={n.server} onPick={(role) => void pick(role)} />;
}
