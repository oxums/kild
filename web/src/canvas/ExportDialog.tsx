// Export architecture (P2b): the canvas as PNG, SVG, Mermaid or JSON, with a
// live preview. Options are the ui.export.* settings, so the last choices are
// remembered per user and the defaults are configurable. Like Excalidraw's
// export dialog: preview on the left of the decision, format, theme,
// background, scale, "only selected", then Download or Copy.
import { Check, Clipboard, Download } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useMemo, useState } from "react";
import type { EnvironmentView } from "@/api/types";
import { foldWires, groupPartsShown } from "@/data/ha/parts";
import { useSpring } from "@/lib/motion";
import { previewSetting, writeSetting } from "@/settings/screen-write";
import { getSetting, useSetting } from "@/settings/store";
import { tokensIn } from "@/theme/colors";
import { THEME_LABELS, useTheme, type ThemeName } from "@/theme/theme";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Slider } from "@/ui/slider";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { brandColor } from "./brand";
import type { CanvasStore } from "./engine/store";
import { svgToPng, toJson, toMermaid, toSvg, type ExportFormat, type ExportModel, type ExportOptions, type ExportPalette } from "./export";
import { setExportOpen, useExportOpen } from "./export-actions";
import { notesOf } from "./notes";
import { NOTE_COLORS } from "./notes-api";
import { cardLinks } from "./domains";
import * as ops from "./ops";
import { errText } from "@/traces/http";

const PALETTE_TOKENS = ["--color-canvas", "--color-surface", "--color-line-strong", "--color-fg", "--color-fg-muted", "--color-grid-dot", "--color-accent", "--color-note-fg", ...NOTE_COLORS.map((c) => `--color-note-${c}`)];

function palette(theme: ThemeName): ExportPalette {
  const t = tokensIn(theme, PALETTE_TOKENS);
  return {
    canvas: t["--color-canvas"]!,
    surface: t["--color-surface"]!,
    line: t["--color-line-strong"]!,
    fg: t["--color-fg"]!,
    muted: t["--color-fg-muted"]!,
    gridDot: t["--color-grid-dot"]!,
    accent: t["--color-accent"]!,
    noteFg: t["--color-note-fg"]!,
    notes: Object.fromEntries(NOTE_COLORS.map((c) => [c, t[`--color-note-${c}`]!])),
  };
}

/** What is on the canvas now (or only the selection), in canvas coordinates. */
function gather(envId: string, store: CanvasStore, onlySelected: boolean): ExportModel {
  const v = ops.view(envId) as EnvironmentView | undefined;
  const pick = (id: string) => !onlySelected || store.selected.has(id);
  const nodes = (v?.resources ?? [])
    .filter((r) => store.pos.has(r.id) && pick(r.id))
    .map((r) => {
      const rect = store.cardRect(r.id)!;
      const port = (r.config as Record<string, unknown> | undefined)?.port;
      return {
        id: r.id,
        name: r.name,
        kind: r.kind,
        ...rect,
        color: brandColor(r.icon, r.name),
        url: cardLinks(r)[0]?.url,
        internal: r.internalHost ? `${r.internalHost}${typeof port === "number" || typeof port === "string" ? `:${port}` : ""}` : undefined,
      };
    });
  const ids = new Set(nodes.map((n) => n.id));
  const wires = (v ? (groupPartsShown() ? v.wires : foldWires(v.wires, v.resources)) : [])
    .filter((w) => ids.has(w.a) && ids.has(w.b))
    .map((w) => {
      // The service holding the reference is the source, as on the canvas.
      const flip = !!w.refs?.length && w.refs.every((r) => r.from === w.b);
      const keys = [...new Set((w.refs ?? []).map((r) => r.key))];
      return { a: flip ? w.b : w.a, b: flip ? w.a : w.b, refs: w.sources.includes("vars"), traffic: w.sources.includes("traffic"), label: keys.length ? keys.slice(0, 2).join(", ") + (keys.length > 2 ? ` +${keys.length - 2}` : "") : undefined };
    });
  const notes = notesOf(envId)
    .filter((n) => pick(n.id))
    .map((n) => ({ id: n.id, x: n.x, y: n.y, w: n.w, h: n.h, color: n.color, text: n.text }));
  return { title: v?.environment.name ? `Architecture: ${v.environment.name}` : "Architecture", nodes, wires, notes };
}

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
  const o: ExportOptions = {
    notes: useSetting("ui.export.include_notes"),
    ports: useSetting("ui.export.include_ports"),
    privateWires: useSetting("ui.export.include_private"),
    publicEntry: useSetting("ui.export.include_public"),
    background: useSetting("ui.export.background"),
    grid: useSetting("ui.export.grid"),
    padding: useSetting("ui.export.padding"),
    font: useSetting("ui.export.font"),
  };
  const hasSelection = open && [...store.selected].length > 0;
  const [onlySelected, setOnlySelected] = useState(false);
  const [copied, setCopied] = useState(false);
  const theme: ThemeName = themeOpt === "current" ? current : (themeOpt as ThemeName);
  const set = (k: Parameters<typeof writeSetting>[0], v: unknown) => void writeSetting(k, v);

  // store-read-ok: the canvas as it is when the dialog opens (it can't change behind the modal)
  const model = useMemo(() => (open ? gather(envId, store, hasSelection && onlySelected) : null), [open, envId, store, hasSelection, onlySelected]);
  const pal = useMemo(() => (open ? palette(theme) : null), [open, theme]);
  const svg = model && pal ? toSvg(model, o, pal) : null;
  const text = model && pal ? (format === "mermaid" ? toMermaid(model, o, pal) : format === "json" ? toJson(model, o) : null) : null;
  const empty = !!model && !model.nodes.length && !(o.notes && model.notes.length);
  const base = model?.title.replace(/^Architecture: /, "").replace(/[^\w.-]+/g, "-").toLowerCase() || "kild";

  const blob = async (): Promise<Blob> => {
    if (!svg) throw new Error("Nothing to export");
    if (format === "png") return svgToPng(svg.svg, svg.width, svg.height, scale);
    if (format === "svg") return new Blob([svg.svg], { type: "image/svg+xml" });
    return new Blob([text!], { type: format === "json" ? "application/json" : "text/plain" });
  };
  const ext = { png: "png", svg: "svg", mermaid: "mmd", json: "json" }[format];

  const onDownload = () =>
    blob().then(
      (b) => {
        download(b, `${base}-architecture.${ext}`);
        toast({ title: `Exported ${ext.toUpperCase()}`, tone: "success" });
      },
      (e) => toast({ title: "Couldn't export", description: errText(e), tone: "danger" }),
    );
  const onCopy = () =>
    (format === "png"
      ? blob().then((b) => navigator.clipboard.write([new ClipboardItem({ "image/png": b })]))
      : navigator.clipboard.writeText(format === "svg" ? svg!.svg : text!)
    ).then(
      () => {
        setCopied(true);
        setTimeout(() => setCopied(false), getSetting("ui.feedback.copied_duration"));
      },
      (e) =>
        toast({
          title: "Couldn't copy",
          description: `${errText(e)}. The browser refused clipboard access: allow it for this site (the lock icon in the address bar), or use Download.`,
          tone: "danger",
        }),
    );

  return (
    <Dialog
      open={open}
      onOpenChange={(v) => !v && setExportOpen(false)}
      title="Export architecture"
      description="The canvas as an image or a diagram. Choices are remembered."
      size="lg"
      footer={
        <>
          <Button variant="secondary" icon={copied ? Check : Clipboard} disabled={empty} onClick={onCopy}>
            {copied ? "Copied" : format === "png" ? "Copy image" : "Copy"}
          </Button>
          <Button variant="primary" icon={Download} disabled={empty} onClick={onDownload}>
            Download .{ext}
          </Button>
        </>
      }
    >
      <div className="grid grid-cols-[minmax(0,1fr)_260px] gap-5">
        <div className="relative grid h-[340px] place-items-center overflow-hidden rounded-md bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line)]">
          <AnimatePresence mode="popLayout" initial={false}>
            {empty ? (
              <motion.p key="empty" className="px-6 text-center text-fg-muted" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }}>
                Nothing to export yet. Add a service or a note to the canvas{onlySelected ? ", or turn off “Only the selection”" : ""}.
              </motion.p>
            ) : text !== null ? (
              <motion.pre key="text" className="absolute inset-0 overflow-auto p-3 font-mono text-2xs text-fg-muted select-text" initial={{ opacity: 0, y: 6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0 }} transition={spring}>
                {text}
              </motion.pre>
            ) : svg ? (
              <motion.img
                key={`img-${theme}`}
                alt="Preview of the exported diagram"
                className="max-h-full max-w-full object-contain p-3"
                src={`data:image/svg+xml;charset=utf-8,${encodeURIComponent(svg.svg)}`}
                initial={{ opacity: 0, scale: 0.98 }}
                animate={{ opacity: 1, scale: 1 }}
                exit={{ opacity: 0 }}
                transition={spring}
              />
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
            <Row label="Scale" hint={svg ? `${Math.round(svg.width * scale)} × ${Math.round(svg.height * scale)} px` : undefined}>
              <Slider aria-label="Scale" className="w-28" value={scale} min={0.5} max={6} step={0.5} unit="×" onChange={(v) => previewSetting("ui.export.scale", v)} onCommit={(v) => set("ui.export.scale", v)} />
            </Row>
          )}
        </div>
      </div>
    </Dialog>
  );
}
