// Settings › GeoIP (D200, owner's answer to Q3): the databases country rules
// and analytics read, as a list of DownloadRows (web/src/ui/download-row.tsx,
// shared with the scanner tools). The admin's own MMDB files come first
// ("Your file": path and build date, Replace opens the setting, Remove
// clears it), then DB-IP Lite country and ASN with their state, Download,
// Update, Remove, Retry, Check for updates and Copy path, in the button, the
// More menu and the row's context menu. Nothing downloads until an admin
// clicks; the monthly refresh is geoip.dbip.auto_update (off by default).
// DB-IP Lite is CC BY 4.0, so its attribution link sits under the list.
// Live: geoip.updated on the instance topic carries each change and the
// progress of a running download.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Download, FileBox, Globe2, Network, Pencil } from "lucide-react";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { errorText } from "@/panel/ops";
import { resetSetting } from "@/settings/screen-write";
import { Button } from "@/ui/button";
import { DownloadRow, downloadable } from "@/ui/download-row";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { dbState, fileState } from "./gate";
import { gateApi, geoipKey, type GeoIPStatus } from "./gateApi";

export function GeoIPCard() {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const q = useQuery({ queryKey: geoipKey, queryFn: () => gateApi.geoip() });
  useTopic("instance", (ev: Event) => {
    if (ev.kind !== "geoip.updated" || ev.payload.case !== "json") return;
    qc.setQueryData(geoipKey, parseJsonBytes<GeoIPStatus>(ev.payload.value));
  });
  const s = q.data;
  const act = (what: string, f: () => Promise<GeoIPStatus>) => async () => {
    try {
      qc.setQueryData(geoipKey, await f());
    } catch (e) {
      toast({ title: `Couldn't ${what}`, description: errorText(e), tone: "danger" });
    }
  };
  if (q.error) return <p className="px-4 py-3 text-xs text-crashed">Couldn't load the GeoIP databases: {errorText(q.error)}</p>;
  const states = (s?.databases ?? []).map(dbState);
  const n = downloadable(states);
  return (
    <div className="flex flex-col gap-2 px-4 py-3">
      <div className="flex min-h-7 items-center gap-2">
        <p className="min-w-0 flex-1 text-xs text-fg-muted">
          {s ? (s.ready ? <>Routers read <span className="font-mono">{s.using}</span>.</> : "No country database yet: country rules are refused until one is here.") : " "}
        </p>
        <Button size="sm" icon={Download} disabled={!n} title={n ? undefined : "Everything is downloaded and current"} onClick={act("download", () => gateApi.downloadAll())}>
          Download all{n > 1 ? ` (${n})` : ""}
        </Button>
      </div>
      {!s ? (
        <>
          <Skeleton className="h-[66px] rounded-lg" />
          <Skeleton className="h-[66px] rounded-lg" />
        </>
      ) : (
        <>
          {s.files.map((f) => (
            <DownloadRow
              key={f.setting}
              name="Your file"
              description={f.path}
              icon={FileBox}
              state={fileState(f)}
              path={f.path}
              onDownload={() => q.refetch()}
              onRemove={async () => {
                await resetSetting(f.setting, { scope: "instance" });
                await q.refetch();
              }}
              removeWarning={`Kild stops reading ${f.path} (${f.setting} is cleared); the file stays on disk.${f.setting === "geoip.database.path" ? " Country rules then use the downloaded DB-IP file, or are refused without one." : ""}`}
              extraEntries={[{ kind: "item", label: "Replace…", icon: Pencil, onSelect: () => void navigate({ to: "/settings", hash: f.setting }) }]}
            />
          ))}
          {s.databases.map((d, i) => (
            <DownloadRow
              key={d.id}
              name={`DB-IP Lite ${d.name}`}
              description={d.description}
              icon={d.id === "asn" ? Network : Globe2}
              state={states[i]!}
              path={d.path}
              downloadSize={d.approxBytes}
              onDownload={act("download", () => gateApi.download(d.id))}
              onRemove={act("remove", () => gateApi.removeDb(d.id))}
              onCheck={act("check for updates", () => gateApi.check(d.id))}
              removeWarning={d.id === "country" ? "Country rules stop matching until a country database is back; analytics loses countries." : "Analytics' network filters stop until it is back."}
            />
          ))}
        </>
      )}
      <p className="text-2xs text-fg-subtle">
        {s?.autoUpdate ? "Refreshed monthly (geoip.dbip.auto_update)." : "Updates only when you click (geoip.dbip.auto_update is off)."}{" "}
        <a href={s?.attribution.url ?? "https://db-ip.com"} target="_blank" rel="noreferrer" className="underline underline-offset-2 hover:text-fg">
          {s?.attribution.text ?? "IP Geolocation by DB-IP"}
        </a>
        , licensed{" "}
        <a href={s?.attribution.licenseUrl ?? "https://creativecommons.org/licenses/by/4.0/"} target="_blank" rel="noreferrer" className="underline underline-offset-2 hover:text-fg">
          {s?.attribution.license ?? "CC BY 4.0"}
        </a>
        .
      </p>
    </div>
  );
}
