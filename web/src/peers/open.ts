// The one place that says how "Open" gets a person into another instance: every
// link and menu asks here. Where people sign in with their account of this one,
// it leads through that sign-in, so nobody types a password there (D388).
import { queryClient } from "@/app/queryClient";
import type { PeerList, PeerView } from "./api";
import { pk } from "./keys";

/** items: the cards as they are now. Whoever is signed in there already goes straight on, and one that uses no
 *  sign-in of this instance, or does no longer, gets the plain address. */
export function hrefThere(url: string, items: readonly Pick<PeerView, "peer" | "signIn">[] = []): string {
  const at = items.find((v) => v.signIn === "on" && (url === v.peer.url || url.startsWith(`${v.peer.url}/`)))?.peer.url;
  return at ? `${at}/v1/peers/signin/start?${new URLSearchParams({ to: url.slice(at.length) || "/" })}` : url;
}

/** Another instance in a new tab. It learns neither this page's address nor gets a handle on it. The list is read
 *  when it is clicked, so what changed since the page was drawn counts. */
export const openThere = (url: string) => void window.open(hrefThere(url, queryClient.getQueryData<PeerList>(pk.list)?.items), "_blank", "noopener,noreferrer");
