// ⌘K palette: every registered action, every resource in the environment,
// every project/environment and every setting. No open/close animation: it is
// opened many times a day (Emil Kowalski; Raycast does the same).
import { useQueryClient } from "@tanstack/react-query";
import { Command } from "cmdk";
import { Box, Flag, FolderClosed, KeyRound, Layers, Search, SlidersHorizontal } from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { actionCtx, actionTitle, allActions, runAction, shortcutsOf, type Action } from "@/actions/registry";
import { router } from "@/app/router";
import { useAppContext } from "@/app/context";
import { qk } from "@/api/queries";
import type { EnvironmentView, Environment, Project } from "@/api/types";
import { ensureAllDefs, useAllDefs, useSetting } from "@/settings/store";
import { Kbd, Keys } from "@/ui/kbd";
import { getOverlay, setOverlay, useOverlay } from "./overlays";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { rankGroups, topSettings } from "./palette-rank";
import { useSearchThere } from "@/peers/queries";
import { openThere } from "@/peers/open";
import { whole } from "@/data/ha/parts";
import { showSuperuser } from "@/superuser/logic";
import { openSuperuser } from "@/superuser/open";

const RECENT_KEY = "kild.palette.recent";

function recent(): string[] {
  try {
    return JSON.parse(localStorage.getItem(RECENT_KEY) ?? "[]") as string[];
  } catch {
    return [];
  }
}

function pushRecent(id: string) {
  const next = [id, ...recent().filter((r) => r !== id)].slice(0, 20);
  localStorage.setItem(RECENT_KEY, JSON.stringify(next));
}

const itemCls =
  "group flex h-9 cursor-default select-none items-center gap-2.5 rounded-md px-2.5 text-[13px] text-fg-muted data-[selected=true]:bg-surface-3 data-[selected=true]:text-fg data-[disabled=true]:opacity-45";

const rowValue = (a: Action, c: ReturnType<typeof actionCtx>) => `${a.id} ${actionTitle(a, c)}`;

function ActionRow({ a, onRun }: { a: Action; onRun(): void }) {
  const c = actionCtx(); // store-read-ok: the palette mounts on open, and the context can't change while it is open
  const reason = a.disabled?.(c) || "";
  const Icon = a.icon;
  return (
    <Command.Item
      value={rowValue(a, c)}
      keywords={a.keywords}
      disabled={!!reason}
      onSelect={() => {
        pushRecent(a.id);
        onRun();
        void runAction(a.id);
      }}
      className={itemCls}
    >
      <span className="grid size-5 place-items-center text-fg-subtle group-data-[selected=true]:text-fg">
        {Icon ? <Icon size={15} aria-hidden /> : null}
      </span>
      <span className="min-w-0 flex-1 truncate">{actionTitle(a, c)}</span>
      {reason ? <span className="truncate text-2xs text-fg-subtle">{reason}</span> : null}
      <Keys of={shortcutsOf(a)} />
    </Command.Item>
  );
}

export function CommandPalette() {
  // Mounting on open resets the query; no animation (opened many times a day).
  return useOverlay() === "palette" ? <Palette /> : null;
}

function Palette() {
  const [query, setQuery] = useState("");
  // Closed without running anything, the keyboard is back where it was.
  const [from] = useState(() => document.activeElement);
  useEffect(() => () => void (document.activeElement === document.body && (from as HTMLElement | null)?.focus({ preventScroll: true })), [from]);
  // Server settings (admins) load the first time a search could list them; the list re-renders when they land.
  const defs = useAllDefs(); // re-renders when server settings land
  const settingSearch = query.length > 1;
  useEffect(() => {
    if (settingSearch) void ensureAllDefs();
  }, [settingSearch]);
  const ctx = useAppContext();
  const qc = useQueryClient();
  const close = () => setOverlay(null);
  // The keyboard is the palette's while it is open, also after a click on a toast, or when a page that
  // arrives under it takes it for its search field. Only a menu that opened over it goes first.
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const key = (e: KeyboardEvent) => {
      if (e.key !== "Escape" || e.isComposing || (e.target instanceof Element && e.target.closest("[data-k-menu]"))) return;
      e.preventDefault();
      e.stopPropagation(); // a sheet below it stays open
      setOverlay(null);
    };
    const focus = (e: FocusEvent) => {
      if (getOverlay() !== "palette") return; // the action that closed it moves the keyboard itself
      const t = e.target as Element;
      if (!box.current?.contains(t) && !t.closest("[data-k-menu], section[aria-label=Notifications]")) box.current?.querySelector("input")?.focus();
    };
    document.addEventListener("keydown", key, true);
    document.addEventListener("focusin", focus);
    return () => {
      document.removeEventListener("keydown", key, true);
      document.removeEventListener("focusin", focus);
    };
  }, []);

  // The context can't change while the palette is open: work the action list out once per open.
  const [c] = useState(actionCtx);
  const recentMax = useSetting("ui.palette.recent");
  const { groups, recentActions } = useMemo(() => {
    const actions = allActions().filter((a) => !a.when || a.when(c));
    const byId = new Map(actions.map((a) => [a.id, a]));
    const byGroup = new Map<string, Action[]>();
    for (const a of actions) {
      const list = byGroup.get(a.group);
      if (list) list.push(a);
      else byGroup.set(a.group, [a]);
    }
    const recents = recent()
      .map((id) => byId.get(id))
      .filter((a): a is Action => !!a)
      .slice(0, recentMax);
    return { groups: [...byGroup], recentActions: recents };
  }, [c, recentMax]);
  // Ranked on the live query: cmdk picks the first row when the query changes, so a lagging order would make Enter run the wrong action.
  const ranked = useMemo(() => rankGroups(groups, query, (a) => ({ value: rowValue(a, c), keywords: a.keywords, disabled: !!a.disabled?.(c) })), [groups, query, c]);
  const settingsLimit = useSetting("ui.palette.settings_limit");
  // ~500 short fuzzy scores per keystroke is cheap; mounting every setting was the slow part.
  const settingHits = topSettings(defs, query, settingsLimit);

  // store-read-ok: the palette mounts on open; what it lists is what was there then
  const view = ctx.envId ? qc.getQueryData<EnvironmentView>(qk.env(ctx.envId)) : undefined;
  const projects = qc.getQueryData<{ projects: Project[]; environments: Environment[] }>(qk.projects); // store-read-ok: as above

  const there = useSearchThere(query);

  // The best match comes first, and is in view: cmdk scrolls to where it stood before the groups were ranked.
  const list = useRef<HTMLDivElement>(null);
  useEffect(() => {
    list.current!.scrollTop = 0;
  }, [query]);

  const go = (fn: () => void) => () => {
    close();
    fn();
  };

  return (
    // Over a sheet or dialog that is open: it mounts later, and would cover a palette of the same layer.
    <div ref={box} data-modal className="fixed inset-0 z-[65]" role="presentation">
      <button type="button" tabIndex={-1} aria-label="Close command palette" className="absolute inset-0 cursor-default bg-scrim/40 backdrop-blur-[2px]" onClick={close} />
      <Command
        label="Command palette"
        loop
        className="absolute left-1/2 top-[14vh] w-[640px] max-w-[calc(100vw-32px)] -translate-x-1/2 overflow-hidden rounded-xl bg-overlay shadow-float backdrop-blur-xl"
        onKeyDown={(e) => {
          if (e.key === "Tab") e.preventDefault(); // the field is all there is: Tab would lead to the page behind it, where Escape no longer closes this
        }}
      >
        <div className="flex h-12 items-center gap-2.5 border-b border-line px-4">
          <Search size={16} className="text-fg-subtle" aria-hidden />
          <Command.Input
            autoFocus
            value={query}
            onValueChange={setQuery}
            placeholder="Type a command, a service, a setting…"
            className="h-full flex-1 bg-transparent text-[14px] text-fg outline-none placeholder:text-fg-subtle"
          />
          <Kbd keys={["escape"]} />
        </div>
        <Command.List ref={list} className="max-h-[min(440px,60vh)] overflow-y-auto overscroll-contain p-1.5 [&_[cmdk-group-heading]]:px-2.5 [&_[cmdk-group-heading]]:pb-1 [&_[cmdk-group-heading]]:pt-2 [&_[cmdk-group-heading]]:text-2xs [&_[cmdk-group-heading]]:font-medium [&_[cmdk-group-heading]]:text-fg-subtle">
          <Command.Empty className="px-3 py-8 text-center text-fg-subtle">No match. Try a service name, an action or a setting.</Command.Empty>
          {!query && recentActions.length > 0 && (
            <Command.Group heading="Recent">
              {recentActions.map((a) => (
                <ActionRow key={`r-${a.id}`} a={a} onRun={close} />
              ))}
            </Command.Group>
          )}
          {view && view.resources.length > 0 && (
            <Command.Group heading="Resources">
              {whole(view.resources).map((r) => (
                <Command.Item
                  key={r.id}
                  value={`open ${r.name} ${r.id}`}
                  onSelect={go(() =>
                    void router.navigate({
                      to: "/p/$projectId/e/$envId",
                      params: { projectId: ctx.projectId!, envId: ctx.envId! },
                      search: (s) => ({ ...s, sel: r.id, sub: undefined }),
                    }),
                  )}
                  className={itemCls}
                >
                  <span className="grid size-5 place-items-center">
                    <ResourceIcon icon={r.icon} name={r.name} size={15} />
                  </span>
                  <span className="flex-1 truncate">{r.name}</span>
                  <span className="font-mono text-2xs text-fg-subtle">{r.kind}</span>
                </Command.Item>
              ))}
            </Command.Group>
          )}
          {/* Typed for only, so the empty palette stays short. */}
          {query && view && whole(view.resources).some((r) => showSuperuser(r)) && (
            <Command.Group heading="Superuser setup">
              {whole(view.resources)
                .filter((r) => showSuperuser(r))
                .map((r) => (
                  <Command.Item key={`su-${r.id}`} value={`superuser setup ${r.name} admin login password credentials ${r.id}`} onSelect={go(() => openSuperuser(r.id))} className={itemCls}>
                    <span className="grid size-5 place-items-center text-fg-subtle group-data-[selected=true]:text-fg">
                      <KeyRound size={15} aria-hidden />
                    </span>
                    <span className="flex-1 truncate">Superuser setup: {r.name}</span>
                  </Command.Item>
                ))}
            </Command.Group>
          )}
          {ranked.map(([group, list]) => (
            <Command.Group key={group} heading={group}>
              {list.map((a) => (
                <ActionRow key={a.id} a={a} onRun={close} />
              ))}
            </Command.Group>
          ))}
          {projects && (
            <Command.Group heading="Projects">
              {projects.environments.map((e) => {
                const p = projects.projects.find((x) => x.id === e.projectId);
                return (
                  <Command.Item
                    key={e.id}
                    value={`switch ${p?.name} ${e.name}`}
                    onSelect={go(() => void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: e.projectId, envId: e.id } }))}
                    className={itemCls}
                  >
                    <FolderClosed size={15} className="text-fg-subtle" aria-hidden />
                    <span className="flex-1 truncate">
                      {p?.name} <span className="text-fg-subtle">/</span> {e.name}
                    </span>
                  </Command.Item>
                );
              })}
            </Command.Group>
          )}
          {settingHits.length > 0 && (
            <Command.Group heading="Settings">
              {settingHits.map((d) => (
                <Command.Item
                  key={d.key}
                  value={`setting ${d.title} ${d.key}`}
                  keywords={d.description ? [d.description] : undefined}
                  onSelect={go(() => void router.navigate({ to: "/settings", hash: d.key }))}
                  className={itemCls}
                >
                  <SlidersHorizontal size={15} className="text-fg-subtle" aria-hidden />
                  <span className="flex-1 truncate">{d.title}</span>
                  <span className="truncate font-mono text-2xs text-fg-subtle">{d.key}</span>
                </Command.Item>
              ))}
            </Command.Group>
          )}
          <Command.Item value="components admin" onSelect={go(() => void router.navigate({ to: "/components" }))} className={itemCls}>
            <Box size={15} className="text-fg-subtle" aria-hidden />
            <span className="flex-1">Components</span>
          </Command.Item>
          <Command.Item value="feature flags experimental beta" onSelect={go(() => void router.navigate({ to: "/flags" }))} className={itemCls}>
            <Flag size={15} className="text-fg-subtle" aria-hidden />
            <span className="flex-1">Feature flags</span>
          </Command.Item>
          {/* Last: they arrive later, and nothing above may move. */}
          {there.length > 0 && (
            <Command.Group heading="On your other instances">
              {there.map((h) => (
                <Command.Item key={`${h.link}-${h.id}`} value={`${h.name} ${h.instance} ${h.id}`} keywords={[query]} onSelect={go(() => openThere(h.link))} className={itemCls}>
                  <Layers size={15} className="text-fg-subtle" aria-hidden />
                  <span className="min-w-0 flex-1 truncate">
                    {h.name} {h.kind !== "project" && <span className="text-fg-subtle">in {h.projectName}</span>}
                  </span>
                  <span className="max-w-48 truncate text-2xs text-fg-subtle">{h.instance}</span>
                </Command.Item>
              ))}
            </Command.Group>
          )}
        </Command.List>
      </Command>
    </div>
  );
}
