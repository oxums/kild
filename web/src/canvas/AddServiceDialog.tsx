// "Deploy from anything", Railway-style: a searchable list of what you can add
// (step 1), then a short form for that type (step 2) that shows what Kild
// inferred before anything is staged. Typing filters the list; pasting a repo
// URL, an image, a docker run command or Compose YAML jumps straight to its
// form, filled in ("infer, then confirm", like fly launch). Keyboard first:
// arrows and Enter pick, Esc or Backspace on an empty field go back.
// Adding stages; the canvas bar deploys.
import { Dialog as Base } from "@base-ui/react/dialog";
import { Command } from "cmdk";
import { ChevronLeft, ChevronRight, Search, Sparkles } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import { useState, type ClipboardEvent, type KeyboardEvent, type ReactNode } from "react";
import { envQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { useSvglList, type SvglList } from "@/panel/icons";
import { getSetting, useSetting, useSettingReader } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { Kbd } from "@/ui/kbd";
import { Pages } from "@/ui/pages";
import { Tip } from "@/ui/tooltip";
import "./add/actions";
import { addTypes, engines, typeOf, versionList, type AddType, type AddTypeId } from "./add/catalog";
import { ImportEnvHost } from "@/templates/ImportEnvDialog";
import { templateIcon } from "@/templates/logic";
import { useServerPlan } from "@/templates/picker";
import { useTemplates } from "@/templates/queries";
import { emptyDraft, fromDetected, plan as planOf, score, strong, type Draft, type PlanDefaults } from "./add/plan";
import { stagePlan } from "./add/stage";
import { bucketAddRows } from "@/buckets/add";
import { queueAddRows } from "@/queues/add";
import { kvAddRows } from "@/kv/add";
import { deployFolderTo } from "@/panel/upload";
import { queueStaticUpload } from "@/static/deploy";
import { freeMountPath } from "./attach";
import { StepForm } from "./add/StepForm";
import { createFunction } from "@/functions/AddFunctionForm";
import { detect } from "./detect";
import { canvasHandle, type AddMode } from "./handle";
import { NodeIcon } from "./NodeIcon";
import * as ops from "./ops";

const LAST_KEY = "kild.add.last";
/** A page's first field: the list's search box, or a form's first control. */
const focusable = ".k-add [cmdk-input], .k-add [data-back]:not([tabindex='-1'])";

/**
 * What a plan starts from: settings (through `get`, useSettingReader), the environment `v` and the
 * logo list, all read by hooks in TypeStep, so the plan is worked out again when any of them changes.
 */
const defaults = (envId: string, v: EnvironmentView | undefined, get: typeof getSetting, svgl: SvglList | null): PlanDefaults => ({
  branch: get("ui.add.default_branch"),
  tag: get("ui.add.default_tag"),
  version: (id: string) => {
    const e = engines.find((x) => x.id === id);
    return (e && versionList(get(e.versions))[0]) || "latest";
  },
  maxCompose: get("ui.add.compose_max_services"),
  volumeSize: get("ui.add.volume_size") * 2 ** 30,
  service: (id: string) => {
    const r = ops.resourceOf(envId, id, v);
    const mounts = r?.volumes.map((x) => x.mountPath) ?? [];
    return r && { name: r.name, cannot: ops.cannotAttach(envId, id, v), mounts, freePath: freeMountPath(mounts, get("ui.canvas.attach.mount_path")) };
  },
  group: (id: string) => {
    const g = v?.sizeGroups?.find((x) => x.id === id);
    return g && { name: g.name, maxBytes: g.maxBytes, usedBytes: g.usedBytes, volumes: g.volumes.length };
  },
  groupMax: get("ui.add.size_group_max") * 2 ** 30,
  groupNames: v?.sizeGroups?.map((g) => g.name),
  names: (v?.resources ?? []).flatMap((r) => [r.name, ...r.volumes.map((x) => x.name)]),
  svgl,
});

const enabled = (id: AddMode): id is AddTypeId => id !== "any" && !typeOf(id).disabled;

export function AddServiceDialog({
  envId,
  open,
  mode,
  prefill,
  onOpenChange,
}: {
  envId: string;
  open: boolean;
  mode: AddMode;
  /** Values the form starts with ("Attach volume…" on a service picks it). */
  prefill?: Partial<Draft>;
  onOpenChange(open: boolean): void;
}) {
  const width = useSetting("ui.add.width");
  const height = useSetting("ui.add.height");
  const rememberLast = useSetting("ui.add.remember_last");
  useSvglList(); // loads the logo list, so guessIcon can match any SVGL logo by name (re-plans once it arrives)
  const [step, setStep] = useState<AddTypeId | null>(null);
  const [dir, setDir] = useState<1 | -1>(1);
  const [query, setQuery] = useState("");
  const [draft, setDraft] = useState<Draft>(emptyDraft);
  const [selected, setSelected] = useState("");

  // Each opening starts fresh (adjusting state while rendering, not in an effect, so the first frame is right).
  const [wasOpen, setWasOpen] = useState(false);
  if (open !== wasOpen) {
    setWasOpen(open);
    if (open) {
      setStep(enabled(mode) ? mode : null);
      setDir(1);
      setQuery("");
      setDraft({ ...emptyDraft(), ...prefill });
      const last = rememberLast ? localStorage.getItem(LAST_KEY) : null;
      setSelected(mode === "any" && last ? `type ${last}` : "");
    }
  }

  const go = (type: AddTypeId, patch: Partial<Draft> = {}) => {
    setDir(1);
    setDraft((d) => ({ ...d, name: "", ...patch }));
    setStep(type);
  };
  const back = () => {
    // One back for the whole sheet: an open template goes back to the gallery first (the gallery's own slide plays), then to the list.
    if (step === "template" && draft.template) return setDraft((d) => ({ ...d, template: "", values: {}, name: "" }));
    setDir(-1);
    setSelected(step ? `type ${step}` : "");
    setStep(null);
  };

  const close = () => onOpenChange(false);

  return (
    <>
    {/* The .env import dialog lives with the canvas (the Variables tab and the pane menu open it). */}
    <ImportEnvHost />
    <Base.Root
      open={open}
      onOpenChange={(o, details) => {
        // Esc steps back (an open template to the gallery, a step to the list) before it closes.
        if (!o && details.reason === "escape-key" && step) return back();
        onOpenChange(o);
      }}
    >
      <Base.Portal>
        <Base.Backdrop className="fixed inset-0 z-50 bg-scrim/45 backdrop-blur-[2px] transition-opacity duration-[calc(200ms*var(--k-dur,1))] ease-out data-starting-style:opacity-0 data-ending-style:opacity-0" />
        <Base.Popup
          data-modal
          aria-label="Add to the canvas"
          initialFocus={() => document.querySelector<HTMLElement>(focusable)}
          style={{ width: `min(${width}px, calc(100vw - 32px))`, height: height + 96 }}
          className="k-no-ring fixed top-[min(16vh,140px)] left-1/2 z-50 -translate-x-1/2 overflow-hidden rounded-xl bg-overlay shadow-float outline-none backdrop-blur-xl transition-[opacity,scale,translate] duration-[calc(260ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)] data-starting-style:translate-y-1 data-starting-style:scale-[0.96] data-starting-style:opacity-0 data-ending-style:scale-[0.98] data-ending-style:opacity-0 data-ending-style:duration-[calc(150ms*var(--k-dur,1))] data-ending-style:ease-out"
        >
          <Pages page={step ?? "list"} dir={dir} focus={focusable} className="k-add">
            {step ? (
              <TypeStep key={step} envId={envId} type={step} draft={draft} setDraft={setDraft} onBack={back} onSwitch={go} onDone={close} height={height} />
            ) : (
              <TypeList key="list" query={query} setQuery={setQuery} selected={selected} setSelected={setSelected} onPick={go} height={height} />
            )}
          </Pages>
        </Base.Popup>
      </Base.Portal>
    </Base.Root>
    </>
  );
}

const rowCls =
  "group flex h-11 cursor-default select-none items-center gap-3 rounded-md px-2.5 text-[13px] text-fg-muted data-[selected=true]:bg-surface-3 data-[selected=true]:text-fg data-[disabled=true]:opacity-45";

function TypeTile({ t, size = 28 }: { t: AddType; size?: number }) {
  if (t.brand) return <NodeIcon icon={{ kind: "svgl", value: t.brand }} name={t.label} size={size} />;
  const G = t.glyph;
  return (
    <span className="grid shrink-0 place-items-center rounded-[8px] bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)] group-data-[selected=true]:text-fg" style={{ width: size, height: size }}>
      <G size={15} aria-hidden />
    </span>
  );
}

function Footer({ children }: { children: ReactNode }) {
  return <div className="flex h-12 shrink-0 items-center gap-3 border-t border-line px-4 text-2xs text-fg-subtle">{children}</div>;
}

interface Row {
  value: string;
  label: string;
  hint?: string;
  keywords: string[];
  /** Right-hand label for deep links ("Database", "Template"). */
  tag?: string;
  icon: ReactNode;
  disabled?: string;
  pick(): void;
}

function TypeList({
  query,
  setQuery,
  selected,
  setSelected,
  onPick,
  height,
}: {
  query: string;
  setQuery(q: string): void;
  selected: string;
  setSelected(v: string): void;
  onPick(type: AddTypeId, patch?: Partial<Draft>): void;
  height: number;
}) {
  // Pasted text keeps its newlines here; the single-line input flattens them.
  const [pasted, setPasted] = useState<{ raw: string; flat: string } | null>(null);
  const raw = pasted && pasted.flat === query ? pasted.raw : query;
  const d = detect(raw);
  const hit = strong(d, raw) ? fromDetected(d, raw) : null;

  const onPaste = (e: ClipboardEvent<HTMLInputElement>) => {
    const text = e.clipboardData.getData("text");
    const found = detect(text);
    const to = strong(found, text) ? fromDetected(found, text) : null;
    if (!to) return;
    if (getSetting("ui.add.paste_jump")) {
      e.preventDefault();
      onPick(to.type, to.patch);
    } else setPasted({ raw: text, flat: text.replace(/\r?\n/g, " ") });
  };

  // Ranked here, not by cmdk: types always; databases and templates as deep links once you type ("redis", "ghost").
  // They come from the server's gallery; the built-in engine list stands in until it loads.
  const gallery = useTemplates().data;
  const deep: Row[] = gallery
    ? gallery.map((t) => ({
        value: `template ${t.id}`,
        label: t.title,
        hint: t.description,
        keywords: [t.id, t.category ?? "", ...(t.tags ?? []), t.quickAdd ? "database" : "template", "db"],
        tag: t.quickAdd ? "Database" : "Template",
        icon: <NodeIcon icon={templateIcon(t)} name={t.title} size={28} />,
        pick: () => (t.quickAdd ? onPick("database", { engine: t.id, version: "" }) : onPick("template", { template: t.id, values: {} })),
      }))
    : engines.map((e) => ({ value: `engine ${e.id}`, label: e.label, keywords: [e.image, e.id, "database", "db"], tag: "Database", icon: <NodeIcon icon={e.icon} name={e.label} size={28} />, pick: () => onPick("database", { engine: e.id, version: "" }) }));
  const rows: Row[] = [
    ...addTypes.map((t) => ({ value: `type ${t.id}`, label: t.label, hint: t.hint, keywords: t.keywords, icon: <TypeTile t={t} />, disabled: t.disabled, pick: () => onPick(t.id) })),
    ...bucketAddRows(),
    ...queueAddRows(),
    ...kvAddRows(),
    ...(query ? deep : []),
  ];
  const ranked = query
    ? rows
        .map((r) => ({ r, s: score(query, r.label, r.keywords) }))
        .filter((x) => x.s > 0)
        .sort((x, y) => y.s - x.s)
        .map((x) => x.r)
    : rows;

  return (
    <Command label="What would you like to add?" loop shouldFilter={false} value={selected} onValueChange={setSelected} className="flex h-full flex-col">
      <div className="flex h-12 shrink-0 items-center gap-2.5 border-b border-line px-4">
        <Search size={16} className="text-fg-subtle" aria-hidden />
        <Command.Input
          value={query}
          onValueChange={setQuery}
          onPaste={onPaste}
          placeholder="What would you like to add? Or paste a repo, image, Compose…"
          spellCheck={false}
          className="h-full flex-1 bg-transparent text-[14px] text-fg outline-none placeholder:text-fg-subtle"
        />
        <Kbd keys={["escape"]} />
      </div>
      <Command.List style={{ height }} className="overflow-y-auto overscroll-contain p-1.5 [&_[cmdk-group-heading]]:px-2.5 [&_[cmdk-group-heading]]:pt-2 [&_[cmdk-group-heading]]:pb-1 [&_[cmdk-group-heading]]:text-2xs [&_[cmdk-group-heading]]:font-medium [&_[cmdk-group-heading]]:text-fg-subtle">
        {!hit && !ranked.length && (
          <div className="px-3 py-10 text-center text-[13px] text-pretty text-fg-subtle">Nothing matches. Paste a repository URL, an image, a docker run command or a Compose file.</div>
        )}
        {hit && (
          <Command.Group heading="Detected">
            <Command.Item value="detected" onSelect={() => onPick(hit.type, hit.patch)} className={rowCls}>
              <span className="grid size-7 shrink-0 place-items-center rounded-[8px] bg-accent/15 text-accent">
                <Sparkles size={15} aria-hidden />
              </span>
              <span className="min-w-0 flex-1 truncate text-fg">{hit.label}</span>
              <span className="shrink-0 text-2xs text-fg-subtle">{typeOf(hit.type).label}</span>
              <Kbd keys={["enter"]} />
            </Command.Item>
          </Command.Group>
        )}
        {ranked.length > 0 && (
          <Command.Group heading={query ? "Results" : undefined}>
            {ranked.map((r) => {
              const row = (
                <Command.Item key={r.value} value={r.value} disabled={!!r.disabled} onSelect={r.pick} className={rowCls}>
                  {r.icon}
                  <span className="min-w-0 flex-1">
                    <span className="block truncate text-fg">{r.label}</span>
                    {r.hint && <span className="block truncate text-2xs text-fg-subtle">{r.hint}</span>}
                  </span>
                  {r.disabled ? (
                    <span className="shrink-0 text-2xs text-fg-subtle">{r.disabled}</span>
                  ) : r.tag ? (
                    <span className="shrink-0 text-2xs text-fg-subtle">{r.tag}</span>
                  ) : (
                    <ChevronRight size={14} className="shrink-0 text-fg-faint transition-transform duration-150 ease-out group-data-[selected=true]:translate-x-0.5 group-data-[selected=true]:text-fg-subtle" aria-hidden />
                  )}
                </Command.Item>
              );
              return r.disabled ? (
                <Tip key={r.value} content={`${r.label}: ${r.disabled.toLowerCase()}`} side="right">
                  {row}
                </Tip>
              ) : (
                row
              );
            })}
          </Command.Group>
        )}
      </Command.List>
      <Footer>
        <span className="flex items-center gap-1.5">
          <Kbd keys={["up"]} />
          <Kbd keys={["down"]} /> choose
        </span>
        <span className="flex items-center gap-1.5">
          <Kbd keys={["enter"]} /> open
        </span>
        <span className="ml-auto truncate">Nothing deploys until you review and deploy</span>
      </Footer>
    </Command>
  );
}

function TypeStep({
  envId,
  type,
  draft,
  setDraft,
  onBack,
  onSwitch,
  onDone,
  height,
}: {
  envId: string;
  type: AddTypeId;
  draft: Draft;
  setDraft(f: (d: Draft) => Draft): void;
  onBack(): void;
  onSwitch(type: AddTypeId, patch: Partial<Draft>): void;
  onDone(): void;
  height: number;
}) {
  const t = typeOf(type);
  const view = useQuery({ ...envQuery(envId), enabled: !!envId }).data;
  const get = useSettingReader();
  const svgl = useSvglList();
  const local = planOf(type, draft, defaults(envId, view, get, svgl));
  // Databases, templates and Compose files are rendered and staged by the server (templates/picker).
  const server = useServerPlan(envId, type, draft, local);
  const p = server?.plan ?? local;
  const n = p.items.length;
  const set = (patch: Partial<Draft>) => setDraft((d) => ({ ...d, ...patch }));

  const add = async () => {
    if (p.error || !n) return;
    let ids: string[];
    try {
      ids = type === "function" ? [await createFunction(envId, draft, p.items[0]!)] : server ? await server.stage() : await stagePlan(envId, p.items);
    } catch {
      return; // ops showed why; stay open to retry
    }
    localStorage.setItem(LAST_KEY, type);
    // The service is only staged: its folder waits and uploads right after the deploy that creates it.
    if (type === "folder" && draft.folder && ids[0]) void deployFolderTo(envId, ids[0], draft.folder);
    if (type === "static" && draft.static?.mode === "folder" && draft.folder && ids[0]) queueStaticUpload(envId, ids[0], draft.folder);
    onDone();
    if (ids.length) canvasHandle.get()?.select(ids);
    // A function opens on its code: to write it, or to see an uploaded component arrive (or why it failed).
    const code = type === "function" && getSetting("ui.add.open_function");
    if (ids[0] && (code || getSetting("ui.add.open_after"))) canvasHandle.get()?.openResource(ids[0], code || (type === "function" && draft.fn?.component === "upload") ? "code" : undefined);
  };

  const onKey = (e: KeyboardEvent<HTMLFormElement>) => {
    const el = e.target as HTMLElement;
    const field = el instanceof HTMLTextAreaElement || (el instanceof HTMLInputElement && el.type !== "radio" && el.type !== "checkbox");
    if (e.key === "Backspace" && el.hasAttribute("data-back") && (!field || !(el as HTMLInputElement).value)) {
      e.preventDefault();
      onBack();
    }
    // Enter adds from anywhere but a textarea, where ⌘/Ctrl + Enter does.
    if (e.key === "Enter" && !e.shiftKey && !(el instanceof HTMLButtonElement) && (!(el instanceof HTMLTextAreaElement) || e.metaKey || e.ctrlKey) && !el.closest("[role=listbox]")) {
      e.preventDefault();
      void add();
    }
  };

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- form-wide keys: Enter adds, Backspace on the first field goes back
    <form
      className="flex h-full flex-col"
      onKeyDown={onKey}
      onSubmit={(e) => {
        e.preventDefault();
        void add();
      }}
    >
      <div className="flex h-12 shrink-0 items-center gap-2 border-b border-line pr-4 pl-2">
        <IconButton label={type === "template" && draft.template ? "All templates" : "Back"} shortcut={["escape"]} icon={ChevronLeft} size="icon-sm" onClick={onBack} />
        <TypeTile t={t} size={22} />
        <span className="font-display whitespace-nowrap text-[15px] text-fg">{t.label}</span>
        <span className="ml-2 truncate text-xs text-fg-subtle">{t.hint}</span>
      </div>
      <div style={{ height }} className="overflow-y-auto overscroll-contain px-4 pt-3 pb-4 text-[13px]">
        <StepForm envId={envId} view={view} type={type} draft={draft} set={set} plan={p} switchTo={onSwitch} />
      </div>
      <Footer>
        <span className="flex items-center gap-1.5">
          <Kbd keys={["escape"]} /> back
        </span>
        <span className="ml-auto flex items-center gap-1.5 truncate">
          <Kbd keys={type === "compose" ? ["mod", "enter"] : ["enter"]} /> {type === "function" ? "creates and deploys it" : "stages it until you deploy"}
        </span>
        <Button variant="primary" size="sm" disabled={!!p.error || !n} onClick={add}>
          {n > 1 ? `Add ${n} services` : "Add"}
        </Button>
      </Footer>
    </form>
  );
}
