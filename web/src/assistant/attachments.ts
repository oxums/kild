// Attachments in the composer (D131): what a picked file is, whether the
// model can take it, and its chip's state. Pure parts are tested in
// attachments.test.ts; the server has the last word on every rule
// (core/assistant/attachments.go) and its errors say what, why and the fix.
import { bootMode } from "@/app/boot";
import type { Attachment } from "@/gen/api/types.gen";

export type { Attachment };

/** One chip in the composer. */
export interface Draft {
  key: string;
  name: string;
  size: number;
  /** What it looks like from its name, until the server says (att.kind). */
  kind: Attachment["kind"];
  status: "uploading" | "ready" | "error";
  /** 0..1 while uploading. */
  progress: number;
  /** The server's what/why/fix. */
  error?: string;
  att?: Attachment;
  /** A local object URL for an image's thumbnail. */
  preview?: string;
}

const images = new Set(["png", "jpg", "jpeg", "gif", "webp"]);

/** The kind a file name suggests (the server sniffs the content and has the last word). */
export function kindOf(name: string): Draft["kind"] {
  const ext = /\.([^./\\]+)$/.exec(name.toLowerCase())?.[1] ?? "";
  return images.has(ext) ? "image" : ext === "pdf" ? "pdf" : "text";
}

/** "812 B", "3.4 KB", "12 MB". */
export function formatSize(n: number): string {
  const units = ["B", "KB", "MB", "GB"];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return i === 0 ? `${n} B` : `${v >= 10 ? Math.round(v) : Math.round(v * 10) / 10} ${units[i]}`;
}

/**
 * Why the model can't take a file of this kind ("" when it can). inputs is
 * the model's (status models[].inputs); empty means unknown: the file is sent
 * and the provider says if it can't read it.
 */
export function blockedReason(kind: Draft["kind"], inputs: readonly string[] | null | undefined, model: string | undefined): string {
  const need = kind === "image" ? "image" : kind === "pdf" ? "pdf" : "";
  if (!need || !inputs?.length || inputs.includes(need)) return "";
  const what = need === "image" ? "images" : "PDFs";
  return `${model ?? "This model"} doesn't read ${what}. Pick a model that does in Settings → AI, or remove the file.`;
}

/** Why the message can't go yet ("" when it can). */
export function sendBlock(drafts: readonly Draft[], inputs: readonly string[] | null | undefined, model: string | undefined): string {
  if (drafts.some((d) => d.status === "uploading")) return "Wait for the files to finish uploading";
  if (drafts.some((d) => d.status === "error")) return "Remove the files that couldn't be attached";
  if (drafts.some((d) => blockedReason(d.att?.kind ?? d.kind, inputs, model))) return "Remove the files this model can't read, or pick another model";
  return "";
}

/** Files from a paste or a drop (images pasted from the clipboard get a name). */
export function filesOf(list: FileList | readonly File[] | null | undefined): File[] {
  const out: File[] = [];
  for (const f of Array.from(list ?? [])) {
    if (f.name) out.push(f);
    else {
      const ext = f.type.split("/")[1]?.replace("jpeg", "jpg") || "bin";
      out.push(new File([f], `pasted-${new Date().toISOString().slice(11, 19).replaceAll(":", "")}.${ext}`, { type: f.type }));
    }
  }
  return out;
}

/** Mock mode keeps uploaded files as object URLs (mock.ts fills it). */
export const mockUrls = new Map<string, string>();

/** Where an attachment's content is served (an image's src, a link to open it). */
export function attachmentUrl(id: string): string {
  if (bootMode() === "mock") return mockUrls.get(id) ?? "";
  return `/v1/assistant/attachments/${encodeURIComponent(id)}/content`;
}

/** The size an image is scaled to so its longer side is at most max (unchanged when it fits). */
export function fitWithin(w: number, h: number, max: number): { w: number; h: number } {
  const long = Math.max(w, h);
  if (long <= max || long === 0) return { w, h };
  const k = max / long;
  return { w: Math.max(1, Math.round(w * k)), h: Math.max(1, Math.round(h * k)) };
}

/**
 * A large photo or screenshot scaled down before upload (ui.assistant.attachments.image_max_px):
 * providers scale it down anyway (Claude to 2576 px, OpenAI's high detail to
 * 2048), so the full size only costs upload time. GIFs stay (they may move);
 * anything that fails is sent as is.
 */
export async function shrinkImage(file: File, maxPx: number, quality: number): Promise<File> {
  if (!/^image\/(png|jpeg|webp)$/.test(file.type) || typeof createImageBitmap !== "function" || typeof OffscreenCanvas === "undefined") return file;
  try {
    const bmp = await createImageBitmap(file);
    const { w, h } = fitWithin(bmp.width, bmp.height, maxPx);
    if (w === bmp.width && h === bmp.height) {
      bmp.close();
      return file;
    }
    const canvas = new OffscreenCanvas(w, h);
    canvas.getContext("2d")?.drawImage(bmp, 0, 0, w, h);
    bmp.close();
    const blob = await canvas.convertToBlob({ type: file.type, quality });
    return blob.size < file.size ? new File([blob], file.name, { type: file.type }) : file;
  } catch {
    return file;
  }
}
