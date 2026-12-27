// Shared terminals (D402, docs/37-share-terminal.md; core/api/ops_termshare.go):
// links that give a guest a shell in a service or sandbox, and the sessions
// that came of them. Live: terminal_share.updated on env.<id> carries an id
// only, so it makes the list be read again.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import * as sdk from "@/gen/api/sdk.gen";
import type { TerminalClaimed, TerminalGuestView, TerminalInvite, TerminalJoined, TerminalShareCreate, TerminalShareCreated, TerminalShareLimits, TerminalShareList, TerminalShareView } from "@/gen/api/types.gen";
import { useTopic } from "@/live/LiveProvider";
import { liveSocket, type SocketFactory } from "@/shell-tab/protocol";
import { bootMode } from "@/app/boot";
import { backendOf, o } from "@/traces/http";

export type { TerminalClaimed, TerminalGuestView, TerminalInvite, TerminalJoined, TerminalShareCreate, TerminalShareCreated, TerminalShareLimits, TerminalShareList, TerminalShareView };

export interface JoinBody {
  token: string;
  attempt: string;
  cols?: number;
  rows?: number;
}

export interface TermShareApi {
  list(envId: string): Promise<TerminalShareList>;
  create(resourceId: string, body: TerminalShareCreate): Promise<TerminalShareCreated>;
  /** The UI asks first (revoke, end), so these confirm. */
  revoke(id: string, keepSessions: boolean): Promise<{ ended: number }>;
  end(id: string): Promise<void>;
  claim(id: string): Promise<TerminalClaimed>;
  /** The guest's side: what a link opens (costs nothing), and opening it. */
  look(token: string): Promise<TerminalInvite>;
  join(body: JoinBody): Promise<TerminalJoined>;
}

const live: TermShareApi = {
  list: async (id) => (await sdk.listTerminalShares({ ...o, path: { id } })).data,
  create: async (id, body) => (await sdk.createTerminalShare({ ...o, path: { id }, body })).data,
  revoke: async (id, keepSessions) => (await sdk.revokeTerminalShare({ ...o, path: { id }, query: { confirm: true, keepSessions } })).data,
  end: async (id) => void (await sdk.endTerminalGuest({ ...o, path: { id }, query: { confirm: true } })),
  claim: async (id) => (await sdk.claimTerminalGuest({ ...o, path: { id } })).data,
  look: async (token) => (await sdk.lookTerminalInvite({ ...o, body: { token } })).data,
  join: async (body) => (await sdk.joinTerminal({ ...o, body: { ...body, client: "web" } })).data,
};

const b = backendOf<TermShareApi>(live, () => import("@/mock/termshare").then((m) => m.mockTermShare()));
export const termShareApi = b.api;

/** The guest socket; its token is sent as the first message (ShellSession's auth). */
export const GUEST_SOCKET = "/v1/terminal-guest/socket";
export const guestSocket = async (): Promise<SocketFactory> => (bootMode() === "mock" ? (await import("@/mock/termshare")).guestSocket : liveSocket);

export const termShareKey = (envId: string) => ["termshare", envId] as const;

/** An environment's links and guests: one query feeds the dialog and the toolbar's mark. */
export function useTermShares(envId: string, enabled = true) {
  const qc = useQueryClient();
  useTopic(enabled && envId ? `env.${envId}` : null, (ev) => {
    if (ev.kind === "terminal_share.updated") void qc.invalidateQueries({ queryKey: termShareKey(envId) }, { cancelRefetch: false });
  });
  return useQuery({ queryKey: termShareKey(envId), queryFn: () => termShareApi.list(envId), enabled: enabled && !!envId, retry: false });
}
