// "Not reachable" on a public port's row, and the popup a click opens: where
// the connection stops, and each way to fix it with its button. The row itself
// says the two words only.
//
// References: NN/g's error message guidelines and Google's "Format error
// messages to enhance readability" (say the cause, then concrete steps; short
// first, the long part one click away), Cloudflare's own error pages (you,
// Cloudflare, the host in one line, and which of them fails).
import { Popover } from "@base-ui/react/popover";
import { useNavigate } from "@tanstack/react-router";
import { Activity, Cable, CircleCheck, Clock3, Cloud, Server, Signpost, TriangleAlert, Users, X, type LucideIcon } from "lucide-react";
import { useEffect, type ReactNode } from "react";
import type { RoutePort } from "@/api/types";
import { cn } from "@/lib/cn";
import { popupClass } from "@/tcphttp/TcpAddresses";
import { plural } from "@/tcphttp/logic";
import { Button } from "@/ui/button";
import { Tip } from "@/ui/tooltip";
import { DocsLink } from "./common";
import { RowState } from "./DomainMeta";

/** The app's own state, which the name's problem would hide. */
const APP: Record<NonNullable<RoutePort["appState"]>, [LucideIcon, string, string]> = {
  listening: [CircleCheck, "text-live", "The port itself is open"],
  starting: [Clock3, "text-warning", "The app is still starting"],
  refusing: [TriangleAlert, "text-warning", "The app does not answer either"],
};

export function NotReachable({ at, name, port, open, onOpenChange, addresses, onTest, className }: {
  /** host:port, as people type it. */
  at: string;
  name: string;
  port: RoutePort;
  open: boolean;
  onOpenChange(open: boolean): void;
  /** TCP: its HTTP addresses. */
  addresses?: { made: number; blocked: string | false; open(): void };
  onTest?: () => void;
  className?: string;
}) {
  const navigate = useNavigate();
  // Fixed while it is open: the row says so, and it must not open again by itself the next time.
  useEffect(() => () => onOpenChange(false), []); // eslint-disable-line react-hooks/exhaustive-deps
  const go = (f: () => void) => () => {
    onOpenChange(false);
    f();
  };
  const [AppIcon, appTone, app] = APP[port.appState ?? "listening"];
  return (
    <Popover.Root open={open} onOpenChange={onOpenChange}>
      <RowState word="Not reachable" tone="problem" tip="Click to see why, and how to fix it." open={open} trigger={Popover.Trigger} className={className} />
      <Popover.Portal>
        <Popover.Positioner side="bottom" align="start" sideOffset={6} collisionPadding={12} className="z-50">
          <Popover.Popup className={popupClass}>
            <div className="flex flex-col gap-0.5">
              <Popover.Title className="font-display text-sm text-fg">Nobody can connect to this port</Popover.Title>
              <span className="truncate font-mono text-2xs text-fg-muted select-all" title={at}>
                {at}
              </span>
            </div>

            <div className="flex flex-col gap-2 rounded-sm bg-bg/60 px-3 py-2.5">
              <div className="flex items-start" aria-hidden>
                <Stop icon={Users} label="People" />
                <span className="mt-3.5 h-px flex-1 bg-line-strong" />
                <Stop icon={Cloud} label="Cloudflare" bad />
                <span className="relative mt-3.5 flex-1 border-t border-dashed border-danger/60">
                  <X size={14} className="absolute top-0 left-1/2 -translate-x-1/2 -translate-y-1/2 rounded-full bg-overlay p-px text-danger" />
                </span>
                <Stop icon={Server} label="This server" />
              </div>
              <Popover.Description className="text-pretty text-fg-muted">
                The name leads to Cloudflare, which passes on websites only and drops everything else.
              </Popover.Description>
            </div>

            <div className={cn(card, "flex shrink-0 flex-col divide-y divide-line/60")}>
              {addresses && (
                <Way
                  icon={Cable}
                  title={addresses.made ? "Use its HTTP address" : "Make an HTTP address"}
                  action={
                    <Tip content={addresses.blocked} disabled={!addresses.blocked || !!addresses.made}>
                      <span className="flex">
                        <Button size="xs" variant="primary" disabled={!!addresses.blocked && !addresses.made} onClick={go(addresses.open)}>
                          {addresses.made ? `Show ${plural(addresses.made, "address", "addresses")}` : "Make one"}
                        </Button>
                      </span>
                    </Tip>
                  }
                >
                  Works at once. People connect with Kild TCP.
                </Way>
              )}
              {port.nameShared ? (
                <Way
                  icon={Signpost}
                  title="Or give ports a name of their own"
                  action={
                    <Button size="xs" onClick={go(() => void navigate({ to: "/settings", hash: "ui.forms.domains.tcp_host" }))}>
                      Set the name
                    </Button>
                  }
                >
                  <Steps
                    steps={[
                      <>
                        In Cloudflare, add an <b>A</b> record for the new name with this server's IP address, proxy off (<b>DNS only</b>).
                      </>,
                      "Set that name in Kild.",
                      <>
                        Let port <b className="tabular">{port.port}</b> through your router or firewall.
                      </>,
                    ]}
                  />
                </Way>
              ) : (
                <Way icon={Signpost} title={addresses ? "Or point the name at this server" : "Point the name at this server"}>
                  <Steps
                    steps={[
                      <>
                        In Cloudflare, give <span className="font-mono text-fg [overflow-wrap:anywhere] select-all">{name}</span> an <b>A</b> record with this server's IP address, proxy off (<b>DNS only</b>).
                      </>,
                      <>
                        Let port <b className="tabular">{port.port}</b> through your router or firewall.
                      </>,
                    ]}
                  />
                </Way>
              )}
            </div>

            <div className="flex min-h-6 shrink-0 items-center gap-1.5 text-fg-muted">
              <AppIcon size={13} className={cn("shrink-0", appTone)} aria-hidden />
              <Tip content={port.appMessage} disabled={!port.appMessage}>
                <span className="min-w-0 flex-1 truncate">{app}</span>
              </Tip>
              <DocsLink href="/guides/tcp-over-https/#names-behind-cloudflare" />
              {onTest && (
                <Button size="xs" variant="ghost" icon={Activity} onClick={go(onTest)}>
                  Test
                </Button>
              )}
            </div>
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}

const card = "rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]";

/** One place on the way of a connection. */
function Stop({ icon: Icon, label, bad }: { icon: LucideIcon; label: string; bad?: boolean }) {
  return (
    <span className="flex w-16 flex-col items-center gap-1 text-2xs text-fg-muted">
      <span className={cn("grid size-7 place-items-center rounded-full", bad ? "bg-danger/12 text-danger" : "bg-tint/[0.08] text-fg")}>
        <Icon size={14} />
      </span>
      {label}
    </span>
  );
}

function Way({ icon: Icon, title, action, children }: { icon: LucideIcon; title: string; action?: ReactNode; children: ReactNode }) {
  return (
    <section className="grid grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-x-2 gap-y-1 p-2.5">
      <Icon size={14} className="text-fg-subtle" aria-hidden />
      <h4 className="font-medium text-fg">{title}</h4>
      <span className="flex min-h-6 items-center">{action}</span>
      <div className="col-span-2 col-start-2 leading-[18px] text-pretty text-fg-muted [&_b]:font-medium [&_b]:text-fg">{children}</div>
    </section>
  );
}

function Steps({ steps }: { steps: ReactNode[] }) {
  return (
    <ol className="flex flex-col gap-1">
      {steps.map((s, i) => (
        // oxlint-disable-next-line react/no-array-index-key -- a fixed list
        <li key={i} className="flex gap-2">
          <span className="w-2 shrink-0 text-fg-subtle tabular">{i + 1}</span>
          <span className="min-w-0">{s}</span>
        </li>
      ))}
    </ol>
  );
}
