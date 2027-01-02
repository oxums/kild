// Pieces the index's cards, detail sheet and permission sheet share. All text
// from an index is drawn as plain text, its icon only from the packs inside
// Kild (never an address), and only its https links can be opened.
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowUpRight, CircleAlert, CircleHelp, Cpu, FileUp, FolderPen, Globe, Info, KeyRound, Network, Radio, RotateCw, ShieldAlert, ShieldOff, SquareTerminal, TriangleAlert, type LucideIcon } from "lucide-react";
import { motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { Icon } from "@/api/types";
import { useNow } from "@/backups/parts";
import { useSvglLogo } from "@/canvas/NodeIcon";
import { iconOf } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { lucideSvg, useLucidePack } from "@/panel/icons";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button, buttonVariants } from "@/ui/button";
import { Tip } from "@/ui/tooltip";
import { InstanceLogo } from "../InstanceLogo";
import { TierBadge } from "../TierBadge";
import type { ComponentPermission, IndexItem, IndexList, IndexSource, IndexVersionView } from "./api";
import { LEAVES_SANDBOX, own, permissionLine, prefixOf, revokedText, safeUrl, sentence, sourceLine, urlText, type Tone } from "./logic";
import { cannotUninstall, checkNow, stopItem, uninstallItem } from "./ops";

/** The latest value there was: something closing keeps its content while it leaves. */
export function useLast<T>(v: T | undefined): T | undefined {
  const [last, setLast] = useState(v);
  if (v !== undefined && v !== last) setLast(v);
  return v ?? last;
}

export const toneText: Record<Tone, string> = { muted: "text-fg-subtle", warning: "text-warning", danger: "text-danger", accent: "text-accent" };

// ---------------------------------------------------------------- icon

const kindIcons: Record<string, string> = {
  c: "container", net: "network", n: "globe", e: "arrow-up-from-line", b: "hammer", bc: "layers", f: "zap", s: "hard-drive", v: "database", g: "git-branch", src: "git-branch",
  o: "activity", ai: "sparkles", dns: "signpost", chat: "message-square", q: "list-ordered", kv: "key-round",
};

/** The instance's own icon, else the component's when Kild has it, else its kind's. */
export function ItemIcon({ item, custom, size = 40, plain }: { item: Pick<IndexItem, "id" | "name"> & { icon?: string }; custom?: Icon; size?: number; plain?: boolean }) {
  const icon = iconOf(item.icon);
  const pack = useLucidePack();
  const logo = useSvglLogo(icon?.kind === "svgl" ? icon.value : undefined);
  // store-read-ok: keyed on pack, the only state lucideSvg reads
  const unknown = icon?.kind === "svgl" ? logo === null : !!icon && !!pack && lucideSvg(icon.value) === null;
  return <InstanceLogo plain={plain} custom={custom} icon={unknown ? undefined : item.icon} name={item.name} size={size} fallback={{ kind: "lucide", value: own(kindIcons, prefixOf(item.id)) ?? "package" }} />;
}

/** Who made it and what that is worth; the tooltip names the index and the key. */
export function ItemTier({ item, compact }: { item: IndexItem; compact?: boolean }) {
  const from = item.builtin
    ? undefined
    : `From ${item.official ? "Kild's index" : `the index ${item.index}`}. ${item.keyId ? `${item.publisher} signs it with key ${item.keyId}.` : item.gone ? "It is no longer listed there." : `${item.publisher} does not sign it.`}`;
  return <TierBadge tier={item.tier} from={from} index={item.builtin ? undefined : item.index} compact={compact} />;
}

// ---------------------------------------------------------------- ring

/** A real progress ring, or with no progress a broken one that turns. */
export function Ring({ size, stroke = 2, progress, className }: { size: number; stroke?: number; progress?: number; className?: string }) {
  const reduce = useReduce();
  const glide = useSetting("ui.pull.bar_glide");
  const circle = { cx: size / 2, cy: size / 2, r: (size - stroke) / 2, strokeWidth: stroke };
  return (
    <svg
      aria-hidden
      width={size}
      height={size}
      viewBox={`0 0 ${size} ${size}`}
      fill="none"
      stroke="currentColor"
      strokeLinecap="round"
      className={cn("shrink-0", progress === undefined ? (reduce ? "animate-pulse" : "animate-spin") : "-rotate-90", className)}
    >
      <circle {...circle} opacity={0.2} />
      {progress === undefined ? (
        <circle {...circle} pathLength={100} strokeDasharray="30 100" />
      ) : (
        <motion.circle {...circle} initial={{ pathLength: 0 }} animate={{ pathLength: Math.min(1, Math.max(0.02, progress)) }} transition={{ type: "tween", ease: "linear", duration: glide / 1000 }} />
      )}
    </svg>
  );
}

// ---------------------------------------------------------------- notes and links

const noteTone = {
  info: { icon: Info, box: "bg-tint/[0.04] shadow-[inset_0_0_0_1px_var(--color-line)]", mark: "text-fg-subtle" },
  warning: { icon: TriangleAlert, box: "bg-warning/[0.08] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]", mark: "text-warning" },
  danger: { icon: CircleAlert, box: "bg-danger/[0.08] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_30%,transparent)]", mark: "text-danger" },
};

/** Something to know before going on: what, why, and what to do. */
export function Note({ tone, title, children, actions, alert }: { tone: keyof typeof noteTone; title: ReactNode; children?: ReactNode; actions?: ReactNode; /** It answers what the person just did. */ alert?: boolean }) {
  const { icon: Icon, box, mark } = noteTone[tone];
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <motion.div
      role={alert ? "alert" : undefined}
      initial={alert ? { opacity: 0, scale: reduce ? 1 : 0.98 } : false}
      animate={{ opacity: 1, scale: 1 }}
      transition={spring}
      className={cn("flex items-start gap-2.5 rounded-md p-2.5 text-[13px]", box)}
    >
      <Icon aria-hidden size={15} className={cn("mt-0.5 shrink-0", mark)} />
      <div className="min-w-0 flex-1">
        <div className="font-medium text-pretty break-words text-fg">{title}</div>
        {children && <div className="mt-0.5 text-xs text-pretty break-words text-fg-muted select-text">{typeof children === "string" ? <SettingText text={children} /> : children}</div>}
        {actions && <div className="mt-2 flex flex-wrap items-center gap-1.5">{actions}</div>}
      </div>
    </motion.div>
  );
}

/** A link an index gave us: it says where it leads, not what the index calls it. Nothing when it is not https. button: a label of ours, the address in the tooltip. */
export function OutLink({ href, button }: { href: string | undefined; button?: string }) {
  const url = safeUrl(href);
  if (!url) return null;
  return (
    <Tip content={<span className="min-w-0 break-all">{url}</span>}>
      <a href={url} target="_blank" rel="noopener noreferrer" className={button ? cn(buttonVariants({ variant: "ghost", size: "xs" }), "first:-ml-2") : "k-ring inline-flex max-w-full items-center gap-0.5 rounded-xs text-accent underline-offset-2 outline-none hover:underline"}>
        <span className="truncate">{button ?? urlText(url)}</span>
        <ArrowUpRight size={12} aria-hidden className="shrink-0" />
      </a>
    </Tip>
  );
}

// ---------------------------------------------------------------- permissions

const permissionIcons: Record<string, LucideIcon> = { [LEAVES_SANDBOX]: ShieldOff, root: ShieldAlert, files: FolderPen, programs: SquareTerminal, network: Network, secrets: KeyRound, devices: Cpu, listen: Radio, internet: Globe };

/** What it asks for, one row each, in the server's order: the riskiest first. */
export function Permissions({ ps, publisher, fresh }: { ps: readonly ComponentPermission[]; publisher: string; /** What an update adds. */ fresh?: boolean }) {
  return (
    <ul className="flex flex-col gap-1">
      {ps.map((p, k) => {
        const l = permissionLine(p);
        const Icon = own(permissionIcons, p.name) ?? CircleHelp;
        return (
          <li key={k} className={cn("flex items-start gap-2.5 rounded-md px-2.5 py-2", l.risky ? "bg-warning/[0.08]" : fresh ? "bg-accent/[0.08]" : "bg-tint/[0.03]")}>
            <Icon aria-hidden size={15} className={cn("mt-0.5 shrink-0", l.risky ? "text-warning" : "text-fg-muted")} />
            <div className="min-w-0 flex-1 text-xs text-pretty break-words text-fg-muted">
              <div className="text-[13px] text-fg">{l.title}</div>
              {l.only && <div>{l.only}</div>}
              {l.note && <div className="text-warning">{l.note}</div>}
              {l.why && (
                <div>
                  Why, says {publisher}: {l.why}
                </div>
              )}
            </div>
            {fresh && <span className="mt-0.5 shrink-0 rounded-full bg-accent/15 px-1.5 text-2xs font-medium text-accent">New</span>}
          </li>
        );
      })}
    </ul>
  );
}

/** Under every list of permissions: what it is worth. */
export function Declared({ list, v }: { list: Pick<IndexList, "runsAsRoot"> | undefined; v: Pick<IndexVersionView, "platforms"> }) {
  if (v.platforms.includes("wasm"))
    return <p className="text-2xs text-pretty text-fg-subtle">It is WebAssembly and runs in a sandbox: Kild holds it to this list. It still sees what Kild sends it, including the credentials you enter here.</p>;
  return (
    <p className="text-2xs text-pretty text-fg-subtle">
      The publisher declares this list. Kild shows it but does not enforce it yet.
      {list?.runsAsRoot && " The kild server runs as root here, so every component does too, whatever it declares."}
    </p>
  );
}

// ---------------------------------------------------------------- sources

function SourceRow({ s, now }: { s: IndexSource; now: number }) {
  const navigate = useNavigate();
  const l = sourceLine(s, now);
  if (l.tone === "quiet") return <p className="h-6 truncate text-2xs leading-6 text-fg-subtle tabular">{l.title}</p>;
  return (
    <Note
      tone={l.tone}
      title={l.title}
      actions={
        (l.retry || l.file) && (
          <>
            {l.retry && (
              <Button size="xs" icon={RotateCw} onClick={checkNow}>
                {l.tone === "info" ? "Check now" : "Try again"}
              </Button>
            )}
            {l.file && (
              <Button size="xs" variant="ghost" icon={FileUp} onClick={() => void navigate({ to: "/components", hash: "packages" })}>
                Install from file…
              </Button>
            )}
          </>
        )
      }
    >
      {l.text}
    </Note>
  );
}

/** One line per index: how old its list is, or what is wrong with it. */
export function SourceRows({ list }: { list: IndexList }) {
  const now = useNow();
  return (
    <div className="flex flex-col gap-1.5">
      {list.error && (
        <Note tone="danger" title="The list of indexes cannot be used">
          {`${sentence(list.error)} Fix component.index.urls: each index is "official", or its address, a space, and its public key.`}
        </Note>
      )}
      {/* On an empty page the empty state says this one, with the next steps. */}
      {list.sources.map((s) => (s.state !== "notReady" || list.items.length > 0) && <SourceRow key={s.id + s.location} s={s} now={now} />)}
      {!list.error && !list.sources.length && list.items.length > 0 && (
        <Note tone="info" title="No index is set up">
          component.index.urls is empty, so there is no list to read. You see only what is installed, without updates or warnings.
        </Note>
      )}
    </div>
  );
}

// ---------------------------------------------------------------- withdrawn

/** An installed version its index took back: why, what still runs, and the way out. onWay: to the version that helps (none: the newest). */
export function RevokedBanner({ item, onWay }: { item: IndexItem; onWay(i: IndexItem, version?: string): void }) {
  const now = useNow();
  const all = useQuery({ queryKey: qk.components, queryFn: () => api.components() }).data;
  const rev = item.installed?.revoked;
  if (!rev) return null;
  const mine = all?.filter((c) => c.component === item.id) ?? [];
  const alive = mine.length ? mine.filter((c) => c.enabled && c.state !== "stopped").length : item.installed!.instances;
  const t = revokedText(item, rev, alive, now);
  return (
    <Note
      tone="danger"
      title={t.title}
      actions={
        <>
          {t.way && (
            <Button size="xs" variant="primary" onClick={() => onWay(item, t.way!.update ? undefined : t.way!.version)}>
              {t.way.label}
            </Button>
          )}
          {alive > 0 && (
            <Button size="xs" variant={t.malware ? "danger" : "secondary"} onClick={() => void stopItem(item)}>
              Stop it…
            </Button>
          )}
          {!cannotUninstall(item) && (
            <Button size="xs" variant={t.malware ? "danger" : "secondary"} onClick={() => void uninstallItem(item)}>
              Uninstall…
            </Button>
          )}
          <OutLink href={rev.url} button="Read the report" />
        </>
      }
    >
      {t.body}
    </Note>
  );
}
