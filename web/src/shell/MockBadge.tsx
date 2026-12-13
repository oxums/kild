import { FlaskConical } from "lucide-react";
import { bootMode } from "@/app/boot";
import { Tip } from "@/ui/tooltip";

/** A quiet corner badge so nobody mistakes mock data for production. */
export function MockBadge() {
  if (bootMode() !== "mock") return null;
  return (
    <Tip content="The dashboard is running on in-browser mock data. Add ?mock=0 to the address to use the server." side="top">
      <button
        type="button"
        onClick={() => {
          const u = new URL(location.href);
          u.searchParams.set("mock", "0");
          location.href = u.toString();
        }}
        className="fixed bottom-3 left-3 z-40 flex h-6 items-center gap-1.5 rounded-full bg-surface-2/80 px-2.5 text-2xs text-fg-muted shadow-pop backdrop-blur transition-[color,transform] duration-150 ease-[var(--ease-out)] hover:text-fg active:scale-[0.97]"
      >
        <FlaskConical size={12} aria-hidden />
        Mock data
      </button>
    </Tip>
  );
}
