// Code to read and copy in the editor's own colours, without an editor: plain
// text in the page, so its box scrolls, selects and is read out like text.
import { ensureSyntaxTree } from "@codemirror/language";
import { EditorState } from "@codemirror/state";
import { highlightCode, tagHighlighter } from "@lezer/highlight";
import type { ReactNode } from "react";
import { highlight, langExt } from "./CodeEditor";

// The class is the index of the editor's style: its own classes exist only while an editor is open.
const colours = tagHighlighter(highlight.specs.map((s, i) => ({ tag: s.tag, class: String(i) })));

/** file: any name with the language's extension. */
export default function SnippetCode({ code, file }: { code: string; file: string }) {
  const tree = ensureSyntaxTree(EditorState.create({ doc: code, extensions: langExt(file) }), code.length);
  if (!tree) return <>{code}</>;
  const out: ReactNode[] = [];
  highlightCode(
    code,
    tree,
    colours,
    (text, classes) => {
      const style = classes ? highlight.specs[Number(classes.split(" ").pop())] : undefined;
      out.push(
        style ? (
          <span key={out.length} style={{ color: style.color, fontStyle: style.fontStyle }}>
            {text}
          </span>
        ) : (
          text
        ),
      );
    },
    () => out.push("\n"),
  );
  return <>{out}</>;
}
