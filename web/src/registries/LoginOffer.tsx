// Where a missing registry login hurts: a button that opens the login sheet
// filled in, under a failed deployment and beside an image that cannot be read.
import { KeyRound, LockKeyhole } from "lucide-react";
import { explain } from "@/fixes/logic";
import { cn } from "@/lib/cn";
import { copy } from "@/panel/ops";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { useRegistryLogins } from "./api";
import { failedImage } from "./logic";
import { openLogin, type AskLogin } from "./store";

/** What a deployment failed on because its registry wants a login, or a better one; null for any other failure. */
export function loginFailure(message: string, image: string | undefined) {
  const code = explain(message)?.code;
  return code === "registry_unauthorized" || code === "registry_rate_limited" ? failedImage(message, image) : null;
}

/** "Add a login for ghcr.io", or "Change" when the one there is does not work for the image. */
export function LoginButton({ host, image, projectId, deploy }: { host: string; image?: string; projectId?: string; deploy?: AskLogin["deploy"] }) {
  const q = useRegistryLogins({ projectId }, { image }, !!projectId);
  const used = q.data?.items.find((l) => l.id === q.data.for?.loginId);
  const edit = used && q.data?.places.some((p) => p.manage && p.scope === used.scope) ? used : undefined;
  if (q.data?.for?.own) return null;
  return (
    // Its words depend on the answer: it keeps its place and appears once.
    <Button size="xs" icon={KeyRound} className={cn("self-start transition-opacity duration-150", q.isPending && "opacity-0")} onClick={() => openLogin({ projectId, host, image, deploy, edit })}>
      {edit ? "Change" : "Add"} {edit ? "the" : "a"} login for {host}
    </Button>
  );
}

export function LoginNote({ host, image, projectId, className }: { host: string; image: string; projectId?: string; className?: string }) {
  const menu = useContextMenu(() => [
    { kind: "item", label: `Add a login for ${host}…`, icon: KeyRound, onSelect: () => openLogin({ projectId, host, image }) },
    { kind: "item", label: "Copy the image", onSelect: () => void copy(image, "the image") },
  ]);
  return (
    <div className={className}>
      {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu repeats the button */}
      <output onContextMenu={menu} className="flex items-start gap-2 rounded-md bg-warning/[0.08] px-2.5 py-2 text-xs text-pretty text-fg-muted shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_26%,transparent)]">
        <LockKeyhole size={13} className="mt-px shrink-0 text-warning" aria-hidden />
        <span className="flex min-w-0 flex-col gap-1.5">
          <span>
            {host} does not show <code className="font-mono text-[0.95em] break-all text-fg">{image}</code> to Kild. It is private and there is no login that may read it, or its name has a typo.
          </span>
          <LoginButton host={host} image={image} projectId={projectId} />
        </span>
      </output>
    </div>
  );
}
