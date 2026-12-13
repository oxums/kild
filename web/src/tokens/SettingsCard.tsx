// The API tokens entry on the Settings screen: a glance at your tokens and
// the way into /tokens. The ui.tokens.* settings list under it.
import { Link } from "@tanstack/react-router";
import { ChevronRight } from "lucide-react";
import { useSetting } from "@/settings/store";
import { buttonVariants } from "@/ui/button";
import { DAY, tokenState } from "./logic";
import { useNow } from "./parts";
import { useTokens } from "./queries";

export function TokensSettingsCard() {
  const list = useTokens().data;
  const warn = useSetting("ui.tokens.expiry_warn_days");
  const now = useNow();
  const active = list?.filter((t) => t.type !== "fed" && tokenState(t, now) === "active");
  const soon = active?.filter((t) => Date.parse(t.expiresAt) - now < warn * DAY);
  const stat = (v: string | undefined) => <span className="h-4 font-mono text-xs text-fg tabular">{v ?? ""}</span>;
  return (
    <div className="flex items-center gap-6 px-4 py-3">
      <div className="flex flex-col gap-0.5">
        <span className="text-2xs text-fg-subtle">Active tokens</span>
        {stat(active && String(active.length))}
      </div>
      <div className="flex flex-col gap-0.5">
        <span className="text-2xs text-fg-subtle">Expiring within {warn}d</span>
        <span className={soon?.length ? "text-warning" : undefined}>{stat(soon && String(soon.length))}</span>
      </div>
      <span className="flex-1" />
      <Link to="/tokens" className={buttonVariants({ size: "sm" })}>
        Tokens and trust rules <ChevronRight size={14} />
      </Link>
    </div>
  );
}
