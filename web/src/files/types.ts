// The file browser's wire shapes (core/api/ops_fs.go, D26).

export interface FileEntry {
  name: string;
  path: string;
  size: number;
  mode: number;
  /** Like ls -l: "drwxr-xr-x". */
  modeText: string;
  modifiedMs: number;
  uid: number;
  gid: number;
  isDir: boolean;
  isLink: boolean;
  linkTarget?: string;
  /** A device, socket, pipe or /proc, /sys, /dev path: listed, never opened. */
  special: boolean;
  /** Inside a volume or file mount: survives a redeploy. */
  persistent: boolean;
  /** "volume" or "file" where one is mounted. */
  mount?: "volume" | "file" | string;
  sealed?: boolean;
}

export interface Replica {
  index: number;
  handle: string;
  startedMs?: number;
  healthy: boolean;
}

export interface FileMount {
  path: string;
  kind: string;
  name: string;
  volumeId?: string;
}

export interface FileTarget {
  kind: "service" | "volume";
  resourceId: string;
  name: string;
  replica?: number;
  replicas?: Replica[];
  mounts?: FileMount[];
  database: boolean;
  ephemeral: boolean;
  readOnly: boolean;
  maxUploadBytes: number;
  maxEditBytes: number;
  maxPreviewBytes: number;
}

export interface Listing {
  path: string;
  entries: FileEntry[];
  truncated: boolean;
  target: FileTarget;
}

export interface ReplicasInfo {
  replicas: Replica[];
  shell: boolean;
  files: boolean;
  portForward: boolean;
  filesReason?: string;
  shellReason?: string;
}

/** A text file's content and the modified time to send back on save. */
export interface TextFile {
  text: string;
  modifiedMs: number;
}
