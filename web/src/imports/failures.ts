// The list of what an import could not do, as a text file to work through later.
import { ClipboardList, FileDown } from "lucide-react";
import { errorText } from "@/panel/ops";
import { copyText } from "@/panel/CopyButton";
import { downloadText } from "@/screens/doctor-api";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { importsApi, type ImportPreview, type ImportReport } from "./api";

/** The user's own day (the server's may be another one), as YYYY-MM-DD. */
const today = () => new Date().toLocaleDateString("sv-SE");

/** refused: why staging was turned down as a whole; "" when it was not. */
export const withRefusal = (r: ImportReport, refused: string): ImportReport =>
  refused ? { ...r, failed: [...r.failed, { item: "Staging", why: `Kild refused it, so nothing was staged. ${refused}` }] } : r;

export const notesOf = (p: ImportPreview) => [...new Set([...p.result.notes, ...p.plan.notes])];

export const reportOf = (p: ImportPreview, skip: string[]): ImportReport => ({
  from: p.result.from,
  project: p.result.project,
  failed: p.result.unmapped,
  notes: notesOf(p),
  leftOut: p.plan.resources.filter((r) => skip.includes(r.key)).map((r) => r.name),
});

export async function downloadFailures(r: ImportReport) {
  try {
    const f = await importsApi.failures(r, today());
    downloadText(f.text, f.fileName);
  } catch (e) {
    toast({ tone: "danger", title: "Couldn't download the failures", description: errorText(e) });
  }
}

export const failuresText = (r: ImportReport) => async () => (await importsApi.failures(r, today())).text;

export const failureItems = (r: ImportReport): MenuEntry[] => [
  { kind: "item", label: "Download failures", icon: FileDown, onSelect: () => void downloadFailures(r) },
  {
    kind: "item",
    label: "Copy as text",
    icon: ClipboardList,
    onSelect: () => void copyText(failuresText(r), "the failures").then((ok) => ok && toast({ tone: "success", title: "Copied" })),
  },
];

/** After staging the dialog is gone: this keeps the list one click away until it is taken or dismissed. */
export const stagedToast = (title: string, description: string, r: ImportReport) =>
  toast({
    tone: "success",
    title,
    description: r.failed.length ? `${description} ${r.failed.length} ${r.failed.length === 1 ? "part" : "parts"} could not be imported.` : description,
    ...(r.failed.length ? { duration: Infinity, action: { label: "Download failures", onClick: () => void downloadFailures(r) } } : {}),
  });
