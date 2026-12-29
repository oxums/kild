// What the function reaches with its own token (D358): a row for each store,
// queue, bucket and database its variables refer to, which opens to a whole
// function that uses it, to copy in the function's language. A line comes from
// a variable (D42), so nothing is connected or cut here, and the token is
// never shown: the code reads it from KILD_TOKEN.
//
// Patterns: a binding is listed by what it is, what it allows and its names
// (Cloudflare Workers, https://developers.cloudflare.com/workers/runtime-apis/bindings/);
// code in a box of one height that scrolls, with its copy button always in the
// same corner (Carbon, https://carbondesignsystem.com/components/code-snippet/usage/);
// an empty list says what will be here and has the way to fill it
// (NN/g, https://www.nngroup.com/articles/empty-state-interface-design/).
import { ArrowUpRight, Asterisk, Braces, Cable, ChevronRight, Focus, Link2, MoreHorizontal } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { lazy, Suspense, useId, useState, type ReactNode } from "react";
import { useResource, useStagedIds } from "@/api/queries";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import { canvasHandle } from "@/canvas/handle";
import { NodeIcon } from "@/canvas/NodeIcon";
import { DocsLink, Reveal } from "@/forms/widgets/common";
import { connectKVMenu } from "@/kv/connect";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { copy, errorText } from "@/panel/ops";
import { getPanel } from "@/panel/panel-store";
import { connectQueueMenu } from "@/queues/connect";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { nodeConnectMenu } from "@/templates/actions";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { FitSegmented, Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import type { FunctionConnectionView, FunctionLanguageView, FunctionSnippetView, FunctionView } from "./api";
import { accessText, fileIn, keepLanguage, lastLanguage, pickLanguage, stagedCount, stagedText } from "./connections";
import { useConnections } from "./queries";

const SnippetCode = lazy(() => import("./SnippetCode"));

/** The guide in the repository: relative links resolve against ui.docs.base_url (docs/). */
const GUIDE = "../site/src/content/docs/guides/webassembly-functions.mdx#use-kilds-stores-queues-buckets-and-databases";

const editVariables: MenuEntry = { kind: "item", label: "Edit variables", icon: Asterisk, onSelect: () => getPanel()?.setTab("variables") };

/** What the function's card offers on the canvas; what has no menu there (a bucket) is connected by a reference in Variables. */
const connectEntries = (envId: string, id: string): MenuEntry[] => [
  ...[nodeConnectMenu(envId, id), connectQueueMenu(envId, id), connectKVMenu(envId, id)].filter((m): m is MenuEntry => !!m),
  { kind: "separator" },
  editVariables,
];

export function ConnectionsPanel({ envId, fn }: { envId: string; fn: FunctionView }) {
  const { data, isPending, error, refetch } = useConnections(fn.id);
  const references = useResource(envId, fn.id)?.references;
  const drafted = useStagedIds(envId).has(fn.id);
  const [open, setOpen] = useState<string | null>();
  const [last, setLast] = useState(lastLanguage);

  if (isPending)
    return (
      <div aria-busy className="flex flex-col gap-2">
        <Skeleton className="h-12 rounded-[10px]" />
        <Skeleton className="h-12 rounded-[10px]" />
      </div>
    );
  if (!data)
    return (
      <EmptyState
        icon={Cable}
        title="Couldn't load the connections"
        body={errorText(error)}
        action={
          <Button size="sm" onClick={() => refetch()}>
            Try again
          </Button>
        }
      />
    );

  const { token, languages, connections } = data;
  // Decided once: a second connection that arrives later does not close the first.
  if (open === undefined && connections.length) setOpen(connections.length === 1 ? connections[0]!.id : null);
  const lang = pickLanguage(languages, last, { preset: fn.spec.preset, entry: fn.spec.entry || fn.code?.entry });
  const staged = drafted && references ? stagedCount(references, connections) : 0;
  const waiting = token.state === "not_deployed" || token.state === "no_runner";
  const never = token.state === "unsupported" || token.state === "fork" || token.state === "off";

  return (
    <div className="flex flex-col gap-2">
      <Reveal show={!!error}>
        <Notice warn>
          <span className="min-w-0 flex-1">Couldn't refresh the list, so it may be out of date. {error && errorText(error)}</span>
          <Button size="xs" onClick={() => refetch()}>
            Try again
          </Button>
        </Notice>
      </Reveal>
      <Reveal show={token.state !== "ready" && !!token.reason}>
        <Notice warn={!waiting && token.state !== "unsupported"}>
          <span className="min-w-0 flex-1">
            <SettingText text={token.reason} />
          </span>
        </Notice>
      </Reveal>

      <ul aria-label="Connections" className="flex flex-col gap-2 empty:hidden">
        <AnimatePresence initial={false}>
          {connections.map((c) => (
            <Row
              key={c.id}
              envId={envId}
              c={c}
              open={open === c.id}
              onToggle={() => setOpen(open === c.id ? null : c.id)}
              noToken={never ? (token.reason ?? "") : undefined}
              languages={languages}
              lang={lang}
              onLang={(id) => {
                setLast(id);
                keepLanguage(id);
              }}
            />
          ))}
        </AnimatePresence>
      </ul>
      {!connections.length && (
        <EmptyState
          icon={Cable}
          title="This function reaches nothing yet"
          body="Connect a store, queue, bucket or database, and the code to use it appears here."
          action={
            <Button size="sm" icon={Cable} aria-haspopup="menu" onClick={(e) => openContextMenu(e, () => connectEntries(envId, fn.id))}>
              Connect
            </Button>
          }
        />
      )}

      <Reveal show={staged > 0}>
        <p className="flex items-center gap-2 px-1 text-xs text-fg-muted">
          <span aria-hidden className="size-1.5 shrink-0 rounded-full bg-staged" />
          {stagedText(staged)}
        </p>
      </Reveal>
      {!!connections.length && (token.state === "ready" || waiting) && (
        <p className="px-1 text-2xs text-pretty text-fg-subtle">
          Uses this function's own token. Kild renews it, and it opens only what is listed here. <DocsLink href={GUIDE}>How it works</DocsLink>
        </p>
      )}
    </div>
  );
}

function Notice({ warn, children }: { warn: boolean; children: ReactNode }) {
  return <div className={cn("flex items-start gap-2 rounded-md px-3 py-2 text-xs text-pretty", warn ? "bg-warning/10 text-warning" : "bg-surface-2 text-fg-muted")}>{children}</div>;
}

/** blocked: why there is no code to copy. */
function rowMenu(envId: string, c: FunctionConnectionView, snippet: FunctionSnippetView | undefined, language: string, blocked: string | false): MenuEntry[] {
  const names = c.variables.map((v): MenuEntry => ({ kind: "item", label: v, onSelect: () => void copy(v, "variable name") }));
  return [
    { kind: "item", label: snippet ? `Copy code (${snippet.label}, ${language})` : "Copy code", icon: Braces, disabled: blocked || (snippet ? false : "There is no code for this one"), onSelect: () => void (snippet && copy(snippet.code, "code")) },
    { kind: "item", label: "Copy address", icon: Link2, disabled: blocked || (c.url ? false : "It has no address"), onSelect: () => void (c.url && copy(c.url, "address")) },
    c.variables.length === 1
      ? { kind: "item", label: "Copy variable name", icon: Asterisk, onSelect: () => void copy(c.variables[0]!, "variable name") }
      : { kind: "submenu", label: "Copy variable name", icon: Asterisk, items: names },
    { kind: "separator" },
    { kind: "item", label: `Open ${c.name}`, icon: ArrowUpRight, onSelect: () => canvasHandle.get()?.openResource(c.id) },
    { kind: "item", label: "Show on canvas", icon: Focus, onSelect: () => canvasHandle.get()?.fit([c.id]) },
    mentionItem(resourceMention(envId, c.id, c.name)),
    editVariables,
  ];
}

/** noToken: why the function gets no token; the code would not work, so its variables are shown instead. */
function Row({ envId, c, open, onToggle, noToken, languages, lang, onLang }: { envId: string; c: FunctionConnectionView; open: boolean; onToggle(): void; noToken: string | undefined; languages: FunctionLanguageView[]; lang: string; onLang(id: string): void }) {
  const id = useId();
  const icon = useResource(envId, c.id)?.icon;
  const spring = useSpring("bouncy");
  const unfold = useSpring("snappy");
  const reduce = useReduce();
  const [action, setAction] = useState<string>();
  const unreachable = c.state === "unreachable";
  const byHand = noToken !== undefined || unreachable;
  const actions = c.snippets.filter((s) => s.language === lang);
  const snippet = byHand ? undefined : (actions.find((s) => s.action === action) ?? actions[0]);
  const language = languages.find((l) => l.id === lang)?.label ?? lang;
  const menu = () => rowMenu(envId, c, snippet, language, unreachable ? "The data API does not lead here: use its variables" : byHand && "The function gets no token: use its variables");
  const onContextMenu = useContextMenu(menu);

  return (
    <motion.li
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, scale: reduce ? 1 : 0.97 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: reduce ? 1 : 0.97 }}
      transition={spring}
      onContextMenu={onContextMenu}
      className="rounded-[10px] bg-surface shadow-[0_0_0_1px_var(--color-line)]"
    >
      <div className="flex items-center rounded-[10px] pr-1.5 transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:bg-tint/[0.03]">
        <button
          type="button"
          aria-expanded={open}
          aria-controls={open ? id : undefined}
          onClick={onToggle}
          className="k-ring group flex h-12 min-w-0 flex-1 items-center gap-2.5 rounded-[10px] pr-1.5 pl-3 text-left transition-[scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-[0.99]"
        >
          <NodeIcon icon={icon} name={c.name} size={20} />
          <span className="flex min-w-0 flex-1 flex-col">
            <span className="truncate text-xs font-medium text-fg">{c.name}</span>
            <span className="truncate text-2xs text-fg-subtle" title={c.variables.join(", ")}>
              <span className={cn(!byHand && c.state === "sql_off" ? "text-warning" : "text-fg-muted")}>{accessText(c, byHand)}</span>
              {" · "}
              <span className="font-mono text-[10px]">{c.variables.join(", ")}</span>
            </span>
          </span>
          <ChevronRight size={13} aria-hidden className={cn("shrink-0 text-fg-faint transition-[rotate,color] duration-[calc(180ms*var(--k-dur,1))] ease-out group-hover:text-fg-muted", open && "rotate-90")} />
        </button>
        <DropdownMenu align="end" entries={menu} trigger={<IconButton label={`More for ${c.name}`} size="icon-sm" icon={MoreHorizontal} />} />
      </div>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div
            key="code"
            id={id}
            initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
            transition={unfold}
            className="overflow-hidden"
          >
            <div className="flex flex-col gap-2 border-t border-line p-2.5">
              {byHand ? (
                <>
                  <Reason text={unreachable ? c.reason : noToken} />
                  <ul aria-label="Variables" className="flex flex-col">
                    {c.variables.map((v) => (
                      <li key={v} className="flex h-7 items-center gap-2">
                        <code className="min-w-0 flex-1 truncate font-mono text-[11px] text-fg">{v}</code>
                        <CopyButton text={v} what={`the name ${v}`} />
                      </li>
                    ))}
                  </ul>
                </>
              ) : (
                <>
                  {/* The key in it is a link for admins, who can turn it on; the words say so to everyone else. */}
                  <Reason text={c.reason} warn />
                  {actions.length > 1 && snippet && <FitSegmented aria-label="What the code does" value={snippet.action} onChange={setAction} items={actions.map((s) => ({ value: s.action, label: s.label }))} />}
                  {snippet && (
                    <div className="overflow-hidden rounded-md bg-canvas shadow-[inset_0_0_0_1px_var(--color-line)]">
                      <div className="flex h-9 items-center justify-between gap-2 border-b border-line px-1.5">
                        <Segmented size="sm" aria-label="Language" value={lang} onChange={onLang} items={languages.map((l) => ({ value: l.id, label: l.label }))} />
                        <CopyButton text={snippet.code} what="code" />
                      </div>
                      <Code snippet={snippet} language={language} />
                    </div>
                  )}
                  {c.url && (
                    <div className="flex h-6 items-center gap-2 pr-1.5 pl-1 text-xs">
                      <span className="shrink-0 text-fg-subtle">Address</span>
                      <code className="min-w-0 flex-1 truncate font-mono text-[11px] text-fg-muted select-all" title={c.url}>
                        {c.url}
                      </code>
                      <CopyButton text={c.url} what="address" />
                    </div>
                  )}
                </>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </motion.li>
  );
}

function Reason({ text, warn }: { text: string | undefined; warn?: boolean }) {
  if (!text) return null;
  return (
    <p className={cn("px-1 text-xs text-pretty", warn ? "text-warning" : "text-fg-muted")}>
      <SettingText text={text} />
    </p>
  );
}

/** One height for every action and language, so a switch only fades. Each keeps to its own scroll position, from the top. */
function Code({ snippet, language }: { snippet: FunctionSnippetView; language: string }) {
  const height = useSetting("ui.functions.connections.code_height");
  const fade = { duration: 0.15 / useSetting("ui.motion.speed") };
  return (
    <div className="relative" style={{ height }}>
      <AnimatePresence initial={false}>
        <motion.section
          key={`${snippet.action}/${snippet.language}`}
          aria-label={`${snippet.label}, ${language}`}
          tabIndex={0} // it scrolls, so the keyboard must reach it
          initial={{ opacity: 0 }}
          animate={{ opacity: 1 }}
          exit={{ opacity: 0 }}
          transition={fade}
          // The ring is drawn inside: the box clips what is outside it.
          className="k-no-ring absolute inset-0 overflow-auto focus-visible:shadow-[inset_0_0_0_2px_var(--color-focus)] [scrollbar-width:thin]"
        >
          <pre className="w-max p-3 font-mono text-2xs leading-5 text-fg select-text">
            <Suspense fallback={snippet.code}>
              <SnippetCode code={snippet.code} file={fileIn[snippet.language] ?? ""} />
            </Suspense>
          </pre>
        </motion.section>
      </AnimatePresence>
    </div>
  );
}
