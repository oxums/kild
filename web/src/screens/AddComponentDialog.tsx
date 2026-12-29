// Components › Add, built like the canvas's Add dialog (AddServiceDialog) so
// every add flow looks and moves the same: a searchable list first, then a
// short form for the pick, pushed like a navigation stack.
//
// The list is a command palette (cmdk; the "type to filter, arrows, Enter"
// pattern of Raycast and Linear) grouped by kind, each row a component with
// what this instance knows about it: installed, default, needs setup, or not
// runnable on this host (disabled with the reason, never hidden; docs/18
// "Unshipped features"). The form is progressive disclosure (Nielsen Norman
// Group, "Progressive Disclosure"): name and default first, then only the
// settings the component's schema asks for. Esc clears the search, then goes
// back a step, then closes.
import { Dialog as Base } from "@base-ui/react/dialog";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Command } from "cmdk";
import { BookOpen, ChevronLeft, ChevronRight, Copy, Plus, RotateCw, Search, Star } from "lucide-react";
import { useRef, useState, type KeyboardEvent, type MouseEvent, type ReactNode } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { ComponentCatalogItem } from "@/api/types";
import { ErrorNote } from "@/envs/parts";
import { NodeIcon } from "@/canvas/NodeIcon";
import { SchemaForm } from "@/forms/SchemaForm";
import { validateAll } from "@/forms/validate";
import { DocsLink, iconOf, useDocsHref } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { copy, errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Field, Input } from "@/ui/input";
import { Kbd } from "@/ui/kbd";
import { Pages } from "@/ui/pages";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { kindDefault, kindOf, pickerGroups, pickerRow, type PickerRow } from "./component-picker";
import { kindLabel } from "./component-state";
import { proposalsQuery } from "./doctor-api";
import { RequirementsPanel } from "@/components/RequirementsPanel";
import { hostLabel, missingLabel } from "@/components/requirements";

/** A page's first field: the list's search box, or the form's name. */
const focusable = "[cmdk-input], [data-autofocus]";

/** component undefined = closed, "" = the list, else that component's form. onPick("") goes back to the list. */
export function AddComponentDialog({ component, onClose, onPick }: { component?: string; onClose(): void; onPick(c: string): void }) {
  const open = component !== undefined;
  const width = useSetting("ui.add.width");
  const height = useSetting("ui.add.height");
  const catalog = useQuery({ queryKey: [...qk.components, "catalog"], queryFn: () => api.componentCatalog(), enabled: open, staleTime: 60_000 });
  const instances = useQuery({ queryKey: qk.components, queryFn: () => api.components(), enabled: open });
  // The setup wizard's verdicts (needs setup, not on this host). Optional: without them (mock mode, an older server) rows just carry no badge.
  const proposals = useQuery({ ...proposalsQuery, enabled: open, staleTime: 60_000 });
  const [query, setQuery] = useState("");
  const [selected, setSelected] = useState("");
  const [dir, setDir] = useState<1 | -1>(1);

  // Adjusting state while rendering, so the first frame of each page is right.
  const [prev, setPrev] = useState(component);
  if (component !== prev) {
    setPrev(component);
    if (prev === undefined) {
      setQuery(""); // each opening starts fresh
      setSelected("");
      setDir(1);
    } else if (component === "") {
      setDir(-1);
      setSelected(prev); // back on the list, the one you had picked stays highlighted
    } else setDir(1);
  }

  const item = catalog.data?.find((it) => it.component === component && !it.component.endsWith("/fake"));
  // A deep link (#add=<component>) opens on its form, which waits for the catalog; an unknown one falls back to the list.
  const page = component && (item || catalog.isPending) ? component : "list";
  const loading = catalog.isPending || instances.isPending || proposals.isPending;
  const back = () => onPick("");

  return (
    <Base.Root
      open={open}
      onOpenChange={(o, details) => {
        if (!o && details.reason === "escape-key") {
          if (page !== "list") return back();
          if (query) return setQuery("");
        }
        if (!o) onClose();
      }}
    >
      <Base.Portal>
        <Base.Backdrop className="fixed inset-0 z-50 bg-scrim/45 backdrop-blur-[2px] transition-opacity duration-[calc(200ms*var(--k-dur,1))] ease-out data-starting-style:opacity-0 data-ending-style:opacity-0" />
        <Base.Popup
          data-modal
          aria-label="Add a component"
          initialFocus={() => document.querySelector<HTMLElement>(`.k-add-component :is(${focusable})`)}
          style={{ width: `min(${width}px, calc(100vw - 32px))`, height: height + 96 }}
          className="k-no-ring fixed top-[min(16vh,140px)] left-1/2 z-50 -translate-x-1/2 overflow-hidden rounded-xl bg-overlay shadow-float outline-none backdrop-blur-xl transition-[opacity,scale,translate] duration-[calc(260ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)] data-starting-style:translate-y-1 data-starting-style:scale-[0.96] data-starting-style:opacity-0 data-ending-style:scale-[0.98] data-ending-style:opacity-0 data-ending-style:duration-[calc(150ms*var(--k-dur,1))] data-ending-style:ease-out"
        >
          <Pages page={page} dir={dir} focus={focusable} className="k-add-component">
            {page === "list" ? (
              <PickerList
                groups={pickerGroups(catalog.data ?? [], instances.data ?? [], proposals.data ?? [], query)}
                loading={loading}
                error={catalog.error}
                retry={() => void catalog.refetch()}
                missing={component && catalog.data ? component : undefined}
                query={query}
                setQuery={setQuery}
                selected={selected}
                setSelected={setSelected}
                onPick={onPick}
              />
            ) : item && !loading ? (
              <ComponentStep key={item.component} item={item} row={pickerRow(item, instances.data ?? [], proposals.data ?? [])} defaultName={kindDefault(instances.data ?? [], kindOf(item.component))?.name} onBack={back} />
            ) : (
              <StepSkeleton onBack={back} />
            )}
          </Pages>
        </Base.Popup>
      </Base.Portal>
    </Base.Root>
  );
}

function Footer({ children }: { children: ReactNode }) {
  return <div className="flex h-12 shrink-0 items-center gap-3 border-t border-line px-4 text-2xs text-fg-subtle">{children}</div>;
}

function ComponentIcon({ item, size = 28 }: { item: ComponentCatalogItem; size?: number }) {
  // Lucide glyphs and logos sit on the same tile, so rows line up whichever icon a component ships.
  return (
    <span className="grid shrink-0 place-items-center rounded-[8px] bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)] group-data-[selected=true]:text-fg" style={{ width: size, height: size }}>
      <NodeIcon icon={iconOf(item.icon)} name={item.displayName} size={Math.round(size * 0.6)} />
    </span>
  );
}

function Pill({ tone, children }: { tone?: "warning"; children: ReactNode }) {
  return (
    <span className={cn("inline-flex h-[18px] shrink-0 items-center gap-1 rounded-full px-1.5 text-2xs", tone === "warning" ? "bg-warning/15 text-warning" : "bg-tint/[0.06] text-fg-muted")}>
      {children}
    </span>
  );
}

function Badges({ row }: { row: PickerRow }) {
  return (
    <>
      {row.isDefault && (
        <Tip content={`An instance of it is the default for ${kindLabel[row.kind] ?? row.kind}`}>
          <Pill>
            <Star size={10} className="fill-warning text-warning" aria-hidden />
            Default
          </Pill>
        </Tip>
      )}
      {row.installed > 0 && (
        <Tip content={`${row.installed === 1 ? "One instance exists" : `${row.installed} instances exist`}. Add another to give a project its own setup.`}>
          <Pill>{row.installed === 1 ? "Installed" : `${row.installed} installed`}</Pill>
        </Tip>
      )}
      {row.needsSetup && (
        <Tip content={row.needsSetup}>
          <Pill tone="warning">Needs setup</Pill>
        </Tip>
      )}
      {missingLabel(row.item.requirements) && (
        <Tip content={`Not installed on ${hostLabel(row.item.requirements!)}. Pick it to see the install command.`}>
          <Pill tone="warning">{missingLabel(row.item.requirements)}</Pill>
        </Tip>
      )}
    </>
  );
}

const rowCls =
  "group flex h-12 cursor-default select-none items-center gap-3 rounded-md px-2.5 text-[13px] text-fg-muted data-[selected=true]:bg-surface-3 data-[selected=true]:text-fg data-[disabled=true]:opacity-45";

function PickerItem({ row, onPick }: { row: PickerRow; onPick(c: string): void }) {
  const { item } = row;
  const docs = useDocsHref(item.docsUrl);
  const menu = (e: MouseEvent) =>
    openContextMenu(e, [
      { kind: "item", label: "Add…", icon: Plus, shortcut: ["enter"], disabled: row.unavailable ?? false, onSelect: () => onPick(item.component) },
      { kind: "item", label: "Open docs", icon: BookOpen, disabled: docs ? false : "This component doesn't link any docs", onSelect: () => void window.open(docs, "_blank", "noopener") },
      { kind: "separator" },
      { kind: "item", label: "Copy component id", icon: Copy, onSelect: () => void copy(item.component, "component") },
    ]);
  const el = (
    <Command.Item value={item.component} disabled={!!row.unavailable} onSelect={() => onPick(item.component)} onContextMenu={menu} className={rowCls}>
      <ComponentIcon item={item} />
      <span className="min-w-0 flex-1">
        <span className="flex items-baseline gap-2">
          <span className="truncate text-fg">{item.displayName}</span>
          <span className="shrink-0 font-mono text-2xs text-fg-faint">{item.component}</span>
        </span>
        <span className="block truncate text-2xs text-fg-subtle">{row.unavailable ?? item.description ?? " "}</span>
      </span>
      <Badges row={row} />
      {row.unavailable ? (
        <span className="shrink-0 text-2xs text-fg-subtle">Not on this host</span>
      ) : (
        <ChevronRight size={14} className="shrink-0 text-fg-faint transition-transform duration-150 ease-out group-data-[selected=true]:translate-x-0.5 group-data-[selected=true]:text-fg-subtle" aria-hidden />
      )}
    </Command.Item>
  );
  return row.unavailable ? (
    <Tip content={`${item.displayName} can't run on this host: ${row.unavailable}`} side="right">
      {el}
    </Tip>
  ) : (
    el
  );
}

function SkeletonRow() {
  return (
    <div className="flex h-12 items-center gap-3 px-2.5">
      <Skeleton className="size-7 rounded-[8px]" />
      <span className="flex flex-1 flex-col gap-1.5">
        <Skeleton className="h-3.5 w-40" />
        <Skeleton className="h-3 w-64" />
      </span>
    </div>
  );
}

function PickerList({
  groups,
  loading,
  error,
  retry,
  missing,
  query,
  setQuery,
  selected,
  setSelected,
  onPick,
}: {
  groups: ReturnType<typeof pickerGroups>;
  loading: boolean;
  error: Error | null;
  retry(): void;
  /** A deep-linked component this build doesn't have. */
  missing?: string;
  query: string;
  setQuery(q: string): void;
  selected: string;
  setSelected(v: string): void;
  onPick(c: string): void;
}) {
  const count = groups.reduce((n, g) => n + g.rows.length, 0);
  return (
    <Command label="Add a component" loop shouldFilter={false} value={selected} onValueChange={setSelected} className="flex h-full flex-col">
      <div className="flex h-12 shrink-0 items-center gap-2.5 border-b border-line px-4">
        <Search size={16} className="text-fg-subtle" aria-hidden />
        <Command.Input
          value={query}
          onValueChange={setQuery}
          placeholder="Add a component: search by name, kind or id"
          spellCheck={false}
          className="h-full flex-1 bg-transparent text-[14px] text-fg outline-none placeholder:text-fg-subtle"
        />
        <Kbd keys={["escape"]} />
      </div>
      <Command.List className="min-h-0 flex-1 overflow-y-auto overscroll-contain p-1.5 [&_[cmdk-group-heading]]:px-2.5 [&_[cmdk-group-heading]]:pt-2 [&_[cmdk-group-heading]]:pb-1 [&_[cmdk-group-heading]]:text-2xs [&_[cmdk-group-heading]]:font-medium [&_[cmdk-group-heading]]:text-fg-subtle">
        {missing && !error && (
          <p className="k-rise mx-1 mt-1 mb-1.5 rounded-md bg-warning/10 px-2.5 py-2 text-xs text-pretty text-warning">
            This build doesn't include <span className="font-mono">{missing}</span>, so there is nothing to set up for it. Pick another component, or update Kild if a newer release ships it.
          </p>
        )}
        {error ? (
          <div className="flex flex-col items-center gap-3 px-6 py-10 text-center text-[13px] text-pretty text-fg-subtle">
            <span className="text-fg">Couldn't load the components</span>
            <span>{errorText(error)}</span>
            <Button size="sm" icon={RotateCw} onClick={retry}>
              Try again
            </Button>
          </div>
        ) : loading ? (
          <Command.Loading label="Loading components">
            <Skeleton className="mx-2.5 mt-3 mb-2 h-3 w-24" />
            {Array.from({ length: 6 }, (_, i) => (
              <SkeletonRow key={i} />
            ))}
          </Command.Loading>
        ) : count === 0 ? (
          <div className="px-6 py-10 text-center text-[13px] text-pretty text-fg-subtle">
            {query ? (
              <>
                Nothing matches “{query}”. Try a kind like <span className="text-fg-muted">builder</span> or <span className="text-fg-muted">ingress</span>, or an id like <span className="font-mono text-fg-muted">c/docker</span>. <Kbd keys={["escape"]} /> clears the search.
              </>
            ) : (
              "This build ships no components that can be added here. Components come with the Kild release: update Kild to get new ones."
            )}
          </div>
        ) : (
          groups.map((g) => (
            <Command.Group key={g.kind} heading={g.label}>
              {g.rows.map((row) => (
                <PickerItem key={row.item.component} row={row} onPick={onPick} />
              ))}
            </Command.Group>
          ))
        )}
      </Command.List>
      <Footer>
        <span className="flex items-center gap-1.5">
          <Kbd keys={["up"]} />
          <Kbd keys={["down"]} /> choose
        </span>
        <span className="flex items-center gap-1.5">
          <Kbd keys={["enter"]} /> set up
        </span>
        <span className="flex items-center gap-1.5">
          <Kbd keys={["escape"]} /> {query ? "clear" : "close"}
        </span>
        <span className="ml-auto truncate tabular-nums">{loading || error ? "" : count === 1 ? "1 component" : `${count} components`}</span>
      </Footer>
    </Command>
  );
}

function ChangeButton({ onBack }: { onBack(): void }) {
  return (
    <Tip content="Pick another component" shortcut={["escape"]}>
      <Button variant="ghost" size="sm" icon={ChevronLeft} onClick={onBack} className="-ml-1 px-1.5">
        Change
      </Button>
    </Tip>
  );
}

function StepSkeleton({ onBack }: { onBack(): void }) {
  return (
    <div className="flex h-full flex-col">
      <div className="flex h-16 shrink-0 items-center gap-3 border-b border-line px-4">
        <ChangeButton onBack={onBack} />
        <Skeleton className="size-8 rounded-[8px]" />
        <span className="flex flex-1 flex-col gap-1.5">
          <Skeleton className="h-4 w-36" />
          <Skeleton className="h-3 w-64" />
        </span>
      </div>
      <div className="flex flex-1 flex-col gap-4 px-4 pt-4">
        <Skeleton className="h-14 w-full" />
        <Skeleton className="h-8 w-full" />
        <Skeleton className="h-24 w-full" />
      </div>
      <Footer>
        <span className="ml-auto" />
        <Button variant="primary" size="sm" disabled>
          Add
        </Button>
      </Footer>
    </div>
  );
}

/** Focuses the name without scrolling to it: what the component needs from this machine stands above it, and has to be seen first. */
const focusQuietly = (el: HTMLInputElement | null) => el?.focus({ preventScroll: true });

function ComponentStep({ item, row, defaultName, onBack }: { item: ComponentCatalogItem; row: PickerRow; defaultName?: string; onBack(): void }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const [draft, setDraft] = useState<Record<string, unknown>>(item.defaults);
  const [name, setName] = useState(item.displayName);
  const [makeDefault, setMakeDefault] = useState(false);
  const [tried, setTried] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const addRef = useRef<HTMLButtonElement>(null);
  const kind = kindLabel[row.kind] ?? row.kind;
  const noSettings = !Object.keys(item.schema.properties ?? {}).length;
  const agents = item.requirements?.host === "agent"; // the agent names its components and never makes one the default (createOnAgent)

  const create = async () => {
    setTried(true);
    if (row.unavailable || Object.keys(validateAll(item.schema, draft)).length) return;
    setError(null);
    try {
      const c = await api.createComponent({ component: item.component, name: name.trim() || item.displayName, config: draft, isDefault: makeDefault });
      void qc.invalidateQueries({ queryKey: qk.components });
      toast({ title: `${c.name} added`, description: "It's starting; its page shows the lifecycle.", tone: "success" });
      if (c.warning) toast({ title: "Some services move later", description: c.warning, tone: "info", duration: Infinity });
      void navigate({ to: "/components/$id", params: { id: c.id } });
    } catch (e) {
      setError(`Couldn't add ${item.displayName}. ${errorText(e)}`);
    }
  };

  // Enter adds from anywhere but a textarea (⌘/Ctrl + Enter there), a button or an open list; through the button, so it shows its spinner.
  const onKey = (e: KeyboardEvent<HTMLFormElement>) => {
    const el = e.target as HTMLElement;
    if (e.key === "Enter" && !e.shiftKey && !(el instanceof HTMLButtonElement) && (!(el instanceof HTMLTextAreaElement) || e.metaKey || e.ctrlKey) && !el.closest("[role=listbox]")) {
      e.preventDefault();
      addRef.current?.click();
    }
  };

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- form-wide Enter adds
    <form className="flex h-full flex-col" onKeyDown={onKey} onSubmit={(e) => e.preventDefault()}>
      <div className="flex h-16 shrink-0 items-center gap-3 border-b border-line pr-4 pl-3">
        <ChangeButton onBack={onBack} />
        <ComponentIcon item={item} size={32} />
        <span className="min-w-0 flex-1">
          <span className="flex items-baseline gap-2">
            <span className="truncate font-display text-[15px] text-fg">{item.displayName}</span>
            <span className="shrink-0 font-mono text-2xs text-fg-faint">{item.component}</span>
          </span>
          <span className="block truncate text-xs text-fg-subtle">{item.description ?? kind}</span>
        </span>
        <DocsLink href={item.docsUrl} className="shrink-0 text-xs" />
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto overscroll-contain px-4 pt-3 pb-4 text-[13px]">
        {row.unavailable ? (
          <p role="alert" className="mb-3 rounded-md bg-danger/10 px-2.5 py-2 text-xs text-pretty text-danger">
            This host can't run {item.displayName}: {row.unavailable}
          </p>
        ) : row.needsSetup ? (
          <p className="mb-3 rounded-md bg-warning/10 px-2.5 py-2 text-xs text-pretty text-warning">{row.needsSetup}</p>
        ) : null}
        {item.requirements && <RequirementsPanel report={item.requirements} className="mb-3" />}
        {!agents && (
          <>
            <Field label="Name" htmlFor="k-add-component-name" hint={row.installed ? `${row.installed === 1 ? "One already exists" : `${row.installed} already exist`}: give this one a name that tells them apart.` : "How it shows in Components and in project settings."}>
              <Input id="k-add-component-name" ref={focusQuietly} spellCheck={false} autoComplete="off" value={name} onChange={(e) => setName(e.target.value)} placeholder={item.displayName} />
            </Field>
            <div className="mb-3 flex items-start justify-between gap-3">
              <span className="min-w-0">
                <span className="block text-[13px] text-fg">Default for its kind</span>
                <span className="block text-2xs text-pretty text-fg-subtle">
                  Projects and services that don't choose one get the kind's default.{" "}
                  {defaultName ? `Now: ${defaultName}.` : `${kind} have no default yet.`}
                </span>
              </span>
              <Switch aria-label="Default for its kind" checked={makeDefault} onCheckedChange={setMakeDefault} />
            </div>
          </>
        )}
        <div className="border-t border-line pt-3">
          {noSettings ? (
            <p className="py-2 text-center text-xs text-fg-subtle">No settings needed: it works with its defaults.</p>
          ) : (
            <SchemaForm schema={item.schema} value={draft} onChange={setDraft} showErrors={tried} />
          )}
        </div>
        <div className="mt-3">
          <ErrorNote text={error} />
        </div>
      </div>
      <Footer>
        <span className="flex items-center gap-1.5">
          <Kbd keys={["escape"]} /> back
        </span>
        <span className="ml-auto flex items-center gap-1.5 truncate">
          <Kbd keys={["enter"]} /> adds and starts it
        </span>
        <Tip content={row.unavailable ?? "Add it"} disabled={!row.unavailable}>
          <span className="flex">
            <Button ref={addRef} autoFocus={agents} variant="primary" size="sm" icon={Plus} disabled={!!row.unavailable} onClick={create}>
              Add
            </Button>
          </span>
        </Tip>
      </Footer>
    </form>
  );
}
