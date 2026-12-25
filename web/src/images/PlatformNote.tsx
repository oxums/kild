// "`mariadb:11` has no riscv64 build. Use `postgres:17`, which has one…": the
// server's sentence, as a warning that folds open where the image is chosen.
import { Copy, Cpu } from "lucide-react";
import { useState } from "react";
import { Reveal } from "@/forms/widgets/common";
import { copy } from "@/panel/ops";
import { useContextMenu } from "@/ui/context-menu";
import { useMissingBuild } from "./platforms";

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

export function PlatformWarning({ message, className }: { message: string; className?: string }) {
  // Without the marks: what lands in a chat or an issue reads as a sentence.
  const menu = useContextMenu(() => [{ kind: "item", label: "Copy this message", icon: Copy, onSelect: () => void copy(message.replaceAll("`", ""), "the message") }]);
  return (
    <div className={className}>
      {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu only copies the text */}
      <p role="status" onContextMenu={menu} className="flex items-start gap-2 rounded-md bg-warning/[0.08] px-2.5 py-2 text-xs text-pretty text-fg-muted shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_26%,transparent)]">
        <Cpu size={13} className="mt-px shrink-0 text-warning" aria-hidden />
        <span className="min-w-0">
          <Ticks text={message} />
        </span>
      </p>
    </div>
  );
}

/** Nothing while the image has a build, or nobody knows. */
export function PlatformNote({ envId, image, architecture }: { envId: string; image: string; architecture: string }) {
  const message = useMissingBuild(envId, image, architecture);
  const [last, setLast] = useState(message); // keeps its words while it folds away
  if (message && message !== last) setLast(message);
  return (
    <Reveal show={!!message}>
      <PlatformWarning message={message || last} className="pb-3" />
    </Reveal>
  );
}
