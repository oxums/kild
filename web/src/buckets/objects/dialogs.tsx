// The object browser's dialogs: name (New folder, Rename / move), preview
// (images, video, audio, text, JSON, with ← → between objects) and details.
import { ChevronLeft, ChevronRight, Download, FileQuestion } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { CopyButton } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { ago, bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { Button, IconButton } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Kbd } from "@/ui/kbd";
import { SpinnerScan } from "@/ui/spinners";
import { buckets } from "../api";
import { useBucketSetting } from "../config";
import { baseName, previewKind } from "../logic";
import type { BucketObject } from "../types";
import { download } from "./ops";
import { SettingText } from "@/settings/SettingLink";

/** One text field and a submit that resolves to an error message (shown inline) or undefined (closes). */
export function NameDialog({
  open,
  title,
  description,
  label,
  initial,
  hint,
  confirmLabel,
  validate,
  onSubmit,
  onClose,
}: {
  open: boolean;
  title: string;
  description?: string;
  label: string;
  initial: string;
  hint: string;
  confirmLabel: string;
  validate(v: string): string | undefined;
  onSubmit(v: string): Promise<string | undefined>;
  onClose(): void;
}) {
  const [value, setValue] = useState(initial);
  const [error, setError] = useState<string | undefined>();
  const [was, setWas] = useState(open);
  if (open !== was) {
    setWas(open);
    if (open) {
      setValue(initial);
      setError(undefined);
    }
  }
  const submit = async () => {
    const bad = validate(value);
    if (bad) return setError(bad);
    const err = await onSubmit(value);
    if (err) setError(err);
    else onClose();
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={title}
      description={description}
      size="sm"
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={submit}>
            {confirmLabel}
          </Button>
        </>
      }
    >
      <Field label={label} htmlFor="k-obj-name" hint={hint} error={error}>
        <Input
          id="k-obj-name"
          mono
          autoFocus
          spellCheck={false}
          autoComplete="off"
          value={value}
          aria-invalid={!!error}
          onFocus={(e) => {
            // Select the name, not the folder path or the extension (Finder's rename).
            const v = e.currentTarget.value;
            const start = v.replace(/\/$/, "").lastIndexOf("/") + 1;
            const dot = v.lastIndexOf(".");
            e.currentTarget.setSelectionRange(start, v.endsWith("/") ? v.length - 1 : dot > start ? dot : v.length);
          }}
          onChange={(e) => {
            setValue(e.target.value);
            setError(undefined);
          }}
          onKeyDown={(e) => e.key === "Enter" && void submit()}
        />
      </Field>
    </Dialog>
  );
}

/** Fetches what a preview shows: an object URL, and the text for text and JSON. */
function useContent(envId: string, id: string, obj: BucketObject | undefined, kind: string | null) {
  const [state, setState] = useState<{ key: string; url?: string; text?: string; error?: string } | null>(null);
  const key = obj?.key;
  useEffect(() => {
    if (!key || !kind) return;
    let alive = true;
    let url = "";
    buckets
      .objectUrl(envId, id, key)
      .then(async (u) => {
        url = u;
        let text: string | undefined;
        if (kind === "text" || kind === "json") {
          const res = await fetch(u, { credentials: "include" });
          if (!res.ok) throw new Error(`The server answered ${res.status} for ${baseName(key)}. Refresh the list; it may have been deleted.`);
          text = await res.text();
          if (kind === "json")
            try {
              text = JSON.stringify(JSON.parse(text), null, 2);
            } catch {
              // not valid JSON: show it as it is
            }
        }
        if (alive) setState({ key, url: u, text });
      })
      .catch((e: unknown) => alive && setState({ key, error: errorText(e) }));
    return () => {
      alive = false;
      if (url.startsWith("blob:")) URL.revokeObjectURL(url);
    };
  }, [envId, id, key, kind]);
  return state?.key === key ? state : null;
}

export function PreviewDialog({ envId, id, list, at, onAt, onClose }: { envId: string; id: string; list: BucketObject[]; at: string | null; onAt(key: string): void; onClose(): void }) {
  const max = useBucketSetting("ui.buckets.preview_max_bytes");
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const i = list.findIndex((o) => o.key === at);
  const obj = i >= 0 ? list[i] : undefined;
  const kind = obj ? previewKind(obj.key, obj.contentType, obj.size, max) : null;
  const content = useContent(envId, id, obj, kind);
  const go = (d: number) => {
    const next = list[i + d];
    if (next) onAt(next.key);
  };
  return (
    <Dialog
      open={!!obj}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title={<span className="font-mono text-[13px]">{obj ? baseName(obj.key) : ""}</span>}
      description={obj ? `${bytes(obj.size, 1)} · ${obj.contentType ?? "unknown type"} · modified ${ago(obj.lastModified)}` : undefined}
      footer={
        <>
          <span className="mr-auto flex items-center gap-1.5 text-2xs text-fg-subtle">
            <Kbd keys={["left"]} />
            <Kbd keys={["right"]} /> previous and next · {i + 1} of {list.length}
          </span>
          <IconButton label="Previous" icon={ChevronLeft} disabled={i <= 0} onClick={() => go(-1)} />
          <IconButton label="Next" icon={ChevronRight} disabled={i >= list.length - 1} onClick={() => go(1)} />
          {obj && (
            <Button icon={Download} onClick={() => download(envId, id, obj.key)}>
              Download
            </Button>
          )}
        </>
      }
    >
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- ← → move between objects inside the dialog */}
      <div
        className="relative grid h-[min(60vh,520px)] place-items-center overflow-hidden rounded-md bg-canvas"
        onKeyDown={(e) => {
          if ((e.target as HTMLElement).closest("video, audio")) return;
          if (e.key === "ArrowLeft") go(-1);
          if (e.key === "ArrowRight") go(1);
        }}
      >
        <AnimatePresence initial={false} mode="popLayout">
          <motion.div
            key={obj?.key ?? "none"}
            initial={{ opacity: 0, scale: reduce ? 1 : 0.98, filter: "blur(2px)" }}
            animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
            exit={{ opacity: 0, transition: { duration: 0.1 } }}
            transition={spring}
            className="grid size-full place-items-center"
          >
            {!kind ? (
              <div className="flex flex-col items-center gap-2 px-6 text-center text-[13px] text-fg-muted">
                <FileQuestion size={22} className="text-fg-subtle" />
                <SettingText
                  text={
                    obj && obj.size > max
                      ? `Too big to preview here (${bytes(obj.size, 1)}; the limit is ${bytes(max)}, setting ui.buckets.preview_max_bytes). Download it instead.`
                      : "No preview for this type. Download it to open it."
                  }
                />
              </div>
            ) : content?.error ? (
              <p role="alert" className="max-w-md px-6 text-center text-[13px] text-danger">
                <SettingText text={content.error} />
              </p>
            ) : !content ? (
              <SpinnerScan size={22} className="text-fg-subtle" />
            ) : kind === "image" ? (
              <img src={content.url} alt={baseName(obj!.key)} className="max-h-full max-w-full object-contain" />
            ) : kind === "video" ? (
              // oxlint-disable-next-line jsx-a11y/media-has-caption -- user content; captions aren't known
              <video src={content.url} controls className="max-h-full max-w-full" />
            ) : kind === "audio" ? (
              // oxlint-disable-next-line jsx-a11y/media-has-caption -- user content; captions aren't known
              <audio src={content.url} controls />
            ) : (
              <pre className="size-full overflow-auto p-4 font-mono text-xs leading-5 whitespace-pre-wrap text-fg-muted [scrollbar-width:thin]">{content.text}</pre>
            )}
          </motion.div>
        </AnimatePresence>
      </div>
    </Dialog>
  );
}

function Line({ label, value, copy }: { label: string; value?: string; copy?: string }) {
  return (
    <div className="flex min-h-7 items-center gap-3 border-b border-line py-1 last:border-0">
      <span className="w-28 shrink-0 text-xs text-fg-subtle">{label}</span>
      <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg" title={value}>
        {value || "—"}
      </span>
      {copy && value && <CopyButton text={value} what={copy} />}
    </div>
  );
}

export function DetailsDialog({ obj, onClose }: { obj: BucketObject | null; onClose(): void }) {
  const meta = Object.entries(obj?.metadata ?? {});
  return (
    <Dialog open={!!obj} onOpenChange={(o) => !o && onClose()} title="Object details" description={obj ? baseName(obj.key) : undefined} size="md">
      {obj && (
        <div className="flex flex-col">
          <Line label="Key" value={obj.key} copy="key" />
          <Line label="Size" value={`${bytes(obj.size, 1)} (${obj.size.toLocaleString("en-US")} bytes)`} />
          <Line label="Content type" value={obj.contentType} />
          <Line label="ETag" value={obj.etag?.replace(/"/g, "")} copy="ETag" />
          <Line label="Last modified" value={`${new Date(obj.lastModified).toLocaleString()} (${ago(obj.lastModified)})`} />
          <div className="mt-3 mb-1 text-xs font-medium text-fg-muted">Metadata</div>
          {meta.length ? meta.map(([k, v]) => <Line key={k} label={k} value={v} />) : <p className="text-xs text-fg-subtle">No user metadata (x-amz-meta-*).</p>}
        </div>
      )}
    </Dialog>
  );
}
