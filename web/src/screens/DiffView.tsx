// The diff renderer, lazy-loaded (ChangeDiff imports it with React.lazy) so
// @pierre/diffs and Shiki stay out of the main bundle. Library: diffs.com
// (Apache-2.0, github.com/pierrecomputer/pierre). Colours and fonts come from
// Kild's tokens through its CSS variables; every option is a ui.diff.* setting.
import { MultiFileDiff, type FileContents } from "@pierre/diffs/react";
import { useSetting } from "@/settings/store";
import { useTheme } from "@/theme/theme";

export interface DiffViewProps {
  /** Old and new text; null for the side that doesn't exist (create, delete). */
  before: string | null;
  after: string | null;
  /** Names the file (and its cache entry); not shown. */
  name: string;
  onReady(): void;
}

export default function DiffView({ before, after, name, onReady }: DiffViewProps) {
  const layout = useSetting("ui.diff.layout");
  const indicators = useSetting("ui.diff.indicators");
  const inline = useSetting("ui.diff.inline");
  const context = useSetting("ui.diff.context");
  const wrap = useSetting("ui.diff.wrap");
  const lineNumbers = useSetting("ui.diff.line_numbers");
  const highlight = useSetting("ui.diff.highlight");
  const theme = useSetting("ui.diff.theme");
  const fontSize = useSetting("ui.diff.font_size");
  const lineHeight = useSetting("ui.diff.line_height");
  const light = useTheme() === "light";

  const file = (contents: string): FileContents => ({ name, contents: contents ? `${contents}\n` : "", lang: highlight ? "yaml" : "text" });
  const files =
    before === null ? { oldFile: null, newFile: file(after ?? "") } : after === null ? { oldFile: file(before), newFile: null } : { oldFile: file(before), newFile: file(after) };

  return (
    <MultiFileDiff
      {...files}
      disableWorkerPool
      options={{
        theme: { dark: theme, light: theme.replace("-dark", "-light") }, // every theme of the setting has a light twin
        themeType: light ? "light" : "dark",
        diffStyle: layout === "split" ? "split" : "unified",
        diffIndicators: indicators,
        lineDiffType: inline,
        overflow: wrap ? "wrap" : "scroll",
        disableLineNumbers: !lineNumbers,
        disableFileHeader: true,
        hunkSeparators: "line-info-basic",
        parseDiffOptions: { context },
        unsafeCSS: css(fontSize, lineHeight),
        onPostRender: onReady,
      }}
    />
  );
}

// Kild's surface, text, state colours and mono font (docs/18-ui-design.md). Custom properties
// inherit into the library's shadow root; the unsafe layer wins over the theme's own colours.
const css = (size: number, line: number) => `:host{
  --diffs-dark-bg: var(--color-surface);
  --diffs-light-bg: var(--color-surface);
  --diffs-dark: var(--color-fg);
  --diffs-light: var(--color-fg);
  --diffs-addition-color-override: var(--color-live);
  --diffs-deletion-color-override: var(--color-danger);
  --diffs-modified-color-override: var(--color-accent);
  --diffs-font-family: var(--font-mono);
  --diffs-header-font-family: var(--font-sans);
  --diffs-font-size: ${size}px;
  --diffs-line-height: ${line}px;
  font-size: ${size}px;
  line-height: ${line}px;
}`;
