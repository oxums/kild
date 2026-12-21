// kild connect REST shapes (core/api/ops_connect.go). Written by hand until the
// generated client (web/src/gen/api) is regenerated with them.

/** connect.environment.modes: modes joined with +; "both" (ports+tunnel) and "all" are kept from before http mode (D312). */
export type ConnectModes = "ports+http" | "ports" | "http" | "tunnel" | "tunnel+http" | "both" | "all";
/** ports: SSH gateway. http: the same over the dashboard's HTTPS address. tunnel: WireGuard. */
export type ConnectMode = "ports" | "http" | "tunnel";

/** A connected device (ConnectPeerView: kconnect.Peer plus mine). */
export interface ConnectPeerView {
  id: string;
  projectId: string;
  environmentId: string;
  userId: string;
  userName?: string;
  /** Its host name unless --device gave one. */
  device: string;
  /** e.g. darwin/arm64. */
  system?: string;
  mode: ConnectMode;
  /** Tunnel mode: the device's WireGuard public key. */
  publicKey?: string;
  /** Tunnel mode: the device's address in the environment's block. */
  address?: string;
  createdAt: string;
  expiresAt: string;
  /** Its last heartbeat or WireGuard handshake. */
  lastSeenAt?: string;
  /** Bytes from the device into the environment. */
  rxBytes: number;
  /** Bytes from the environment to the device. */
  txBytes: number;
  revokedAt?: string;
  revokedBy?: string;
  /** One of your own devices. */
  mine: boolean;
}

/** GET /v1/environments/{id}/connect. */
export interface ConnectInfo {
  /** flags.connect is on for the project. */
  available: boolean;
  /** connect.environment.enabled here. */
  enabled: boolean;
  modes: ConnectModes;
  /** Why ports mode cannot work now, with the fix; absent when it can. */
  gateway?: string;
  /** The WireGuard endpoint (host:port) once a device used tunnel mode. */
  tunnel?: string;
  /** The CLI line to copy. */
  command: string;
  /** You may revoke anyone's device here. */
  canManage: boolean;
  /** Live devices, newest first. */
  devices: ConnectPeerView[] | null;
}
