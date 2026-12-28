// Query cache of one sign-in. The two views for admins sit under ["peers"], so
// every peer.* event reads them again with the list of instances.
import { useQuery } from "@tanstack/react-query";
import { queryClient } from "@/app/queryClient";
import { tm } from "@/team/queries";
import { signInApi, type IssuerView, type MainView } from "./api";

export const sk = {
  issuer: ["peers", "issuer"] as const,
  main: ["peers", "main"] as const,
  connected: ["peers", "main", "people"] as const,
  door: ["main-door"] as const,
  welcome: (again: boolean) => ["main-welcome", again] as const,
};

export const useIssuer = (on: boolean) => useQuery({ queryKey: sk.issuer, queryFn: () => signInApi.issuer(), enabled: on, retry: false });
export const useMain = (on: boolean) => useQuery({ queryKey: sk.main, queryFn: () => signInApi.main(), enabled: on, retry: false });
/** Who has connected an account of the main instance, for the list of people. */
export const useConnected = (on: boolean) => useQuery({ queryKey: sk.connected, queryFn: () => signInApi.connected(), enabled: on, retry: false });
/** Asked again when somebody comes back to the tab, so a main instance that is back lets them in without a reload. */
export const useDoor = (on: boolean) => useQuery({ queryKey: sk.door, queryFn: () => signInApi.door(), enabled: on, retry: false, refetchOnWindowFocus: "always" });

export const putIssuer = (v: IssuerView) => {
  queryClient.setQueryData(sk.issuer, v);
  void readMarks();
};
export const putMain = (v: MainView) => {
  queryClient.setQueryData(sk.main, v);
  void readMarks();
  void queryClient.invalidateQueries({ queryKey: tm.ssoOptions }); // its name on the account page
};
/** The chips on the cards come with the list. */
const readMarks = () => queryClient.invalidateQueries({ queryKey: ["peers", "list"] });
export const readIssuer = () => queryClient.fetchQuery({ queryKey: sk.issuer, queryFn: () => signInApi.issuer(), staleTime: 0 });
