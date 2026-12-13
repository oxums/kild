// Drop a folder (or a ready .tar.gz) anywhere on a service's Deployments tab to
// deploy it, as `kild up` would. The overlay floats over the tab, so nothing moves.
import { FolderUp } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type DragEvent, type ReactNode } from "react";
import { api } from "@/api/api";
import { fromEntry } from "@/lib/pack";
import { useSpring } from "@/lib/motion";
import { toast } from "@/ui/toast";
import { errorText } from "./ops";
import { alwaysIgnored, deployFolderTo } from "./upload";

const hasFiles = (e: DragEvent) => e.dataTransfer.types.includes("Files");

export function FolderDrop({ envId, resourceId, name, children }: { envId: string; resourceId: string; name: string; children: ReactNode }) {
  const [over, setOver] = useState(0);
  const spring = useSpring("bouncy");

  const onDrop = async (e: DragEvent) => {
    e.preventDefault();
    setOver(0);
    const item = [...e.dataTransfer.items].find((i) => i.kind === "file");
    const entry = item?.webkitGetAsEntry();
    if (entry?.isDirectory) return deployFolderTo(envId, resourceId, await fromEntry(entry as FileSystemDirectoryEntry, alwaysIgnored()));
    const file = item?.getAsFile();
    if (file && /\.(tar\.gz|tgz)$/i.test(file.name)) {
      return toast.promise(api.uploadSource(resourceId, file, `Uploaded ${file.name}`), {
        loading: `Uploading ${file.name} to ${name}…`,
        success: `${file.name} is deploying to ${name}`,
        error: (err) => ({ title: `Couldn't upload ${file.name}`, description: errorText(err) }),
      }).catch(() => {});
    }
    toast({ title: "Drop a folder to deploy it", description: `${file?.name ?? "That"} is a single file. Drop the project's folder, or a .tar.gz of it.`, tone: "danger" });
  };

  return (
    <div
      className="relative min-h-full"
      onDragEnter={(e) => hasFiles(e) && setOver((n) => n + 1)}
      onDragLeave={(e) => hasFiles(e) && setOver((n) => Math.max(0, n - 1))}
      onDragOver={(e) => {
        if (!hasFiles(e)) return;
        e.preventDefault();
        e.dataTransfer.dropEffect = "copy";
      }}
      onDrop={(e) => hasFiles(e) && void onDrop(e)}
    >
      {children}
      <AnimatePresence>
        {over > 0 && (
          <motion.div
            initial={{ opacity: 0, scale: 0.97 }}
            animate={{ opacity: 1, scale: 1 }}
            exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.12 } }}
            transition={spring}
            className="pointer-events-none absolute inset-0 z-10 grid place-items-center rounded-[14px] border border-dashed border-accent/60 bg-canvas/85 backdrop-blur-sm"
          >
            <div className="flex flex-col items-center gap-2 text-center">
              <FolderUp size={22} className="text-accent" aria-hidden />
              <p className="text-sm font-medium text-fg">Drop to deploy to {name}</p>
              <p className="text-2xs text-fg-subtle">A folder (.gitignore and .kildignore apply) or a .tar.gz</p>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
