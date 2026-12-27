// "Make an HTTP address" on a public TCP port's row, and its popover: the
// addresses that carry the port over HTTPS, who gets in, and where to get
// kild-tcp. Everything here takes effect at once, like share links.
//
// References: Cloudflare Access for arbitrary TCP (the address, one command,
// the sign-in opens in the browser), PlanetScale's connection passwords (named
// after who they are for, each deleted on its own), Railway's TCP proxy (it
// lives on the port's row in Networking), MDN on getHighEntropyValues (the
// architecture is a hint only some browsers give), Apple's HIG on popovers ("a
// small amount of information") and progressive disclosure (NN/g): each line is
// a few words, and the sentence behind it is its tooltip (Say).
import { Popover } from "@base-ui/react/popover";
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Cable, ChevronDown, ChevronRight, Download, Ellipsis, Link2, LockKeyhole, Terminal, TriangleAlert, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useRef, useState, type ReactNode, type RefObject } from "react";
import { accessApi, accessKey, useAccessLive, useDefaultsLive } from "@/access/api";
import { projectsQuery, useEnvironmentView } from "@/api/queries";
import { openUrl } from "@/canvas/domains";
import { ErrorNote } from "@/envs/parts";
import type { TcpAddressView } from "@/gen/api/types.gen";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { usePanel } from "@/panel/panel-store";
import { Button, buttonVariants, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { Input } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { SwapLabel } from "@/ui/swap-label";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { tcpHttpApi, tcpKey, tcpListQuery, type useTcpAddresses } from "./api";
import { detectPlatform, guessPlatform, platformLabel, plural, shortUrl, usageLine } from "./logic";
import { addressMenu, makeAddress, revokeAddress, saveNote, switchAddress } from "./ops";

const popupClass = cn(
  "k-no-ring flex max-h-(--available-height) w-[min(400px,calc(100vw-24px))] origin-(--transform-origin) flex-col gap-3 overflow-y-auto overscroll-contain rounded-lg bg-overlay p-3 text-xs shadow-float outline-none backdrop-blur-xl",
  "transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)]",
  "data-starting-style:scale-[0.96] data-starting-style:opacity-0 data-ending-style:scale-[0.98] data-ending-style:opacity-0 data-ending-style:duration-[calc(120ms*var(--k-dur,1))]",
);
const card = "rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]";
const link = "k-ring rounded-xs text-fg underline decoration-line-strong underline-offset-2 outline-none transition-colors duration-150 hover:decoration-fg";

/** A few words; the whole sentence on hover, and for screen readers. */
function Say({ children, more, className }: { children: ReactNode; more: string; className?: string }) {
  return (
    <Tip content={more}>
      <span className={cn("min-w-0 truncate", className)}>
        {children}
        <span className="sr-only">. {more}</span>
      </span>
    </Tip>
  );
}

interface Closing {
  closed: boolean;
  /** That is only staged: the running deployment still has it the other way. */
  staged: boolean;
  at: string;
  readOnly: string | false;
  set(on: boolean): Promise<void>;
}

interface Props {
  envId?: string;
  resourceId?: string;
  /** The row's public port; undefined: `query.list` are addresses of ports this service no longer has. */
  publicPort?: number;
  /** This port's addresses. */
  query: ReturnType<typeof useTcpAddresses>;
  /** Why the port can't get an address yet. */
  blocked?: string | false;
  /** The public port itself: closed or not in your draft, its host:port, and the change (it asks first). */
  closing?: Closing;
  open: boolean;
  onOpenChange(open: boolean): void;
  children?: ReactNode;
}

export function TcpAddresses({ query, blocked = false, open, onOpenChange, children, ...p }: Props) {
  const id = useId();
  const n = query.list.length;
  const off = !!blocked && !n;
  // Set while a confirmation is up: it sits outside this popover, which must not close under it.
  const held = useRef(false);
  const create = useRef<HTMLButtonElement>(null);
  const inMenu = (t: EventTarget | null | undefined) => t instanceof Element && !!t.closest("[data-k-menu]");
  return (
    <Popover.Root
      open={open}
      triggerId={id}
      onOpenChange={(o, d) => {
        if (o ? off : held.current || inMenu(d.event.target) || inMenu((d.event as FocusEvent).relatedTarget) || inMenu(document.activeElement)) return d.cancel();
        onOpenChange(o);
      }}
    >
      <Tip content={blocked} disabled={!off}>
        <span className="flex shrink-0">
          <Popover.Trigger
            id={id}
            aria-disabled={off || undefined}
            aria-label={off ? `Make an HTTP address (${blocked})` : undefined}
            className={cn(
              "k-ring relative flex items-center gap-1 rounded-xs text-fg-muted outline-none transition-[color,opacity,scale] duration-150 ease-out before:absolute before:-inset-x-1 before:-inset-y-1",
              off ? "cursor-not-allowed text-fg-subtle opacity-60" : "hover:text-fg aria-expanded:text-fg active:scale-[0.97]",
            )}
          >
            {children ? (
              <>
                <Cable size={11} aria-hidden />
                {children}
              </>
            ) : (
              // Both labels share one cell, so the count arriving moves nothing. The icon is part of each: the shorter one leaves its free room outside, not between the two.
              <SwapLabel
                align="[justify-items:var(--aside)]"
                active={n ? "some" : "none"}
                items={{
                  none: (
                    <>
                      <Cable size={11} aria-hidden />
                      Make an HTTP address
                    </>
                  ),
                  some: (
                    <>
                      <Cable size={11} aria-hidden />
                      <span className="tabular">{plural(n, "HTTP address", "HTTP addresses")}</span>
                    </>
                  ),
                }}
              />
            )}
          </Popover.Trigger>
        </span>
      </Tip>
      <Popover.Portal>
        <Popover.Positioner side="bottom" align="end" sideOffset={6} collisionPadding={12} className="z-50">
          {/* The one-click case: with no address yet, Enter makes it. */}
          <Popover.Popup initialFocus={() => (n || create.current?.disabled ? true : (create.current ?? true))} className={popupClass}>
            {p.envId && p.resourceId && (
              <Body
                {...p}
                envId={p.envId}
                resourceId={p.resourceId}
                query={query}
                blocked={blocked}
                createRef={create}
                close={() => onOpenChange(false)}
                hold={async (f) => {
                  held.current = true;
                  await f().finally(() => (held.current = false));
                }}
              />
            )}
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}

interface BodyProps {
  envId: string;
  resourceId: string;
  publicPort?: number;
  query: Props["query"];
  blocked: string | false;
  closing?: Closing;
  createRef: RefObject<HTMLButtonElement | null>;
  close(): void;
  hold(f: () => Promise<void>): Promise<void>;
}

function Body({ envId, resourceId, publicPort, query, blocked, closing, createRef, close, hold }: BodyProps) {
  const { list } = query;
  const view = useEnvironmentView(envId).data;
  const r = view?.resources.find((x) => x.id === resourceId);
  const name = r?.name ?? "this service";
  const access = useQuery({ queryKey: accessKey.view(resourceId), queryFn: () => accessApi.view(resourceId) }).data;
  const projectId = view?.environment.projectId;
  const workspaceId = useQuery({ ...projectsQuery, select: (d) => d.projects.find((p) => p.id === projectId)?.workspaceId }).data;
  useAccessLive(envId);
  useDefaultsLive(projectId, workspaceId);
  useQuery(tcpListQuery(envId)); // reads the list again on opening: a default policy may have changed while closed
  const readOnly = access && !access.canDeploy ? "You need deploy rights on this environment to change its addresses. Ask a project admin." : false;
  const [shown, setShown] = useState<string | null>(() => (list.length === 1 ? list[0]!.id : null));
  const [noting, setNoting] = useState<string | null>(null);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const refusing = list.some((a) => !a.serving);

  return (
    <>
      <div className="flex min-h-6 items-center gap-2">
        <Popover.Title className="min-w-0 flex-1 truncate font-display text-sm text-fg">
          {publicPort ? (
            <>
              HTTP addresses{" "}
              <span className="ml-0.5 text-fg-subtle tabular">
                <span className="sr-only">for </span>port {publicPort}
              </span>
            </>
          ) : (
            "HTTP addresses of removed ports"
          )}
        </Popover.Title>
        <Popover.Description className="sr-only">
          {publicPort ? "Carries this port over HTTPS, for networks where only HTTPS gets out. People open it on their own machine with Kild TCP." : `${name} no longer lists these ports. Revoke the addresses you don't need.`}
        </Popover.Description>
        <AccessChip
          name={name}
          // Before the first address only "public" is certain: the policy may be there and not enforced.
          signIn={list[0]?.signIn ?? (access && !access.policy.protected ? false : undefined)}
          own={r?.kind !== "function"}
          projectId={projectId}
          close={close}
        />
      </div>

      {refusing && (
        <p className="flex items-start gap-1.5 text-2xs leading-4 text-pretty text-warning">
          <TriangleAlert size={12} className="mt-0.5 shrink-0" aria-hidden />
          {publicPort
            ? `Connections are refused: port ${publicPort} isn't deployed. Deploy the change that adds it, or revoke the ${list.length === 1 ? "address" : "addresses"}.`
            : "Connections are refused: these ports are gone. Add them again and deploy, or revoke the addresses."}
        </p>
      )}

      {query.error ? (
        <div className="flex flex-col items-start gap-2">
          <ErrorNote text={`Couldn't load the addresses: ${errorText(query.error)}`} />
          <Button size="xs" onClick={query.retry}>
            Try again
          </Button>
        </div>
      ) : query.pending ? (
        <Skeleton className="h-11 w-full rounded-sm" />
      ) : (
        <ul aria-label="Addresses" className={cn("shrink-0 overflow-hidden transition-[margin] duration-200 ease-out empty:shadow-none", card, !list.length && "-mt-3")}>
          <AnimatePresence initial={false}>
            {list.map((a) => (
              <motion.li
                key={a.id}
                initial={{ height: 0, opacity: 0 }}
                animate={{ height: "auto", opacity: 1 }}
                exit={{ height: 0, opacity: 0, x: reduce ? 0 : -8 }}
                transition={spring}
                className="overflow-hidden border-b border-line/60 last:border-b-0"
              >
                <Row
                  a={a}
                  showPort={!publicPort}
                  readOnly={readOnly}
                  shown={shown === a.id}
                  onShow={(on) => setShown(on ? a.id : null)}
                  noting={noting === a.id}
                  onNoting={(on) => {
                    setNoting(on ? a.id : null);
                    if (on) setShown(a.id);
                  }}
                  revoke={() => hold(() => revokeAddress(a))}
                />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}

      {publicPort && <Create envId={envId} resourceId={resourceId} publicPort={publicPort} first={!list.length} blocked={blocked || readOnly} buttonRef={createRef} onMade={setShown} />}
      <div className="flex shrink-0 flex-col border-t border-line pt-2 empty:hidden">
        <AnimatePresence initial={false}>
          {closing && (list.length > 0 || closing.closed) && (
            <motion.div key="port" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
              <PortItself c={closing} none={!list.length} hold={hold} />
            </motion.div>
          )}
        </AnimatePresence>
        {publicPort && <ClientDownload />}
      </div>
    </>
  );
}

/** The offer to close the port the addresses carry: it stays open beside them until somebody closes it. */
function PortItself({ c, none, hold }: { c: Closing; none: boolean; hold: BodyProps["hold"] }) {
  const [words, more] = c.staged
    ? c.closed
      ? ["Port closes on deploy", "The public port closes when you deploy the change. After that only these addresses reach it."]
      : ["Port opens on deploy", "The public port opens again when you deploy the change."]
    : c.closed
      ? none
        ? ["Port closed, no address", "The public port is closed and there is no address: nobody outside reaches it."]
        : ["Port closed", "The public port is closed. Only these addresses reach it."]
      : [null, "People can still connect to it directly, without the access policy."];
  return (
    <div className="flex h-9 items-center gap-2 text-fg-muted">
      <Say more={more!} className="flex-1">
        {words ?? (
          <>
            <span className="font-mono text-2xs text-fg">{c.at}</span> is still open
          </>
        )}
      </Say>
      <Tip content={c.readOnly} disabled={!c.readOnly}>
        <span className="flex shrink-0">
          <Button size="xs" disabled={!!c.readOnly} onClick={() => void hold(() => c.set(!c.closed))}>
            {c.closed ? "Open it…" : "Close the port…"}
          </Button>
        </span>
      </Tip>
    </div>
  );
}

/** Who gets in, and the way to change it. Functions have no Access section: they follow the default policies. */
function AccessChip({ name, signIn, own, projectId, close }: { name: string; signIn?: boolean; own: boolean; projectId?: string; close(): void }) {
  const navigate = useNavigate();
  const panel = usePanel();
  const open = signIn === false;
  const go = own
    ? panel && (() => panel.setTab("access"))
    : () => void navigate({ to: "/settings", search: { section: "Access", scope: projectId ? `project:${projectId}` : undefined } });
  const more = open
    ? `Anyone with the address reaches this port: ${name} asks nobody to sign in. ${own ? "Protect it in Access" : "Set a default policy"}.`
    : signIn
      ? `The people ${name}'s access policy names get in, after signing in through the browser.`
      : `${name}'s access policy decides who gets in.`;
  const Icon = open ? TriangleAlert : LockKeyhole;
  return (
    <Tip content={more}>
      <button
        type="button"
        aria-disabled={!go || undefined}
        onClick={() => {
          if (!go) return;
          close();
          go();
        }}
        className={cn(
          "k-ring inline-flex h-6 shrink-0 items-center gap-1 rounded-full px-2 text-2xs font-medium outline-none transition-[color,background-color,scale] duration-150 ease-out",
          open ? "bg-warning/12 text-warning" : "bg-tint/[0.06] text-fg-muted",
          go && (open ? "hover:bg-warning/20 active:scale-[0.97]" : "hover:bg-tint/[0.1] hover:text-fg active:scale-[0.97]"),
        )}
      >
        <Icon size={11} aria-hidden />
        {open ? "Open to anyone" : signIn ? "Sign-in required" : "Access policy"}
        <span className="sr-only">. {more}</span>
        {go && <ChevronRight size={11} aria-hidden className="-mr-0.5 opacity-60" />}
      </button>
    </Tip>
  );
}

function Row({
  a,
  showPort,
  readOnly,
  shown,
  onShow,
  noting,
  onNoting,
  revoke,
}: {
  a: TcpAddressView;
  showPort: boolean;
  readOnly: string | false;
  shown: boolean;
  onShow(on: boolean): void;
  /** Edit note was picked: the field takes focus. */
  noting: boolean;
  onNoting(on: boolean): void;
  revoke(): Promise<void>;
}) {
  const id = useId();
  const spring = useSpring("snappy");
  const title = a.note || shortUrl(a);
  const menu = () => addressMenu(a, readOnly, { editNote: () => onNoting(true), revoke: () => void revoke() });
  return (
    <>
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the row's More button has the same menu */}
      <div className="flex h-11 items-center gap-1 pr-1.5 pl-1" onContextMenu={(e) => openContextMenu(e, menu)}>
        <button type="button" aria-expanded={shown} aria-controls={id} onClick={() => onShow(!shown)} className="k-ring flex min-w-0 flex-1 items-center gap-1.5 rounded-xs p-1 text-left outline-none">
          <ChevronRight size={12} aria-hidden className={cn("shrink-0 text-fg-subtle transition-transform duration-200 ease-out", shown && "rotate-90")} />
          <span className={cn("flex min-w-0 flex-col transition-opacity duration-150", a.disabled && "opacity-60")}>
            <span className={cn("truncate text-fg", !a.note && "font-mono")} title={`${a.url}\n${a.form === "host" ? "Has a name of its own" : "On Kild's own address"}${a.why ? `: ${a.why}` : ", as tcp_http.form says"}.`}>
              {title}
            </span>
            <span title={`Made ${ago(a.createdAt)} · ${plural(a.connections, "connection")} · ${bytes(a.bytesIn)} in · ${bytes(a.bytesOut)} out`} className={cn("truncate text-2xs tabular", a.open && !a.disabled ? "text-live" : "text-fg-subtle")}>
              {showPort && `Port ${a.publicPort} · `}
              {usageLine(a)}
            </span>
          </span>
        </button>
        <Tip content={readOnly || (a.disabled ? "Switch on" : "Switch off")}>
          <span className="flex">
            <Switch aria-label={`Let people connect: ${title}`} checked={!a.disabled} disabled={!!readOnly} onCheckedChange={(on) => void switchAddress(a, on)} />
          </span>
        </Tip>
        <CopyButton text={a.url} what="address" />
        <DropdownMenu align="end" entries={menu()} trigger={<IconButton label={`More for ${title}`} icon={Ellipsis} size="icon-sm" />} />
      </div>
      <AnimatePresence initial={false}>
        {shown && (
          <motion.div id={id} initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex flex-col gap-1.5 px-2.5 pt-0.5 pb-2.5">
              {/* Without a note the row's title is the address already. */}
              {a.note && <CopyLine icon={Link2} text={a.url} what="address" />}
              <CopyLine icon={Terminal} text={a.command} what="command" />
              {a.open > 0 && <Clients a={a} />}
              <AnimatePresence initial={false}>
                {noting && (
                  <motion.div key="note" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-m-1 overflow-hidden p-1">
                    <NoteField a={a} onDone={() => onNoting(false)} />
                  </motion.div>
                )}
              </AnimatePresence>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </>
  );
}

function CopyLine({ icon: Icon, text, what }: { icon: LucideIcon; text: string; what: string }) {
  return (
    <div className="flex h-8 items-center gap-1.5 rounded-xs bg-bg/60 pr-1 pl-2">
      <Icon size={12} className="shrink-0 text-fg-subtle" aria-hidden />
      <span className="min-w-0 flex-1 truncate font-mono text-2xs text-fg select-all" title={text}>
        {text}
      </span>
      <CopyButton text={text} what={what} />
    </div>
  );
}

/** Who is connected now. */
function Clients({ a }: { a: TcpAddressView }) {
  const clients = useQuery({ queryKey: tcpKey.one(a.id), queryFn: () => tcpHttpApi.get(a.id) }).data?.clients;
  return (
    <ul aria-label="Connected now" className="max-h-24 overflow-y-auto text-2xs text-fg-muted">
      {clients
        ? clients.map((c) => (
            <li key={`${c.ip} ${c.since}`} className="flex h-5 items-center gap-2 tabular" title={c.ip}>
              <span className="size-1.5 shrink-0 rounded-full bg-live" aria-hidden />
              <span className="min-w-0 flex-1 truncate">{c.who}</span>
              <span className="shrink-0 text-fg-subtle">
                {bytes(c.bytesIn + c.bytesOut)} · since {ago(c.since)}
              </span>
            </li>
          ))
        : Array.from({ length: a.open }, (_, i) => (
            <li key={i} className="flex h-5 items-center">
              <Skeleton className="h-3 w-3/5" />
            </li>
          ))}
    </ul>
  );
}

/** Open while the note is edited. Saves on Enter and when it loses focus; Escape leaves the old note. */
function NoteField({ a, onDone }: { a: TcpAddressView; onDone(): void }) {
  const ref = useRef<HTMLInputElement>(null);
  const [draft, setDraft] = useState(a.note ?? "");
  const dropped = useRef(false);
  useEffect(() => {
    ref.current?.focus();
    ref.current?.select();
  }, []);
  return (
    <Input
      ref={ref}
      aria-label="Note"
      placeholder="Who it is for"
      maxLength={200}
      value={draft}
      onChange={(e) => setDraft(e.target.value)}
      onBlur={() => {
        if (!dropped.current && draft.trim() !== (a.note ?? "")) void saveNote(a, draft);
        onDone();
      }}
      onKeyDown={(e) => {
        if (e.key !== "Enter" && e.key !== "Escape") return;
        e.stopPropagation(); // Escape leaves the field, the next one closes the popover
        dropped.current = e.key === "Escape";
        e.currentTarget.blur();
      }}
      className="h-7"
    />
  );
}

function Create({ envId, resourceId, publicPort, first, blocked, buttonRef, onMade }: { envId: string; resourceId: string; publicPort: number; first: boolean; blocked: string | false; buttonRef: RefObject<HTMLButtonElement | null>; onMade(id: string): void }) {
  const [note, setNote] = useState("");
  const [error, setError] = useState<string | null>(null);
  const make = async () => {
    setError(null);
    try {
      const a = await makeAddress(envId, resourceId, publicPort, note);
      setNote("");
      onMade(a.id);
      // The click's clipboard permission may have lapsed meanwhile: the copy button is right there.
      const copied = await navigator.clipboard?.writeText(a.url).then(() => true, () => false);
      toast({ tone: "success", title: copied ? "HTTP address copied" : "HTTP address ready", description: shortUrl(a) });
    } catch (e) {
      setError(errorText(e));
    }
  };
  return (
    <div className="flex flex-col gap-2">
      <div className="flex gap-1.5">
        <Input
          aria-label="Who the new address is for"
          placeholder="Who it is for"
          maxLength={200}
          disabled={!!blocked}
          value={note}
          onChange={(e) => setNote(e.target.value)}
          onKeyDown={(e) => e.key === "Enter" && buttonRef.current?.click()}
          className="h-7 flex-1"
        />
        <Button ref={buttonRef} size="sm" variant={first ? "primary" : "secondary"} disabled={!!blocked} onClick={make}>
          <SwapLabel active={first ? "first" : "more"} items={{ first: "Make address", more: "Make another" }} />
        </Button>
      </div>
      {blocked && <p className="text-2xs text-pretty text-fg-subtle">{blocked}</p>}
      <ErrorNote text={error} />
    </div>
  );
}

function ClientDownload() {
  const q = useQuery({ queryKey: tcpKey.client, queryFn: () => tcpHttpApi.client(), staleTime: Infinity });
  const platform = useQuery({ queryKey: tcpKey.platform, queryFn: () => detectPlatform(), placeholderData: () => guessPlatform(), staleTime: Infinity }).data;
  const items = q.data?.items ?? [];
  const mine = items.find((i) => i.os === platform?.os && i.arch === platform.arch);
  return (
    <div className="flex min-h-9 items-center gap-1.5 text-fg-muted">
      {q.isPending ? (
        <Skeleton className="h-7 w-full rounded-sm" />
      ) : q.isError ? (
        <p role="alert" className="text-pretty text-danger">
          Couldn't load the Kild TCP downloads: {errorText(q.error)}
        </p>
      ) : !items.length ? (
        <p className="text-pretty">
          This development build of Kild has no Kild TCP.{" "}
          {q.data.page ? (
            <a href={q.data.page} target="_blank" rel="noreferrer" className={link}>
              Get it from the releases
            </a>
          ) : (
            "Build it from tools/kild-tcp."
          )}
        </p>
      ) : (
        <>
          <Say more="People open these addresses with it, on their own computer. It runs on Windows, macOS (Apple silicon) and Linux." className="flex-1">
            {!mine && platform?.os === "darwin" ? "No Kild TCP for Intel Macs" : "Kild TCP"}
          </Say>
          {mine && (
            <a href={mine.url} target="_blank" rel="noreferrer" className={buttonVariants({ size: "sm" })}>
              <Download aria-hidden /> {platformLabel(mine)}
            </a>
          )}
          <DropdownMenu
            align="end"
            entries={[
              { kind: "label", label: `Kild TCP ${q.data.version ?? ""}` },
              ...items.map((i) => ({ kind: "item" as const, label: platformLabel(i), icon: Download, checked: i === mine, onSelect: () => openUrl(i.url) })),
            ]}
            trigger={mine ? <IconButton size="icon-sm" label="Other platforms" icon={ChevronDown} /> : <Button size="sm" icon={Download} iconRight={ChevronDown}>Download</Button>}
          />
        </>
      )}
    </div>
  );
}
