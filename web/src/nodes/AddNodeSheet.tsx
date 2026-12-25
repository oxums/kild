// Add a node: one command to copy and nothing to fill in, then the machine's
// progress as it works through the checklist. Opening the sheet makes exactly
// one command; closing it keeps the command valid, and the page lists it.
import { ArrowRight, Boxes, Check, Copy, ListChecks, Server, TerminalSquare } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useEffect, useEffectEvent, useRef, useState } from "react";
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { useNow } from "@/backups/parts";
import { Problem } from "@/data/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useLiveStatus } from "@/live/LiveProvider";
import { CommandLine } from "@/screens/doctor-parts";
import { getSetting } from "@/settings/store";
import { useOpenKey } from "@/traces/parts";
import { Button } from "@/ui/button";
import { CheckButton } from "@/ui/check-button";
import { Sheet } from "@/ui/dialog";
import { Disclosure } from "@/ui/disclosure";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerAtom } from "@/ui/spinners";
import { SwapLabel } from "@/ui/swap-label";
import { nodesApi, type Node, type NodeJoin, type NodeList } from "./api";
import { Checklist } from "./Checklist";
import { checklist, clock, expired, nameProblem, progressText, runsSandboxes } from "./logic";
import { copy, checkNode, newSandboxOn } from "./ops";
import { ListenerNotice } from "./parts";
import { nk } from "./queries";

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
  const [join, setJoin] = useState<{ t: NodeJoin; got: number }>();
  const [error, setError] = useState<unknown>();
  const [name, setName] = useState("");
  const now = useNow(5_000);
  const live = useLiveStatus();

  /** Makes a command. The one it takes over from stops working, unless a machine used it. */
  const make = async (as = "") => {
    const old = join?.t;
    setError(undefined);
    try {
      const t = await nodesApi.join({ name: as || undefined, replace: replace?.id });
      setJoin({ t, got: Date.now() });
      if (old) nodesApi.revoke(old.id).catch(() => {}); // used or over already: nothing to stop
    } catch (e) {
      setError(e);
    }
    void queryClient.invalidateQueries({ queryKey: nk.all });
  };

  // One command per opening, also when React runs the effect twice.
  const made = useRef(false);
  const first = useEffectEvent(() => {
    if (made.current) return;
    made.current = true;
    void make();
  });
  const wanted = open && !!list?.adding;
  useEffect(() => {
    if (wanted) first();
  }, [wanted]);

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
  const rows = checklist(node);
  const done = !!node && rows.every((r) => r.state === "done");
  const failed = rows.some((r) => r.state === "failed");
  const closed = error instanceof ApiError && error.code === "node_address_closed" ? (error.detail ?? error.message) : undefined;
  const listener = join?.t.listener ?? list?.listener;
  const status = error ? "The command could not be made." : !join ? "Making the command." : (over ?? progressText(node));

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
          : "Another machine for services, sandboxes, coding tasks and dev boxes. It connects to this server, so it can sit behind a router or firewall."
      }
      footer={
        <>
          <p className="mr-auto min-w-0 text-2xs text-pretty text-fg-subtle">{join && !nodeId && !over && !error ? `You can close this: the command works until ${until}, and the page lists it.` : ""}</p>
          {done ? (
            <>
              {runsSandboxes(node) && (
                <Button size="sm" icon={Boxes} onClick={() => newSandboxOn(node.id)}>
                  New sandbox here
                </Button>
              )}
              <Button size="sm" variant="primary" icon={Check} onClick={onClose}>
                Done
              </Button>
            </>
          ) : (
            <Button size="sm" variant="ghost" onClick={onClose}>
              Close
            </Button>
          )}
        </>
      }
    >
      <div className="flex flex-col gap-4">
        {listener && <ListenerNotice l={closed ? { ...listener, error: closed } : listener} />}

        <section className="flex flex-col gap-2">
          <p className="text-xs text-pretty text-fg-muted">
            Run this on the other machine (Linux). It installs Kild&apos;s agent and what gVisor sandboxes need, opens no port there, and works once{until && `, until ${until}`}.
          </p>
          <CommandBox
            command={join?.t.command}
            state={closed || over ? "over" : error ? "error" : node ? "used" : join ? "ready" : "making"}
            error={error}
            say={closed ? "No command yet: the address above has to open first." : (over ?? `${node?.name} used this command. It works only once.`)}
            again={closed ? "Try again" : over ? "Make a new one" : replace ? "" : "Add another"}
            onMake={() => make(nodeId ? "" : name)}
          />
        </section>

        <div className={cn("flex flex-col gap-1.5 transition-opacity duration-200", (nodeId || !join) && "pointer-events-none opacity-40")} inert={!!nodeId || !join}>
          <Disclosure label="Kild is installed there already">
            <p className="text-pretty text-fg-subtle">Then this is enough: it joins with the agent that is there.</p>
            {join && !over && !nodeId ? <CommandLine command={join.t.rejoin} className="break-all" /> : <Skeleton className="h-8 rounded-md" />}
          </Disclosure>
          {!replace && (
            <Disclosure label="Give it a name">
              <NameForm name={name} onName={setName} onApply={() => make(name)} />
            </Disclosure>
          )}
        </div>

        <section className="flex flex-col gap-1.5 rounded-lg bg-surface-2 px-3.5 py-3">
          <div className="flex h-5 items-center gap-2">
            <h3 className="flex-1 truncate text-xs font-medium text-fg-muted">{node?.name ?? "The other machine"}</h3>
            {(live === "reconnecting" || live === "offline") && (
              <span className="flex items-center gap-1.5 text-2xs text-warning">
                <SpinnerAtom size={12} /> Reconnecting to Kild. The steps catch up by themselves.
              </span>
            )}
          </div>
          <Checklist n={node} over={!!over && !nodeId} />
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

/** The command in a box of a fixed height: loading, over and failed are shown in the same place. */
function CommandBox({
  command,
  state,
  error,
  say,
  again,
  onMake,
}: {
  command?: string;
  state: "making" | "ready" | "used" | "over" | "error";
  error: unknown;
  /** What is shown in place of a command that is used or over, and its button (none when empty). */
  say: string;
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
      <div className="relative h-32 overflow-hidden rounded-md bg-canvas/70 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <AnimatePresence initial={false} mode="popLayout">
          <motion.div key={state + (command ?? "")} className="absolute inset-0 overflow-y-auto px-3 py-2.5" initial={{ opacity: 0, y: reduce ? 0 : 6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0 }} transition={spring}>
            {state === "ready" ? (
              <code className="block font-mono text-[11.5px] leading-[18px] break-all text-fg select-all">{command}</code>
            ) : state === "making" ? (
              <div className="flex flex-col gap-2 pt-0.5" aria-busy>
                <Skeleton className="h-3.5 w-full" />
                <Skeleton className="h-3.5 w-full" />
                <Skeleton className="h-3.5 w-3/5" />
              </div>
            ) : state === "error" ? (
              <Problem error={error} onRetry={onMake} />
            ) : (
              <div role={state === "over" ? "alert" : undefined} className="grid h-full place-items-center content-center gap-2.5 text-center text-xs text-fg-muted">
                {say}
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
