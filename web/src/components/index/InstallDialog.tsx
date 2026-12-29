// Installing or updating, in one dialog of one size: what the version asks for,
// then a real progress ring, then the component's add form, which opens in the
// same place at the same size (screens/AddComponentDialog, ui.add.width and
// height). Closing it stops nothing: the card goes on showing the ring.
//
// What the person agrees to is the version's consent value. When the package,
// its key or its permissions changed since, the server answers review_again and
// the sheet is shown again with the new list.
import { Dialog as Base } from "@base-ui/react/dialog";
import { Check, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useEffectEvent, useState, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { useNow } from "@/backups/parts";
import { Problem } from "@/data/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { getSetting, useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { Disclosure } from "@/ui/disclosure";
import { Pages } from "@/ui/pages";
import { Skeleton } from "@/ui/skeleton";
import { Truncated } from "@/ui/tooltip";
import { indexApi, type IndexDetail, type IndexItem, type IndexList, type IndexOperation, type IndexVersionView } from "./api";
import { sandboxOf } from "../sandbox";
import { SandboxChip } from "../SandboxChip";
import { absence, compareVersions, day, isMine, phaseText, plural, running, sentence, size, sizeOf, splitPermissions } from "./logic";
import { cancelInstall } from "./ops";
import { Declared, ItemIcon, ItemTier, Note, Permissions, Ring, useLast } from "./parts";
import { ik, putOperation, useIndexDetail } from "./queries";

export interface InstallTarget {
  id: string;
  index: string;
  /** Another version than the newest that runs here. */
  version?: string;
  /** Tells one opening from the next. */
  n: number;
}

export function InstallDialog({ target, list, onClose, onInstalled }: { target?: InstallTarget; list?: IndexList; onClose(): void; /** A first installation is done and still being watched: its add form is next. */ onInstalled(id: string): void }) {
  const shown = useLast(target);
  const width = useSetting("ui.add.width");
  const height = useSetting("ui.add.height");
  return (
    <Base.Root open={!!target} onOpenChange={(o) => !o && onClose()}>
      <Base.Portal>
        <Base.Backdrop className="fixed inset-0 z-50 bg-scrim/45 backdrop-blur-[2px] transition-opacity duration-[calc(200ms*var(--k-dur,1))] ease-out data-starting-style:opacity-0 data-ending-style:opacity-0" />
        <Base.Popup
          data-modal
          initialFocus={() => document.querySelector<HTMLElement>(".k-index-install [data-autofocus]")}
          style={{ width: `min(${width}px, calc(100vw - 32px))`, height: height + 96, maxHeight: "calc(100vh - min(16vh, 140px) - 16px)" }}
          className="k-no-ring fixed top-[min(16vh,140px)] left-1/2 z-50 -translate-x-1/2 overflow-hidden rounded-xl bg-overlay shadow-float outline-none backdrop-blur-xl transition-[opacity,scale,translate] duration-[calc(260ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)] data-starting-style:translate-y-1 data-starting-style:scale-[0.96] data-starting-style:opacity-0 data-ending-style:scale-[0.98] data-ending-style:opacity-0 data-ending-style:duration-[calc(150ms*var(--k-dur,1))] data-ending-style:ease-out"
        >
          {shown && <Body key={shown.n} target={shown} open={!!target} list={list} onClose={onClose} onInstalled={onInstalled} />}
        </Base.Popup>
      </Base.Portal>
    </Base.Root>
  );
}

function Body({ target, open, list, onClose, onInstalled }: { target: InstallTarget; open: boolean; list?: IndexList; onClose(): void; onInstalled(id: string): void }) {
  const detail = useIndexDetail(target.id, target.index);
  const item = list?.items.find((i) => i.id === target.id && i.index === target.index) ?? detail.data;
  const [started, setStarted] = useState<string>(); // startedAt of the installation this dialog watches
  const [answer, setAnswer] = useState<{ code: "review_again" | "index_frozen" | "other"; error: unknown }>();
  const op = started && item?.operation?.startedAt === started ? item.operation : undefined;

  const close = useEffectEvent(onClose);
  const installed = useEffectEvent(onInstalled);
  const first = op?.phase === "done" && !op.from;
  const cancelled = op?.phase === "canceled";
  useEffect(() => {
    if (!open) return;
    if (cancelled) return close();
    if (!first) return;
    const t = setTimeout(() => installed(target.id), getSetting("ui.feedback.copied_duration") / 2); // the check is seen, then the form
    return () => clearTimeout(t);
  }, [open, first, cancelled, target.id]);

  // The list can change while the sheet is read: a check on schedule, another admin. What is on screen
  // stays, and a click agrees to that and nothing else.
  const live = target.version ? detail.data?.versions.find((x) => x.version === target.version) : item?.latest;
  const [seen, setSeen] = useState<IndexVersionView>();
  if (live && !seen) setSeen(live);
  const v = seen ?? live;
  const retry = () => {
    setSeen(undefined);
    setAnswer(undefined);
    setStarted(undefined);
  };
  // From the cache: what is drawn may still be the list before.
  const newest = () => {
    const d = queryClient.getQueryData<IndexDetail>(ik.detail(target.id, target.index));
    const l = queryClient.getQueryData<IndexList>(ik.list);
    return target.version ? d?.versions.find((x) => x.version === target.version) : (l?.items.find((i) => i.id === target.id && i.index === target.index) ?? d)?.latest;
  };
  const install = async () => {
    if (!item || !v) return;
    const now = newest();
    if (!now || now.consent !== v.consent || now.blocked !== v.blocked) {
      setSeen(now);
      return setAnswer({ code: "review_again", error: undefined });
    }
    try {
      const next = await indexApi.install(item.id, { index: item.index, version: v.version, consent: v.consent, acceptStale: answer?.code === "index_frozen" || undefined });
      putOperation(next);
      setAnswer(undefined);
      setStarted(next.startedAt);
    } catch (error) {
      const code = error instanceof ApiError ? error.code : undefined;
      if (code === "already_running") {
        // Somebody else was faster: watch theirs.
        const theirs = await queryClient.fetchQuery({ queryKey: ik.list, queryFn: () => indexApi.list() }).then((l) => l.items.find((i) => i.id === item.id && running(i.operation))?.operation, () => undefined);
        if (theirs && theirs.index === item.index) return setStarted(theirs.startedAt);
      }
      // Waits for the new list, so the same click cannot agree to it unseen.
      if (code === "review_again") {
        await queryClient.invalidateQueries({ queryKey: ik.all });
        const next = newest(); // unchanged means it could not be read again
        if (!next || next.consent === v.consent) return setAnswer({ code: "other", error });
        setSeen(next);
        return setAnswer({ code, error });
      }
      setAnswer({ code: code === "index_frozen" ? code : "other", error });
    }
  };

  if (!item || !v)
    return (
      <Frame title={<Base.Title className="font-display text-base text-fg">Install a component</Base.Title>} footer={<Button data-autofocus onClick={onClose}>Close</Button>}>
        {detail.isError ? (
          <Problem error={detail.error} onRetry={() => detail.refetch()} />
        ) : detail.isPending ? (
          Array.from({ length: 4 }, (_, i) => <Skeleton key={i} className="h-12 rounded-md" />)
        ) : (
          <Note tone="warning" title={target.version ? `${target.version} is not in the index any more` : "There is no version to install"}>
            {`The index ${target.index} does not list it, so there is nothing to download. Pick another version in its details, or add its package file by hand on the Components page.`}
          </Note>
        )}
      </Frame>
    );
  return (
    <Pages page={started ? "progress" : "sheet"} dir={started ? 1 : -1} focus="[data-autofocus]" className="k-index-install">
      {started ? (
        <Progress item={item} op={op} onClose={onClose} onRetry={retry} />
      ) : (
        <PermissionSheet item={{ ...item, tier: v.tier }} v={v} list={list} answer={answer} onInstall={install} onClose={onClose} />
      )}
    </Pages>
  );
}

function Frame({ title, children, footer }: { title: ReactNode; children: ReactNode; footer: ReactNode }) {
  return (
    <div className="flex h-full flex-col">
      <header className="flex shrink-0 items-start gap-3 px-5 pt-4 pb-3">
        <div className="min-w-0 flex-1">{title}</div>
        <Base.Close render={<IconButton label="Close" shortcut={["esc"]} icon={X} size="icon-sm" className="-mt-0.5 -mr-2" />} />
      </header>
      {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- it scrolls; the keyboard must reach it */}
      <section tabIndex={0} aria-label="Details" className="k-ring flex min-h-0 flex-1 flex-col gap-3 overflow-y-auto overscroll-contain px-5 pb-4 text-[13px] break-words">
        {children}
      </section>
      <footer className="flex h-14 shrink-0 items-center gap-2 border-t border-line px-5">{footer}</footer>
    </div>
  );
}

function PermissionSheet({
  item,
  v,
  list,
  answer,
  onInstall,
  onClose,
}: {
  item: IndexItem;
  v: IndexVersionView;
  list?: IndexList;
  answer?: { code: string; error: unknown };
  onInstall(): Promise<void>;
  onClose(): void;
}) {
  const have = isMine(item) ? item.installed!.version : undefined;
  const update = !!have && have !== v.version;
  const { fresh, same } = splitPermissions(v);
  const community = item.tier === "community";
  const frozen = answer?.code === "index_frozen";
  const now = useNow();
  const source = list?.sources.find((s) => s.name === item.index);
  const expires = source?.expires;
  const last = item.operation?.phase === "failed" && item.operation.version === v.version ? item.operation.error : undefined;
  const older = item.latest && !item.latest.blocked && compareVersions(item.latest.version, v.version) > 0;
  const back = update && compareVersions(have, v.version) > 0;
  const verb = back ? `Go back to ${v.version}` : update ? (frozen ? "Update anyway" : fresh.length ? "Allow and update" : "Update") : frozen || community ? "Install anyway" : have ? "Reinstall" : "Install";
  return (
    <Frame
      title={
        <div className="flex items-center gap-3">
          <ItemIcon item={item} size={40} />
          <div className="min-w-0 flex-1">
            <Base.Title className="truncate font-display text-base leading-6 text-fg">{update ? `${item.name} ${have} to ${v.version}` : `${have ? "Reinstall" : "Install"} ${item.name}?`}</Base.Title>
            <Base.Description render={<div />} className="flex h-5 items-center gap-1.5 text-xs text-fg-muted">
              <Truncated>by {item.publisher}</Truncated>
              <ItemTier item={item} />
              <SandboxChip sandbox={sandboxOf(v)} />
            </Base.Description>
            {/* The id cannot be made to look like another one as a name can. */}
            <Truncated className="block text-2xs text-fg-subtle tabular">{[item.id, !update && v.version, size(v.size)].filter(Boolean).join(" · ")}</Truncated>
          </div>
        </div>
      }
      footer={
        <>
          <span className="min-w-0 flex-1 text-2xs text-pretty text-fg-subtle">
            {update ? `${have} keeps running until you decide.` : community ? "Nobody has vouched for this publisher." : ""}
          </span>
          <Button variant="ghost" onClick={onClose}>
            {update ? `Stay on ${have}` : "Cancel"}
          </Button>
          <Button variant="primary" data-autofocus disabled={!!v.blocked} onClick={onInstall}>
            {verb}
          </Button>
        </>
      }
    >
      {answer?.code === "review_again" && (
        <Note alert tone="warning" title="It changed since you looked">
          The package, its key or what it asks for is not what you were shown a moment ago. This is the new version of the list: read it again before you go on.
        </Note>
      )}
      {frozen && (
        <Note alert tone="warning" title="The list may be out of date">
          {`The index ${item.index} expired${expires ? ` on ${day(expires, now)}` : ""} and was not renewed, so a warning about ${item.name} may be missing. Close this and press Check now to ask the index again, or go on without knowing.`}
        </Note>
      )}
      {answer?.code === "other" && <Problem error={answer.error} />}
      {v.blocked && (
        <Note tone="warning" title={v.blockedTag || "It cannot be installed here"}>
          {v.blocked}
        </Note>
      )}
      {last && !answer && (
        <Note tone="danger" title={update ? "The last try did not work" : "It did not install last time"}>
          {last}
        </Note>
      )}
      {v.keyChanged && (
        <Note tone="warning" title={`${item.publisher} signs with another key now`}>
          {`The old key did not sign the change, so only the index vouches that it is still the same publisher. It says: “${v.keyChanged}”`}
        </Note>
      )}
      {item.notKild && (
        <Note tone="warning" title="This is not from Kild">
          {`Its name or its publisher's sounds as if it were. It is by “${item.publisher}”, from the index ${item.index}. Kild's own components are built in or come from Kild's own index.`}
        </Note>
      )}
      {item.lookalike && (
        <Note tone="warning" title={`Its name looks like ${item.lookalike}`}>
          {`This one is ${item.id}, by ${item.publisher}. Make sure it is the one you want.`}
        </Note>
      )}
      {!item.official && !have && (
        <Note tone="info" title={`From the index ${item.index}, not from Kild's`}>
          {`${source ? `It is read from ${source.location}. ` : ""}Whoever runs that index decides what it lists, what each is called and whom it calls verified. Kild checks only that nothing was changed on the way.`}
        </Note>
      )}
      {v.needs.length > 0 && (
        <Note tone="info" title="Install this first">
          <span>
            It uses {v.needs.length === 1 ? "a program" : "programs"} that must be on this server: <span className="font-mono text-fg">{v.needs.join(", ")}</span>
          </span>
        </Note>
      )}
      {update ? (
        <>
          <section className="flex flex-col gap-1">
            <h3 className="text-xs font-medium text-fg-muted">What changed</h3>
            <p className="text-xs break-words whitespace-pre-line text-fg-muted select-text">{v.changes || "Its publisher does not say."}</p>
          </section>
          {fresh.length > 0 ? (
            <section className="flex flex-col gap-1.5">
              <h3 className="text-xs font-medium text-fg-muted">New in this version. This component will also be able to:</h3>
              <Permissions ps={fresh} publisher={item.publisher} fresh />
            </section>
          ) : (
            <p className="text-xs text-fg-muted">It asks for nothing new.</p>
          )}
          {same.length > 0 && (
            <Disclosure label={`${plural(same.length, "permission")} ${same.length === 1 ? "stays" : "stay"} the same`}>
              <Permissions ps={same} publisher={item.publisher} />
            </Disclosure>
          )}
        </>
      ) : v.permissions.length > 0 ? (
        <section className="flex flex-col gap-1.5">
          <h3 className="text-xs font-medium text-fg-muted">This component will be able to:</h3>
          <Permissions ps={v.permissions} publisher={item.publisher} />
          <p className="text-xs text-fg-muted">{absence(v.permissions)}</p>
        </section>
      ) : (
        <p className="text-fg">{v.platforms.includes("wasm") ? "It asks for nothing, so it reaches nothing on the network." : "It asks for nothing beyond its own folder."}</p>
      )}
      {item.replaces && !have && <p className="text-xs text-pretty text-fg-muted">Replaces: {sentence(item.replaces)} Yours keeps running until you switch.</p>}
      {older && <p className="text-xs text-pretty text-fg-muted">{item.latest!.version} is newer. Kild pins the version you pick here, so an automatic update does not undo your choice.</p>}
      <Declared list={list} v={v} />
    </Frame>
  );
}

function Progress({ item, op, onClose, onRetry }: { item: IndexItem; op?: IndexOperation; onClose(): void; onRetry(): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const failed = op?.phase === "failed";
  const done = op?.phase === "done";
  const loading = !op || op.phase === "download";
  const text = op ? phaseText(op, item.name) : `Starting ${item.name}`;
  return (
    <Frame
      title={<Base.Title className="sr-only">{item.name}</Base.Title>}
      footer={
        <>
          <span className="min-w-0 flex-1 text-2xs text-pretty text-fg-subtle">{op && !op.finishedAt ? "You can close this. It goes on without you." : ""}</span>
          {op?.phase === "download" && (
            <Button variant="ghost" onClick={() => cancelInstall(item)}>
              Cancel download
            </Button>
          )}
          {failed && (
            <Button variant="ghost" onClick={onClose}>
              Close
            </Button>
          )}
          <Button data-autofocus variant={failed || done ? "primary" : "secondary"} onClick={failed ? onRetry : onClose}>
            {failed ? "Try again" : done ? "Done" : "Close"}
          </Button>
        </>
      }
    >
      <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-4 text-center">
        <div className="relative grid size-28 place-items-center">
          <ItemIcon item={item} size={64} />
          <AnimatePresence initial={false}>
            {!op?.finishedAt ? (
              <motion.span key={loading ? "load" : "work"} className="absolute inset-0 text-accent" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={spring}>
                <Ring size={112} stroke={3} progress={op?.phase === "download" && op.total > 0 ? op.done / op.total : undefined} />
              </motion.span>
            ) : (
              <motion.span
                key="end"
                className={cn("absolute right-3 bottom-3 grid size-7 place-items-center rounded-full text-on-accent shadow-pop", failed ? "bg-danger" : "bg-live")}
                initial={{ opacity: 0, scale: reduce ? 1 : 0.6 }}
                animate={{ opacity: 1, scale: 1 }}
                transition={spring}
              >
                {failed ? <X size={16} strokeWidth={2.6} aria-hidden /> : <Check size={16} strokeWidth={2.6} aria-hidden />}
              </motion.span>
            )}
          </AnimatePresence>
        </div>
        <div className="flex w-full flex-col items-center gap-1">
          <div aria-live="polite" className="grid h-6 w-full place-items-center font-display text-[15px] text-fg">
            <AnimatePresence initial={false}>
              <motion.span
                key={text}
                className="max-w-full truncate [grid-area:1/1]"
                initial={{ opacity: 0, y: reduce ? 0 : 6, filter: "blur(2px)" }}
                animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
                exit={{ opacity: 0, y: reduce ? 0 : -6, filter: "blur(2px)", transition: { duration: 0.12 } }}
                transition={spring}
              >
                {text}
              </motion.span>
            </AnimatePresence>
          </div>
          <span className="h-4 text-xs text-fg-subtle tabular">{op?.phase === "download" && op.total > 0 ? sizeOf(op.done, op.total) : done && !op.from ? "Its settings are next" : ""}</span>
        </div>
        {failed && (
          <div className="w-full text-left">
            <Note alert tone="danger" title="Why">
              {op.error || "Kild does not know why. The server's log has more: sudo journalctl -u kild"}
            </Note>
          </div>
        )}
      </div>
    </Frame>
  );
}
