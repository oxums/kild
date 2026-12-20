// DNS actions shared by the domain row and Settings: each writes, says what
// happened in a toast, and refreshes every DNS view. Repair overwrites changes
// made by hand at the provider, so it always asks first and shows both sides.
import type { DnsRec } from "@/gen/api/types.gen";
import { errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { dnsApi, refreshDns, type DnsDomainStatus } from "./api";
import { RecordList } from "./parts";

const fail = (title: string, e: unknown) => toast({ title, description: errorText(e), tone: "danger" });

/** Puts Kild's records back over hand changes, after a confirmation that shows what the zone holds now and what Kild writes. */
export async function repairDns(host: string, zone: string | undefined, found: DnsRec[] | null | undefined, ours: DnsRec[] | null | undefined): Promise<DnsDomainStatus | null> {
  const ok = await confirm({
    title: `Repair ${host}'s DNS records?`,
    body: (
      <div className="flex flex-col gap-2 text-[13px]">
        <p className="text-pretty text-fg-muted">Kild puts its records back at the provider and replaces what was changed by hand. Anyone who made that change on purpose loses it.</p>
        {found?.length ? (
          <div className="flex flex-col gap-1">
            <span className="text-2xs text-fg-subtle">The zone holds now</span>
            <RecordList records={found} zone={zone} />
          </div>
        ) : null}
        {ours?.length ? (
          <div className="flex flex-col gap-1">
            <span className="text-2xs text-fg-subtle">Kild writes</span>
            <RecordList records={ours} zone={zone} />
          </div>
        ) : null}
      </div>
    ),
    confirmLabel: "Repair",
    danger: true,
  });
  if (!ok) return null;
  try {
    const st = await dnsApi.repair(host);
    toast({ title: `Repaired ${host}`, description: "Kild's records are back at the provider.", tone: "success" });
    return st;
  } catch (e) {
    fail(`Couldn't repair ${host}`, e);
    return null;
  } finally {
    void refreshDns();
  }
}

/** "Create the records for me" off: Kild leaves the records as they are and stops changing them. */
export async function manageByHand(host: string): Promise<DnsDomainStatus | null> {
  try {
    const st = await dnsApi.manual(host);
    toast({ title: `You manage ${host}'s records now`, description: "Kild leaves them as they are. Let Kild manage them again from the domain's menu.", tone: "success" });
    return st;
  } catch (e) {
    fail(`Couldn't hand ${host}'s records over`, e);
    return null;
  } finally {
    void refreshDns();
  }
}

/** "Create the records for me" on: Kild writes the domain's records now. */
export async function letKildManage(host: string): Promise<DnsDomainStatus | null> {
  try {
    const st = await dnsApi.apply(host);
    toast({ title: `Kild manages ${host}'s records`, description: "It creates them now and keeps them in place.", tone: "success" });
    return st;
  } catch (e) {
    fail(`Couldn't create ${host}'s records`, e);
    return null;
  } finally {
    void refreshDns();
  }
}

/** Picks which provider writes a zone two of them hold. */
export async function pickProvider(zone: string, instance: string, name: string): Promise<boolean> {
  try {
    await dnsApi.setProvider(zone, instance);
    toast({ title: `${name} writes ${zone} now`, description: "Domains in the zone get their records at the next check.", tone: "success" });
    return true;
  } catch (e) {
    fail(`Couldn't pick ${name} for ${zone}`, e);
    return false;
  } finally {
    void refreshDns();
  }
}
