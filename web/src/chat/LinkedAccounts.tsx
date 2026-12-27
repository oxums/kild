// Linked chat accounts: the Discord and Slack users whose commands run as a
// Kild user. Yours, or everyone's for admins (the Everyone segment). Unlink
// asks first: from then on that chat account's commands are refused until it
// runs the link command again.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Copy, Ellipsis, Link2Off, MessagesSquare } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { sessionQuery } from "@/api/queries";
import { ErrorNote } from "@/envs/parts";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { Rich } from "@/screens/authorize-parts";
import { problemOf } from "@/screens/fields";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { chatApi, chatKey, type ChatIdentity, type ChatOverview } from "./api";
import { chatCommand, newestLinks, platformLabel, teamWord } from "./logic";
import { PlatformIcon } from "./parts";

type Who = "mine" | "everyone";

export function LinkedAccounts({ own, ownError, admin }: { own?: ChatIdentity[]; ownError: unknown; admin: boolean }) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const me = useQuery(sessionQuery).data?.user.id;
  const [who, setWho] = useState<Who>("mine");
  const everyone = who === "everyone" && admin;
  const all = useQuery({ queryKey: chatKey.links(true), queryFn: () => chatApi.links(true), retry: false, enabled: everyone });
  const rows = everyone ? all.data : own;
  const error = everyone ? all.error : ownError;

  const unlink = async (l: ChatIdentity) => {
    const mine = l.userId === me;
    const ok = await confirm({
      title: `Unlink ${l.chatUserName}?`,
      body: `Commands from this ${platformLabel(l.platform)} account stop running as ${mine ? "you" : (l.userName ?? "its Kild user")} at once, and it can't approve or deploy until it runs the link command again.`,
      confirmLabel: "Unlink",
      danger: true,
    });
    if (!ok) return;
    try {
      await chatApi.unlink(l.id);
      qc.setQueryData<ChatOverview>(chatKey.overview, (o) => (o ? { ...o, links: (o.links ?? []).filter((x) => x.id !== l.id) } : o));
      qc.setQueryData<ChatIdentity[]>(chatKey.links(true), (x) => x?.filter((y) => y.id !== l.id));
      toast({ tone: "success", title: `Unlinked ${l.chatUserName}` });
    } catch (err) {
      const p = problemOf(err);
      toast({ tone: "danger", title: `Couldn't unlink ${l.chatUserName}`, description: p.detail ? `${p.title}. ${p.detail}` : p.title });
    }
  };

  return (
    <section className="flex flex-col gap-2" aria-label="Linked chat accounts">
      <div className="flex items-center gap-2">
        <h3 className="text-xs font-medium text-fg-muted">Linked chat accounts</h3>
        <span className="flex-1" />
        {admin && (
          <Segmented<Who>
            size="sm"
            aria-label="Whose links"
            value={who}
            onChange={setWho}
            items={[
              { value: "mine", label: "Mine" },
              { value: "everyone", label: "Everyone" },
            ]}
          />
        )}
      </div>
      {error ? (
        <ErrorNote text={errorText(error)} />
      ) : !rows ? (
        <div className="flex flex-col gap-1.5" aria-busy>
          <Skeleton className="h-9 w-full" />
          <Skeleton className="h-9 w-full" />
        </div>
      ) : !rows.length ? (
        <div className="k-rise flex items-start gap-2.5 rounded-sm bg-bg/50 px-3 py-2.5">
          <MessagesSquare size={15} className="mt-0.5 shrink-0 text-fg-subtle" aria-hidden />
          <p className="text-xs text-pretty text-fg-subtle">
            {everyone ? (
              "Nobody has linked a chat account yet."
            ) : (
              <Rich text={`None yet. Run ${chatCommand("link")}: the bot answers with a one-time link only you can see. Open it here, check the account and confirm. Then status, deploy, approvals and every other command run as you.`} />
            )}
          </p>
        </div>
      ) : (
        <ul className="overflow-hidden rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]">
          <AnimatePresence initial={false}>
            {newestLinks(rows).map((l) => (
              <motion.li
                key={l.id}
                initial={{ height: 0, opacity: 0 }}
                animate={{ height: "auto", opacity: 1 }}
                exit={{ height: 0, opacity: 0, x: reduce ? 0 : -8 }}
                transition={spring}
                className="overflow-hidden border-b border-line/60 last:border-b-0"
              >
                <LinkRow l={l} everyone={everyone} onUnlink={() => unlink(l)} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}
    </section>
  );
}

function LinkRow({ l, everyone, onUnlink }: { l: ChatIdentity; everyone: boolean; onUnlink: () => Promise<void> }) {
  const entries = (): MenuEntry[] => [
    { kind: "item", label: "Copy chat user id", icon: Copy, onSelect: () => void copy(l.chatUserId, `${platformLabel(l.platform)} user id`) },
    { kind: "separator" },
    { kind: "item", label: "Unlink…", icon: Link2Off, danger: true, onSelect: () => void onUnlink() },
  ];
  const menu = useContextMenu(entries);
  return (
    <div onContextMenu={menu} className="group/l flex h-10 items-center gap-2 px-2.5">
      <PlatformIcon platform={l.platform} size={15} />
      <span className="min-w-0 truncate text-[13px] text-fg">{l.chatUserName}</span>
      {l.teamName && (
        <span className="truncate text-xs text-fg-subtle">
          in {l.teamName}
          <span className="sr-only"> ({teamWord(l.platform)})</span>
        </span>
      )}
      {everyone && l.userName && <span className="shrink-0 rounded-full bg-tint/[0.06] px-1.5 text-[10px] leading-4 text-fg-muted">as {l.userName}</span>}
      <span className="flex-1" />
      <Tip content={`Linked ${new Date(l.createdAt).toLocaleString()}`}>
        <span className="shrink-0 text-2xs text-fg-subtle tabular">{ago(l.createdAt)}</span>
      </Tip>
      <span className="flex shrink-0 items-center gap-0.5 opacity-60 transition-opacity duration-150 group-focus-within/l:opacity-100 group-hover/l:opacity-100">
        <Button size="xs" variant="ghost" icon={Link2Off} onClick={onUnlink}>
          Unlink…
        </Button>
        <DropdownMenu align="end" entries={entries()} trigger={<IconButton label="More" icon={Ellipsis} size="icon-sm" />} />
      </span>
    </div>
  );
}
