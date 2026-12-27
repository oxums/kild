// A custom domain's DNS, under its row in the service's domains (D201).
//
// When a connected provider holds the domain's zone (plan mode auto), Kild
// shows "Create the records for me", on by default, and the exact records it
// will write before anything is written; off, the copy-and-paste record the
// row has always shown is the way. Once written, three live steps tick off
// with drawn checkmarks (Records created, Visible in public DNS, Certificate
// issued) while plan is asked again every ui.forms.domains.dns_poll; all done,
// they fold into one line. Conflict, drift, error and a zone two providers
// hold show a compact warning with the server's what / why / fix; drift has
// Repair (confirmed, both sides shown). No zone connected (mode none): a
// subtle link to Settings › Networking. Right-click for Copy record, Repair,
// Manage by hand / Let Kild manage and Show zone records.
//
// Pattern: Vercel's and Netlify's domain setup (records listed before they
// are written, a verification status that updates by itself), and Domain
// Connect's consent step (the records shown before the provider writes them).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Copy, ListTree, Plug, Wrench } from "lucide-react";
import { useEffect, useState, type MouseEvent, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { copy, errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { dnsApi, dnsKey, hasManualIntent, refreshDns, setManualIntent, type DnsDomainStatus as Status } from "./api";
import { letKildManage, repairDns } from "./actions";
import { allDone, primaryRecord, providerLabel, shouldPoll, stepsOf, zoneLine } from "./logic";
import { AutoHeight, RecordList, StepMark, Steps, Warning } from "./parts";
import { RecordsSheet } from "./RecordsSheet";

/** Answers that mean "nothing to show here": the feature is off, no component host, no access, or a domain the server can't place yet. */
const QUIET = new Set(["feature_off", "unavailable", "forbidden", "not_found", "not_in_mock"]);
const quiet = (e: unknown) => e instanceof ApiError && (QUIET.has(e.code ?? "") || e.status === 401 || e.status === 403 || e.status === 404);

const hhmm = (iso: string) => new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });

export function DnsDomainStatus({ host, target, environmentId }: { host: string; target?: string; environmentId?: string }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const poll = useSetting("ui.forms.domains.dns_poll");
  const key = dnsKey.plan(host, target);
  const q = useQuery({
    queryKey: key,
    queryFn: () => dnsApi.plan(host, { environmentId, target, probe: true }),
    enabled: !!host,
    retry: false,
    refetchInterval: (x) => (shouldPoll(x.state.data) ? poll : false),
  });
  const [intent, setIntent] = useState(() => hasManualIntent(host));
  const [busy, setBusy] = useState(false);
  const [sheet, setSheet] = useState(false);
  const s = q.data;
  const put = (st: Status | null) => st && qc.setQueryData(key, st);

  // "Create the records for me" turned off before the domain was applied: send it once the server knows the domain.
  const live = s?.mode === "auto" && intent;
  useEffect(() => {
    if (!live) return;
    let gone = false;
    dnsApi.manual(host).then(
      (st) => {
        if (gone) return;
        setManualIntent(host, false);
        setIntent(false);
        qc.setQueryData(dnsKey.plan(host, target), st);
      },
      () => {}, // not applied yet: try again at the next answer
    );
    return () => {
      gone = true;
    };
    // oxlint-disable-next-line react/exhaustive-effect-dependencies -- dataUpdatedAt on purpose: try once per answer, not per render
  }, [live, q.dataUpdatedAt, host, target, qc]);

  const manual = s?.mode === "manual" || intent;
  const zone = s?.zone?.zone;
  const toggle = async (on: boolean) => {
    if (!s) return;
    setBusy(true);
    try {
      if (on) {
        if (intent) {
          setManualIntent(host, false);
          setIntent(false);
        }
        if (s.mode === "manual") put(await letKildManage(host));
        return;
      }
      try {
        put(await dnsApi.manual(host));
        void refreshDns();
      } catch (e) {
        // The server only knows applied domains: keep the choice until this one is.
        if (e instanceof ApiError && e.code === "not_found") {
          setManualIntent(host, true);
          setIntent(true);
        } else toast({ title: `Couldn't hand ${host}'s records over`, description: errorText(e), tone: "danger" });
      }
    } finally {
      setBusy(false);
    }
  };

  const repair = async () => put(await repairDns(host, zone, s?.found, s?.records));
  const settings = () => void navigate({ to: "/settings", search: { section: "Networking" } });

  const menu = (e: MouseEvent) => {
    e.stopPropagation(); // the row's own menu stays for the row
    if (!s) return;
    const first = primaryRecord(s);
    const entries: MenuEntry[] = [
      { kind: "item", label: "Copy record", icon: Copy, disabled: first ? false : "No record to copy yet", onSelect: () => first && void copy(zoneLine(first.rec, first.zone), "record") },
      {
        kind: "item",
        label: "Repair…",
        icon: Wrench,
        danger: true,
        disabled:
          s.state === "drift"
            ? false
            : s.state === "conflict"
              ? "Kild never changes records it did not make: delete the one in the way at the provider, or manage this domain by hand"
              : "Nothing to repair: the records are as Kild wrote them",
        onSelect: () => void repair(),
      },
      s.mode === "none"
        ? { kind: "item", label: "Connect your DNS provider…", icon: Plug, onSelect: settings }
        : manual
          ? { kind: "item", label: "Let Kild manage the records", icon: Plug, disabled: busy ? "Working on it" : false, onSelect: () => void toggle(true) }
          : { kind: "item", label: "Manage the records by hand", icon: Plug, disabled: busy ? "Working on it" : false, onSelect: () => void toggle(false) },
      { kind: "separator" },
      { kind: "item", label: "Show zone records…", icon: ListTree, disabled: zone ? false : "No connected DNS provider holds this domain's zone", onSelect: () => setSheet(true) },
    ];
    openContextMenu(e, entries);
  };

  let body: ReactNode = null;
  if (q.error && !quiet(q.error)) body = <Warning text={`Couldn't read ${host}'s DNS records: ${errorText(q.error)}`} />;
  else if (s?.mode === "none")
    body = (
      <span className="flex min-h-5 flex-wrap items-center gap-x-1.5 text-2xs text-fg-subtle">
        No connected DNS provider holds this zone.
        <button type="button" onClick={settings} className="rounded-xs text-accent hover:underline k-ring">
          Connect your DNS provider
        </button>
      </span>
    );
  else if (s) {
    const problem = s.state === "conflict" || s.state === "drift" || s.state === "error" || s.state === "ambiguous";
    const where = s.zone ? `${s.zone.zone} at ${s.zone.instanceName} (${providerLabel(s.zone.component)})` : "";
    const done = s.mode === "auto" && !manual && !problem && allDone(s);
    body = (
      <>
        {problem && s.message && (
          <Warning text={s.message} tone={s.state === "error" ? "danger" : "warning"}>
            {s.state === "drift" && (
              <Button size="xs" variant="ghost" icon={Wrench} onClick={repair}>
                Repair…
              </Button>
            )}
            {(s.state === "conflict" || s.state === "drift") && (
              <Button size="xs" variant="ghost" icon={Plug} onClick={() => toggle(false)}>
                Manage by hand
              </Button>
            )}
            {s.state === "ambiguous" && (
              <Button size="xs" variant="ghost" icon={Plug} onClick={settings}>
                Pick a provider
              </Button>
            )}
            {zone && (
              <Button size="xs" variant="ghost" icon={ListTree} onClick={() => setSheet(true)}>
                Zone records
              </Button>
            )}
          </Warning>
        )}
        {s.retryAt && <span className="text-2xs text-warning">The provider failed; retrying at {hhmm(s.retryAt)}.</span>}
        {s.caa && <Warning text={s.caa} />}
        {done ? (
          <span className="flex h-5 items-center gap-1.5 text-2xs text-fg-subtle">
            <StepMark step={{ done: true, active: false }} />
            <span className="truncate">Records kept by Kild in {where}</span>
          </span>
        ) : !problem && (manual || !s.created) ? (
          <div className="flex flex-col gap-1.5 rounded-xs bg-bg/60 p-2">
            {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the switch is inside */}
            <label className="flex items-center gap-2 text-xs text-fg">
              <Switch checked={!manual} onCheckedChange={(v) => void toggle(v)} disabled={busy} aria-label="Create the records for me" />
              <span className="min-w-0 flex-1">
                Create the records for me
                <span className="block truncate text-2xs text-fg-subtle">{manual ? "You add the record at your DNS provider; Kild leaves the zone alone." : `Kild writes these to ${where}.`}</span>
              </span>
            </label>
            {manual ? (
              s.fallback?.length ? (
                <>
                  <RecordList records={s.fallback} />
                  {intent && <span className="text-2xs text-fg-subtle">Kild stops managing this domain once the change is applied.</span>}
                </>
              ) : null
            ) : s.records?.length ? (
              <RecordList records={s.records} zone={zone} />
            ) : null}
          </div>
        ) : !problem && s.mode === "auto" ? (
          <div className="rounded-xs bg-bg/60 px-2 py-1.5">
            <Steps steps={stepsOf(s)} />
          </div>
        ) : null}
      </>
    );
  }

  return (
    <div className="pl-6" onContextMenu={body ? menu : undefined}>
      <AutoHeight className="flex flex-col gap-1.5 pt-1.5 empty:pt-0">{body}</AutoHeight>
      {zone && <RecordsSheet domain={host} open={sheet} onOpenChange={setSheet} />}
    </div>
  );
}
