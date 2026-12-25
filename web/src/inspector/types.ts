// The webhook inspector's API shapes (core/inspector, core/api/ops_inspector.go, D210).

export interface CaptureSummary {
  id: string;
  at: string;
  service?: string;
  /** rule:<service>:<path> or url:<capture URL id>. */
  source: string;
  replayOf?: string;
  method: string;
  path: string;
  contentType?: string;
  /** 0 when there was no answer. */
  status: number;
  durationMs: number;
  requestBytes: number;
  responseBytes: number;
  truncated: boolean;
  incomplete: boolean;
  streamed: boolean;
  failed: boolean;
  loop: boolean;
  replay: boolean;
  hops: number;
  error?: string;
  target?: string;
}

export interface CapturePage {
  items: CaptureSummary[];
  next?: string;
  dropped: number;
}

export interface CaptureRule {
  path: string;
  keepCount?: number;
  keepAge?: number;
}

export interface CaptureList extends CapturePage {
  rules: CaptureRule[] | null;
  enabled: boolean;
  bodyMax: number;
  canEdit: boolean;
  canSend: boolean;
  maxHops: number;
  redacted: string[] | null;
}

export interface CaptureHeader {
  name: string;
  value: string;
  masked?: boolean;
}

export interface CaptureBodyPart {
  name?: string;
  filename?: string;
  contentType?: string;
  size: number;
  text?: string;
  base64?: string;
}

export type BodyKind = "empty" | "json" | "text" | "form" | "multipart" | "binary";

export interface CaptureBody {
  size: number;
  kept: number;
  truncated: boolean;
  encoding?: string;
  decoded: boolean;
  kind: BodyKind;
  text?: string;
  base64?: string;
  parts?: CaptureBodyPart[];
  form?: CaptureHeader[];
  note?: string;
  raw?: string;
}

export interface CaptureSignature {
  provider: string;
  header: string;
  timestamped: boolean;
  toleranceSeconds?: number;
  ageSeconds?: number;
  resign: boolean;
  note: string;
}

export interface CaptureForward {
  target: string;
  state: "pending" | "done" | "failed";
  attempts: number;
  status?: number;
  error?: string;
  nextAt?: string;
}

export interface CaptureDetail extends CaptureSummary {
  host?: string;
  remote?: string;
  query: CaptureHeader[] | null;
  requestHeaders: CaptureHeader[] | null;
  request: CaptureBody;
  responseHeaders: CaptureHeader[] | null;
  response: CaptureBody;
  signature?: CaptureSignature;
  replayable: boolean;
  notReplayable?: string;
  revealed: boolean;
  forwards?: CaptureForward[];
}

export type ReplayTargetKind = "service" | "environment" | "url";
export type SignatureMode = "strip" | "keep" | "resign";
export type ResignScheme = "stripe" | "github" | "slack" | "standard";

export interface ReplayInput {
  target: ReplayTargetKind;
  service?: string;
  environment?: string;
  url?: string;
  signatures?: SignatureMode;
  scheme?: ResignScheme;
  secret?: string;
}

export interface CaptureForwardTarget {
  service?: string;
  path?: string;
  url?: string;
}

export interface CaptureURL {
  id: string;
  name: string;
  address: string;
  masked: boolean;
  targets: CaptureForwardTarget[];
  status: number;
  keepCount?: number;
  keepAge?: number;
  createdAt: string;
  rotatedAt?: string;
  warning?: string;
}

export interface CaptureURLInput {
  name?: string;
  targets?: CaptureForwardTarget[];
  status?: number;
  keepCount?: number;
  keepAge?: number;
  confirmDelete?: boolean;
}

export interface CaptureQuery {
  before?: string;
  limit?: number;
  method?: string;
  status?: "" | "2xx" | "3xx" | "4xx" | "5xx" | "failed";
  q?: string;
}
