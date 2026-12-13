// The audit log entry on the Settings screen (group audit.retention): the way
// into /audit. The audit.* settings list under it.
import { Link } from "@tanstack/react-router";
import { ChevronRight } from "lucide-react";
import { buttonVariants } from "@/ui/button";

export function AuditSettingsCard() {
  return (
    <div className="flex items-center gap-6 px-4 py-3">
      <p className="text-xs text-pretty text-fg-subtle">Who did what, from where, with before and after values. Append-only and hash-chained, so an edit outside Kild shows up.</p>
      <span className="flex-1" />
      <Link to="/audit" className={buttonVariants({ size: "sm" })}>
        Open the audit log <ChevronRight size={14} />
      </Link>
    </div>
  );
}
