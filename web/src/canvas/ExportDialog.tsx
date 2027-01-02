// Export architecture (P2b): the canvas as PNG, SVG, Mermaid or JSON, with a
// live preview. Options are the ui.export.* settings, so the last choices are
// remembered per user and the defaults are configurable. Like Excalidraw's
// export dialog: preview on the left of the decision, format, theme,
// background, scale, "only selected", then Download or Copy. The preview is the
// exported file itself, always whole.
import { Check, Clipboard, Download } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useQuery } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import type { EnvironmentView } from "@/api/types";
import { foldWires, groupPartsShown, joinWires } from "@/data/ha/parts";
import { useLate } from "@/lib/late";
import { useSpring } from "@/lib/motion";
import { previewSetting, writeSetting } from "@/settings/screen-write";
import { getSetting, useSetting } from "@/settings/store";
import { cssHex, tokensIn } from "@/theme/colors";
import { THEME_LABELS, useTheme, type ThemeName } from "@/theme/theme";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Slider } from "@/ui/slider";
import { SpinnerFill } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { brandColor, NEUTRAL } from "./brand";
import type { CanvasStore } from "./engine/store";
import { layout, pngScale, svgToPng, toJson, toMermaid, toSvg, type ExportFormat, type ExportModel, type ExportNode, type ExportOptions, type ExportPalette } from "./export";
import { loadAssets } from "./export-assets";
import { setExportOpen, useExportOpen } from "./export-actions";
import { boxesOf } from "./folding";
import { evenFill } from "./GroupFolder";
import { colorOf, groupPalette, groupsOf, selectedGroup } from "./groups";
import type { Group } from "./groups-api";
import { centre, groupAt, insideClosed } from "./groups-geom";
import { notesOf } from "./notes";
import { NOTE_COLORS } from "./notes-api";
import { cardLinks } from "./domains";
import * as ops from "./ops";
import { bytes } from "@/lib/format";
import { errText } from "@/traces/http";

const PALETTE_TOKENS = ["--color-canvas", "--color-surface", "--color-line-strong", "--color-fg", "--color-fg-muted", "--color-grid-dot", "--color-note-fg", ...NOTE_COLORS.map((c) => `--color-note-${c}`)];

function palette(theme: ThemeName): ExportPalette {
  const t = tokensIn(theme, PALETTE_TOKENS);
  return {
    canvas: t["--color-canvas"]!,
    surface: t["--color-surface"]!,
    line: t["--color-line-strong"]!,
    fg: t["--color-fg"]!,
    muted: t["--color-fg-muted"]!,
    gridDot: t["--color-grid-dot"]!,
    noteFg: t["--color-note-fg"]!,
    tint: (c) => evenFill(c, cssHex(t["--color-canvas"]!), getSetting("ui.canvas.group.fill_opacity"), groupPalette().map((p) => p.color)),
    notes: Object.fromEntries(NOTE_COLORS.map((c) => [c, t[`--color-note-${c}`]!])),
  };
}

/** A closed group is one thing on the canvas, and so it is in the picture. */
const folderNode = (envId: string, g: Group) => ({
  id: g.id,
  name: g.title,
  kind: "group",
  x: g.x,
  y: g.y,
  w: g.w,
  h: g.h,
  color: colorOf(g),
  contains: (g.members ?? []).flatMap((id) => ops.resourceOf(envId, id)?.name ?? []),
});

/** What is on the canvas now (or only the selection), in canvas coordinates. */
function gather(envId: string, store: CanvasStore, onlySelected: boolean, light: boolean, neutral: string): ExportModel {
  const v = ops.view(envId) as EnvironmentView | undefined;
  const pick = (id: string) => !onlySelected || store.selected.has(id) || selectedGroup.get() === id;
  const boxes = boxesOf(envId);
  const closed = insideClosed(groupsOf(envId));
  const nodes: ExportNode[] = (v?.resources ?? [])
    .filter((r) => store.pos.has(r.id) && pick(r.id))
    .map((r) => {
      const rect = store.rect(r.id)!;
      const port = r.config?.port ?? r.httpPort;
      const links = cardLinks(r);
      const domains = Array.isArray(r.config?.domains) ? (r.config.domains as { kind?: string; host?: string; publicPort?: number; via?: string }[]) : [];
      const color = brandColor(r.icon, r.name, light);
      return {
        id: r.id,
        name: r.name,
        kind: r.kind,
        ...rect,
        color: color === NEUTRAL ? neutral : cssHex(color),
        url: links[0]?.url,
        more: links.length > 1 ? links.length - 1 : undefined,
        tcp: domains
          .filter((d) => (d.kind === "tcp" || d.kind === "udp") && d.host && d.publicPort)
          // Open on another server (D436): at that one's address, once the port says it.
          .flatMap((d) => (d.via ? (r.routePorts?.find((p) => p.kind === d.kind && p.port === d.publicPort && p.via === d.via)?.address ?? []) : `${d.host}:${d.publicPort}`)),
        internal: r.internalHost ? `${r.internalHost}${typeof port === "number" || typeof port === "string" ? `:${port}` : ""}` : undefined,
        volumes: r.volumes.map((x) => ({ name: x.name, size: x.sizeBytes ? bytes(x.sizeBytes) : undefined })),
      };
    });
  nodes.push(...boxes.filter((g) => g.folded && pick(g.id)).map((g) => folderNode(envId, g)));
  const ids = new Set(nodes.map((n) => n.id));
  const wires = joinWires(v ? (groupPartsShown() ? v.wires : foldWires(v.wires, v.resources)) : [], closed)
    .filter((w) => ids.has(w.a) && ids.has(w.b))
    .map((w) => {
      // The service holding the reference is the source, as on the canvas.
      const flip = !!w.refs?.length && w.refs.every((r) => (closed.get(r.from) ?? r.from) === w.b);
      const keys = [...new Set((w.refs ?? []).map((r) => r.key))];
      return { a: flip ? w.b : w.a, b: flip ? w.a : w.b, refs: w.sources.includes("vars"), traffic: w.sources.includes("traffic"), label: keys.length ? keys.slice(0, 2).join(", ") + (keys.length > 2 ? ` +${keys.length - 2}` : "") : undefined };
    });
  const notes = notesOf(envId)
    .filter((n) => !closed.has(n.id) && pick(n.id))
    .map((n) => ({ id: n.id, x: n.x, y: n.y, w: n.w, h: n.h, color: n.color, text: n.text }));
  const used = new Set([...nodes, ...notes].map((n) => groupAt(centre(n), boxes)?.id));
  const groups = boxes.filter((g) => !g.folded && (!onlySelected || used.has(g.id))).map((g) => ({ id: g.id, title: g.title, color: colorOf(g), x: g.x, y: g.y, w: g.w, h: g.h }));
  return { title: v?.environment.name ? `Architecture: ${v.environment.name}` : "Architecture", nodes, wires, notes, groups };
}

/** The icons of the picture's cards and groups. */
const iconsOf = (envId: string, m: ExportModel) => [
  ...m.nodes.filter((n) => !n.contains).map((n) => ({ id: n.id, name: n.name, icon: ops.resourceOf(envId, n.id)?.icon })),
  ...groupsOf(envId).flatMap((g) => (g.icon?.kind ? [{ id: g.id, name: g.title, icon: g.icon }] : [])),
];

const download = (blob: Blob, name: string) => {
  const a = document.createElement("a");
  a.href = URL.createObjectURL(blob);
  a.download = name;
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 1000);
};

function Row({ label, hint, children }: { label: string; hint?: string; children: React.ReactNode }) {
  return (
    // oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the control is the child
    <label className="flex min-h-8 items-center justify-between gap-3">
      <span className="min-w-0">
        <span className="block text-fg">{label}</span>
        {hint && <span className="block text-2xs text-fg-subtle">{hint}</span>}
      </span>
      {children}
    </label>
  );
}

export function ExportDialog({ envId, store }: { envId: string; store: CanvasStore }) {
  const open = useExportOpen();
  const current = useTheme();
  const spring = useSpring("snappy");
  const format = useSetting("ui.export.format") as ExportFormat;
  const themeOpt = useSetting("ui.export.theme");
  const scale = useSetting("ui.export.scale");
  // A setting that is no list of fonts would leave the texts unmeasured.
  const wished = useSetting("ui.export.font");
  const font = CSS.supports("font-family", wished) ? wished : "sans-serif";
  const o: ExportOptions = {
    notes: useSetting("ui.export.include_notes"),
    ports: useSetting("ui.export.include_ports"),
    volumes: useSetting("ui.export.include_volumes"),
    privateWires: useSetting("ui.export.include_private"),
    publicEntry: useSetting("ui.export.include_public"),
    background: useSetting("ui.export.background"),
    grid: useSetting("ui.export.grid"),
    padding: useSetting("ui.export.padding"),
    font,
  };
  const hasSelection = open && [...store.selected].length > 0;
  const [onlySelected, setOnlySelected] = useState(false);
  const [copied, setCopied] = useState(false);
  const theme: ThemeName = themeOpt === "current" ? current : (themeOpt as ThemeName);
  const set = (k: Parameters<typeof writeSetting>[0], v: unknown) => void writeSetting(k, v);

  const pal = useMemo(() => (open ? palette(theme) : null), [open, theme]);
  // store-read-ok: the canvas as it is when the dialog opens (it can't change behind the modal)
  const model = useMemo(() => (open && pal ? gather(envId, store, hasSelection && onlySelected, theme === "light", pal.muted) : null), [open, pal, theme, envId, store, hasSelection, onlySelected]);
  const texts = model ? JSON.stringify(model) : "";
  const assets = useQuery({
    queryKey: ["export-assets", envId, theme, o.font, texts],
    queryFn: () => loadAssets(iconsOf(envId, model!), `${texts}Internet…+☑☐•`, { font: o.font, light: theme === "light", muted: pal!.muted }),
    enabled: !!model && !!pal,
    staleTime: Infinity,
    gcTime: 0,
    networkMode: "always", // offline there are still the names, and tiles for icons
  }).data;
  const asText = format === "mermaid" || format === "json";
  // Finding the ways of the wires is the slow part: only again when something moves.
  const pic = useMemo(
    () => (model && assets && !asText ? layout(model, { notes: o.notes, ports: o.ports, volumes: o.volumes, privateWires: o.privateWires, publicEntry: o.publicEntry, padding: o.padding }, assets.measure) : null),
    [model, assets, asText, o.notes, o.ports, o.volumes, o.privateWires, o.publicEntry, o.padding],
  );
  const svg = useMemo(
    () => (model && pal && assets && pic ? toSvg(model, { background: o.background, grid: o.grid, font: o.font }, pal, assets, pic) : null),
    [model, pal, assets, pic, o.background, o.grid, o.font],
  );
  const at = svg ? pngScale(svg.width, svg.height, scale) : scale;
  const text = model && pal ? (format === "mermaid" ? toMermaid(model, o, pal) : format === "json" ? toJson(model, o) : null) : null;
  const empty = !!model && !model.nodes.length && !(o.notes && model.notes.length) && !model.groups.length;
  const ready = text !== null || !!svg;
  const waiting = useLate(open && !empty && !ready);
  const base = model?.title.replace(/^Architecture: /, "").replace(/[^\w.-]+/g, "-").toLowerCase() || "kild";

  const blob = async (): Promise<{ blob: Blob; note?: string }> => {
    if (text !== null) return { blob: new Blob([text], { type: format === "json" ? "application/json" : "text/plain" }) };
    if (!svg) throw new Error("Nothing to export");
    if (format === "svg") return { blob: new Blob([svg.svg], { type: "image/svg+xml" }) };
    const png = await svgToPng(svg.svg, svg.width, svg.height, scale);
    return { blob: png.blob, note: png.width < Math.round(svg.width * at) ? `${png.width} × ${png.height} px, the most this browser draws. SVG has no limit.` : undefined };
  };
  const ext = { png: "png", svg: "svg", mermaid: "mmd", json: "json" }[format];

  const onDownload = () =>
    blob().then(
      (b) => {
        download(b.blob, `${base}-architecture.${ext}`);
        toast({ title: `Exported ${ext.toUpperCase()}`, description: b.note, tone: "success" });
      },
      (e) => toast({ title: "Couldn't export", description: errText(e), tone: "danger" }),
    );
  const onCopy = async () => {
    try {
      if (!window.isSecureContext) throw new Error("Browsers copy only on pages opened over https. Open Kild over https, or use Download");
      // The promise itself: Safari wants the call inside the click.
      if (format === "png") await navigator.clipboard.write([new ClipboardItem({ "image/png": blob().then((b) => b.blob) })]);
      else await navigator.clipboard.writeText(text ?? svg!.svg);
      setCopied(true);
      setTimeout(() => setCopied(false), getSetting("ui.feedback.copied_duration"));
    } catch (e) {
      toast({
        title: "Couldn't copy",
        description: window.isSecureContext ? `${errText(e)}. The browser refused clipboard access: allow it for this site (the lock icon in the address bar), or use Download.` : `${errText(e)}.`,
        tone: "danger",
      });
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(v) => !v && setExportOpen(false)}
      title="Export architecture"
      description="The canvas as an image or a diagram. Choices are remembered."
      size="lg"
      footer={
        <>
          <Button variant="secondary" icon={copied ? Check : Clipboard} disabled={empty || !ready} onClick={() => void onCopy()}>
            {copied ? "Copied" : format === "png" ? "Copy image" : "Copy"}
          </Button>
          <Button variant="primary" icon={Download} disabled={empty || !ready} onClick={onDownload}>
            Download .{ext}
          </Button>
        </>
      }
    >
      <div className="grid gap-5 sm:grid-cols-[minmax(0,1fr)_260px]">
        {/* The picture's own background, or squares where it has none: nothing here is part of the file. */}
        <div
          className="relative grid h-[240px] place-items-center overflow-hidden rounded-md border border-line transition-colors duration-[calc(200ms*var(--k-dur,1))] sm:h-auto sm:min-h-[340px]"
          style={text === null && pal ? { backgroundColor: pal.canvas, backgroundImage: o.background ? undefined : `conic-gradient(${pal.surface} 25%, transparent 0 50%, ${pal.surface} 0 75%, transparent 0)`, backgroundSize: "20px 20px" } : { backgroundColor: "var(--color-surface-2)" }}
        >
          <AnimatePresence mode="popLayout" initial={false}>
            {empty ? (
              <motion.p key="empty" className="px-6 text-center text-fg-muted" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }}>
                {model.notes.length ? "There are only notes here, and Notes is off. Turn it on." : `Nothing to export yet. Add a service or a note to the canvas${hasSelection && onlySelected ? ", or turn off “Only the selection”" : ""}.`}
              </motion.p>
            ) : text !== null ? (
              <motion.pre key="text" className="absolute inset-0 overflow-auto p-3 font-mono text-2xs text-fg-muted select-text" initial={{ opacity: 0, y: 6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0 }} transition={spring}>
                {text}
              </motion.pre>
            ) : svg ? (
              <motion.img
                key={`img-${theme}`}
                alt="Preview of the exported diagram"
                className="absolute inset-0 size-full object-contain"
                src={`data:image/svg+xml;charset=utf-8,${encodeURIComponent(svg.svg)}`}
                initial={{ opacity: 0, scale: 0.98 }}
                animate={{ opacity: 1, scale: 1 }}
                exit={{ opacity: 0 }}
                transition={spring}
              />
            ) : waiting ? (
              <motion.output key="wait" className="flex items-center gap-2 text-fg-muted" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }}>
                <SpinnerFill size={14} /> Loading icons and fonts…
              </motion.output>
            ) : null}
          </AnimatePresence>
        </div>
        <div className="flex flex-col gap-1.5">
          <Segmented<ExportFormat>
            aria-label="Format"
            size="sm"
            value={format}
            onChange={(v) => set("ui.export.format", v)}
            items={[
              { value: "png", label: "PNG" },
              { value: "svg", label: "SVG" },
              { value: "mermaid", label: "Mermaid" },
              { value: "json", label: "JSON" },
            ]}
          />
          <div className="mt-2" />
          {(format === "png" || format === "svg") && (
            <Row label="Theme">
              <Select
                aria-label="Theme"
                value={themeOpt}
                onChange={(v) => set("ui.export.theme", v)}
                items={[{ value: "current", label: `Current (${THEME_LABELS[current]})` }, ...(["dark", "light", "hc"] as const).map((t) => ({ value: t, label: THEME_LABELS[t] }))]}
              />
            </Row>
          )}
          {hasSelection && (
            <Row label="Only the selection" hint={`${[...store.selected].length} selected`}>
              <Switch checked={onlySelected} onCheckedChange={setOnlySelected} />
            </Row>
          )}
          <Row label="Notes">
            <Switch checked={o.notes} onCheckedChange={(v) => set("ui.export.include_notes", v)} />
          </Row>
          <Row label="Ports and URLs">
            <Switch checked={o.ports} onCheckedChange={(v) => set("ui.export.include_ports", v)} />
          </Row>
          <Row label="Volumes">
            <Switch checked={o.volumes} onCheckedChange={(v) => set("ui.export.include_volumes", v)} />
          </Row>
          <Row label="Private wires" hint="Between services">
            <Switch checked={o.privateWires} onCheckedChange={(v) => set("ui.export.include_private", v)} />
          </Row>
          <Row label="Public entry" hint="Internet → public services">
            <Switch checked={o.publicEntry} onCheckedChange={(v) => set("ui.export.include_public", v)} />
          </Row>
          {(format === "png" || format === "svg") && (
            <>
              <Row label="Background" hint="Off: transparent">
                <Switch checked={o.background} onCheckedChange={(v) => set("ui.export.background", v)} />
              </Row>
              <Row label="Dot grid">
                <Switch checked={o.grid} onCheckedChange={(v) => set("ui.export.grid", v)} />
              </Row>
            </>
          )}
          {format === "png" && (
            <Row label="Scale" hint={svg && !empty ? `${Math.round(svg.width * at)} × ${Math.round(svg.height * at)} px${at < scale ? ", the largest a browser draws" : ""}` : undefined}>
              <Slider aria-label="Scale" className="w-28" value={scale} min={0.5} max={6} step={0.5} unit="×" onChange={(v) => previewSetting("ui.export.scale", v)} onCommit={(v) => set("ui.export.scale", v)} />
            </Row>
          )}
        </div>
      </div>
    </Dialog>
  );
}
