// One sign-in for several Kilds (D388), both sides of it: this instance signs
// people in on other ones (issuer), and people come in here through another one
// (main). The server is core/api/ops_peerauth.go. ?mock=1 uses ./mock.ts.
import type { IssuerClient, IssuerOffer, IssuerUntold, IssuerView, MainConfirmInBody, MainConfirmOutBody, MainDoor, MainEnd, MainPerson, MainPlan, MainView, MainWelcome } from "@/gen/api/types.gen";
import * as sdk from "@/gen/api/sdk.gen";
import { backendOf, o } from "@/traces/http";

export type { IssuerClient, IssuerOffer, IssuerUntold, IssuerView, MainConfirmInBody, MainConfirmOutBody, MainDoor, MainEnd, MainPerson, MainPlan, MainView, MainWelcome };

export interface SignInApi {
  issuer(): Promise<IssuerView>;
  issue(on: boolean): Promise<IssuerView>;
  rotate(): Promise<IssuerView>;
  /** A setup code for the instance of this card. Shown once. */
  offer(peer: string): Promise<IssuerOffer>;
  people(peer: string, everyone: boolean, people: string[]): Promise<IssuerView>;
  stop(peer: string): Promise<IssuerView>;

  main(): Promise<MainView>;
  /** What this setup code would do; it still works after. */
  look(code: string): Promise<MainPlan>;
  use(code: string): Promise<MainView>;
  /** The one that was switched off here, once more. */
  on(): Promise<MainView>;
  off(): Promise<MainView>;
  cutOff(): Promise<MainView>;
  connected(): Promise<MainPerson[]>;

  /** For the sign-in page: does the main instance let people in right now? */
  door(): Promise<MainDoor>;
  welcome(again: boolean): Promise<MainWelcome>;
  confirm(body: MainConfirmInBody): Promise<MainConfirmOutBody>;

  /** Signs you out of every other browser here, and of the instances you entered with your account here. How many browsers that were. */
  elsewhere(): Promise<number>;
}

const live: SignInApi = {
  issuer: async () => (await sdk.getSignInForOthers(o)).data,
  issue: async (enabled) => (await sdk.setSignInForOthers({ ...o, body: { enabled } })).data,
  rotate: async () => (await sdk.rotateSignInKey(o)).data,
  offer: async (id) => (await sdk.offerSignIn({ ...o, path: { id } })).data,
  people: async (id, everyone, people) => (await sdk.setSignInPeople({ ...o, path: { id }, body: { everyone, people } })).data,
  stop: async (id) => (await sdk.stopSignIn({ ...o, path: { id }, query: { confirm: true } })).data,
  main: async () => (await sdk.getMainInstance(o)).data,
  look: async (code) => (await sdk.setMainInstance({ ...o, body: { code, check: true } })).data.plan!,
  use: async (code) => (await sdk.setMainInstance({ ...o, body: { code } })).data.main,
  on: async () => (await sdk.setMainInstance({ ...o, body: {} })).data.main,
  off: async () => (await sdk.switchOffMainInstance(o)).data,
  cutOff: async () => (await sdk.cutOffMainInstance({ ...o, query: { confirm: true } })).data,
  connected: async () => (await sdk.listMainPeople(o)).data.items,
  door: async () => (await sdk.mainSignIn(o)).data,
  welcome: async (again) => (await sdk.describeMainSignIn({ ...o, query: { again } })).data,
  confirm: async (body) => (await sdk.confirmMainSignIn({ ...o, body })).data,
  elsewhere: async () => (await sdk.revokeOtherSessions({ ...o, query: { confirm: true } })).data.revoked,
};

const b = backendOf<SignInApi>(live, () => import("./mock").then((m) => m.mockSignIn().api));
/** Use this, never `live` or the mock directly. */
export const signInApi = b.api;
/** Tests: replace the backend. */
export const setSignInApi = b.setOverride;
