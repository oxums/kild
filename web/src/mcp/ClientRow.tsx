// One agent: its logo, how it stands and its fastest action on the row; opened,
// the steps. Everything on the row is also in its menus.
//
// The token lives in this component only: it is shown once, never stored, and
// gone when the page closes (or its row's choices change and come back: it is
// kept per choice, as a token can't change what it may do).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Ban, Check, ChevronDown, Copy, Ellipsis, ExternalLink, FileText, KeyRound, Link2, Plus } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { projectsQuery } from "@/api/queries";
import { router } from "@/app/router";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { tokensApi } from "@/tokens/api";
import { ago, defaultExpiry, expiryChoices, fullDate, maxLifetime, parsePresets, shortDuration, tokenState } from "@/tokens/logic";
import { revokeToken } from "@/tokens/ops";
import { CodeBlock, CopyPill, PassMark, ProblemCard, problemOf, useCopy, useNow, type Problem } from "@/tokens/parts";
import { putTokens, useTokenOptions, useTokens } from "@/tokens/queries";
import type { NewToken, Token } from "@/tokens/types";
import { Button, buttonVariants, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Disclosure } from "@/ui/disclosure";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { FitSegmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { SwapLabel } from "@/ui/swap-label";
import { Tip, Truncated } from "@/ui/tooltip";
import { ACCESS, fileSecret, isTokenOf, mcpUrl, primary, saveCommand, savedIn, secretFor, tokenName, type Access, type Client, type McpOptions, type Secret, type System } from "./clients";
import { ClientLogo } from "./logos";

export interface Choices {
  origin: string;
  system: System;
  project?: { id: string; name: string };
  access: Access;
  allOperations: boolean;
  name: string;
  envVar: string;
  toolsOff: boolean;
}

const SECRET_LABEL: Record<Secret, (envVar: string, file: boolean) => string> = {
  ask: () => "Asks for it",
  env: () => "From a variable",
  inline: (_, file) => (file ? "In the file" : "In the command"),
};

export function ClientRow({ client: c, open, onOpen, choices }: { client: Client; open: boolean; onOpen(on: boolean): void; choices: Choices }) {
  const { origin, system, project, access, allOperations, name, envVar } = choices;
  const spring = useSpring("snappy");
  const now = useNow();
  const start = useSetting("ui.tokens.mcp_secret");
  const [want, setWant] = useState<Secret>();
  const [made, setMade] = useState<Record<string, NewToken>>({});
  const what = `${project?.id ?? ""} ${access}`;
  const fresh = made[what];

  const secret = secretFor(c, want ?? start);
  const o: McpOptions = { origin, system, secret, projectId: project?.id, readOnly: access === "read", allOperations, name, envVar, token: fresh?.secret };
  const way = primary(c, o);
  const file = c.file(o);
  const url = mcpUrl(o);
  const text = way.kind === "link" ? "" : way.text;
  const noun = way.kind === "command" ? `${c.label} command` : `${c.label} configuration`;
  const copied = useCopy(text, noun, () => onOpen(true));

  // Only tokens this address takes: a token counts as used even when it is refused for another project.
  const fits = (t: Token) => !project || (!t.environmentId && (!t.projectId || t.projectId === project.id));
  const mine = useTokens().data?.filter((t) => isTokenOf(c, t.name) && tokenState(t, now) === "active" && fits(t));
  const used = mine?.filter((t) => t.lastUsedAt).sort((a, b) => Date.parse(b.lastUsedAt!) - Date.parse(a.lastUsedAt!))[0];

  const dir = useQuery(projectsQuery).data;
  const revoke = async (t: Token) => {
    if (!(await revokeToken(t, dir))) return;
    // its secret is of no use now: the row offers a new one
    setMade((m) => Object.fromEntries(Object.entries(m).filter(([, n]) => n.token.id !== t.id)));
  };

  const entries = (): MenuEntry[] => [
    way.kind === "link"
      ? { kind: "item", label: `Add to ${c.label}`, icon: ExternalLink, onSelect: () => (onOpen(true), location.assign(way.href)) }
      : { kind: "item", label: way.kind === "command" ? "Copy command" : "Copy configuration", icon: Copy, onSelect: () => (onOpen(true), void copy(text, noun)) },
    ...(way.kind === "file" ? [] : [{ kind: "item" as const, label: "Copy configuration", icon: FileText, onSelect: () => void copy(c.file({ ...o, secret: fileSecret(c, secret) }).code, `${c.label} configuration`) }]),
    ...(c.id === "other" ? [] : [{ kind: "item" as const, label: "Copy file path", icon: FileText, onSelect: () => void copy(file.path, "path") }]),
    { kind: "item", label: "Copy address", icon: Link2, onSelect: () => void copy(url, "address") },
    { kind: "separator" },
    ...(fresh ? [{ kind: "item" as const, label: "Copy its token", icon: KeyRound, onSelect: () => void copy(fresh.secret, "token") }] : open ? [] : [{ kind: "item" as const, label: "Create a token…", icon: Plus, onSelect: () => onOpen(true) }]),
    { kind: "item", label: "All API tokens", icon: KeyRound, onSelect: () => void router.navigate({ to: "/tokens" }) },
    ...(mine?.length === 1
      ? [{ kind: "item" as const, label: "Revoke its token…", icon: Ban, danger: true, onSelect: () => void revoke(mine[0]!) }]
      : mine?.length
        ? [{ kind: "submenu" as const, label: "Revoke a token", icon: Ban, items: mine.map((t): MenuEntry => ({ kind: "item", label: `${t.name}, ${t.lastUsedAt ? `used ${ago(Date.parse(t.lastUsedAt), now)}` : "not used yet"}…`, danger: true, onSelect: () => void revoke(t) })) }]
        : []),
  ];
  const menu = useContextMenu(entries);
  const bodyId = `mcp-${c.id}-steps`;

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- every entry is also in the More menu
    <li id={`mcp-${c.id}`} onContextMenu={menu} className="scroll-m-4">
      <div className="flex h-14 items-center gap-2 pr-3">
        <button type="button" onClick={() => onOpen(!open)} aria-expanded={open} aria-controls={bodyId} className="k-ring group flex h-full min-w-0 flex-1 items-center gap-3 rounded-md pl-4 text-left outline-none">
          <span className="grid size-8 shrink-0 place-items-center rounded-[9px] bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]">
            <ClientLogo client={c} size={20} />
          </span>
          <span className="flex min-w-0 flex-1 flex-col leading-4">
            <span className="flex min-w-0 items-center gap-1.5">
              <Truncated className="text-[13px] font-medium text-fg">{c.label}</Truncated>
              <motion.span animate={{ rotate: open ? 0 : -90 }} transition={spring} className="shrink-0 text-fg-faint transition-colors duration-150 group-hover:text-fg-muted">
                <ChevronDown size={13} aria-hidden />
              </motion.span>
            </span>
            <span className="flex min-w-0 items-center gap-1.5 text-2xs text-fg-subtle">
              {used && <span className="size-1.5 shrink-0 rounded-full bg-live" aria-hidden />}
              <Truncated>{used ? `Connected, last used ${ago(Date.parse(used.lastUsedAt!), now)}` : mine?.length ? "Has a token, not used yet" : c.id === "other" ? "Address and header" : HOW[way.kind]}</Truncated>
            </span>
          </span>
        </button>
        {way.kind === "link" ? (
          <a href={way.href} aria-label={`Add to ${c.label}`} onClick={() => onOpen(true)} className={cn(buttonVariants({ size: "md" }), WIDE)}>
            <ExternalLink aria-hidden strokeWidth={1.9} />
            <span>
              Add<span className="hidden sm:inline"> to {c.label}</span>
            </span>
          </a>
        ) : (
          <Button aria-label={`${way.kind === "command" ? "Copy command" : "Copy configuration"} for ${c.label}`} onClick={() => copied.run()} className={cn(WIDE, copied.copied && "text-live")}>
            <Swap done={copied.copied} label={way.kind === "command" ? "Copy command" : "Copy configuration"} />
          </Button>
        )}
        <DropdownMenu align="end" trigger={<IconButton label={`More for ${c.label}`} icon={Ellipsis} />} entries={entries()} />
      </div>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div id={bodyId} key="steps" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <ol className="flex flex-col gap-4 px-4 pt-1 pb-4 sm:pl-15">
              <Step n={1} title={`Give ${c.id === "other" ? "it" : c.label} a token`}>
                <TokenStep key={what} client={c} choices={choices} fresh={fresh} onMade={(t) => setMade((m) => ({ ...m, [what]: t }))} />
              </Step>
              {secret === "env" && (
                <Step n={2} title={`Save it as ${envVar}`}>
                  <SaveVariable client={c} system={system} envVar={envVar} />
                </Step>
              )}
              <Step n={secret === "env" ? 3 : 2} title={way.kind === "link" ? `Add Kild to ${c.label}` : way.kind === "command" ? "Run the command" : c.id === "other" ? "Connect with this address and header" : "Add Kild to its configuration"}>
                {c.secrets.length > 1 && (
                  <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                    <span className="text-fg-muted">The token</span>
                    <div className="min-w-44 flex-1">
                      <FitSegmented<Secret> value={secret} onChange={setWant} aria-label="How it gets the token" items={c.secrets.map((s) => ({ value: s, label: SECRET_LABEL[s](envVar, s === "inline" && primary(c, { ...o, secret: s }).kind === "file") }))} />
                    </div>
                  </div>
                )}
                <p>{secretHint(c, secret, way.kind, envVar, !!fresh)}</p>
                {way.kind === "link" ? (
                  <a href={way.href} className={cn(buttonVariants({ variant: "primary" }), "self-start")}>
                    <ExternalLink aria-hidden strokeWidth={1.9} />
                    Add to {c.label}
                  </a>
                ) : way.kind === "command" ? (
                  <CodeBlock code={way.text} what={noun} wrap />
                ) : (
                  <FileBlock client={c} o={o} />
                )}
                {c.note && <p className="text-fg-subtle">{c.note}</p>}
                {way.kind !== "file" && (
                  <Disclosure label={way.kind === "link" ? `Nothing opened? Use the file` : "Or use the file"}>
                    <FileBlock client={c} o={{ ...o, secret: fileSecret(c, secret) }} />
                    {fileSecret(c, secret) === "inline" && <p>The token is in these lines, so don't share or commit the file.</p>}
                    {fileSecret(c, secret) !== secret && fileSecret(c, secret) === "env" && (
                      <>
                        <p>The file only names {envVar}, so save the token as that first:</p>
                        <SaveVariable client={c} system={system} envVar={envVar} />
                      </>
                    )}
                  </Disclosure>
                )}
              </Step>
              <Step n={secret === "env" ? 4 : 3} title="See that it works" last>
                <Connected client={c} token={fresh ? (mine?.find((t) => t.id === fresh.token.id) ?? fresh.token) : used} waiting={!!fresh || !!mine?.length} off={choices.toolsOff} now={now} />
                <p>{c.then}</p>
              </Step>
            </ol>
          </motion.div>
        )}
      </AnimatePresence>
    </li>
  );
}

/** One width for every row's button, so they line up. */
const WIDE = "sm:w-[168px]";
const HOW = { command: "One command", link: "One click", file: "Configuration file" } as const;

const SHELL: Record<System, string> = { mac: "Terminal", linux: "a terminal", powershell: "PowerShell", cmd: "Command Prompt" };

function SaveVariable({ client: c, system, envVar }: { client: Client; system: System; envVar: string }) {
  return (
    <>
      <p>
        Run this in {SHELL[system]}. When it asks, copy the token above and paste it. It is kept in {savedIn(system, envVar)}, for your account only. Then {system === "cmd" ? "open a new Command Prompt and " : ""}start {c.id === "other" ? "the agent" : c.label} again, so that it sees the variable.
      </p>
      <CodeBlock code={saveCommand(system, envVar)} what="command that saves the token" wrap />
    </>
  );
}

function secretHint(c: Client, s: Secret, kind: "command" | "link" | "file", envVar: string, fresh: boolean): string {
  if (s === "ask") return "Run it, and when it asks, copy the token above and paste it. So it is not in your shell's history, only in the agent's own settings.";
  if (s === "env") return kind === "link" ? `The link holds the address and the name ${envVar}, never the token.` : `It only names ${envVar}: the token is neither in it nor in your shell's history.`;
  const put = fresh ? "Your new token is already in it." : "Put your token where it says so, or create one above and it is filled in.";
  if (kind === "command") return `${put} Your shell keeps the command in its history, the token with it: choose this only on a computer that is yours alone.`;
  return `${put} ${c.id === "other" ? "Whoever has the token can do what it may, so don't share or commit it." : "The token stays in that file, so don't share or commit it."}`;
}

function FileBlock({ client: c, o }: { client: Client; o: McpOptions }) {
  const f = c.file(o);
  return (
    <div className="flex flex-col gap-1.5">
      <p className="text-fg-muted">
        <span className={cn("break-words", c.id !== "other" && /[\\/]/.test(f.path) && "font-mono text-[11.5px]")}>{f.path}</span>
        {f.open && <span className="text-fg-subtle"> · {f.open}</span>}
      </p>
      <CodeBlock code={f.code} what={`${c.label} configuration`} maxHeight={280} wrap />
      {/^(\{|extensions:)/.test(f.code) && <p className="text-2xs text-fg-subtle">If the file already has content, add only the “{o.name}” part beside the others.</p>}
    </div>
  );
}

function Swap({ done, label }: { done: boolean; label: string }) {
  return (
    <>
      <SwapLabel
        active={done ? "y" : "n"}
        items={{
          n: (
            <>
              <Copy size={14} strokeWidth={1.9} aria-hidden />
              <span className="sm:hidden">Copy</span>
              <span className="hidden sm:inline">{label}</span>
            </>
          ),
          y: (
            <>
              <Check size={14} strokeWidth={2.75} aria-hidden />
              Copied
            </>
          ),
        }}
      />
      <span aria-live="polite" className="sr-only">
        {done ? "Copied" : ""}
      </span>
    </>
  );
}

function Step({ n, title, last, children }: { n: number; title: string; last?: boolean; children: ReactNode }) {
  return (
    <li className="relative flex gap-3">
      {!last && <span aria-hidden className="absolute top-6 -bottom-4 left-[9px] w-px bg-line" />}
      <span aria-hidden className="tabular grid size-[19px] shrink-0 place-items-center rounded-full bg-surface-3 text-2xs font-semibold text-fg-muted">
        {n}
      </span>
      <div className="flex min-w-0 flex-1 flex-col gap-2 text-xs text-pretty text-fg-subtle">
        <h3 className="text-[13px] leading-[19px] font-medium text-fg">{title}</h3>
        {children}
      </div>
    </li>
  );
}

// ---------------------------------------------------------------- the token

/** A project's token never manages the project (core/authz: no Manage or Update). */
const may = (access: Access, project: boolean) => ({ read: "It can only read.", stage: "It prepares changes; you apply them.", all: project ? "It may do what you may there, except manage the project and its members." : "It may do everything you may." })[access];

function TokenStep({ client: c, choices, fresh, onMade }: { client: Client; choices: Choices; fresh?: NewToken; onMade(t: NewToken): void }) {
  const { project, access } = choices;
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const now = useNow();
  const opts = useTokenOptions().data;
  const type = project ? "prj" : "pat";
  const max = maxLifetime(opts?.limits, type);
  const presets = expiryChoices(parsePresets(useSetting("ui.tokens.expiry_presets")), max, type).filter((x) => !x.disabled);
  const def = defaultExpiry(useSetting("ui.tokens.default_expiry"), max);
  const [picked, setPicked] = useState<number>();
  const life = picked ?? def;
  const lives = presets.some((p) => p.ms === def) ? presets : [...presets, { ms: def, label: shortDuration(def) }].sort((a, b) => a.ms - b.ms);
  const [problem, setProblem] = useState<Problem | null>(null);
  const rights = ACCESS.find((a) => a.value === access)!;
  // The button that made it is gone then, and the focus with it: Copy, the next step, takes it. Not when the row opens again.
  const justMade = useRef(false);

  const create = async () => {
    setProblem(null);
    try {
      const t = await tokensApi.create({ type, name: tokenName(c, project?.name), projectId: project?.id, scopes: rights.scopes, expiresAt: new Date(Date.now() + life).toISOString() });
      putTokens(qc, t.token);
      justMade.current = true;
      onMade(t);
    } catch (e) {
      const p = problemOf(e);
      // The usual reason here, and the general advice (ask for manage access) is not the way out.
      if (project && e instanceof ApiError && e.status === 403) setProblem({ ...p, why: `A token for one project needs the right to deploy in ${project.name}, and you don't have it.`, fix: "Choose “All your projects” under Project: that token can do no more than you. Or ask a project admin for the deployer role." });
      else setProblem(p);
    }
  };

  return (
    <>
      <p>
        {project ? <>Works in <b className="font-medium text-fg-muted">{project.name}</b> only.</> : "Works in all your projects."} {may(access, !!project)}
      </p>
      <AnimatePresence initial={false} mode="popLayout">
        {fresh ? (
          <motion.div key="made" initial={{ opacity: 0, y: reduce ? 0 : 6, scale: reduce ? 1 : 0.98 }} animate={{ opacity: 1, y: 0, scale: 1 }} transition={spring} className="flex flex-col gap-1.5">
            <div className="flex h-11 items-center gap-2 rounded-md bg-bg/70 pr-1.5 pl-3 shadow-[0_0_0_1px_var(--color-line-strong)]">
              <code className="min-w-0 flex-1 truncate font-mono text-[12px] text-fg select-all">{fresh.secret}</code>
              <CopyPill
                text={fresh.secret}
                what="token"
                primary
                ref={(el) => {
                  if (el && justMade.current) el.focus();
                  justMade.current = false;
                }}
              />
            </div>
            <p className="text-warning">Shown once: it is gone when you leave this page. Expires {fullDate(fresh.token.expiresAt)}.</p>
          </motion.div>
        ) : (
          <motion.div key="make" exit={{ opacity: 0, transition: { duration: 0.1 } }} className="flex flex-col gap-1.5">
            <div className="flex flex-wrap items-center gap-2">
              <Button variant="primary" icon={KeyRound} onClick={create}>
                Create token
              </Button>
              <Tip content={`Expires ${fullDate(new Date(now + life).toISOString())}`}>
                <span className="flex items-center gap-2">
                  <span>for</span>
                  <Select value={String(life)} onChange={(v) => setPicked(Number(v))} aria-label="Expires after" className="w-24" items={lives.map((l) => ({ value: String(l.ms), label: l.label }))} />
                </span>
              </Tip>
            </div>
            <p>
              Have one already? Use it instead: what it may do is up to that token{project ? ", and one for another project is refused" : ""}. <Link to="/tokens" className="text-fg-muted underline decoration-fg-faint underline-offset-2 hover:text-fg">Your tokens</Link>
            </p>
          </motion.div>
        )}
      </AnimatePresence>
      {problem && <ProblemCard problem={problem} />}
    </>
  );
}

/** Waiting, then connected: the server says so when the token is used for the first time. */
function Connected({ client: c, token, waiting, off, now }: { client: Client; token?: Token; waiting: boolean; off: boolean; now: number }) {
  const at = token?.lastUsedAt;
  const spring = useSpring("bouncy");
  const label = at ? "Connected" : waiting ? (off ? "The MCP server is off, so it can't connect yet" : `Waiting for ${c.id === "other" ? "the agent" : c.label} to connect…`) : "Turns green once it connects";
  return (
    <div className={cn("flex h-9 items-center gap-2.5 rounded-md px-3 text-[13px] transition-[background-color,color] duration-300", at ? "bg-live/10 text-live" : "bg-surface-2 text-fg-muted")}>
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span key={at ? "y" : "n"} initial={{ opacity: 0, scale: 0.6 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.6 }} transition={spring} className="grid size-[18px] shrink-0 place-items-center">
          {at ? <PassMark pass /> : <span className={cn("size-2 rounded-full", waiting && !off ? "animate-pulse bg-building" : "bg-fg-faint")} />}
        </motion.span>
      </AnimatePresence>
      {/* The time ticks, so it is outside what screen readers announce. */}
      <span className="flex min-w-0">
        <output aria-live="polite" className="flex min-w-0">
          <Truncated>{label}</Truncated>
        </output>
        {at && <span className="shrink-0 whitespace-pre">, last used {ago(Date.parse(at), now)}</span>}
      </span>
    </div>
  );
}
