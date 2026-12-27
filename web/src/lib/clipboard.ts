/**
 * Puts text on the clipboard. navigator.clipboard is missing on a page opened
 * over plain http (a home server's address), so there it goes through a hidden
 * field and the browser's old copy command. Throws when both are refused.
 */
export async function writeClipboard(text: string): Promise<void> {
  if (navigator.clipboard) return navigator.clipboard.writeText(text);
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
