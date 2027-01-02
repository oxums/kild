// The open dev box: what it is and does now, its warnings (a cold start
// notice, its owner leaving, a failed setup with Retry), then Overview (the
// setup log, its ports with their lock and state, its devcontainer.json as
// read) or Shell (its sandbox's terminal, owner only). The header buttons are
// the context menu's primary actions. For its owner, a banner says when a
// push will fail (no git credential of theirs for its host, or one the host
// refused) with the fix: Add a token opens Git credentials on that host.
import { Code2, Copy, ExternalLink, FileCode2, Hammer, Info, KeyRound, Lock, MoreHorizontal, Play, Plug, ScrollText, Square, SquareTerminal, TriangleAlert, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, type ReactNode } from "react";
import { bytes, cores } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy } from "@/sandboxes/actions";
import { BackendMessage } from "@/sandboxes/BackendMessage";
import { SandboxTerminal } from "@/sandboxes/SandboxTerminal";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerScan } from "@/ui/spinners";
import { toneText } from "@/ui/status";
import { Tabs } from "@/ui/tabs";
import { Tip, Truncated } from "@/ui/tooltip";
import type { Devbox, DevboxGitPush, DevboxPort, Devcontainer } from "./api";
import { fixedByToken, pushBanner } from "./gitcreds";
import { devboxMenu, openEditor, openPort, rebuildDevbox, startDevbox, stopDevbox, type Me } from "./actions";
import type { Pane } from "./DevboxesPage";
import { ErrorText, Guide, IdleLine, LogLines, StateMark } from "./parts";
import { busy, can, cutOff, portHint, portStateText, stateLabel, stateTone, stepLabel, type PortState } from "./logic";
import { useDevbox } from "./queries";

const swallow = () => {};

export function DevboxDetail({ b: listed, me, pane, onPane, onGone, onGit }: { b: Devbox; me: Me; pane?: Pane; onPane(p: Pane): void; onGone(): void; onGit(host?: string): void }) {
  const q = useDevbox(listed.id);
  // The list copy follows every event; the GET adds the owner's port URLs and the log.
  const b = q.data ? { ...listed, ports: q.data.devbox.ports, config: q.data.devbox.config ?? listed.config } : listed;
  const c = can(b, me);
  const fallback = useSetting("ui.devboxes.default_pane");
  const tab: Pane = pane ?? (fallback === "shell" && b.state === "running" && !c.shell ? "shell" : "overview");
  const failed = b.state === "setup_failed" || b.state === "failed";
  const step = busy(b.state) ? stepLabel(b.step) : "";
  return (
    <>
      {/* Narrow: the title keeps its room and the buttons wrap under it. */}
      <header className="flex flex-wrap items-center gap-x-3 gap-y-2 border-b border-line px-4 py-3">
        <StateMark b={b} />
        <div className="min-w-0 flex-1 basis-56">
          <Truncated as="div" className="font-display text-[15px] font-semibold">
            <h2 className="contents">{b.name}</h2>
          </Truncated>
          <p className="flex min-w-0 items-center gap-1 text-2xs text-fg-subtle">
            <span className={cn("shrink-0", toneText[stateTone(b.state)])}>{stateLabel[b.state]}</span>
            {step && <span className="shrink-0">· {step}</span>}
            {b.state === "running" && (
              <>
                <span>·</span>
                <IdleLine b={b} className="shrink-0" />
              </>
            )}
            <span>·</span>
            <Truncated className="min-w-0 font-mono">
              {b.repository}
              {b.branch && `@${b.branch}`}
            </Truncated>
          </p>
        </div>
        <div className="flex items-center gap-3">
          <Tip content={c.open || "Open its browser editor in a new tab"} shortcut={c.open ? undefined : ["o"]}>
            {/* The span takes the hover: a disabled button has no tooltip of its own. */}
            <span className="inline-flex">
              <Button size="sm" variant={c.open ? "secondary" : "primary"} icon={Code2} disabled={!!c.open} onClick={() => openEditor(b)}>
                Open in browser IDE
              </Button>
            </span>
          </Tip>
          <IconButton label={c.shell || "Open shell (T)"} size="icon-sm" icon={SquareTerminal} disabled={!!c.shell} onClick={() => onPane("shell")} />
          {b.state === "stopped" ? (
            <IconButton label={c.start || "Start (S)"} size="icon-sm" icon={Play} disabled={!!c.start} onClick={() => startDevbox(b).catch(swallow)} />
          ) : (
            <IconButton label={c.stop || "Stop (S)"} size="icon-sm" icon={Square} disabled={!!c.stop} onClick={() => stopDevbox(b, me).catch(swallow)} />
          )}
          <DropdownMenu align="end" entries={devboxMenu(b, me, () => onPane("shell"), onGone)} trigger={<IconButton label="More" size="icon-sm" icon={MoreHorizontal} />} />
        </div>
      </header>

      <Banners b={b} me={me} failed={failed} retry={c.rebuild} git={b.state === "running" ? q.data?.git : undefined} docs={q.data?.docs} onGit={onGit} />

      <Tabs
        className="px-4"
        aria-label="Dev box views"
        value={tab}
        onChange={onPane}
        items={[
          { value: "overview", label: "Overview", icon: Info },
          { value: "shell", label: "Shell", icon: SquareTerminal, disabled: c.shell || undefined, shortcut: ["t"] },
        ]}
      />

      {tab === "shell" && !c.shell && b.sandboxId ? (
        <div className="flex min-h-0 flex-1 p-3">
          <SandboxTerminal key={b.sandboxId} id={b.sandboxId} name={b.name} popOut={{ projectId: b.projectId, envId: b.environmentId }} />
        </div>
      ) : tab === "shell" ? (
        <EmptyState
          icon={SquareTerminal}
          title="No shell right now"
          body={c.shell || "Its sandbox is not running."}
          action={
            b.state === "stopped" && !c.start ? (
              <Button size="sm" icon={Play} onClick={() => startDevbox(b).catch(swallow)}>
                Start
              </Button>
            ) : undefined
          }
        />
      ) : (
        <div className="flex min-h-0 flex-1 flex-col gap-4 overflow-y-auto p-4">
          <Log lines={q.data?.log} fetching={q.isFetching} error={q.error} onRetry={() => void q.refetch()} />
          <Ports ports={b.ports ?? []} owner={b.ownerId === me.id} running={b.state === "running"} onOpen={(port) => void openPort(b, port)} />
          <Container b={b} />
        </div>
      )}
    </>
  );
}

function Banner({ tone, icon: Icon, children, action }: { tone: "warning" | "danger" | "info"; icon: LucideIcon; children: ReactNode; action?: ReactNode }) {
  const spring = useSpring("bouncy");
  const cls = { warning: "bg-warning/10 text-warning", danger: "bg-danger/10 text-danger", info: "bg-accent/10 text-fg" }[tone];
  return (
    <motion.div
      layout="position"
      initial={{ opacity: 0, scale: 0.98 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: 0.98 }}
      transition={spring}
      role={tone === "info" ? "status" : "alert"}
      className={cn("mx-4 mt-3 flex flex-wrap items-start gap-x-2.5 gap-y-2 rounded-md px-3 py-2 text-[13px] text-pretty", cls)}
    >
      <Icon size={15} className="mt-0.5 shrink-0" />
      <div className="min-w-0 flex-1 basis-56 break-words select-text">{children}</div>
      {action}
    </motion.div>
  );
}

function Banners({ b, me, failed, retry, git, docs, onGit }: { b: Devbox; me: Me; failed: boolean; retry: string | false; git?: DevboxGitPush; docs?: string; onGit(host?: string): void }) {
  const push = pushBanner(git?.state);
  const cut = cutOff(b);
  return (
    <AnimatePresence initial={false}>
      {push && git && (
        <Banner
          key="push"
          tone={push}
          icon={KeyRound}
          action={
            fixedByToken(git.state) && (
              <Button size="xs" icon={KeyRound} onClick={() => onGit(git.host)}>
                {git.state === "rejected" ? "Replace token" : "Add a token"}
              </Button>
            )
          }
        >
          {git.message}
        </Banner>
      )}
      {b.removedAt && (
        <Banner key="removed" tone="warning" icon={TriangleAlert}>
          <SettingText
            text={`${b.ownerId === me.id ? "You" : "Its owner"} left the project on ${new Date(b.removedAt).toLocaleString()}, so this dev box is stopped, and is deleted for good once the time in devbox.member_grace is over. If they come back before that, it is kept.`}
          />
        </Banner>
      )}
      {b.notice && (
        <Banner key="notice" tone="info" icon={Info}>
          {b.notice}
        </Banner>
      )}
      {cut && (
        <Banner key="cut" tone="warning" icon={Plug}>
          <BackendMessage lead={`Its ports cannot all be reached. It keeps running on ${b.nodeName}, and shells and SSH work.`} text={cut} /> <Guide href={docs} />
        </Banner>
      )}
      {failed && (
        <Banner
          key="failed"
          tone="danger"
          icon={TriangleAlert}
          action={
            !retry && (
              <Button size="xs" icon={Hammer} onClick={() => rebuildDevbox(b).catch(swallow)}>
                {b.volumeDriver ? "Retry setup" : "Rebuild…"}
              </Button>
            )
          }
        >
          <span className="font-medium">{b.state === "setup_failed" ? `Setup failed${b.step ? ` at ${b.step}` : ""}.` : "It could not be made."}</span> <SettingText text={b.message || "Its log below says what went wrong."} /> <Guide href={docs} />
        </Banner>
      )}
    </AnimatePresence>
  );
}

function Section({ icon: Icon, title, busy: spinning, children, extra }: { icon: LucideIcon; title: string; busy?: boolean; children: ReactNode; extra?: ReactNode }) {
  return (
    <section className="flex flex-col gap-2">
      <h3 className="flex items-center gap-2 text-xs font-medium text-fg-muted">
        <Icon size={13} />
        {title}
        {/* The scan spinner's slot is always there: fetching never moves the title. */}
        <span className="grid size-3.5 place-items-center" aria-hidden={!spinning}>
          {spinning && <SpinnerScan size={14} className="text-fg-subtle" />}
        </span>
        <span className="flex-1" />
        {extra}
      </h3>
      {children}
    </section>
  );
}

function Log({ lines, fetching, error, onRetry }: { lines?: string[]; fetching: boolean; error: unknown; onRetry(): void }) {
  const box = useRef<HTMLPreElement>(null);
  const stick = useRef(true);
  useEffect(() => {
    const el = box.current;
    if (el && stick.current) el.scrollTop = el.scrollHeight;
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- follow the log as it grows
  }, [lines]);
  return (
    <Section
      icon={ScrollText}
      title="Setup log"
      busy={fetching}
      extra={lines?.length ? <IconButton label="Copy log" size="icon-sm" variant="ghost" icon={Copy} onClick={() => copy(lines.join("\n"), "Setup log")} /> : undefined}
    >
      {error && !lines ? (
        <p role="alert" className="rounded-md bg-danger/10 px-3 py-2 text-[13px] text-danger">
          <ErrorText error={error} />{" "}
          <button type="button" className="underline" onClick={onRetry}>
            Try again
          </button>
        </p>
      ) : !lines ? (
        <Skeleton className="h-48 rounded-md" />
      ) : (
        <pre
          ref={box}
          onScroll={(e) => {
            const el = e.currentTarget;
            stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 24;
          }}
          className="h-48 overflow-auto rounded-md bg-surface-2 px-3 py-2 font-mono text-2xs leading-[18px] whitespace-pre-wrap text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)]"
        >
          {lines.length ? <LogLines lines={lines} /> : <span className="text-fg-subtle">Nothing yet.</span>}
        </pre>
      )}
    </Section>
  );
}

const portTone: Record<PortState, string> = { ready: "text-live", provisioning: "text-building", paused: "text-paused", error: "text-crashed", not_listening: "text-warning" };

function Ports({ ports, owner, running, onOpen }: { ports: DevboxPort[]; owner: boolean; running: boolean; onOpen(port: number): void }) {
  const spring = useSpring("snappy");
  return (
    <Section icon={Plug} title="Ports">
      {!ports.length ? (
        <p className="text-[13px] text-fg-subtle">{running ? "None forwarded. Add forwardPorts to its devcontainer.json and Rebuild." : "Its ports appear once it runs."}</p>
      ) : (
        <ul className="flex flex-col divide-y divide-line overflow-hidden rounded-md bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line)]">
          <AnimatePresence initial={false}>
            {ports.map((p) => (
              <motion.li key={p.port} layout="position" initial={{ opacity: 0, scale: 0.98 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring} className="flex h-10 items-center gap-2.5 px-3 text-[13px]">
                <Tip content="Private: only its owner reaches it, signed in">
                  <Lock size={13} className="shrink-0 text-fg-subtle" aria-label="Private" />
                </Tip>
                <span className="w-14 shrink-0 font-mono text-fg-muted tabular-nums">{p.port}</span>
                <Truncated className="min-w-0 flex-1 text-fg">{p.label || (p.editor ? "Editor" : `Port ${p.port}`)}</Truncated>
                <Tip content={p.message || portHint(p.state, p.port)}>
                  <span className={cn("w-24 shrink-0 text-right text-2xs", portTone[p.state])}>
                    {portStateText[p.state]}
                  </span>
                </Tip>
                <IconButton label={p.url ? "Copy URL" : "No URL yet"} size="icon-sm" variant="ghost" icon={Copy} disabled={!p.url} onClick={() => { if (p.url) copy(p.url, "URL"); }} />
                <IconButton
                  label={!owner ? "Only its owner opens it" : p.state === "error" ? "It cannot be reached now" : !p.url ? "Not ready yet" : `Open port ${p.port} in a new tab`}
                  size="icon-sm"
                  variant="ghost"
                  icon={ExternalLink}
                  disabled={!owner || !p.url || p.state === "error"}
                  onClick={() => (p.openUrl ? void window.open(p.openUrl, "_blank", "noopener") : onOpen(p.port))}
                />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}
    </Section>
  );
}

function Container({ b }: { b: Devbox }) {
  const { config, folder, image }: { config?: Devcontainer; folder: string; image?: string } = b;
  const rows: [string, ReactNode][] = [];
  rows.push(["Size", <span key="v" className="tabular-nums">{cores(b.cpu)} CPU · {bytes(b.memoryBytes)} memory · {bytes(b.diskBytes)} disk{b.gpu && " · 1 GPU"}</span>]);
  if (b.nodeName) rows.push(["Runs on", b.nodeName]);
  rows.push(["Read from", config?.path ? <code key="v" className="font-mono">{config.path}</code> : <SettingText key="v" text="No devcontainer.json: the default image (devbox.default_image)" />]);
  if (config?.dockerfile) rows.push(["Dockerfile", <code key="v" className="font-mono">{config.dockerfile}{config.context ? ` (context ${config.context})` : ""}</code>]);
  if (image || config?.image) rows.push(["Image", <code key="v" className="font-mono">{image || config?.image}</code>]);
  rows.push(["Folder", <code key="v" className="font-mono">{config?.workspaceFolder || folder}</code>]);
  if (config?.remoteUser) rows.push(["User", <code key="v" className="font-mono">{config.remoteUser}</code>]);
  if (config?.forwardPorts?.length) rows.push(["Forwards", <span key="v" className="font-mono tabular-nums">{config.forwardPorts.join(", ")}</span>]);
  if (config?.extensions?.length) rows.push(["Extensions", <span key="v">{config.extensions.join(", ")}</span>]);
  return (
    <Section icon={FileCode2} title="Dev container">
      <dl className="grid grid-cols-[6.5rem_1fr] gap-x-3 gap-y-1.5 text-[13px]">
        {rows.map(([k, v]) => (
          <div key={k} className="contents">
            <dt className="text-fg-subtle">{k}</dt>
            <dd className="min-w-0 text-fg">
              <Truncated as="div">{v}</Truncated>
            </dd>
          </div>
        ))}
      </dl>
      {!!config?.features?.length && (
        <div className="flex flex-wrap gap-1.5" aria-label="Features">
          {config.features.map((f) => (
            <Truncated key={f.ref} className="max-w-full rounded-full bg-surface-2 px-2 py-0.5 font-mono text-2xs text-fg-muted">
              {f.ref}
            </Truncated>
          ))}
        </div>
      )}
      {!!config?.notes?.length && (
        <div className="flex flex-col gap-1 rounded-md bg-surface-2 px-3 py-2 text-2xs text-fg-muted">
          <span className="font-medium text-fg">Read but not used here</span>
          <ul className="list-disc pl-4">
            {config.notes.map((n) => (
              <li key={n}>{n}</li>
            ))}
          </ul>
        </div>
      )}
    </Section>
  );
}
