// Saved queries beside the explorer (D213, D279-D282): a searchable row of
// chips under the query bar, each with a context menu (Run, Edit in the bar,
// Rename, Share, Duplicate, Copy link, Copy query, Pin to dashboard, Create
// metric, Create monitor, Delete), and the dialog that saves or renames one.
// Sharing follows Honeycomb's "My / Team saved queries" split: Only me,
// Project, Workspace. Delete lists what follows the query first: a dashboard
// or monitor can let go of it (it keeps the text); a release analysis must be
// changed in the service's settings.
import { useQueryClient } from "@tanstack/react-query";
import { Activity, BellPlus, Bookmark, Building2, Copy, CopyPlus, LayoutDashboard, Link2, Lock, Pencil, Play, TextCursorInput, Trash2, Users } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState, type ComponentProps } from "react";
import { getAppContext } from "@/app/context";
import { queryMention } from "./mention";
import { ApiError } from "@/api/api";
import { mentionItem } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { errText } from "@/traces/http";
import { useOpenKey } from "@/traces/parts";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Field, Input, SearchInput } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { toast } from "@/ui/toast";
import type { QRange } from "./queries";
import { refreshSaved, savedApi, shareLabel, userLine, type QueryUser, type SavedQueryView, type Share } from "./saved";

const shareIcon = { private: Lock, project: Users, workspace: Building2 } satisfies Record<Share, unknown>;
const shareHint: Record<Share, string> = {
  private: "Only you see it.",
  project: "Everyone who can read this project sees it; editors may change it.",
  workspace: "Every member of the workspace sees it, in each of its projects.",
};

/** What the saved-query row asks the explorer to do. */
export interface SavedActions {
  run(q: SavedQueryView): void;
  edit(q: SavedQueryView): void;
  rename(q: SavedQueryView): void;
  pin(q: SavedQueryView): void;
  metric(q: SavedQueryView): void;
  monitor(q: SavedQueryView): void;
}

/** A link that opens the explorer on the saved query's text and range. */
export function savedLink(q: SavedQueryView): string {
  const u = new URL(location.href);
  u.searchParams.set("q", q.query);
  if (q.range) u.searchParams.set("range", q.range);
  u.searchParams.delete("viz");
  return u.toString();
}


export function savedMenu(qc: ReturnType<typeof useQueryClient>, q: SavedQueryView, a: SavedActions): MenuEntry[] {
  const ro = q.canEdit ? false : "Only its owner (or a project editor, when shared) can change it";
  return [
    { kind: "item", label: "Run", icon: Play, onSelect: () => a.run(q) },
    { kind: "item", label: "Edit in the bar", icon: TextCursorInput, onSelect: () => a.edit(q) },
    { kind: "separator" },
    { kind: "item", label: "Rename…", icon: Pencil, disabled: ro, onSelect: () => a.rename(q) },
    { kind: "item", label: "Share…", icon: shareIcon[q.share], disabled: ro, onSelect: () => a.rename(q) },
    { kind: "item", label: "Duplicate", icon: CopyPlus, onSelect: () => void duplicate(qc, q) },
    { kind: "item", label: "Copy link", icon: Link2, onSelect: () => copy(savedLink(q), "a link to it") },
    { kind: "item", label: "Copy query", icon: Copy, onSelect: () => copy(q.query, "the query") },
    mentionItem(queryMention(q.name, q.query, { projectId: getAppContext().projectId ?? q.projectId, environmentId: getAppContext().envId, range: q.range, id: q.id })),
    { kind: "separator" },
    { kind: "item", label: "Pin to dashboard…", icon: LayoutDashboard, onSelect: () => a.pin(q) },
    { kind: "item", label: "Create metric…", icon: Activity, onSelect: () => a.metric(q) },
    { kind: "item", label: "Create monitor…", icon: BellPlus, onSelect: () => a.monitor(q) },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: ro, onSelect: () => void deleteSaved(qc, q) },
  ];
}

async function duplicate(qc: ReturnType<typeof useQueryClient>, q: SavedQueryView) {
  try {
    const d = await savedApi.create({ name: `${q.name} copy`, query: q.query, projectId: q.projectId, environment: q.environment, range: q.range, description: q.description, share: "private" });
    await refreshSaved(qc, q.projectId);
    toast({ tone: "success", title: `Saved “${d.name}”`, description: "A private copy: it follows nothing the original had." });
  } catch (err) {
    toast({ tone: "danger", title: "Couldn't duplicate it", description: errText(err) });
  }
}

function UserList({ users }: { users: QueryUser[] }) {
  return (
    <ul className="mt-2 flex max-h-40 flex-col gap-0.5 overflow-y-auto text-xs text-fg-muted">
      {users.map((u, i) => (
        <li key={`${u.kind}:${u.id}:${i}`} className="truncate">
          {userLine(u)}
        </li>
      ))}
    </ul>
  );
}

export async function deleteSaved(qc: ReturnType<typeof useQueryClient>, q: SavedQueryView): Promise<boolean> {
  let users: QueryUser[];
  try {
    users = await savedApi.users(q.id);
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't check what uses “${q.name}”`, description: errText(err) });
    return false;
  }
  const releases = users.filter((u) => !u.detachable);
  if (releases.length) {
    toast({
      tone: "danger",
      title: `“${q.name}” is in a release analysis`,
      description: `${releases.map(userLine).join(", ")} reads it to judge new releases. Point that analysis at another query in the service's Release settings, then delete it.`,
      duration: Infinity,
    });
    return false;
  }
  const ok = await confirm({
    title: `Delete “${q.name}”?`,
    body: users.length ? (
      <>
        {users.length === 1 ? "One panel or monitor follows it." : `${users.length} panels and monitors follow it.`} They keep its current text and stop following it:
        <UserList users={users} />
      </>
    ) : q.share === "private" ? (
      "Only you had it. This can't be undone."
    ) : (
      `It disappears for everyone in the ${q.share}. This can't be undone.`
    ),
    confirmLabel: users.length ? "Delete and let go" : "Delete query",
    danger: true,
    typeToConfirm: users.length ? q.name : undefined,
  });
  if (!ok) return false;
  try {
    await savedApi.remove(q.id, q.name, users.length > 0);
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't delete “${q.name}”`, description: errText(err) });
    return false;
  }
  await refreshSaved(qc, q.projectId);
  toast({ tone: "success", title: `Deleted “${q.name}”` });
  return true;
}

/** The saved queries as chips, with a search field once there are more than a few. */
export function SavedRow({ list, current, actions, searchFrom }: { list: SavedQueryView[]; current: string; actions: SavedActions; searchFrom: number }) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const [find, setFind] = useState("");
  const f = find.trim().toLowerCase();
  const shown = f ? list.filter((q) => q.name.toLowerCase().includes(f) || q.query.toLowerCase().includes(f) || q.description?.toLowerCase().includes(f)) : list;
  return (
    <>
      {list.length > searchFrom && <SearchInput value={find} onChange={setFind} placeholder="Find a saved query" aria-label="Find a saved query" className="w-44" />}
      <AnimatePresence initial={false} mode="popLayout">
        {shown.map((q) => {
          const Icon = shareIcon[q.share];
          return (
            <motion.button
              layout="position"
              key={q.id}
              initial={{ opacity: 0, scale: 0.9 }}
              animate={{ opacity: 1, scale: 1 }}
              exit={{ opacity: 0, scale: 0.9 }}
              transition={spring}
              type="button"
              title={`${q.query}\n${shareLabel[q.share]}${q.description ? ` · ${q.description}` : ""}`}
              onClick={() => actions.run(q)}
              onContextMenu={(e) => openContextMenu(e, savedMenu(qc, q, actions))}
              className={cn(
                "inline-flex h-6 cursor-pointer items-center gap-1 rounded-full px-2.5 text-2xs transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-[0.96]",
                q.query === current ? "bg-fg text-bg" : "bg-surface-3 text-fg-muted shadow-[0_0_0_1px_var(--color-line)] hover:text-fg",
              )}
            >
              <Icon size={10} aria-label={shareLabel[q.share]} />
              {q.name}
            </motion.button>
          );
        })}
      </AnimatePresence>
      {f && shown.length === 0 && <span className="text-2xs text-fg-subtle">No saved query matches “{find}”</span>}
    </>
  );
}

export function SaveDialog(props: ComponentProps<typeof SaveBody>) {
  return <SaveBody key={useOpenKey(props.open)} {...props} />;
}

/** Saves the explorer's query, or renames and re-shares a saved one (edit). */
function SaveBody({
  open,
  onClose,
  projectId,
  envId,
  range,
  query,
  edit,
  onSaved,
}: {
  open: boolean;
  onClose(): void;
  projectId: string;
  envId: string;
  range: QRange;
  query: string;
  edit?: SavedQueryView;
  onSaved?(q: SavedQueryView): void;
}) {
  const qc = useQueryClient();
  const [name, setName] = useState(edit?.name ?? "");
  const [description, setDescription] = useState(edit?.description ?? "");
  const [share, setShare] = useState<Share>(edit?.share ?? "private");
  const [error, setError] = useState<string | null>(null);
  const [blocked, setBlocked] = useState<QueryUser[]>([]);
  const nameRef = useRef<HTMLInputElement>(null);
  const submit = async () => {
    if (!name.trim()) return setError("Name it, so you can find it in the row and in a dashboard's panel list");
    try {
      let saved: SavedQueryView;
      if (edit) {
        const r = await savedApi.update(edit.id, { name: name.trim(), description, share });
        saved = r.query;
        if (r.warnings?.length) toast({ tone: "danger", title: "Some followers were not updated", description: r.warnings.join(". ") });
      } else {
        saved = await savedApi.create({ name: name.trim(), description, share, query, projectId, environment: envId, range });
      }
      await refreshSaved(qc, projectId);
      toast({ tone: "success", title: `Saved “${saved.name}”`, description: edit ? undefined : `${shareHint[share]} Right-click it for more.` });
      onSaved?.(saved);
      onClose();
    } catch (err) {
      const users = err instanceof ApiError ? ((err.problem?.queryUsers as QueryUser[] | undefined) ?? []) : [];
      setBlocked(users);
      setError(errText(err));
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={edit ? `“${edit.name}”` : "Save query"}
      description={edit ? "Dashboards and monitors follow it by id, so a new name changes nothing for them." : "It appears beside the query bar, and dashboards and monitors can follow it."}
      size="sm"
      initialFocus={nameRef}
      footer={
        <>
          {edit?.canEdit && (
            <Button variant="ghost" icon={Trash2} className="mr-auto -ml-3 text-danger hover:not-disabled:text-danger" onClick={async () => (await deleteSaved(qc, edit)) && onClose()}>
              Delete…
            </Button>
          )}
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" icon={Bookmark} onClick={submit}>
            Save
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <Field label="Name" htmlFor="saved-name" error={error}>
          <Input id="saved-name" ref={nameRef} value={name} maxLength={120} onChange={(e) => (setName(e.target.value), setError(null), setBlocked([]))} />
        </Field>
        {blocked.length > 0 && <UserList users={blocked} />}
        <Field label="Description" htmlFor="saved-desc" hint="Optional: what it answers, for whoever finds it later.">
          <Input id="saved-desc" value={description} maxLength={500} onChange={(e) => setDescription(e.target.value)} />
        </Field>
        <Field label="Who sees it" hint={shareHint[share]}>
          <Segmented<Share>
            aria-label="Who sees it"
            value={share}
            onChange={(v) => (setShare(v), setError(null), setBlocked([]))}
            items={(["private", "project", "workspace"] as const).map((v) => ({ value: v, label: shareLabel[v], icon: shareIcon[v] }))}
          />
        </Field>
      </form>
    </Dialog>
  );
}
