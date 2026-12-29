// Context menu of a followed service on the Updates screen. Every entry is
// also a button or a link on the row or in its details.
import { ArchiveRestore, ClipboardCopy, ExternalLink, Fingerprint, RefreshCcwDot, Rocket, Settings2, SkipForward } from "lucide-react";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { cannotApply, hasUpdate, inFlight, showVersion } from "./logic";
import * as ops from "./ops";
import type { UpdateState } from "./types";

const sep: MenuEntry = { kind: "separator" };

export function updateMenu(u: UpdateState): MenuEntry[] {
  const pending = hasUpdate(u) && !inFlight(u);
  const saved = (u.saved ?? []).length > 0;
  return [
    { kind: "item", label: hasUpdate(u) ? `Update to ${showVersion(u.latest)}…` : "Update", icon: Rocket, disabled: cannotApply(u), onSelect: () => void ops.apply(u) },
    { kind: "item", label: "Check now", icon: RefreshCcwDot, disabled: inFlight(u) ? "An update is rolling out" : false, onSelect: () => void ops.check(u.resourceId, u.name) },
    { kind: "item", label: "Skip this version…", icon: SkipForward, disabled: pending ? false : "No new version to skip", onSelect: () => void ops.skip(u) },
    { kind: "item", label: "Open changelog", icon: ExternalLink, disabled: u.changelog ? false : "The image declares no source (org.opencontainers.image.source)", onSelect: () => ops.openChangelog(u.changelog!) },
    sep,
    mentionItem(resourceMention(u.environmentId, u.resourceId, u.name)),
    { kind: "item", label: "Update settings", icon: Settings2, onSelect: () => ops.openSettings(u) },
    { kind: "item", label: "Copy image", icon: ClipboardCopy, onSelect: () => void ops.copy(u.image, "image") },
    { kind: "item", label: "Copy newest version", icon: Fingerprint, disabled: u.latest ? false : "Not checked yet", onSelect: () => void ops.copy(u.latestImage ?? u.latest ?? "", "version") },
    sep,
    { kind: "item", label: "Restore saved data…", icon: ArchiveRestore, danger: true, disabled: saved ? false : "Nothing was saved before the last update", onSelect: () => void ops.restore(u) },
  ];
}
