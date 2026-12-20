// A zone's records in a side sheet (GET /v1/dns/records): every record at the
// provider, Kild's own badged "Managed by Kild" with the domain they serve.
// Type to filter; right-click a record for Copy name, value or zone-file line.
import { useQuery } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";
import { useDeferredValue, useState } from "react";
import { ErrorNote } from "@/envs/parts";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { SearchInput } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { dnsApi, dnsKey, type DnsRec, type DnsZoneRecord } from "./api";
import { absName, providerLabel } from "./logic";
import { RecordList } from "./parts";

/** "Managed by Kild" with the domain the record serves; RecordList hands back the rows it was given, so they are zone records. */
function managedBadge(r: DnsRec) {
  const z = r as DnsZoneRecord;
  return z.managed ? (
    <Tip content={z.host ? `Kild keeps this record for ${z.host}. Changes made at the provider show up as drift.` : "Kild keeps this record."}>
      <span className="shrink-0 truncate rounded-full bg-live/12 px-1.5 text-[10px] leading-4 text-live">Managed by Kild{z.host ? ` · ${z.host}` : ""}</span>
    </Tip>
  ) : null;
}

export function RecordsSheet({ domain, open, onOpenChange }: { domain: string; open: boolean; onOpenChange: (open: boolean) => void }) {
  const q = useQuery({ queryKey: dnsKey.records(domain), queryFn: () => dnsApi.records(domain), enabled: open && !!domain, retry: false });
  const [filter, setFilter] = useState("");
  const f = useDeferredValue(filter.trim().toLowerCase());
  const zone = q.data?.zone?.zone;
  const recs = (q.data?.records ?? []).filter(
    (r) => !f || [absName(r.name, zone), r.type, r.data, r.host ?? ""].some((x) => x.toLowerCase().includes(f)) || (f === "kild" && r.managed),
  );
  return (
    <Sheet
      open={open}
      onOpenChange={onOpenChange}
      title={zone ? `Records of ${zone}` : "Zone records"}
      description={q.data?.zone ? `At ${q.data.zone.instanceName} (${providerLabel(q.data.zone.component)}). Kild changes only the records it made, marked Managed by Kild.` : `The zone that holds ${domain}.`}
      footer={
        <Button size="sm" variant="ghost" icon={RefreshCw} onClick={() => q.refetch()} disabled={!open}>
          Refresh
        </Button>
      }
    >
      <div className="flex flex-col gap-2">
        <SearchInput value={filter} onChange={setFilter} placeholder="Filter by name, type, value or domain" aria-label="Filter records" />
        {q.isPending ? (
          <div className="flex flex-col gap-1.5" aria-busy>
            {[0, 1, 2, 3, 4].map((i) => (
              <Skeleton key={i} className="h-6 w-full" />
            ))}
          </div>
        ) : q.error ? (
          <ErrorNote text={errorText(q.error)} />
        ) : recs.length ? (
          <RecordList
            records={recs}
            zone={zone}
            badge={managedBadge}
          />
        ) : (
          <p className="py-6 text-center text-xs text-fg-subtle">{filter ? `No record matches “${filter}”.` : "This zone has no records yet."}</p>
        )}
      </div>
    </Sheet>
  );
}
