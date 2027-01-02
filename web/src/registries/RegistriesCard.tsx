// Settings › Registries (D372): the logins for private images that count here,
// nearest place first, each with who uses it and what its registry said last.
// Check, change and remove are in the row and its context menu; adding and
// changing happen in ./LoginSheet. The settings from before there was a list
// are offered to be moved over.
//
// Research: Railway and Render keep one login per service or workspace, Coolify
// and Dokploy a list per server with a test before saving; GitLab's deploy
// tokens and GitHub's token page show "last used" and never the token; NN/g on
// confirmation (name what is affected).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowRightLeft, ChevronDown, Copy, KeyRound, Link2, Pencil, Plus, ShieldCheck, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { projectsQuery } from "@/api/queries";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useIsAdmin } from "@/nodes/queries";
import { copy } from "@/panel/ops";
import { parseScope } from "@/settings/links";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Hold, Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { registriesApi, registryKey, useRegistryLogins, type At, type RegistryLoginView } from "./api";
import { connectedAs, health, listed, loginName, presetOf, removal } from "./logic";
import { RegistryIcon, ToneIcon, TONES, Verdict } from "./parts";
import { openLogin } from "./store";

export function RegistriesCard({ scope }: { scope?: string }) {
  const ref = parseScope(scope);
  // An environment has no logins of its own: its project's count.
  const env = useQuery({ ...projectsQuery, enabled: ref?.scope === "environment", select: (d) => d.environments.find((e) => e.id === ref?.id)?.projectId });
  const at: At = ref?.scope === "project" ? { projectId: ref.id } : ref?.scope === "workspace" ? { workspaceId: ref.id } : ref?.scope === "environment" ? { projectId: env.data } : {};
  const q = useRegistryLogins(at, { uses: true }, ref?.scope !== "environment" || !!env.data);
  const spring = useSpring("snappy");
  if (!q.data)
    return q.isError ? (
      <EmptyState icon={KeyRound} title="Couldn't load the registry logins" body={errText(q.error)} action={<Button size="sm" onClick={() => q.refetch()}>Try again</Button>} />
    ) : (
      <div aria-busy aria-label="Loading the registry logins" className="flex flex-col py-1">
        {[0, 1].map((i) => (
          <div key={i} className="flex h-14 items-center gap-3 px-4">
            <Skeleton className="size-7 rounded-md" />
            <span className="flex flex-1 flex-col gap-1.5">
              <Skeleton className="h-3 w-32" />
              <Skeleton className="h-2.5 w-56" />
            </span>
          </div>
        ))}
      </div>
    );
  const { items, places, presets, github, appNote } = q.data;
  const denied = places.some((p) => p.manage) ? false : `Only people who manage ${listed(places.map((p) => (p.scope === "instance" ? "this Kild" : p.name)))} can add one`;
  return (
    <div className="flex flex-col">
      {items.length === 0 ? (
        <EmptyState
          icon={KeyRound}
          title="No registry logins yet"
          body={github ? "Public images need none. For private ones, connect GitHub in one click or add a token for any registry." : "Public images need none. Add a token for the registry of a private one."}
          action={
            <Button size="sm" variant="primary" icon={Plus} disabled={!!denied} title={denied || undefined} onClick={() => openLogin(at)}>
              Add a login
            </Button>
          }
        />
      ) : (
        <ul aria-label="Registry logins" className="flex flex-col py-1">
          <AnimatePresence initial={false}>
            {items.map((l) => (
              <motion.li key={l.id} layout="position" initial={{ opacity: 0, scale: 0.98 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring}>
                <Row l={l} at={at} scope={scope} preset={presetOf(presets, l.host)?.id} place={places.length > 1 ? l.place : ""} manage={!!places.find((p) => p.scope === l.scope && (p.scopeId ?? "") === (l.scopeId ?? ""))?.manage} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}
      {(items.length > 0 || appNote) && (
        <div className="flex min-h-11 items-center gap-3 border-t border-line px-4 py-2">
          <p className="min-w-0 flex-1 text-2xs leading-4 text-pretty text-fg-subtle">{appNote}</p>
          {items.length > 0 && (
            <Button size="xs" icon={Plus} disabled={!!denied} title={denied || undefined} onClick={() => openLogin(at)}>
              Add a login
            </Button>
          )}
        </div>
      )}
      {/* Last: its answer can wait for a slow machine, and nothing above may move under the pointer when it comes. */}
      <OldLogins />
    </div>
  );
}

function Row({ l, at, scope, preset, place, manage }: { l: RegistryLoginView; at: At; scope: string | undefined; preset: string | undefined; place: string; manage: boolean }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const [open, setOpen] = useState(false);
  const h = health(l);
  const name = loginName(l);
  const denied = manage ? false : `Only people who manage ${l.scope === "instance" ? "this Kild" : l.place} can change this login`;
  const n = l.uses.length;

  const check = async () => {
    try {
      const r = await registriesApi.checkSaved(l.id);
      toast({ tone: r.ok ? "success" : "danger", title: r.title, description: r.message });
      await qc.invalidateQueries({ queryKey: registryKey.all });
    } catch (e) {
      toast({ tone: "danger", title: `Couldn't check the login for ${name}`, description: errText(e) });
    }
  };
  const remove = async () => {
    if (!(await confirm({ title: `Remove the login for ${name}?`, body: removal(l), confirmLabel: "Remove login", danger: true }))) return;
    try {
      await registriesApi.remove(l.id);
      await qc.invalidateQueries({ queryKey: registryKey.all });
      toast({ tone: "success", title: `The login for ${name} is removed`, description: "Kild forgot the token. If it may have leaked, revoke it at the registry too." });
    } catch (e) {
      toast({ tone: "danger", title: `Couldn't remove the login for ${name}`, description: errText(e) });
    }
  };
  const edit = () => openLogin({ ...at, edit: l });
  const menu = useContextMenu(() => [
    { kind: "item", label: "Check now", icon: ShieldCheck, disabled: denied, onSelect: () => void check() },
    { kind: "item", label: l.kind === "github" ? "Change or connect again…" : "Change or replace the token…", icon: Pencil, disabled: denied, onSelect: edit },
    { kind: "item", label: open ? "Hide who uses it" : "Show who uses it", icon: ChevronDown, disabled: !n && "No service uses it", onSelect: () => setOpen((o) => !o) },
    { kind: "separator" },
    { kind: "item", label: "Copy the registry", icon: Copy, onSelect: () => void copy(l.host, "the registry") },
    { kind: "item", label: "Copy link", icon: Link2, onSelect: () => void copy(`${location.origin}/settings?section=registry.login${scope ? `&scope=${encodeURIComponent(scope)}` : ""}`, "link") },
    { kind: "separator" },
    { kind: "item", label: "Remove…", icon: Trash2, danger: true, disabled: denied, onSelect: () => void remove() },
  ]);

  return (
    <div className="group px-4 py-2 transition-colors duration-150 hover:bg-tint/[0.03]" onContextMenu={menu}>
      <div className="flex min-h-10 items-center gap-3">
        <span className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">
          <RegistryIcon preset={preset} size={15} strokeWidth={1.9} aria-hidden />
        </span>
        <span className="min-w-0 flex-1">
          <span className="flex min-w-0 items-center gap-2">
            {/* A long host gives way first: the path is what tells two logins apart. */}
            <span className="flex min-w-0 font-mono text-[13px] text-fg" title={name}>
              <span className="shrink-[99] truncate">{l.host}</span>
              {l.path && <span className="truncate">/{l.path}</span>}
            </span>
            {place && <span className="max-w-40 shrink-0 truncate rounded-full bg-tint/[0.07] px-1.5 text-2xs leading-4 text-fg-muted" title={place}>{place}</span>}
          </span>
          <span className="flex min-w-0 items-center gap-1.5 text-2xs text-fg-subtle">
            {l.username && (
              <span className="truncate" title={l.username}>
                {l.kind === "github" ? connectedAs(l) : l.username}
              </span>
            )}
            {l.hint && l.kind !== "github" && <span className="shrink-0 font-mono">{l.hint}</span>}
            <button
              type="button"
              disabled={!n}
              aria-expanded={open}
              onClick={() => setOpen((o) => !o)}
              className="k-ring inline-flex shrink-0 items-center gap-0.5 rounded-xs transition-[color,scale] duration-150 ease-out hover:not-disabled:text-fg active:not-disabled:scale-[0.97]"
            >
              {n ? `${n} ${n === 1 ? "service" : "services"}` : "No service"}
              {n > 0 && <ChevronDown size={11} aria-hidden className={cn("transition-[rotate] duration-[calc(200ms*var(--k-dur,1))] ease-out", open && "rotate-180")} />}
            </button>
          </span>
        </span>
        {/* One slot: the state and the hover actions swap in place, nothing moves. Without a pointer to hover with, both are there. */}
        <span className="relative grid h-8 w-40 shrink-0 items-center justify-items-end [@media(hover:none)]:flex [@media(hover:none)]:w-auto [@media(hover:none)]:gap-1">
          <span
            className={cn(
              "col-start-1 row-start-1 inline-flex items-center gap-1 text-2xs transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out",
              manage && "group-focus-within:-translate-y-0.5 group-focus-within:opacity-0 group-hover:-translate-y-0.5 group-hover:opacity-0",
              "[@media(hover:none)]:translate-y-0! [@media(hover:none)]:opacity-100!",
              TONES[h.tone],
            )}
          >
            {h.tone !== "none" && <ToneIcon tone={h.tone} size={12} strokeWidth={2.2} aria-hidden />}
            {h.text}
            {l.check && <span className="text-fg-subtle [@media(hover:none)]:max-sm:hidden">{ago(l.check.at)}</span>}
          </span>
          {manage && (
            <span className="col-start-1 row-start-1 flex translate-y-0.5 gap-0.5 opacity-0 transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out group-focus-within:translate-y-0 group-focus-within:opacity-100 group-hover:translate-y-0 group-hover:opacity-100 [@media(hover:none)]:translate-y-0 [@media(hover:none)]:opacity-100">
              <IconButton label={`Check the login for ${name}`} size="icon-sm" icon={ShieldCheck} onClick={check} />
              <IconButton label={`Change the login for ${name}`} size="icon-sm" icon={Pencil} onClick={edit} />
              <IconButton label={`Remove the login for ${name}`} size="icon-sm" icon={Trash2} onClick={remove} />
            </span>
          )}
        </span>
      </div>
      {h.why && (
        <p className={cn("mt-0.5 pl-10 text-2xs leading-4 text-pretty", TONES[h.tone])}>
          {h.why}{" "}
          {l.ended &&
            (manage ? (
              <button type="button" onClick={edit} className="k-ring rounded-xs font-medium underline underline-offset-2">
                Connect again
              </button>
            ) : (
              `Somebody who manages ${l.scope === "instance" ? "this Kild" : l.place} has to connect it again.`
            ))}
        </p>
      )}
      <Reveal show={open && n > 0}>
        <ul aria-label={`Services that use the login for ${name}`} className="flex max-h-56 flex-col overflow-y-auto pt-1 pl-8">
          {l.uses.map((u) => (
            <li key={u.environmentId + u.resourceId}>
              <button
                type="button"
                onClick={() => void navigate({ to: "/p/$projectId/e/$envId", params: { projectId: u.projectId, envId: u.environmentId }, search: { sel: u.resourceId } })}
                className="k-ring flex h-7 w-full min-w-0 items-center gap-2 rounded-xs px-2 text-left text-xs transition-colors duration-150 hover:bg-tint/[0.05]"
              >
                <span className="shrink-0 text-fg">{u.name}</span>
                <span className="shrink-0 text-2xs text-fg-subtle">
                  {u.projectName}, {u.environmentName}
                </span>
                <span className="min-w-0 truncate font-mono text-2xs text-fg-subtle" title={u.image}>
                  {u.image}
                </span>
              </button>
            </li>
          ))}
        </ul>
      </Reveal>
    </div>
  );
}

/** Logins still kept as JSON in a component's settings, and the button that moves them here. */
function OldLogins() {
  const qc = useQueryClient();
  const admin = useIsAdmin() === true;
  const q = useQuery({ queryKey: [...registryKey.all, "old"], queryFn: () => registriesApi.old(), enabled: admin, retry: false });
  const old = q.data ?? [];
  const hosts = [...new Set(old.flatMap((o) => o.hosts))];
  const movable = old.some((o) => !o.problem);
  const [left, setLeft] = useState<string[]>([]);
  const move = async () => {
    try {
      const r = await registriesApi.moveOld();
      setLeft(r.left.map((o) => `${o.title}: ${o.problem}`));
      const got = [...r.added.map(loginName), ...r.kept];
      toast({ tone: r.left.length ? "info" : "success", title: got.length ? `Moved the logins for ${listed(got)}` : "Nothing was moved", description: r.left.length ? "Some settings stay as they are; the list says why." : "The old settings are empty now." });
      await qc.invalidateQueries({ queryKey: registryKey.all });
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't move the old logins", description: errText(e) });
    }
  };
  const why = left.length ? left : old.flatMap((o) => (o.problem ? [`${o.title}: ${o.problem}`] : []));
  if (q.isLoading) return <Hold />; // what follows comes once its place is known
  return (
    <Reveal show={old.length > 0}>
      <div className="px-4 pt-1 pb-3">
        <Verdict
          tone="warn"
          title={hosts.length ? `Logins for ${listed(hosts)} are still in the old settings` : "There are logins in the old settings"}
          action={
            movable && (
              <Button size="xs" icon={ArrowRightLeft} className="mt-1" onClick={move}>
                Move them here
              </Button>
            )
          }
        >
          {`They are in the settings of ${listed(old.map((o) => o.title))}, go on working, and come after the logins of this list.`}
          {why.map((w) => (
            <span key={w} className="mt-1 block">
              {w}
            </span>
          ))}
        </Verdict>
      </div>
    </Reveal>
  );
}
