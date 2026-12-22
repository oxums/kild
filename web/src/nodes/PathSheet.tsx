// The path between two machines in full, at /settings/nodes?path=<a~b>: how they
// talk, since when, what is in the way and the command that clears it, a test,
// where each is reached, and the switch that sends it through the server.
import { Activity, Copy, Unplug } from "lucide-react";
import { useId, useState } from "react";
import { Problem } from "@/data/parts";
import { CommandLine } from "@/screens/doctor-parts";
import { SettingLink, SettingText } from "@/settings/SettingLink";
import { Button, IconButton } from "@/ui/button";
import { CheckButton } from "@/ui/check-button";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import type { MeshMember, MeshOverview } from "./api";
import { clock } from "./logic";
import { pathMenu } from "./menus";
import { cannotRelay, latencyText, pairText, pairTitle, PATH_WORD, pathMeaning, who, titleOf } from "./mesh-logic";
import { LineMark } from "./MeshPicture";
import { Section } from "./NodeSheet";
import * as ops from "./ops";
import { MoreButton, sentence } from "./parts";
import { useMesh } from "./queries";

export function PathSheet({ id, o, now, onClose }: { id: string | undefined; o: MeshOverview | undefined; now: number; onClose(): void }) {
  const listed = id ? o?.paths.find((p) => p.id === id) : undefined;
  // With many machines the overview leaves out those that are direct: one end's own list has them.
  const own = useMesh(!!id && !!o?.on && !o.listed && !listed, id?.split("~")[1]);
  const found = listed ?? own.data?.paths.find((p) => p.id === id);
  const relay = useId();
  // What was shown stays while the sheet slides out.
  const [last, setLast] = useState(found);
  if (found && found !== last) setLast(found);
  const p = found ?? (id ? undefined : last);
  const close = (open: boolean) => !open && onClose();
  if (!p || !o) {
    const waits = !o || own.isLoading;
    return (
      <Sheet open={!!id} onOpenChange={close} title="Path">
        {waits ? (
          <Skeleton className="h-20 rounded-lg" />
        ) : own.isError ? (
          <Problem error={own.error} onRetry={() => own.refetch()} />
        ) : (
          <EmptyState icon={Unplug} title="There is no such path" body="One of the two machines was removed, or the network between nodes is off." action={<Button size="sm" onClick={onClose}>Show the network</Button>} />
        )}
      </Sheet>
    );
  }
  const cannot = cannotRelay(p, o.relay);
  const ms = latencyText(p.latencyMs);
  return (
    <Sheet
      open={!!id}
      onOpenChange={close}
      title={pairTitle(p)}
      description="How these two machines talk"
      footer={
        <>
          <CheckButton icon={Activity} run={() => ops.testPath(p)}>
            Test path
          </CheckButton>
          <span className="flex-1" />
          <MoreButton n={{ name: pairText(p) }} entries={pathMenu(p, o)} />
          <Button size="sm" variant="ghost" onClick={onClose}>
            Close
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-5">
        <div className="flex flex-col gap-3">
          <div className="rounded-lg bg-surface-2 px-3.5 py-3">
            <div className="flex h-6 items-center gap-2 text-[13px]">
              <LineMark state={p.state} />
              <span className={p.state === "down" ? "font-medium text-crashed" : "font-medium text-fg"}>{PATH_WORD[p.state]}</span>
              <span className="flex-1" />
              {ms && <span className="tabular text-xs text-fg-muted">{ms} there and back</span>}
            </div>
            <p className="mt-0.5 text-xs text-pretty text-fg-muted select-text">{pathMeaning(p)}</p>
            {p.reason && (
              <p className="mt-1.5 text-xs text-pretty text-fg select-text">
                <SettingText text={sentence(p.reason)} />
              </p>
            )}
            {p.since && <p className="tabular mt-1.5 text-2xs text-fg-subtle">Since {clock(p.since, now)}</p>}
          </div>
          {p.fix && (
            <Section title={p.state === "relayed" ? "To make it direct" : "The fix"}>
              <p className="text-xs text-pretty text-fg select-text">
                <SettingText text={sentence(p.fix)} />
              </p>
              {p.command && (
                <>
                  {p.on && <p className="text-2xs text-fg-subtle">Run it on {who(p.on, p.on)}, then test the path:</p>}
                  <CommandLine command={p.command} />
                </>
              )}
            </Section>
          )}
        </div>
        <Section title="Relay">
          <label htmlFor={relay} className="flex items-start gap-3">
            <span className="min-w-0 flex-1">
              <span className="block text-[13px] text-fg">Prefer relay</span>
              <span className="block text-2xs text-pretty text-fg-subtle">
                {cannot ? <SettingText text={`${cannot}.`} /> : "Sends this path through the server even when the direct way works. For a direct way that is slow or drops out."}
              </span>
            </span>
            <Switch id={relay} aria-label="Prefer relay" checked={p.preferRelay} disabled={!!cannot} onCheckedChange={(on) => void ops.relayPath(p, on)} />
          </label>
          {!cannot && (
            <p className="text-2xs text-fg-subtle">
              The rule for all paths: <SettingLink k="mesh.relay" />.
            </p>
          )}
        </Section>
        <Section title="Addresses">
          <div className="flex flex-col gap-3">
            {[p.a, p.b].map((end) => (
              <Addresses key={end} m={o.members.find((m) => m.id === end)} />
            ))}
          </div>
        </Section>
      </div>
    </Sheet>
  );
}

function Addresses({ m }: { m: MeshMember | undefined }) {
  if (!m) return null;
  const name = titleOf(m.id, m.name);
  const rows: [string, string[]][] = [
    ["Tried at", m.endpoints],
    ["In this network", m.address ? [m.address] : []],
  ];
  return (
    <div>
      <h4 className="text-[13px] font-medium text-fg">{name}</h4>
      <dl className="mt-0.5 grid grid-cols-[8.5rem_1fr] gap-x-4 gap-y-1">
        {rows.map(([what, list]) => (
          <div key={what} className="contents">
            <dt className="text-[13px] leading-6 text-fg-subtle">{what}</dt>
            <dd className="flex min-w-0 flex-col">
              {list.length ? (
                list.map((a) => (
                  <span key={a} className="group tabular flex min-h-6 items-center gap-1 font-mono text-xs text-fg">
                    <span className="min-w-0 break-all select-text">{a}</span>
                    <IconButton label={`Copy ${a}`} size="icon-sm" icon={Copy} className="size-6 shrink-0 opacity-0 group-hover:opacity-100 focus-visible:opacity-100" onClick={() => ops.copy(a, "the address")} />
                  </span>
                ))
              ) : (
                <span className="text-xs leading-6 text-fg-subtle">Not known yet</span>
              )}
            </dd>
          </div>
        ))}
      </dl>
    </div>
  );
}
