// The little Markdown the assistant writes (its system prompt asks for short
// lists and code spans): paragraphs, headings, "- " and "1. " lists, `code`,
// **bold**, *italic*, links and fenced code blocks (```railql ones are
// telemetry queries with explorer and dashboard buttons). Everything else
// stays plain text; nothing is ever rendered as HTML.
// shortcut: no tables or nested lists, add them when models write them here often.
import { Copy, ExternalLink } from "lucide-react";
import type { MouseEvent, ReactNode } from "react";
import { QueryBlock } from "@/explorer/QueryBlock";
import { CopyButton } from "@/panel/CopyButton";
import { copy } from "@/sandboxes/actions";
import { useContextMenu } from "@/ui/context-menu";

/** The address of a link whose own is still being written (settle). */
const PENDING = "…";
const LINK = "text-accent underline decoration-accent/35 underline-offset-2";

/** Opens in a new tab; a page of this Kild opens in the app. */
function MdLink({ href, children }: { href: string; children: ReactNode }) {
  const url = new URL(href);
  // the API and the like are served by the same address, but are no pages of the app
  const inApp = url.origin === window.location.origin && !/^\/(v1|mcp)(\/|$)/.test(url.pathname);
  const open = () => {
    if (!inApp) return void window.open(href, "_blank", "noopener,noreferrer");
    // loaded when asked for: the router imports every page
    void import("@/app/router").then(({ router }) => router.history.push(url.pathname + url.search + url.hash));
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Open", icon: ExternalLink, onSelect: open },
    { kind: "item", label: "Copy link", icon: Copy, onSelect: () => copy(href, "Link") },
  ]);
  const click = (e: MouseEvent) => {
    if (!inApp || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    open();
  };
  return (
    <a
      href={href}
      title={href}
      target={inApp ? undefined : "_blank"}
      rel="noreferrer"
      onClick={click}
      onContextMenu={menu}
      className={`k-ring rounded-[3px] ${LINK} transition-[text-decoration-color] duration-150 hover:decoration-accent`}
    >
      {children}
    </a>
  );
}

const isWeb = (href: string) => /^https?:\/\//i.test(href) && URL.canParse(href);

// Code first, so nothing inside it counts. Then [text](url "title"), **bold**, *italic*, _italic_, <url> and bare urls.
const SPAN =
  /(`[^`]+`)|!?\[((?:`[^`]*`|\[[^\]]*\]|[^[\]`])+)\]\(\s*<?((?:\([^\s()]*\)|[^\s()<>])+)>?(?:\s+"[^"]*")?\s*\)|\*\*(?=\S)((?:`[^`]*`|[^`])+?)\*\*(?!\*)|(?<![\w*])\*(?=[^\s*])((?:`[^`]*`|[^`*])+?)(?<!\s)\*(?![\w*])|(?<!\w)_(?=[^\s_])((?:`[^`]*`|[^`_])+?)(?<!\s)_(?!\w)|<(https?:\/\/[^\s<>]+)>|(https?:\/\/[^\s<>"`]+)/gi;

/** A bare address without the punctuation of the sentence around it. */
function trimUrl(u: string): string {
  for (;;) {
    const next = u.replace(/[.,;:!?'*_\]]+$/, "");
    const open = next.split("(").length < next.split(")").length;
    u = open && next.endsWith(")") ? next.slice(0, -1) : next;
    if (u === next) return u;
  }
}

function inline(s: string, inLink = false): ReactNode[] {
  const out: ReactNode[] = [];
  let last = 0;
  for (const m of s.matchAll(SPAN)) {
    const [t, code, text, href, bold, star, under, angle, bare] = m;
    const key = m.index;
    let end = key + t.length;
    let node: ReactNode;
    if (code)
      node = (
        <code key={key} className="rounded-[4px] bg-tint/[0.08] px-1 py-px font-mono text-[12px] text-fg">
          {code.slice(1, -1)}
        </code>
      );
    else if (bold)
      node = (
        <strong key={key} className="font-semibold text-fg">
          {inline(bold, inLink)}
        </strong>
      );
    else if (star ?? under) node = <em key={key}>{inline((star ?? under)!, inLink)}</em>;
    else if (inLink) continue; // no link in a link
    else if (text && href === PENDING)
      node = (
        <span key={key} className={LINK}>
          {inline(text, true)}
        </span>
      );
    else {
      const url = href ?? angle ?? trimUrl(bare!);
      if (!isWeb(url)) continue; // javascript:, data: and the like stay as they were written
      if (bare) end = key + url.length;
      node = (
        <MdLink key={key} href={url}>
          {text ? inline(text, true) : url}
        </MdLink>
      );
    }
    if (key > last) out.push(s.slice(last, key));
    out.push(node);
    last = end;
  }
  if (last < s.length) out.push(s.slice(last));
  return out;
}

/**
 * The last line of an answer still being written: its open code, link, bold or
 * italic is closed, so it shows as what it becomes and nothing jumps when the
 * rest arrives. Marks that say nothing yet are held back.
 */
export function settle(line: string): string {
  if (/^\s*(#{1,6}|[-*+]|\d+[.)]?|`{1,2})\s*$/.test(line)) return "";
  const count = (mark: string) => line.split(mark).length - 1;
  if (count("`") % 2) line = line.endsWith("`") ? line.slice(0, -1) : line + "`";
  line = line.replace(/(?<!\w)!?\[((?:`[^`]*`|[^[\]`])*)(\](\([^)]*)?)?$/, (_, text: string, _close, url?: string) => (url && text ? `[${text}](${PENDING})` : text));
  if (count("**") % 2) {
    line = line.replace(/\*+$/, "");
    if (count("**") % 2) line += "**";
  } else line = line.replace(/(^|\s)\*$/, "$1");
  return line.replace(/(?<![\w*])\*(?=[\p{L}\d])[^*]*$/u, (t) => `${t.trimEnd()}*`);
}

/** streaming: the text is still being written. */
export function Markdown({ text, streaming }: { text: string; streaming?: boolean }) {
  const blocks: ReactNode[] = [];
  const lines = text.split("\n");
  let list: { ordered: boolean; items: string[] } | null = null;
  const flush = () => {
    if (!list) return;
    const Tag = list.ordered ? "ol" : "ul";
    blocks.push(
      <Tag key={`l${blocks.length}`} className={list.ordered ? "ml-4 list-decimal space-y-0.5" : "ml-4 list-disc space-y-0.5 marker:text-fg-subtle"}>
        {list.items.map((it, i) => (
          <li key={i}>{inline(it)}</li>
        ))}
      </Tag>,
    );
    list = null;
  };
  for (let i = 0; i < lines.length; i++) {
    const line = streaming && i === lines.length - 1 && !lines[i]!.startsWith("```") ? settle(lines[i]!) : (lines[i] ?? "");
    if (line.startsWith("```")) {
      flush();
      const lang = line.slice(3).trim().toLowerCase();
      const code: string[] = [];
      for (i++; i < lines.length && !lines[i]!.startsWith("```"); i++) code.push(lines[i]!);
      if (lang === "kql" || lang === "railql") {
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
    const h = /^\s{0,3}(#{1,6})\s+(.*?)\s*#*$/.exec(line);
    if (h) {
      // Below the page's own headings; the assistant's are short labels.
      blocks.push(
        <h4 key={`h${blocks.length}`} className={`font-semibold text-fg not-first:pt-1.5 ${h[1]!.length < 3 ? "text-[14px]" : ""}`}>
          {inline(h[2]!)}
        </h4>,
      );
      continue;
    }
    if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(line)) {
      blocks.push(<hr key={`r${blocks.length}`} className="border-line" />);
      continue;
    }
    if (line.trim()) blocks.push(<p key={`p${blocks.length}`}>{inline(line)}</p>);
  }
  flush();
  return <div className="space-y-1.5 break-words">{blocks}</div>;
}
