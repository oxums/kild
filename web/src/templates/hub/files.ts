// Adding templates from files: read each one, save it, and say for each what
// came of it. A file whose id the workspace has already replaces that template
// only after a yes. Tested in files.test.ts.
import { ApiError } from "@/api/api";
import { errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { templateHubApi } from "../api";
import type { PrivateTemplate, TemplateWorkspace } from "./types";

export type FileResult = { name: string } & ({ added: PrivateTemplate; replaced: boolean } | { problem: string; kept?: boolean });

/** The file's text, or what is wrong with it, why and the fix. */
export async function readTemplate(file: File, max: number): Promise<{ text: string } | { problem: string }> {
  if (/\.toml$/i.test(file.name)) return { problem: "This is only the settings half of a Dokploy template. Add its docker-compose.yml, or paste both into Add › Compose on a canvas." };
  if (file.size > max) return { problem: `It is ${Math.ceil(file.size / 1024)} KiB, and a template is at most ${Math.floor(max / 1024)} KiB (templates.private.max_bytes). Leave some services out, or ask an admin to raise the limit.` };
  let buf: ArrayBuffer;
  try {
    buf = await file.arrayBuffer();
  } catch {
    return { problem: "The browser couldn't read it. If it is a folder, add the files in it; if it was moved or changed, choose it again." };
  }
  let text: string;
  try {
    text = new TextDecoder("utf-8", { fatal: true }).decode(buf); // also drops a byte order mark
  } catch {
    return { problem: "It isn't UTF-8 text. If it is a template, open it in an editor and save it with the encoding UTF-8." };
  }
  if (text.includes("\0")) return { problem: "It isn't a text file. Add the template's YAML file itself." };
  if (!text.trim()) return { problem: "It is empty. Save the template in it, then add it again." };
  return { text };
}

/**
 * The id a file name stands for: Download names a file after its template's
 * id, which the file itself may not have (storefront-2). Browsers add " (1)".
 */
export function idOfFile(name: string, ids: ReadonlySet<string>): string | undefined {
  const stem = name.replace(/\.ya?ml$/i, "").replace(/ ?\(\d+\)$/, "");
  return ids.has(stem) ? stem : undefined;
}

async function addFile(file: File, ws: TemplateWorkspace, ids: ReadonlySet<string>): Promise<FileResult> {
  const { name } = file;
  const r = await readTemplate(file, ws.maxBytes);
  if ("problem" in r) return { name, ...r };
  const slug = idOfFile(name, ids);
  const save = (onTaken: "refuse" | "replace") => templateHubApi.privateSave(ws.id, { source: r.text, slug, onTaken });
  try {
    return { name, added: await save("refuse"), replaced: false };
  } catch (err) {
    if (!(err instanceof ApiError && err.code === "template_exists")) return { name, problem: errorText(err) };
    const id = (err.problem?.errors as { value?: unknown }[] | undefined)?.[0]?.value ?? slug;
    const yes = await confirm({
      title: `${err.message}. Replace it?`,
      body: `${name} takes the place of ${id ? `the template ${id}` : "it"} for everyone in ${ws.name}. Services already deployed from it are not touched.`,
      confirmLabel: "Replace template",
      danger: true,
    });
    if (!yes) return { name, kept: true, problem: "Not added, the template there stays. To keep both, give this file another name and x-kild.id." };
  }
  try {
    return { name, added: await save("replace"), replaced: true };
  } catch (err) {
    return { name, problem: errorText(err) };
  }
}

/** One after the other: two files may have one id, and each question names one file. */
export async function addFiles(files: File[], ws: TemplateWorkspace): Promise<FileResult[]> {
  let known: Set<string>;
  try {
    known = new Set((await templateHubApi.privateList(ws.id)).templates.map((t) => t.id)); // asked now: an old list would offer to replace the wrong one
  } catch (err) {
    return files.map((f) => ({ name: f.name, problem: errorText(err) }));
  }
  const out: FileResult[] = [];
  for (const f of files) {
    const r = await addFile(f, ws, known);
    if ("added" in r) known.add(r.added.id);
    out.push(r);
  }
  return out;
}

/** "Added “Shop”", "Added 3 templates", "Replaced “Shop”", "Added 2, replaced 1"; "" when nothing was saved. */
export function addedText(results: FileResult[]): string {
  const ok = results.filter((r) => "added" in r);
  const n = ok.filter((r) => !r.replaced).length;
  const m = ok.length - n;
  if (n && m) return `Added ${n}, replaced ${m}`;
  if (!ok.length) return "";
  return `${n ? "Added" : "Replaced"} ${ok.length === 1 ? `“${ok[0]!.added.title}”` : `${ok.length} templates`}`;
}
