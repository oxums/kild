// The public address line of a service card (D75), above its status: the
// first applied web domain as a link (generated first: it is served at once),
// then a +N chip whose popover lists the others, each a link with a copy
// button. The line's height is reserved whether or not there is a domain, so
// a domain being applied never moves the card.
//
// A long host is cut at the end with a plain ellipsis (owner's choice: no
// split into subdomain and domain); the full URL is in the tooltip.
//
// Links are <a> and the chip a <button>: the canvas never starts a drag or a
// selection on them (engine/Surface INTERACTIVE). The popover is portaled, so
// its pointer and context-menu events are stopped before they bubble (through
// the React tree) into the canvas.
import { Popover } from "@base-ui/react/popover";
import { useQuery } from "@tanstack/react-query";
import { CircleCheck, CircleDashed, Clock3, Copy, ExternalLink } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type SyntheticEvent } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import { cn } from "@/lib/cn";
import { slugLabel } from "@/lib/dns";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { usePublishers } from "@/publishing/hooks";
import { wildcardCover } from "@/publishing/logic";
import { useSetting } from "@/settings/store";
import { openContextMenu } from "@/ui/context-menu";
import { Tip } from "@/ui/tooltip";
import { copyText } from "./ops";
import { openUrl, type CardLink } from "./domains";

const stop = (e: SyntheticEvent) => e.stopPropagation();

/**
 * Whether a custom domain still waits for its DNS record. `check` runs the
 * check (shared with Settings › Networking by query key); otherwise only a
 * result already in the cache counts, so cards never poll DNS on their own.
 */
function useWaiting(link: CardLink, cname: string, check: boolean): boolean | undefined {
  const poll = useSetting("ui.forms.domains.dns_poll");
  // One label under a publisher's wildcard: already answered, no DNS to wait for (D153).
  const pubs = usePublishers({});
  const covered = !!wildcardCover(pubs.publishers, link.host);
  const custom = link.kind === "custom" && !covered;
  const q = useQuery({
    queryKey: qk.domainDns(link.host, cname),
    queryFn: () => api.checkDomainDns(link.host, cname),
    enabled: check && custom && pubs.settled,
    refetchInterval: (x) => (x.state.data?.ready ? false : poll),
    retry: false,
  });
  if (!custom) return false;
  return q.data ? !q.data.ready : undefined;
}

const linkMenu = (l: CardLink) => [
  { kind: "item" as const, label: "Open URL", icon: ExternalLink, onSelect: () => openUrl(l.url) },
  { kind: "item" as const, label: "Copy URL", icon: Copy, onSelect: () => copyText(l.url, "URL") },
];

export function DomainLine({ links, name }: { links: CardLink[]; name: string }) {
  // Custom domains are served by the router, so their CNAME fallback is the router's base, as in the domains widget (D126).
  const base = useSetting("ui.forms.domains.base");
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const first = links[0];
  // Custom domains point their CNAME at the generated one, as Settings › Networking shows.
  const cname = links.find((l) => l.kind === "generated")?.host ?? `${slugLabel(name) || "app"}.${base}`;
  return (
    <div className="relative mt-1 flex h-4 min-w-0 items-center gap-1 pr-14 text-xs leading-4">
      <AnimatePresence initial={false} mode="popLayout">
        {first && (
          <motion.div
            key={first.host}
            className="flex min-w-0"
            initial={{ opacity: 0, y: reduce ? 0 : 4 }}
            animate={{ opacity: 1, y: 0 }}
            exit={{ opacity: 0, y: reduce ? 0 : -4, transition: { duration: 0.12 } }}
            transition={spring}
          >
            <HostLink link={first} cname={cname} />
          </motion.div>
        )}
      </AnimatePresence>
      <AnimatePresence initial={false}>
        {links.length > 1 && (
          <motion.span
            key="more"
            className="flex shrink-0"
            initial={{ opacity: 0, scale: reduce ? 1 : 0.6 }}
            animate={{ opacity: 1, scale: 1 }}
            exit={{ opacity: 0, scale: reduce ? 1 : 0.6, transition: { duration: 0.12 } }}
            transition={spring}
          >
            <More links={links} cname={cname} />
          </motion.span>
        )}
      </AnimatePresence>
    </div>
  );
}

/** The card's own link: cut at the end, the full URL in its tooltip; a custom domain known to wait for DNS is tinted. */
function HostLink({ link, cname }: { link: CardLink; cname: string }) {
  const waiting = useWaiting(link, cname, false);
  return (
    <Tip content={<span className="font-mono">{waiting ? `${link.url} · waiting for DNS` : link.url}</span>}>
      <a
        href={link.url}
        target="_blank"
        rel="noopener noreferrer"
        aria-label={`Open ${link.host} in a new tab`}
        className={cn(
          "k-ring block min-w-0 truncate rounded-xs underline-offset-2 transition-colors duration-150 hover:text-fg hover:underline",
          waiting ? "text-warning/80" : "text-fg-subtle",
        )}
        onClick={stop}
        // Keys on the link are the link's: Enter opens it, and canvas shortcuts (Backspace deletes) stay out.
        onKeyDown={stop}
      >
        {link.host}
      </a>
    </Tip>
  );
}

/** +N: hover (after the tooltip delay), click or keyboard focus lists every domain, the card's own first. */
function More({ links, cname }: { links: CardLink[]; cname: string }) {
  const [open, setOpen] = useState(false);
  const n = links.length - 1;
  const delay = useSetting("ui.feedback.tooltip_delay");
  return (
    <Popover.Root open={open} onOpenChange={setOpen}>
      <Popover.Trigger
        openOnHover
        delay={delay}
        closeDelay={120}
        aria-label={`${n} more ${n === 1 ? "domain" : "domains"}: show all ${links.length}`}
        // Keyboard focus opens it too (a mouse click toggles it as usual); Tab then moves into the list.
        onFocus={(e) => e.currentTarget.matches(":focus-visible") && setOpen(true)}
        className={cn(
          "k-ring h-4 shrink-0 cursor-default rounded-full bg-tint/[0.06] px-1.5 font-mono text-2xs leading-4 text-fg-muted tabular",
          "transition-[background-color,color,scale] duration-150 ease-out hover:bg-tint/[0.12] hover:text-fg active:scale-[0.94] data-popup-open:bg-tint/[0.12] data-popup-open:text-fg",
        )}
      >
        +{n}
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Positioner side="bottom" align="start" sideOffset={6} collisionPadding={12} className="z-50">
          <Popover.Popup
            initialFocus={false}
            onPointerDown={stop}
            onContextMenu={stop}
            className={cn(
              "w-max max-w-80 origin-(--transform-origin) rounded-md bg-overlay p-1 shadow-float outline-none backdrop-blur-xl",
              "transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)]",
              "data-starting-style:scale-[0.94] data-starting-style:opacity-0 data-ending-style:scale-[0.98] data-ending-style:opacity-0 data-ending-style:duration-[calc(100ms*var(--k-dur,1))]",
            )}
          >
            <ul aria-label="Domains">
              {links.map((l) => (
                <Row key={l.host} link={l} cname={cname} />
              ))}
            </ul>
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}

function Row({ link, cname }: { link: CardLink; cname: string }) {
  const waiting = useWaiting(link, cname, true);
  const bouncy = useSpring("bouncy");
  const status = waiting === undefined ? "Checking DNS…" : waiting ? "Waiting for DNS: Settings › Networking shows the record to create" : "Serving";
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: the row's link and copy button are the keyboard path
    <li
      className="group/row flex h-7 items-center gap-2 rounded-sm pr-0.5 pl-1.5 transition-colors duration-150 focus-within:bg-tint/[0.06] hover:bg-tint/[0.06]"
      onContextMenu={(e) => {
        e.stopPropagation();
        openContextMenu(e, linkMenu(link));
      }}
    >
      <Tip content={status}>
        <span className={cn("grid size-3.5 shrink-0 place-items-center transition-colors duration-200", waiting ? "text-warning" : waiting === false ? "text-live" : "text-fg-subtle")}>
          <AnimatePresence initial={false} mode="popLayout">
            <motion.span
              key={String(waiting)}
              className="grid place-items-center"
              initial={{ scale: 0.4, opacity: 0 }}
              animate={{ scale: 1, opacity: 1 }}
              exit={{ scale: 0.4, opacity: 0 }}
              transition={bouncy}
            >
              {waiting ? <Clock3 size={12} aria-label={status} /> : waiting === false ? <CircleCheck size={12} aria-label={status} /> : <CircleDashed size={12} aria-label={status} />}
            </motion.span>
          </AnimatePresence>
        </span>
      </Tip>
      <a
        href={link.url}
        target="_blank"
        rel="noopener noreferrer"
        title={link.url}
        className="k-ring min-w-0 flex-1 truncate rounded-xs font-mono text-2xs text-fg underline-offset-2 hover:underline"
      >
        {link.host}
      </a>
      <span className="flex shrink-0 opacity-60 transition-opacity duration-150 group-focus-within/row:opacity-100 group-hover/row:opacity-100">
        <CopyButton text={link.url} what="URL" />
      </span>
    </li>
  );
}
