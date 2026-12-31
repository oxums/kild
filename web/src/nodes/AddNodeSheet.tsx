// Add a node: what it is for, how it connects, one command to copy, then the
// machine's progress as it works through the checklist. Opening the sheet makes
// exactly one command, for the way this Kild prefers; closing it keeps the command
// valid, and the page lists it. One token works for every way, so picking another
// one only swaps what is shown. What the machine is for and its name belong to the
// token, so those make a new one. Nothing below the cards moves when a choice changes:
// what is different is stacked on one spot, as high as the highest. Only the machines
// of the tailnet open below Tailscale, for whoever picks that.
//
// Research: option cards for two to five choices that need a sentence each
// (Volvo Cars, Visa and Emplifi design systems) rather than a segmented control,
// which is for short labels; the likely one is picked already (Nielsen Norman
// Group, "Radio Buttons: Always Select One?"); native radios for the arrow keys
// (W3C APG, radio group).
import { ArrowRight, Boxes, Check, Copy, Globe, ListChecks, Server, TerminalSquare } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useEffect, useEffectEvent, useId, useRef, useState, type ReactNode, type Ref, type RefObject } from "react";
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { useNow } from "@/backups/parts";
import { Problem } from "@/data/parts";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useLiveStatus } from "@/live/LiveProvider";
import { CommandLine } from "@/screens/doctor-parts";
import { SettingText } from "@/settings/SettingLink";
import { getSetting } from "@/settings/store";
import { useOpenKey } from "@/traces/parts";
import { Button } from "@/ui/button";
import { CheckButton } from "@/ui/check-button";
import { Choice } from "@/ui/choice";
import { Sheet } from "@/ui/dialog";
import { Disclosure } from "@/ui/disclosure";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerAtom } from "@/ui/spinners";
import { SwapLabel } from "@/ui/swap-label";
import { Switch } from "@/ui/switch";
import { nodesApi, type Node, type NodeJoin, type NodeList, type Role, type Via } from "./api";
import { Checklist } from "./Checklist";
import { AddressForm } from "./Connection";
import { builds, checklist, clock, commandIn, expired, joinCommand, KEY, nameProblem, onlyBuilds, progressText, runsSandboxes, sentence, viasOf, WAYS } from "./logic";
import { copy, checkNode, commandVia, newSandboxOn, overHttp } from "./ops";
import { Notice } from "./parts";
import { Roles } from "./Purpose";
import { nk } from "./queries";
import { Tailnet } from "./Tailnet";

interface Props {
  open: boolean;
  onClose(): void;
  /** The page's list; undefined while it loads. `at`: when it was read. */
  list: NodeList | undefined;
  at: number;
  fetching: boolean;
  /** The machine takes this node's place. */
  replace?: Node;
}

export function AddNodeSheet(props: Props) {
  return <Body key={useOpenKey(props.open)} {...props} />;
}

function Body({ open, onClose, list, at, fetching, ...props }: Props) {
  const [replace] = useState(props.replace); // as it was on opening: the link loses it before the sheet is gone
  const [join, setJoin] = useState<{ t: NodeJoin; got: number; role: Role; signIn: boolean }>();
  /** What the machine will be for. One that takes a node's place is for what that was for. */
  const [role, setRole] = useState<Role>("services_and_builds");
  /** What somebody picked. Nobody yet: what this Kild prefers. */
  const [picked, setPicked] = useState<Via>();
  /** The address of this server somebody named for TCP, and whether they want to name another. */
  const [named, setNamed] = useState<string>();
  const [asking, setAsking] = useState(false);
  /** The command for Tailscale also brings the machine onto the tailnet: only when somebody wants that, as it then holds a key. */
  const [signIn, setSignIn] = useState(false);
  const [error, setError] = useState<{ via: Via; e: unknown }>();
  const [name, setName] = useState("");
  const group = useId();
  const copyButton = useRef<HTMLButtonElement>(null);
  const changeButton = useRef<HTMLButtonElement>(null);
  const now = useNow(5_000);
  const live = useLiveStatus();

  const id = join?.t.id ?? "";
  const progress = useQuery({ queryKey: nk.token(id), queryFn: () => nodesApi.joinToken(id), enabled: open && !!id, retry: false });
  const nodeId = progress.data?.nodeId;
  const node = nodeId ? list?.nodes.find((n) => n.id === nodeId) : undefined;
  // Both answers are read again on the same event: judge only once neither is on its way.
  const settled = !!join && !fetching && !progress.isFetching && at > join.got;
  const until = join ? clock(join.t.expiresAt, now) : "";
  // Why the command is over. Kept once known, so the next refresh cannot make it flicker.
  const [end, setEnd] = useState<{ id: string; why: string; used: boolean }>();
  const known = !!end && end.id === id && end.used === !!nodeId;
  if (join && !known) {
    const why = nodeId
      ? settled && !node && "That machine joined and was removed again."
      : expired(join.t, join.got, now)
        ? `This command ran out at ${until}.`
        : settled && !list?.joining.some((t) => t.id === id) && "This command was revoked.";
    if (why) setEnd({ id, why, used: !!nodeId });
  }
  const over = known ? end.why : undefined;

  const blocked = progress.data?.blocked;
  // What the machine does counts first: somebody may have changed it elsewhere.
  const via = node?.via ?? (blocked?.switches ? "http" : picked) ?? join?.t.via ?? list?.listener.via ?? "tcp";
  const fits = !!replace || !!nodeId || join?.role === role;
  const made = (v: Via) => (fits && (v !== "tailscale" || !!nodeId || join?.signIn === signIn) ? join?.t.ways.find((w) => w.via === v && w.command) : undefined);
  const today = (v: Via) => list?.listener.ways.find((w) => w.via === v);
  const vias = viasOf(join?.t.ways ?? list?.listener.ways);
  const failure = error?.via === via ? error.e : undefined;
  const held = failure ? undefined : made(via);
  const way = held ?? today(via);
  const code = failure instanceof ApiError ? failure.code : "";
  const asks = !held && (code === "address_needed" || (!!way?.asks && !way.servers.length));
  /** This way does not work now, and no address would change that. */
  const closed = code === "node_address_closed" || code === "way_closed" ? (failure as ApiError).detail : !held && !asks && way && !way.servers.length ? way.problem : undefined;

  const form = asks || asking;
  // Who had the focus in the form gets it back at what took its place.
  const next = useRef<RefObject<HTMLButtonElement | null>>(undefined);
  const leave = (to: RefObject<HTMLButtonElement | null>) => {
    next.current = to;
    setAsking(false);
  };
  useEffect(() => {
    if (form) return;
    next.current?.current?.focus();
    next.current = undefined;
  }, [form]);

  /** Makes a command, for the other ways too where they work. The one it takes over from stops working, unless a machine used it. */
  const making = useRef(false);
  const turn = useRef(0);
  const make = async (at?: { server: string; keep: boolean }, called = name) => {
    const old = join?.t;
    const mine = ++turn.current;
    const key = via === "tailscale" && signIn;
    making.current = true;
    if (!at) setError(undefined); // the form stays until there is a command
    try {
      const server = at?.server ?? (via === "tcp" ? named : undefined);
      const t = await nodesApi.join({ name: !nodeId && called && !nameProblem(called) ? called : undefined, replace: replace?.id, role: replace ? undefined : role, via: key ? via : picked, signIn: key || undefined, server, keep: at?.keep || undefined });
      if (mine !== turn.current) return void nodesApi.revoke(t.id).catch(() => {}); // somebody picked something else meanwhile, and nobody will see this one
      setJoin({ t, got: Date.now(), role, signIn: key });
      setError(undefined);
      if (at) {
        setNamed(at.server);
        leave(copyButton);
      }
      if (old) nodesApi.revoke(old.id).catch(() => {}); // used or over already: nothing to stop
    } catch (e) {
      if (mine !== turn.current) return;
      if (at) throw e; // the form says it
      setError({ via, e });
    } finally {
      if (mine === turn.current) making.current = false;
      void queryClient.invalidateQueries({ queryKey: nk.all });
    }
  };
  useEffect(() => {
    if (open) return;
    turn.current++; // closed while a command is made: nobody sees that one
    making.current = false;
  }, [open]);
  // One command per opening, also when React runs the effect twice, one more when a way was not open at first, and one for what else the machine is for.
  const wanted = open && !!list?.adding && !nodeId && !over && !held && !failure && !!way?.servers.length;
  const first = useEffectEvent(() => void (making.current || make()));
  useEffect(() => {
    if (wanted) first();
  }, [wanted, via, join, role, signIn]);

  // A command for TCP may use this server's address on the tailnet, and is then blocked there.
  const stuck = blocked?.switches || via === "tcp" || via === blocked?.via ? blocked : undefined;
  /** What a machine that waits already does follows; for any other this only changes the command. */
  const pick = async (v: Via) => {
    setPicked(v);
    setAsking(false);
    if (blocked && !nodeId && (blocked.waits || blocked.switches) && blocked.switches !== (v === "http") && !(await commandVia(id, v))) setPicked((now) => (now === v ? picked : now)); // it stays as it was, with the way out
  };
  const purpose = node?.role ?? replace?.role ?? role;
  const only = onlyBuilds({ role: purpose });
  const rows = checklist(node, !!over && !nodeId, node ? undefined : stuck, purpose);
  const done = !!node && rows.every((r) => r.state === "done");
  const failed = rows.some((r) => r.state === "failed");
  const status = over ?? (node ? progressText(node) : closed ? `${WAYS[via].title} does not work now.` : asks ? "TCP needs an address of this server." : failure ? "The command could not be made." : join ? progressText(undefined, stuck) : "Making the command.");

  if (list && !list.adding)
    return (
      <Sheet open={open} onOpenChange={(o) => !o && onClose()} title="Add a node">
        <EmptyState
          icon={Server}
          title="Adding nodes is switched off"
          body="An admin turned the Nodes feature (features.nodes) off for this Kild. Turn it on again on the Flags page, then come back."
          action={
            <Link to="/flags" className="inline-flex items-center gap-1 text-[13px] text-accent outline-none hover:underline k-ring">
              Open Flags <ArrowRight size={13} />
            </Link>
          }
        />
      </Sheet>
    );

  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={replace ? `Replace ${replace.name}` : "Add a node"}
      description={
        replace
          ? `The machine you run this on takes the place of ${replace.name}, with its name and id. For a new disk, or a restored backup.`
          : "Another machine for services, sandboxes, dev boxes and builds. It connects to this server, so it can sit behind a router or firewall."
      }
      footer={
        <div className="flex-1">
          <Stack
            on={done ? "done" : "wait"}
            panels={{
              wait: (
                <div className="flex flex-wrap items-center justify-end gap-2">
                  <p className={cn("mr-auto min-w-0 text-2xs text-pretty text-fg-subtle", !(held && !nodeId && !over) && "invisible")}>You can close this: the command works until {until || "00:00"}, and the page lists it.</p>
                  <Button size="sm" variant="ghost" onClick={onClose}>
                    Close
                  </Button>
                </div>
              ),
              done: done && (
                <div className="flex h-full items-end justify-end gap-2">
                  {runsSandboxes(node) && !only && (
                    <Button size="sm" icon={Boxes} onClick={() => newSandboxOn(node.id)}>
                      New sandbox here
                    </Button>
                  )}
                  <Button size="sm" variant="primary" icon={Check} onClick={onClose}>
                    Done
                  </Button>
                </div>
              ),
            }}
          />
        </div>
      }
    >
      {/* relative: what only screen readers get stays inside the part that scrolls. */}
      <div className="relative flex flex-col gap-4">
        {!replace && (
          <div className="flex flex-col gap-2">
            {/* A machine that waits has this command, so another one would send it away. */}
            <Roles on={purpose} className="sm:grid-cols-[5fr_4fr_4fr]" inert={!!nodeId || !!blocked} onPick={(r) => (setRole(r), setError(undefined))} />
            <p aria-hidden={!builds({ role: purpose })} className={cn("text-2xs text-pretty text-fg-subtle transition-opacity duration-200", !builds({ role: purpose }) && "opacity-0")}>
              A machine that builds sees the source code, the build secrets and the logins for private base images of what it builds.
            </p>
          </div>
        )}
        <div className={cn("transition-opacity duration-200", nodeId && "opacity-40")} inert={!!nodeId}>
          <div role="radiogroup" aria-label="How it connects" className={cn("grid gap-2", vias.length > 2 ? "sm:grid-cols-3" : "grid-cols-2")}>
            {vias.map((v) => (
              <Choice key={v} group={group} on={via === v} title={WAYS[v].title} text={WAYS[v].text} onPick={() => void pick(v)} />
            ))}
          </div>
          {/* A machine that waits has this command, as above. */}
          <div className={cn("transition-opacity duration-200", blocked && !nodeId && "opacity-40")} inert={!!blocked}>
            {!replace && <Tailnet machines={via === "tailscale" && way?.servers.length ? list!.listener.tailscale.machines : NONE} name={name} still={!!nodeId} onPick={(to) => (setName(to), make(undefined, to))} />}
            <Reveal show={via === "tailscale" && !!way?.servers.length && (signIn || !!list?.listener.tailscale.signIn)}>
              <div className="px-px pt-3 pb-px">
                {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the switch is inside */}
                <label className="flex items-start gap-2.5 text-xs text-fg-muted">
                  <Switch checked={signIn} onCheckedChange={(on) => (setSignIn(on), setError(undefined))} aria-label="Sign the machine in to your tailnet" />
                  <span>
                    Sign the machine in to your tailnet
                    <span className="block text-2xs text-fg-subtle">Puts a key for one machine in the command.</span>
                  </span>
                </label>
                <Reveal show={signIn && !!join?.t.signInProblem}>
                  <div className="pt-2">
                    <Notice tone="warning">
                      <SettingText text={`The machine has to sign in by itself. ${sentence(join?.t.signInProblem ?? "")}`} />
                    </Notice>
                  </div>
                </Reveal>
              </div>
            </Reveal>
          </div>
        </div>

        <Stack
          on={form ? "address" : "command"}
          panels={{
            command: (
              <section className="flex flex-col gap-2">
                <Warnings on={via} ways={vias.map((v) => (v === "tcp" && made(v)) || today(v))} />
                <Stack
                  on={only ? "only" : "all"}
                  panels={{
                    all: <Run until={until}>with what sandboxes need</Run>,
                    only: <Run until={until} />,
                  }}
                />
                <CommandBox
                  ref={copyButton}
                  command={held?.command}
                  like={vias.flatMap((v) => [made(v)?.command ?? "", joinCommand(vias.flatMap((x) => made(x) ?? long(today(x)) ?? []), v, list?.version ?? "", !!replace, !replace, undefined, v === "tailscale" && list?.listener.tailscale.signIn ? KEY : "")])}
                  state={over ? "over" : node ? "used" : closed ? "closed" : failure ? "error" : held ? "ready" : "making"}
                  error={failure}
                  say={over ?? (closed ? <Closed why={closed} /> : `${node?.name} used this command. It works only once.`)}
                  again={over ? "Make a new one" : closed ? "Try again" : replace ? "" : "Add another"}
                  onMake={() => make()}
                />
                {/* For every way, so that the line is always there. */}
                <p className={cn("flex h-5 items-center gap-1 text-2xs text-fg-subtle", (!way?.servers.length || !!over || !!nodeId) && "invisible")}>
                  <span className="truncate">It connects to {way?.servers[0]}</span>
                  {via === "tcp" && (
                    <Button ref={changeButton} size="xs" variant="ghost" className="h-5 px-1.5 text-2xs" onClick={() => setAsking(true)}>
                      Change…
                    </Button>
                  )}
                </p>
              </section>
            ),
            address: <AddressForm focus={asking} why={today("tcp")?.asks ? today("tcp")?.problem : undefined} own={list?.listener.own ?? []} submit="Make the command" onSubmit={(server, keep) => make({ server, keep })} onCancel={asks && !made(via) ? undefined : () => (setError(undefined), leave(changeButton), wanted && !making.current && void make())} />,
          }}
        />

        <div className={cn("flex flex-col gap-1.5 transition-opacity duration-200", (nodeId || !(held || failure)) && "pointer-events-none opacity-40")} inert={!!nodeId || !(held || failure)}>
          <Disclosure label="Kild is installed there already">
            <p className="text-pretty text-fg-subtle">Then this is enough: it joins with the agent that is there.</p>
            {held && !over && !nodeId ? <Stack on={via} panels={Object.fromEntries(vias.map((v) => [v, <CommandLine key={v} command={made(v)?.rejoin ?? ""} className="break-all" />]))} /> : <Skeleton className="h-8 rounded-md" />}
          </Disclosure>
          {!replace && (
            <Disclosure label="Give it a name">
              <NameForm name={name} onName={setName} onApply={() => make()} />
            </Disclosure>
          )}
        </div>

        <section className="flex flex-col gap-1.5 rounded-lg bg-surface-2 px-3.5 py-3">
          <div className="flex h-5 items-center gap-2">
            <h3 className="flex-1 truncate text-xs font-medium text-fg-muted">{node?.name ?? join?.t.name ?? "The other machine"}</h3>
            {(live === "reconnecting" || live === "offline") && (
              <span className="flex items-center gap-1.5 text-2xs text-warning">
                <SpinnerAtom size={12} /> Reconnecting to Kild. The steps catch up by themselves.
              </span>
            )}
          </div>
          <Checklist
            n={node}
            over={!!over && !nodeId}
            blocked={node ? undefined : stuck}
            role={purpose}
            overHttp={
              (node || !over) && (
                <Button size="xs" icon={Globe} className="self-start" onClick={() => (node ? overHttp(node) : pick("http"))}>
                  Use HTTP instead
                </Button>
              )
            }
          />
          {/* Its row is kept, so a failure moves only what is below its own step. */}
          <div className="flex min-h-7 items-center gap-2">
            {node && failed && !node.stale && (
              <CheckButton size="xs" icon={ListChecks} run={() => checkNode(node)}>
                Check again
              </CheckButton>
            )}
          </div>
        </section>
        <output className="sr-only">{status}</output>
      </div>
    </Sheet>
  );
}

/** Panels on one spot, as high as the highest, so changing between them moves nothing around it. */
function Stack<K extends string>({ on, panels }: { on: K; panels: Partial<Record<K, ReactNode>> }) {
  const spring = useSpring("snappy");
  return (
    <div className="grid">
      {Object.entries<ReactNode>(panels as Record<string, ReactNode>).map(([k, panel]) => (
        <motion.div key={k} inert={k !== on} initial={false} animate={{ opacity: k === on ? 1 : 0 }} transition={spring} className="min-w-0 [grid-area:1/1]">
          {panel}
        </motion.div>
      ))}
    </div>
  );
}

/** What the command does. Two of these are stacked, so the time has its place before it is known. */
const Run = ({ until, children }: { until: string; children?: ReactNode }) => (
  <p className="text-xs text-pretty text-fg-muted">
    Run this on the other machine (Linux). It installs Kild&apos;s agent {children}
    {children ? ", " : ""}and works once{until ? `, until ${until}.` : <>.<span className="invisible"> until 00:00.</span></>}
  </p>
);

/** Why no machine connects this way now, with the command that changes it. */
function Closed({ why }: { why: string }) {
  const [text, command] = commandIn(why);
  if (!command) return <SettingText text={sentence(text)} />;
  return (
    <>
      <span className="block pb-2">{text}</span>
      <CommandLine command={command} className="text-left" />
    </>
  );
}

type Way = NodeList["listener"]["ways"][number];
const NONE: NodeList["listener"]["tailscale"]["machines"] = [];
/** With an address where TCP has none yet: its command gets one. */
const long = (w: Way | undefined) => (w?.via === "tcp" && !w.servers.length ? { ...w, servers: ["000.000.000.000:7443"] } : w);

/** What is in front of a way that works all the same, such as a sign-in page. */
function Warnings({ on, ways }: { on: Via; ways: (Way | undefined)[] }) {
  const said = ways.filter((w) => w?.servers.length && w.problem);
  return (
    <div className="-mb-2">
      <Reveal show={said.length > 0}>
        <Stack
          on={on}
          panels={Object.fromEntries(
            said.map((w) => [
              w!.via,
              <div key={w!.via} className="pb-2">
                <Notice tone="warning">
                  <SettingText text={sentence(w!.problem!)} />
                </Notice>
              </div>,
            ]),
          )}
        />
      </Reveal>
    </div>
  );
}

/** The command in a box as high as its text, from the start: loading, over and failed are shown in the same place. */
function CommandBox({
  ref,
  command,
  like,
  state,
  error,
  say,
  again,
  onMake,
}: {
  /** The button that copies it. */
  ref: Ref<HTMLButtonElement>;
  command?: string;
  /** Texts as long as each command that can stand here. */
  like: string[];
  state: "making" | "ready" | "used" | "over" | "closed" | "error";
  error: unknown;
  /** What is shown in place of a command there is not, and its button (none when empty). */
  say: ReactNode;
  again: string;
  onMake(): Promise<unknown>;
}) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const [copied, setCopied] = useState(0);
  useEffect(() => {
    if (!copied) return;
    const t = setTimeout(() => setCopied(0), getSetting("ui.feedback.copied_duration"));
    return () => clearTimeout(t);
  }, [copied]);
  return (
    <div className="flex flex-col gap-2">
      <div className="relative overflow-hidden rounded-md bg-canvas/70 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <div aria-hidden className={cn("invisible grid px-3 py-2.5", CODE)}>
          {like.map((c, i) => (
            <span key={i} className="[grid-area:1/1]">
              {c}
            </span>
          ))}
        </div>
        <AnimatePresence initial={false} mode="popLayout">
          <motion.div key={state + (command ?? "")} className="absolute inset-0 overflow-x-hidden overflow-y-auto px-3 py-2.5" initial={{ opacity: 0, y: reduce ? 0 : 6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0 }} transition={spring}>
            {state === "ready" ? (
              <code className={cn("block text-fg select-all", CODE)}>{command}</code>
            ) : state === "making" ? (
              <div className="flex h-full flex-wrap content-start gap-y-1 overflow-hidden pt-0.5" aria-busy>
                {Array.from({ length: 12 }, (_, i) => (
                  <Skeleton key={i} className="h-3.5 w-full" />
                ))}
              </div>
            ) : state === "error" ? (
              <Problem error={error} onRetry={onMake} />
            ) : (
              <div role={state === "over" ? "alert" : undefined} className="grid h-full place-items-center content-center gap-2.5 text-center text-xs text-fg-muted">
                <span className="max-w-full break-words">{say}</span>
                {again && (
                  <Button size="sm" icon={TerminalSquare} onClick={onMake}>
                    {again}
                  </Button>
                )}
              </div>
            )}
          </motion.div>
        </AnimatePresence>
      </div>
      <Button
        ref={ref}
        variant="primary"
        disabled={state !== "ready"}
        onClick={async () => {
          try {
            await navigator.clipboard.writeText(command!);
            setCopied((n) => n + 1);
          } catch {
            await copy(command!, "the command"); // says why, and what to do instead
          }
        }}
      >
        <SwapLabel
          active={copied ? "copied" : "copy"}
          items={{
            copy: (
              <>
                <Copy size={14} aria-hidden /> Copy command
              </>
            ),
            copied: (
              <>
                <Check size={14} aria-hidden /> Copied
              </>
            ),
          }}
        />
      </Button>
    </div>
  );
}

const CODE = "font-mono text-[11.5px] leading-[18px] break-all";

/** A name is part of the command, so changing it makes a new one. */
function NameForm({ name, onName, onApply }: { name: string; onName(v: string): void; onApply(): Promise<unknown> }) {
  const wrong = name ? nameProblem(name) : "";
  return (
    <form className="flex items-start gap-2" onSubmit={(e) => (e.preventDefault(), !wrong && name && void onApply())}>
      <Field className="flex-1" error={wrong} hint="Empty: its host name. Using a name makes a new command; the one above stops working.">
        <Input aria-label="Name of the node" value={name} onChange={(e) => onName(e.target.value.trim())} placeholder="berlin-1" maxLength={40} mono spellCheck={false} autoComplete="off" />
      </Field>
      <Button size="md" disabled={!name || !!wrong} onClick={onApply}>
        Use name
      </Button>
    </form>
  );
}
