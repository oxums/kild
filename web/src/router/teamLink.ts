// "Open as team member" (D66): mint a link past a service's maintenance page
// and open it in a new tab. The tab is opened inside the click, before the
// request, so popup blockers let it through; it follows the link once minted.
import { queryClient } from "@/app/queryClient";
import { errorText } from "@/panel/ops";
import { toast } from "@/ui/toast";
import { routerApi, type MaintenanceView } from "./api";

export const maintenanceKey = (rid: string) => ["router.maintenance", rid] as const;

/** Why a service can't be opened as a team member, from what is cached; false when it can (or nothing is known yet: the server explains). */
export function teamOpenBlocked(rid: string): string | false {
  const v = queryClient.getQueryData<MaintenanceView>(maintenanceKey(rid));
  if (!v) return false;
  if (!v.enabled) return "Maintenance is off";
  if (!v.teamBypass) return "Team members don't get through";
  return false;
}

export async function openAsTeamMember(rid: string, path?: string) {
  const tab = window.open("", "_blank");
  try {
    const link = await routerApi.bypassLink(rid, path);
    const until = new Date(link.expiresAt).toLocaleString();
    if (tab) {
      tab.opener = null;
      tab.location.href = link.url;
      toast({ tone: "success", title: "Opened as a team member", description: `This browser gets past the maintenance page until ${until}.` });
    } else {
      // Blocked anyway: hand the link over instead of losing it.
      toast({
        tone: "info",
        title: "The browser blocked the new tab",
        description: "Allow pop-ups for Kild, or open the link yourself. Anyone holding it gets through until maintenance is switched off.",
        action: { label: "Open", onClick: () => void window.open(link.url, "_blank", "noopener") },
        duration: Infinity,
      });
    }
  } catch (e) {
    tab?.close();
    toast({ tone: "danger", title: "Couldn't open as a team member", description: errorText(e) });
  }
}
