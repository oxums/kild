// One-shot requests from actions and menus to the file panel and the Config
// files tab, which may not be mounted yet when the request is made: the
// request waits here until the component takes it (on mount, or on the signal
// when it is already showing).
import type { FileSource } from "@/api/types";
import { signal } from "@/panel/panel-store";

export type FocusTarget = "path" | "editor";

let focus: { fileId: string; what: FocusTarget } | null = null;

/** Focus a file panel's path field or editor once it shows that file. */
export function requestFileFocus(fileId: string, what: FocusTarget) {
  focus = { fileId, what };
  signal("file.focus");
}

export function takeFileFocus(fileId: string): FocusTarget | undefined {
  if (focus?.fileId !== fileId) return;
  const { what } = focus;
  focus = null;
  return what;
}

let compose: { resourceId: string; source: FileSource } | null = null;

/** Open the Files tab's "Mount a file" form with a source picked. */
export function requestCompose(resourceId: string, source: FileSource) {
  compose = { resourceId, source };
  signal("files.compose");
}

export function takeCompose(resourceId: string): FileSource | undefined {
  if (compose?.resourceId !== resourceId) return;
  const { source } = compose;
  compose = null;
  return source;
}
