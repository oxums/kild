// Mounted once in the app shell: the file browser sheet, opened from the
// volume panel, the volume card's menu and the palette (store.ts). The
// browser loads on first open, so the shell's bundle carries only this file.
import { lazy, Suspense, useState } from "react";
import { closeFileBrowser, useFileBrowserRequest, type BrowserRequest } from "./store";

const FileBrowserSheet = lazy(() => import("./FileBrowserSheet").then((m) => ({ default: m.FileBrowserSheet })));

export function FilesHost() {
  const req = useFileBrowserRequest();
  // Keep the last request rendered while the sheet animates out.
  const [last, setLast] = useState<BrowserRequest | null>(req);
  if (req && req !== last) setLast(req);
  const shown = req ?? last;
  if (!shown) return null;
  return (
    <Suspense fallback={null}>
      <FileBrowserSheet key={shown.seq} req={shown} open={!!req} onClose={closeFileBrowser} />
    </Suspense>
  );
}
