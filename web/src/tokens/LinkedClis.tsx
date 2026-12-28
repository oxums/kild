// Settings › API tokens › Linked CLIs: the tokens `kild link` minted through
// the browser sign-in (source "cli"), one row per machine: system icon, name
// (renamed inline), CLI version and system, last use and address, expiry, and
// Revoke. The context menu carries Rename, Copy token id and Revoke; every
// entry is also a visible button. These tokens are not repeated in Your tokens.
import { Ban, MoreHorizontal, Pencil, SquareTerminal } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState, type KeyboardEvent } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Input } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { deviceLine, isCliToken, osLabel } from "./device";
import { ago, fullDate, tokenState, type Directory } from "./logic";
import { cliMenu } from "./menus";
import { renameToken, revokeToken } from "./ops";
import { Countdown, OsIcon, ScopeChips, ThroughMain, useNow } from "./parts";
import { useTokens } from "./queries";
import type { Token } from "./types";

const grid = "grid grid-cols-[28px_minmax(0,1fr)_minmax(0,120px)_92px_92px_auto] items-center gap-3";

export function LinkedClis({ card, dir }: { card: string; dir?: Directory }) {
  const q = useTokens();
  const now = useNow();
  const list = (q.data ?? []).filter((t) => isCliToken(t) && tokenState(t, now) === "active");
  const stagger = useSetting("ui.tokens.list_stagger");
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const [renaming, setRenaming] = useState<string | null>(null);

  return (
    <div className={card}>
      {q.isPending ? (
        <div className={cn(grid, "min-h-[52px] px-4")}>
          <Skeleton className="size-7 rounded-md" />
          <span className="flex flex-col gap-1">
            <Skeleton className="h-4 w-44" />
            <Skeleton className="h-3.5 w-56" />
          </span>
          <Skeleton className="h-4 w-20" />
          <Skeleton className="h-4 w-14" />
          <Skeleton className="h-4 w-12" />
          <span />
        </div>
      ) : q.isError ? null : !list.length ? (
        // One quiet line: the regular list above already explains its own errors.
        <p className="k-rise flex min-h-[52px] items-center gap-2 px-4 text-xs text-fg-subtle">
          <SquareTerminal size={14} aria-hidden className="shrink-0" />
          <span>
            Run <code className="rounded-[4px] bg-surface-3 px-1 font-mono text-[11px] text-fg select-all">kild link</code> in a terminal to sign in the CLI with your browser.
          </span>
        </p>
      ) : (
        <AnimatePresence initial={true}>
          {list.map((t, i) => (
            <motion.div
              key={t.id}
              layout="position"
              initial={{ opacity: 0, y: reduce ? 0 : 6 }}
              animate={{ opacity: 1, y: 0, transition: { ...spring, delay: (i * stagger) / 1000 } }}
              exit={{ opacity: 0, transition: { duration: 0.12 } }}
              className={cn(i > 0 && "border-t border-line")}
            >
              <CliRow t={t} now={now} dir={dir} renaming={renaming === t.id} onRename={(on) => setRenaming(on ? t.id : null)} />
            </motion.div>
          ))}
        </AnimatePresence>
      )}
    </div>
  );
}

function CliRow({ t, now, dir, renaming, onRename }: { t: Token; now: number; dir?: Directory; renaming: boolean; onRename(on: boolean): void }) {
  const h = { rename: () => onRename(true), revoke: () => void revokeToken(t, dir) };
  const menu = useContextMenu(() => cliMenu(t, h));
  const d = t.device;
  const ip = t.lastUsedIp || d?.ip;
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button
    <div onContextMenu={menu} className={cn(grid, "group min-h-[52px] px-4 py-2")}>
      <Tip content={d ? osLabel(d.os, d.arch) : "Unknown system"}>
        <span>
          <OsIcon os={d?.os ?? ""} />
        </span>
      </Tip>
      <div className="min-w-0">
        <div className="flex h-5 items-center gap-2 text-[13px] text-fg">
          {renaming ? <RenameInput t={t} onDone={() => onRename(false)} /> : <span className="truncate" onDoubleClick={() => onRename(true)}>{t.name}</span>}
          {!renaming && <ScopeChips scopes={t.scopes} max={2} everything="everything" />}
          {!renaming && <ThroughMain device={t.device} />}
        </div>
        <div className="truncate text-2xs text-fg-subtle">{d ? `${deviceLine(d)} · ${osLabel(d.os, d.arch)}` : "kild CLI"}</div>
      </div>
      <span className="truncate text-xs text-fg-muted">
        {t.lastUsedAt ? (
          <Tip content={`${ip ? `From ${ip} · ` : ""}${fullDate(t.lastUsedAt)}`}>
            <span className="tabular">{ago(Date.parse(t.lastUsedAt), now)}</span>
          </Tip>
        ) : (
          <span className="text-fg-faint">Not yet</span>
        )}
      </span>
      <Tip content={d?.ip && d.ip !== ip ? `Linked from ${d.ip}` : "Address of the last use"}>
        <span className="truncate font-mono text-2xs text-fg-subtle">{ip || "unknown"}</span>
      </Tip>
      <span className="truncate">
        <Countdown token={t} now={now} />
      </span>
      <span className="flex items-center justify-end gap-0.5">
        <span className="opacity-0 transition-opacity duration-150 group-hover:opacity-100 group-focus-within:opacity-100">
          <IconButton label="Rename" icon={Pencil} size="icon-sm" onClick={h.rename} />
        </span>
        <Button size="xs" variant="ghost" icon={Ban} onClick={h.revoke} className="hover:not-disabled:text-crashed">
          Revoke
        </Button>
        <IconButton label="More" icon={MoreHorizontal} size="icon-sm" onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, cliMenu(t, h))} />
      </span>
    </div>
  );
}

/** Stable, so it runs once when the field mounts (an inline arrow would reselect on every keystroke). */
const focusSelect = (el: HTMLInputElement | null) => {
  el?.focus();
  el?.select();
};

/** Inline rename: Enter or leaving the field saves, Escape cancels. Same height as the name, so the row doesn't move. */
function RenameInput({ t, onDone }: { t: Token; onDone(): void }) {
  const [v, setV] = useState(t.name);
  const done = useRef(false);
  const finish = () => {
    done.current = true;
    onDone();
  };
  const save = () => {
    if (done.current) return;
    finish();
    if (v.trim() && v.trim() !== t.name) void renameToken(t, v);
  };
  const key = (e: KeyboardEvent<HTMLInputElement>) => {
    if (e.key === "Enter") save();
    else if (e.key === "Escape") {
      e.stopPropagation();
      finish();
    }
  };
  return (
    <Input
      ref={focusSelect}
      aria-label="Token name"
      maxLength={200}
      value={v}
      onChange={(e) => setV(e.target.value)}
      onKeyDown={key}
      onBlur={save}
      className="-ml-1.5 h-6 min-w-0 flex-1 px-1.5 text-[13px]"
    />
  );
}
