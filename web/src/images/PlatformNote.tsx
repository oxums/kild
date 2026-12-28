// "`mariadb:11` has no riscv64 build. Use `postgres:17`, which has one…": the
// server's sentence, as a warning that folds open where the image is chosen.
import { Copy, Cpu } from "lucide-react";
import type { ReactNode } from "react";
import { DocsLink, Reveal } from "@/forms/widgets/common";
import { copy } from "@/panel/ops";
import { useContextMenu } from "@/ui/context-menu";
import { LoginNote } from "@/registries/LoginOffer";
import type { Resource } from "@/api/types";
import { RunEmulated } from "./RunEmulated";
import { useImageAnswer, useProjectOf } from "./platforms";

const GUIDE = "../site/src/content/docs/guides/riscv64.mdx#images-without-a-build-for-your-processor";

/** Text with `code` in it. */
export function Ticks({ text }: { text: string }) {
  return text.split("`").map((s, i) =>
    i % 2 ? (
      // oxlint-disable-next-line react/no-array-index-key -- a sentence's parts have no other name
      <code key={i} className="font-mono text-[0.95em] break-all text-fg">
        {s}
      </code>
    ) : (
      s
    ),
  );
}

/** children: the button that solves it. */
export function PlatformWarning({ message, className, children }: { message: string; className?: string; children?: ReactNode }) {
  // Without the marks: what lands in a chat or an issue reads as a sentence.
  const menu = useContextMenu(() => [{ kind: "item", label: "Copy this message", icon: Copy, onSelect: () => void copy(message.replaceAll("`", ""), "the message") }]);
  return (
    <div className={className}>
      {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu only copies the text */}
      <output onContextMenu={menu} className="flex items-start gap-2 rounded-md bg-warning/[0.08] px-2.5 py-2 text-xs text-pretty text-fg-muted shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_26%,transparent)]">
        <Cpu size={13} className="mt-px shrink-0 text-warning" aria-hidden />
        <span className="min-w-0">
          <Ticks text={message} /> <DocsLink href={GUIDE}>Guide</DocsLink>
          {children && <span className="mt-1.5 block empty:hidden">{children}</span>}
        </span>
      </output>
    </div>
  );
}

/** Nothing while the image can be read and has a build, or nobody knows. */
export function PlatformNote({ envId, image, architecture, resource, onPick }: { envId: string; image: string; architecture: string; resource?: Resource; onPick?(architecture: string): void }) {
  const { missing, loginHost, platforms } = useImageAnswer(envId, image, architecture);
  const projectId = useProjectOf(envId);
  return (
    <>
      <Reveal show={!!missing}>
        <PlatformWarning message={missing ?? ""} className="pb-3">
          <RunEmulated envId={envId} resource={resource} platforms={platforms} onPick={onPick} />
        </PlatformWarning>
      </Reveal>
      <Reveal show={!!loginHost}>{loginHost && <LoginNote host={loginHost} image={image} projectId={projectId} className="pb-3" />}</Reveal>
    </>
  );
}
