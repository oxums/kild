// The Markdown that models write: paragraphs, headings, lists (nested, with
// checkboxes, with code in them), quotes, tables, `code`, **bold**, *italic*,
// ~~struck~~, links and fenced code blocks (```railql ones are telemetry
// queries with explorer and dashboard buttons). Everything else stays plain
// text; nothing is ever rendered as HTML.
import { Copy, ExternalLink, Square, SquareCheck } from "lucide-react";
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

// Code first, so nothing inside it counts. Then [text](url "title"), **bold**, *italic*, _italic_, <url>, bare urls, ~~struck~~ and <br>.
const SPAN =
  /(`[^`]+`)|!?\[((?:`[^`]*`|\[[^\]]*\]|[^[\]`])+)\]\(\s*<?((?:\([^\s()]*\)|[^\s()<>])+)>?(?:\s+"[^"]*")?\s*\)|\*\*(?=\S)((?:`[^`]*`|[^`])+?)\*\*(?!\*)|(?<![\w*])\*(?=[^\s*])((?:`[^`]*`|[^`*])+?)(?<!\s)\*(?![\w*])|(?<!\w)_(?=[^\s_])((?:`[^`]*`|[^`_])+?)(?<!\s)_(?!\w)|<(https?:\/\/[^\s<>]+)>|(https?:\/\/[^\s<>"`]+)|~~(?=\S)((?:`[^`]*`|[^`])+?)~~|<br\s*\/?>/gi;

/** A bare address without the punctuation of the sentence around it. */
function trimUrl(u: string): string {
  for (;;) {
    const next = u.replace(/[.,;:!?'*_\]]+$/, "");
    const open = next.split("(").length < next.split(")").length;
    u = open && next.endsWith(")") ? next.slice(0, -1) : next;
    if (u === next) return u;
  }
}

/** A longer line is no prose, and looking for marks in it would take long: it stays as it is. */
const LONG = 10_000;
/** A table with more columns is left as it was written: to lay one out takes columns times rows. */
const WIDE = 100;

function inline(s: string, inLink = false): ReactNode[] {
  if (s.length > LONG) return [s];
  const out: ReactNode[] = [];
  let last = 0;
  for (const m of s.matchAll(SPAN)) {
    const [t, code, text, href, bold, star, under, angle, bare, struck] = m;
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
    else if (struck) node = <del key={key}>{inline(struck, inLink)}</del>;
    else if (/^<br/i.test(t)) node = <br key={key} />;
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
  if (line.length > LONG) return line;
  if (/^\s*(#{1,6}|([-*+]|\d+[.)]?)(\s+\[[ xX]?\]?)?|--|[`~]{1,2}|\|)\s*$/.test(line)) return "";
  const count = (mark: string) => (mark === "`" ? line : line.replace(/`[^`]*`/g, "")).split(mark).length - 1;
  if (count("`") % 2) line = line.endsWith("`") ? line.slice(0, -1) : line + "`";
  line = line.replace(/(?<!\w)!?\[((?:`[^`]*`|[^[\]`])*)(\](\([^)]*)?)?$/, (_, text: string, _close, url?: string) => (url && text ? `[${text}](${PENDING})` : text));
  if (count("**") % 2) {
    line = line.replace(/\*+$/, "");
    if (count("**") % 2) line += "**";
  } else line = line.replace(/(^|\s)\*$/, "$1");
  line = line.replace(/~+$|<(b(r\s?\/?)?)?$/i, "");
  if (count("~~") % 2) line += "~~";
  return line.replace(/(?<![\w*])\*(?=[\p{L}\d])[^*]*$/u, (t) => `${t.trimEnd()}*`);
}

/** Deeper than this in lists and quotes nothing is taken apart any more. */
const DEEP = 8;
const FENCE = /^( {0,3})(`{3,}|~{3,})([^`]*)$/;
const ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;
const RULE = /^\s*([-*_])(\s*\1){2,}\s*$/;
const QUOTE = /^ {0,3}> ?/;

const indent = (line: string) => /^\s*/.exec(line)![0].length;
const cells = (row: string) =>
  row
    .trim()
    .replace(/^\|/, "")
    .replace(/(?<!\\)\|$/, "")
    .split(/(?<!\\)\|/)
    .map((c) => c.trim().replaceAll("\\|", "|"));
/** The line under a table's head: |---|:-:| */
const isUnder = (head: string, line = "") => {
  if (!line.includes("|")) return false;
  const under = cells(line);
  return under.length <= WIDE && under.length === cells(head).length && under.every((c) => /^:?-+:?$/.test(c));
};

/** live: the last of lines is still being written. */
function blocks(lines: string[], live: boolean, deep = 0): ReactNode[] {
  const out: ReactNode[] = [];
  const end = lines.length;
  let i = 0;
  while (i < end) {
    const raw = lines[i]!;
    const key = i;
    const fence = FENCE.exec(raw);
    if (fence) {
      const [, pad, marks, lang] = fence;
      const closed = new RegExp(`^ {0,3}${marks![0]}{${marks!.length},}\\s*$`);
      const code: string[] = [];
      for (i++; i < end && !closed.test(lines[i]!); i++) if (!(live && i === end - 1 && marks!.startsWith(lines[i]!.trim()))) code.push(lines[i]!.slice(Math.min(pad!.length, indent(lines[i]!))));
      i++;
      out.push(<Code key={key} text={code.join("\n")} lang={lang!.trim().toLowerCase()} />);
      continue;
    }
    const line = live && i === end - 1 ? settle(raw) : raw;

    if (RULE.test(line)) {
      out.push(<hr key={key} className="border-line" />);
      i++;
      continue;
    }

    if (QUOTE.test(line) && deep < DEEP) {
      const said: string[] = [];
      for (; i < end && QUOTE.test(lines[i]!); i++) said.push(lines[i]!.replace(QUOTE, ""));
      const inside = blocks(said, live && i === end, deep + 1);
      if (inside.length)
        out.push(
          <blockquote key={key} className="space-y-1.5 border-l-2 border-line pl-3 text-fg-muted">
            {inside}
          </blockquote>,
        );
      continue;
    }

    // A row with nothing but the beginning of a second line under it: in a moment it is known whether it begins a table.
    if (live && i >= end - 2 && line.trimStart().startsWith("|") && !(lines[i + 1] ?? "").replace(/[\s|:-]+/g, "")) break;
    if (line.includes("|") && isUnder(line, lines[i + 1])) {
      const head = cells(line);
      const align = cells(lines[i + 1]!).map((c) => (c.endsWith(":") ? (c.startsWith(":") ? "center" : "right") : undefined));
      const rows: string[][] = [];
      for (i += 2; i < end && lines[i]!.includes("|"); i++) {
        const row = live && i === end - 1 ? settle(lines[i]!) : lines[i]!;
        if (row) rows.push(cells(row));
      }
      out.push(
        <div key={key} className="overflow-x-auto rounded-md border border-line">
          <table className="w-full border-collapse text-left text-[13px] leading-[1.5]">
            <thead>
              <tr>
                {head.map((c, n) => (
                  <th key={n} scope="col" style={{ textAlign: align[n] }} className="px-2.5 py-1.5 font-medium whitespace-nowrap text-fg-muted">
                    {inline(c)}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {rows.map((row, r) => (
                <tr key={r} className="border-t border-line">
                  {row.slice(0, head.length).map((c, n) => (
                    <td key={n} style={{ textAlign: align[n] }} className="px-2.5 py-1.5 align-top">
                      {inline(c)}
                    </td>
                  ))}
                  {/* oxlint-disable-next-line jsx-a11y/control-has-associated-label -- a row that is too short: the rest of it is empty */}
                  {row.length < head.length && <td colSpan={head.length - row.length} />}
                </tr>
              ))}
            </tbody>
          </table>
        </div>,
      );
      continue;
    }

    const item = ITEM.exec(line);
    if (item && deep < DEEP) {
      const at = item[1]!.length;
      const ordered = /\d/.test(item[2]!);
      const items: ReactNode[] = [];
      for (let next: RegExpExecArray | null = item; next; ) {
        // Its own are the lines that begin further in, and empty ones between them.
        const width = next[0].length - next[3]!.length;
        const own = [next[3]!];
        for (i++; i < end && (!lines[i]!.trim() || indent(lines[i]!) > at); i++) own.push(lines[i]!.slice(Math.min(indent(lines[i]!), width)));
        const box = /^\[([ xX])\]\s+(.*)$/.exec(own[0]!);
        if (box) own[0] = box[2]!;
        while (!own[own.length - 1]!.trim() && own.length > 1) own.pop();
        items.push(
          <li key={items.length} className={box ? "relative list-none" : undefined}>
            {box && (box[1] === " " ? <Square aria-label="Open:" size={13} className="absolute top-[0.3em] -left-4.5 text-fg-subtle" /> : <SquareCheck aria-label="Done:" size={13} className="absolute top-[0.3em] -left-4.5 text-live" />)}
            {own.length === 1 ? inline(own[0]!) : <div className="space-y-1">{blocks(own, live && i === end, deep + 1)}</div>}
          </li>,
        );
        const after = i < end && live && i === end - 1 ? settle(lines[i]!) : (lines[i] ?? "");
        next = RULE.test(after) ? null : ITEM.exec(after);
        if (next && /\d/.test(next[2]!) !== ordered) next = null;
      }
      const Tag = ordered ? "ol" : "ul";
      out.push(
        <Tag key={key} start={ordered ? Number.parseInt(item[2]!, 10) : undefined} className={ordered ? "ml-4.5 list-decimal space-y-0.5" : "ml-4.5 list-disc space-y-0.5 marker:text-fg-subtle"}>
          {items}
        </Tag>,
      );
      continue;
    }

    const h = /^\s{0,3}(#{1,6})\s+(.*)$/.exec(line);
    if (h)
      // Below the page's own headings; a model's are short labels.
      out.push(
        <h4 key={key} className={`font-semibold text-fg not-first:pt-1.5 ${h[1]!.length < 3 ? "text-[14px]" : ""}`}>
          {inline(h[2]!.replace(/(^|\s)#+\s*$/, ""))}
        </h4>,
      );
    else if (line.trim()) out.push(<p key={key}>{inline(line)}</p>);
    i++;
  }
  return out;
}

function Code({ text, lang }: { text: string; lang: string }) {
  if (lang === "kql" || lang === "railql") return <QueryBlock code={text} />;
  // The copy button sits in the top-right corner and shows on hover or focus; the pre's right padding keeps text out from under it.
  return (
    <div className="group/code relative">
      <pre className="overflow-x-auto rounded-md bg-canvas py-2 pr-9 pl-2.5 font-mono text-[12px] leading-[1.5] text-fg">{text}</pre>
      <CopyButton text={text} what="code" className="absolute top-1 right-1 opacity-0 transition-[opacity,background-color,color,scale] group-hover/code:opacity-100 focus-visible:opacity-100 [@media(hover:none)]:opacity-100" />
    </div>
  );
}

/** streaming: the text is still being written. */
export const Markdown = ({ text, streaming }: { text: string; streaming?: boolean }) => <div className="space-y-1.5 break-words">{blocks(text.split(/\r\n|[\n\r\u2028\u2029]/), !!streaming)}</div>;
