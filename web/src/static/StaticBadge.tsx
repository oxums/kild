// The "Static" chip beside a static site's name on its canvas card.
import { Tip } from "@/ui/tooltip";

export function StaticBadge() {
  return (
    <Tip content="Static site: files served as they are, no container">
      <span className="inline-flex h-4 shrink-0 items-center rounded-full bg-accent/12 px-1.5 text-[10px] leading-none font-medium text-accent">Static</span>
    </Tip>
  );
}
