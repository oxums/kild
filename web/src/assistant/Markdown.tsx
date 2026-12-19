// The little Markdown the assistant writes (its system prompt asks for short
// lists and code spans): paragraphs, "- " and "1. " lists, `code`, **bold**
// and fenced code blocks (```railql ones are telemetry queries with explorer
// and dashboard buttons). Everything else stays plain text; nothing is ever
// rendered as HTML.
import type { ReactNode } from "react";
import { QueryBlock } from "@/explorer/QueryBlock";
import { CopyButton } from "@/panel/CopyButton";

function inline(s: string, key: string): ReactNode[] {
  const out: ReactNode[] = [];
  const re = /(`[^`]+`|\*\*[^*]+\*\*)/g;
  let last = 0;
  let m: RegExpExecArray | null;
  let i = 0;
  while ((m = re.exec(s))) {
    if (m.index > last) out.push(s.slice(last, m.index));
    const t = m[0];
    out.push(
      t.startsWith("`") ? (
        <code key={`${key}-${i++}`} className="rounded-[4px] bg-tint/[0.08] px-1 py-px font-mono text-[12px] text-fg">
          {t.slice(1, -1)}
        </code>
      ) : (
        <strong key={`${key}-${i++}`} className="font-semibold text-fg">
          {t.slice(2, -2)}
        </strong>
      ),
    );
    last = m.index + t.length;
  }
  if (last < s.length) out.push(s.slice(last));
  return out;
}

export function Markdown({ text }: { text: string }) {
  const blocks: ReactNode[] = [];
  const lines = text.split("\n");
  let list: { ordered: boolean; items: string[] } | null = null;
  const flush = () => {
    if (!list) return;
    const Tag = list.ordered ? "ol" : "ul";
    blocks.push(
      <Tag key={`l${blocks.length}`} className={list.ordered ? "ml-4 list-decimal space-y-0.5" : "ml-4 list-disc space-y-0.5 marker:text-fg-subtle"}>
        {list.items.map((it, i) => (
          <li key={i}>{inline(it, `li${blocks.length}-${i}`)}</li>
        ))}
      </Tag>,
    );
    list = null;
  };
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i] ?? "";
    if (line.startsWith("```")) {
      flush();
      const lang = line.slice(3).trim().toLowerCase();
      const code: string[] = [];
      for (i++; i < lines.length && !lines[i]!.startsWith("```"); i++) code.push(lines[i]!);
      if (lang === "railql") {
        blocks.push(<QueryBlock key={`c${blocks.length}`} code={code.join("\n")} />);
        continue;
      }
      // The copy button sits in the top-right corner and shows on hover or focus; the pre's right padding keeps text out from under it.
      blocks.push(
        <div key={`c${blocks.length}`} className="group/code relative">
          <pre className="overflow-x-auto rounded-md bg-canvas py-2 pr-9 pl-2.5 font-mono text-[12px] leading-[1.5] text-fg">{code.join("\n")}</pre>
          <CopyButton text={code.join("\n")} what="code" className="absolute top-1 right-1 opacity-0 transition-[opacity,background-color,color,scale] group-hover/code:opacity-100 focus-visible:opacity-100 [@media(hover:none)]:opacity-100" />
        </div>,
      );
      continue;
    }
    const ul = /^\s*[-*] (.*)$/.exec(line);
    const ol = /^\s*\d+[.)] (.*)$/.exec(line);
    if (ul || ol) {
      const ordered = !!ol;
      if (list && list.ordered !== ordered) flush();
      list ??= { ordered, items: [] };
      list.items.push((ul ?? ol)![1] ?? "");
      continue;
    }
    flush();
    if (line.trim()) blocks.push(<p key={`p${blocks.length}`}>{inline(line, `p${blocks.length}`)}</p>);
  }
  flush();
  return <div className="space-y-1.5 break-words">{blocks}</div>;
}
