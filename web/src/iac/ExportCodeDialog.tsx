// "Export as code…": the live project as Kild's project file or as a Terraform
// program, to read, copy or download (`kild pull` and `kild pull --terraform`
// write the same). The text area keeps one height, so switching formats and
// the answer's arrival move nothing.
import { useQuery } from "@tanstack/react-query";
import { Download } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { DocsLink } from "@/forms/widgets/common";
import { CopyButton } from "@/panel/CopyButton";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { iacApi, type CodeFormat } from "./api";
import { TERRAFORM_GUIDE } from "./ManagedNote";

const FORMATS: Record<CodeFormat, { label: string; file: string; next: string; guide: string; about: string }> = {
  yaml: { label: "Project file", file: "project.yaml", next: "kild plan", guide: "../site/src/content/docs/guides/project-file-in-typescript.mdx", about: "One file in your repository for everything in the project. Nothing to install but kild. Save it as .kild/project.yaml, then:" },
  terraform: { label: "Terraform", file: "kild.tf", next: "terraform init && terraform plan", guide: TERRAFORM_GUIDE, about: "For Terraform and OpenTofu, next to what they manage elsewhere. It imports what is here and changes nothing. Install the provider (see the guide), save this in a folder of its own, then:" },
};

export function ExportCodeDialog({ project, onClose }: { project: { id: string; name: string } | null; onClose(): void }) {
  // The last project stays while the dialog closes.
  const [shown, setShown] = useState(project);
  if (project && project !== shown) setShown(project);
  return (
    <Dialog open={!!project} onOpenChange={(o) => !o && onClose()} size="lg" title={`${shown?.name ?? "Project"} as code`} description="As it is live now, without staged changes. Secrets are never in it.">
      {shown && <Body project={shown} />}
    </Dialog>
  );
}

function Body({ project }: { project: { id: string; name: string } }) {
  const [format, setFormat] = useState<CodeFormat>("yaml");
  const f = FORMATS[format];
  const q = useQuery({ queryKey: ["iac-code", project.id, format], queryFn: () => iacApi.code(project.id, format), gcTime: 0, staleTime: 0 });
  const text = q.data?.content;
  const save = () => {
    const a = document.createElement("a");
    a.href = URL.createObjectURL(new Blob([text ?? ""], { type: "text/plain" }));
    a.download = f.file;
    a.click();
    setTimeout(() => URL.revokeObjectURL(a.href), 1000);
  };
  return (
    <div className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center gap-2">
        <Segmented aria-label="Format" value={format} onChange={setFormat} items={(["yaml", "terraform"] as const).map((v) => ({ value: v, label: FORMATS[v].label }))} />
        <div className="ml-auto flex items-center gap-2">
          {text !== undefined && <CopyButton text={text} what={f.file} />}
          <Button size="sm" variant="primary" className="w-32" icon={Download} disabled={text === undefined} onClick={save}>
            {f.file}
          </Button>
        </div>
      </div>
      <div className="relative h-[min(46vh,420px)] overflow-hidden max-sm:h-[38vh] rounded-md bg-canvas shadow-[inset_0_0_0_1px_var(--color-line)]">
        <AnimatePresence initial={false}>
          <motion.div key={text !== undefined ? format : q.isError ? "error" : "wait"} initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={{ duration: 0.15 }} className="absolute inset-0">
            {text !== undefined ? (
              // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- it scrolls, so the keyboard has to reach it
              <pre tabIndex={0} aria-label={f.file} className="k-ring h-full overflow-auto p-3 font-mono text-[11.5px] leading-[18px] text-fg outline-none">
                {parts(text).map((p, i) => (
                  <span key={i} className={p.comment ? "text-fg-subtle" : undefined}>
                    {p.text}
                  </span>
                ))}
              </pre>
            ) : q.isError ? (
              <div role="alert" className="grid h-full place-content-center justify-items-center gap-3 px-8 text-center">
                <p className="text-pretty text-fg-muted">{errText(q.error)}</p>
                <Button size="sm" onClick={() => q.refetch()}>
                  Try again
                </Button>
              </div>
            ) : (
              <div aria-busy="true" className="flex flex-col gap-2.5 p-4">
                {[40, 64, 52, 72, 36, 60, 48].map((w, i) => (
                  <Skeleton key={i} className="h-2.5" style={{ width: `${w}%`, marginLeft: i % 3 ? 16 : 0 }} />
                ))}
              </div>
            )}
          </motion.div>
        </AnimatePresence>
      </div>
      <div className="flex min-h-[72px] flex-col gap-1.5 text-xs text-fg-muted max-sm:min-h-[98px]">
        <p className="text-pretty">
          {f.about} <DocsLink href={f.guide}>Guide</DocsLink>
        </p>
        <div className="flex h-7 items-center gap-1 self-start rounded-sm bg-tint/[0.05] pl-2.5 font-mono text-[11.5px] text-fg">
          <span className="select-all">{f.next}</span>
          <CopyButton text={f.next} what="command" />
        </div>
      </div>
    </div>
  );
}

/** The text in runs of comment lines and other lines: few elements, also for a long file. */
export function parts(text: string): { text: string; comment: boolean }[] {
  const out: { text: string; comment: boolean }[] = [];
  for (const line of text.split(/(?<=\n)/)) {
    const comment = line.trimStart().startsWith("#");
    const last = out[out.length - 1];
    if (last?.comment === comment) last.text += line;
    else out.push({ text: line, comment });
  }
  return out;
}
