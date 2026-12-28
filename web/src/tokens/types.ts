// The token and federation contract (core/api/ops_auth.go "tokens",
// core/api/ops_tokens.go, core/tokens). Mirrors the JSON exactly so swapping
// the hand-written calls in api.ts for the generated sdk is a rename.

export type TokenType = "pat" | "prj" | "dep" | "fed" | "oauth";
/** The types a person can create (fed comes from the exchange, oauth from apps). */
export type CreatableType = "pat" | "prj" | "dep";

/** domain.Token: never carries the secret, only its last characters. */
export interface Token {
  id: string;
  type: TokenType;
  name: string;
  userId: string;
  environmentId?: string;
  projectId?: string;
  /** Empty or missing: everything the owner may do (in the binding). */
  scopes?: string[] | null;
  /** "…ab12" */
  hint: string;
  createdAt: string;
  expiresAt: string;
  lastUsedAt?: string | null;
  lastUsedIp?: string | null;
  revokedAt?: string | null;
  /** Federated: the trust rule that issued it, and the CI subject. */
  trustId?: string;
  subject?: string;
  /** "cli": minted by the browser sign-in for `kild link` (RFC 8628 device grant). */
  source?: "cli" | "peer" | "";
  /** The machine that linked, when source is "cli". Any other token has it only for its via. */
  device?: TokenDevice | null;
}

export interface TokenDevice {
  /** "kild CLI" */
  client: string;
  hostname: string;
  /** GOOS: "windows", "linux", "darwin"… */
  os: string;
  /** GOARCH: "amd64", "arm64"… */
  arch: string;
  /** CLI version, "0.4.2" */
  version: string;
  /** The address that started the sign-in. */
  ip: string;
  /** "main": made in a session that came through the main instance (D388). Cutting that off revokes the token. */
  via?: string;
}

/** GET /v1/auth/device/{userCode}: a pending `kild link` for the approval page (core/tokens/device.go). */
export interface DeviceRequest {
  /** Display form, "WDJB-MJHT". */
  userCode: string;
  state: "pending" | "approved" | "denied" | "linked" | "expired";
  clientName: string;
  hostname: string;
  os: string;
  arch: string;
  version: string;
  /** The address that started `kild link`. */
  address: string;
  /** Compared with the browser's address. */
  network: "same_address" | "same_network" | "different_network";
  /** Requested; [] means everything the person may do. */
  scopes: string[];
  lifetimeSeconds: number;
  maxLifetimeSeconds: number;
  tokenName: string;
  createdAt: string;
  /** When the code stops working. */
  expiresAt: string;
  tokenId?: string;
  approvedBy?: string;
  /** Another Kild asks, for its Instances page (D377): the address it says it has. */
  peerOrigin?: string;
  /** With peerOrigin: the address of the Kild it asked. Not this page's: somebody passed the sign-in on. */
  peerAddress?: string;
}

/** POST /v1/auth/device/{userCode}/approve: the approver may narrow scopes, lifetime and name. */
export interface ApproveDeviceInput {
  name?: string;
  scopes?: string[];
  lifetimeSeconds?: number;
}

export interface CreateTokenInput {
  type: CreatableType;
  name: string;
  environmentId?: string;
  projectId?: string;
  scopes?: string[];
  /** RFC 3339 */
  expiresAt: string;
}

export interface NewToken {
  token: Token;
  /** Shown once. */
  secret: string;
}

export interface RotatedToken extends NewToken {
  /** The old token with its shortened expiresAt, or revokedAt when the grace was 0. */
  previous: Token;
}

export interface TokenLimits {
  maxLifetimeSeconds: Partial<Record<"pat" | "prj" | "dep" | "fed", number>>;
  federatedTtlSeconds: number;
  graceSeconds: number;
  maxGraceSeconds: number;
  warnDays: number;
  defaultAudience: string;
  maxPerUser: number;
}

export interface ScopeInfo {
  scope: string;
  title: string;
  description: string;
}

export interface TokenOptions {
  limits: TokenLimits;
  scopes: ScopeInfo[];
}

export type TrustProvider = "github" | "gitlab" | "custom";

export interface Trust {
  id: string;
  projectId: string;
  name: string;
  provider?: TrustProvider | "";
  issuer: string;
  audience: string;
  /** Glob: * any run (including : and /), ? one character. */
  subject: string;
  claims?: Record<string, string> | null;
  environmentId?: string;
  scopes?: string[] | null;
  ttlSeconds: number;
  ownerId: string;
  disabled?: boolean;
  createdAt: string;
  updatedAt: string;
  lastUsedAt?: string | null;
  lastSubject?: string;
  lastIp?: string;
  uses: number;
}

export interface TrustInput {
  name: string;
  provider?: TrustProvider;
  issuer: string;
  /** Empty: the server default (limits.defaultAudience). */
  audience?: string;
  subject: string;
  claims?: Record<string, string>;
  environmentId?: string;
  scopes?: string[];
  /** 0: the server default. */
  ttlSeconds?: number;
  disabled?: boolean;
}

export interface TrustTestInput {
  trustId?: string;
  rule?: TrustInput;
  token?: string;
  claims?: Record<string, unknown>;
  verify?: boolean;
}

export interface TrustCheck {
  /** signature, expiry, issuer, audience, subject, claim:<name>, disabled */
  condition: string;
  expected: string;
  actual: string;
  pass: boolean;
  detail?: string;
}

export interface TrustTestResult {
  match: boolean;
  checks: TrustCheck[];
  claims: Record<string, unknown>;
  subject: string;
}
