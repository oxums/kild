// Settings › Status page › Subscriptions (D218, D284): who gets incident
// updates. Every subscription is confirmed by email first (double opt-in),
// every message carries a one-click unsubscribe (RFC 8058), and the list is
// for admins only: the public page never shows it. A subscriber whose mail
// bounces or whose webhook keeps failing is disabled with the reason, and can
// be re-enabled here (Atlassian Statuspage quarantines the same way:
// https://support.atlassian.com/jira-service-management-cloud/docs/subscribe-to-a-public-status-page-using-webhooks/).
import { useInfiniteQuery, useQueryClient } from "@tanstack/react-query";
import { CircleAlert, Copy, Mail, RotateCcw, Trash2, Webhook } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { call } from "@/imports/http";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";

export interface Subscriber {
  id: string;
  kind: "email" | "webhook";
  email: string;
  url?: string;
  state: "unconfirmed" | "active" | "disabled";
  disabledReason?: string;
  failures: number;
  createdAt: string;
  confirmedAt?: string;
  lastSentAt?: string;
}
interface SubscriberPage {
  items: Subscriber[];
  next?: string;
  blocker?: string;
}

const KEY = ["statuspage", "subscribers"] as const;
const STATE_LABEL: Record<Subscriber["state"], string> = { unconfirmed: "Waiting for confirmation", active: "Active", disabled: "Disabled" };

export function SubscribersSection({ on }: { on: boolean }) {
  const spring = useSpring("snappy");
  const qc = useQueryClient();
  const q = useInfiniteQuery({
    queryKey: KEY,
    queryFn: ({ pageParam }) => call<SubscriberPage>(`/v1/status-page/subscribers?limit=50${pageParam ? `&cursor=${encodeURIComponent(pageParam)}` : ""}`),
    initialPageParam: "",
    getNextPageParam: (p) => p.next || undefined,
    retry: false,
    enabled: on,
  });
  const refresh = () => void qc.invalidateQueries({ queryKey: KEY });
  const items = q.data?.pages.flatMap((p) => p.items) ?? [];
  const blocker = q.data?.pages[0]?.blocker;
  const active = items.filter((s) => s.state === "active").length;
  return (
    <div className="flex flex-col gap-1 px-2 pb-2">
      <AnimatePresence initial={false}>
        {blocker && (
          <motion.output
            key="blocker"
            initial={{ opacity: 0, height: 0 }}
            animate={{ opacity: 1, height: "auto" }}
            exit={{ opacity: 0, height: 0 }}
            transition={spring}
            className="block overflow-hidden"
          >
            <span className="mx-2 mb-1 flex items-start gap-2 rounded-sm bg-warning/10 px-2.5 py-2 text-xs text-fg-muted">
              <CircleAlert size={13} className="mt-px shrink-0 text-warning" aria-hidden />
              {blocker}
            </span>
          </motion.output>
        )}
      </AnimatePresence>
      {q.isPending && on ? (
        <div className="flex flex-col gap-1 px-2" aria-busy aria-label="Loading subscribers">
          <Skeleton className="h-9" />
          <Skeleton className="h-9" />
        </div>
      ) : (
        <ul className="flex flex-col gap-1">
          <AnimatePresence initial={false}>
            {items.map((s) => (
              <motion.li key={s.id} layout initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring}>
                <SubscriberRow s={s} onChanged={refresh} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}
      <p className="flex items-center gap-2 px-2 text-xs text-fg-subtle">
        <span className="flex-1">
          {q.error
            ? `Couldn't read the subscribers: ${errorText(q.error)}`
            : items.length
              ? `${active} active of ${items.length}${q.hasNextPage ? "+" : ""}. Only admins see this list.`
              : "Nobody has subscribed yet. Visitors subscribe from the page's Subscribe menu by email or webhook."}
        </span>
        {q.hasNextPage && (
          <Button size="xs" variant="ghost" onClick={() => q.fetchNextPage()}>
            Show more
          </Button>
        )}
      </p>
    </div>
  );
}

function SubscriberRow({ s, onChanged }: { s: Subscriber; onChanged(): void }) {
  const address = s.kind === "webhook" ? (s.url ?? s.email) : s.email;
  const enable = async () => {
    try {
      await call(`/v1/status-page/subscribers/${encodeURIComponent(s.id)}/enable`, { method: "POST" });
      onChanged();
      toast({ tone: "success", title: "Re-enabled", description: `${address} gets the next update.` });
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't re-enable", description: errorText(e) });
    }
  };
  const remove = async () => {
    const ok = await confirm({ title: `Remove ${address}?`, body: "They get no more updates and are not told. They can subscribe again from the page.", confirmLabel: "Remove", danger: true });
    if (!ok) return;
    try {
      await call(`/v1/status-page/subscribers/${encodeURIComponent(s.id)}`, { method: "DELETE" });
      onChanged();
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't remove the subscriber", description: errorText(e) });
    }
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: s.kind === "webhook" ? "Copy URL" : "Copy address", icon: Copy, onSelect: () => void copy(address, "the address") },
    ...(s.kind === "webhook" ? [{ kind: "item" as const, label: "Copy contact email", icon: Mail, onSelect: () => void copy(s.email, "the email") }] : []),
    { kind: "item", label: "Re-enable", icon: RotateCcw, disabled: s.state === "disabled" ? false : "Only a disabled subscriber can be re-enabled", onSelect: () => void enable() },
    { kind: "separator" },
    { kind: "item", label: "Remove…", icon: Trash2, danger: true, onSelect: () => void remove() },
  ]);
  const Icon = s.kind === "webhook" ? Webhook : Mail;
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; its actions are buttons too
    <div onContextMenu={menu} className="group flex min-h-9 items-center gap-2.5 rounded-sm px-2 text-[13px] transition-colors duration-150 hover:bg-tint/[0.04]">
      <Icon size={13} className={cn("shrink-0", s.state === "active" ? "text-fg-muted" : s.state === "disabled" ? "text-danger" : "text-fg-faint")} aria-hidden />
      <span className={cn("min-w-0 flex-1 truncate", s.state === "active" ? "text-fg" : "text-fg-muted")} title={s.disabledReason}>
        {address}
      </span>
      <span className="shrink-0 text-xs text-fg-subtle" title={s.disabledReason}>
        {s.state === "active" && s.lastSentAt ? `Last update ${ago(s.lastSentAt)}` : STATE_LABEL[s.state]}
      </span>
      <span className="flex shrink-0 gap-1 opacity-0 transition-opacity duration-150 group-focus-within:opacity-100 group-hover:opacity-100">
        {s.state === "disabled" && (
          <Button size="xs" variant="ghost" icon={RotateCcw} onClick={enable}>
            Re-enable
          </Button>
        )}
        <Button size="xs" variant="ghost" icon={Trash2} onClick={remove} aria-label={`Remove ${address}`} />
      </span>
    </div>
  );
}
