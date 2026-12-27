// navigator.clipboard is missing on a page opened over plain http (a home
// server's address), so there text goes through a hidden field and the
// browser's old copy command. main.tsx imports this first, and every
// navigator.clipboard.writeText of the app works there too. Reading has no old way.
async function byCommand(text: string): Promise<void> {
  const was = document.activeElement as HTMLElement | null;
  const field = document.createElement("textarea");
  field.value = text;
  field.readOnly = true;
  field.style.cssText = "position:fixed;top:0;left:0;opacity:0";
  (was?.closest("dialog,[role=dialog]") ?? document.body).append(field); // inside a dialog, whose focus trap would take the focus back
  field.focus({ preventScroll: true }); // select() alone does not focus in every browser
  field.select();
  const ok = document.execCommand("copy");
  field.remove();
  was?.focus({ preventScroll: true });
  if (!ok) throw new Error("the browser refused to copy");
}
const old = { writeText: byCommand };
if (typeof navigator !== "undefined" && !navigator.clipboard) Object.defineProperty(navigator, "clipboard", { value: old, configurable: true, writable: true });

/** Puts text on the clipboard. Throws when the browser refuses. */
export const writeClipboard = (text: string): Promise<void> => (navigator.clipboard ?? old).writeText(text);
