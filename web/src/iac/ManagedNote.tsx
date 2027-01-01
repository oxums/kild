// "Managed by Terraform" at the top of a resource's settings (D376): a change
// here works, and the tool undoes it with its next run where its configuration
// says something else, so say that before somebody types. The panel asks for
// the list when it opens (useManaged), so the note is there with the settings;
// should it come late, it grows in.
import { useQueryClient } from "@tanstack/react-query";
import { BookOpen, Copy, EyeOff } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { DocsLink, useDocsHref } from "@/forms/widgets/common";
import { useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Hold } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { iacApi, managedKey, useManaged, type Managed } from "./api";

export const TERRAFORM_GUIDE = "../site/src/content/docs/guides/terraform.mdx";

/** "terraform" as people write it; another tool by the name it gave. */
export const toolName = (by: string) => (by === "terraform" ? "Terraform" : by === "pulumi" ? "Pulumi" : by);

export function ManagedNote({ envId, id, className }: { envId: string; id: string; className?: string }) {
  const q = useManaged(envId);
  const m = q.data?.find((x) => x.id === id);
  const spring = useSpring("snappy");
  if (q.isPending) return <Hold />;
  return (
    <AnimatePresence initial={false}>
      {m && (
        <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
          <Note envId={envId} m={m} className={className} />
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function Note({ envId, m, className }: { envId: string; m: Managed; className?: string }) {
  const qc = useQueryClient();
  const guide = useDocsHref(`${TERRAFORM_GUIDE}#changes-in-the-dashboard`);
  const tool = toolName(m.by);
  const forget = async () => {
    try {
      await iacApi.forget(envId, m.id);
      qc.setQueriesData<Managed[]>({ queryKey: managedKey(envId) }, (l) => l?.filter((x) => x.id !== m.id));
      toast({ title: `No longer marked as managed by ${tool}`, description: `Nothing else changed. If ${tool} still has it, its next apply marks it again.`, tone: "success" });
    } catch (e) {
      toast({ title: "Couldn't take the mark away", description: errText(e), tone: "danger" });
    }
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Open the guide", icon: BookOpen, disabled: guide ? false : "ui.docs.base_url is not a web address", onSelect: () => void window.open(guide, "_blank", "noreferrer") },
    { kind: "item", label: "Copy import id", icon: Copy, onSelect: () => void copy(m.id, "the import id") },
    { kind: "separator" },
    { kind: "item", label: `Not managed by ${tool} any more`, icon: EyeOff, onSelect: () => void forget() },
  ]);
  return (
    <div className={className} onContextMenu={menu}>
      <div role="note" className="flex min-h-9 items-center gap-2 rounded-sm bg-tint/[0.05] py-1 pr-1 pl-2.5 text-xs text-pretty text-fg-muted">
        <p className="min-w-0 flex-1">
          <span className="font-medium text-fg">Managed by {tool}.</span> Its next apply undoes changes to what its configuration sets. <DocsLink href={`${TERRAFORM_GUIDE}#changes-in-the-dashboard`}>Guide</DocsLink>
        </p>
        <Tip content={`Takes this note away, for something ${tool} no longer has`}>
          <Button size="xs" variant="ghost" onClick={forget}>
            Not any more
          </Button>
        </Tip>
      </div>
    </div>
  );
}
