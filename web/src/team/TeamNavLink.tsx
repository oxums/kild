// The way into /team from the Settings sidebar: a row styled like the group
// rows above it, pinned under the list.
import { Link } from "@tanstack/react-router";
import { ChevronRight, Users } from "lucide-react";

export function TeamNavLink() {
  return (
    <Link to="/team" className="k-ring group relative flex h-8 w-full shrink-0 items-center gap-2.5 rounded-sm px-2 text-[13px] text-fg-muted transition-[color,background-color,scale] duration-150 hover:bg-white/[0.04] hover:text-fg active:scale-[0.98]">
      <span className="grid size-5 place-items-center rounded-[6px] bg-surface-3 text-fg-muted">
        <Users size={12} strokeWidth={2} />
      </span>
      <span className="flex-1 truncate text-left">Team and access</span>
      <ChevronRight size={13} className="text-fg-subtle transition-transform duration-200 ease-out group-hover:translate-x-0.5" aria-hidden />
    </Link>
  );
}
