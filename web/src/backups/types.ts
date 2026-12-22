// Views of the backup API (core/api/ops_backup*.go, core/backup, core/dr):
// aliases of the generated types. Overrides only where the generated schema is
// looser or stricter than what the server sends: struct pointers (error,
// restoreTest, lastBackup) come back as null, which Huma's schema doesn't say,
// and free-form config is an object.
import type * as G from "@/gen/api/types.gen";

export type DestinationKind = G.DestinationView["kind"];

/** Secret fields (secretAccessKey, sessionToken) come back as "set" or "unset". local: { path }; s3: { endpoint, region, bucket, prefix, accessKeyId, … }; bucket: { instanceId, bucket, prefix }. */
export type BackupDestination = Omit<G.DestinationView, "config"> & { config: Record<string, unknown> };

export type DestinationInput = Omit<G.DestInBody, "config"> & { config: Record<string, unknown> };

/** Every error the backup API records on a run: what happened, why, and the exact fix. */
export type Problem = G.BackupError;

/** One step of a destination test (Open, Write, Stat, Read, List, Delete, Free space). */
export type DestinationCheck = Omit<G.BackupCheck, "error"> & { error: Problem | null };
export type DestinationTest = { ok: boolean; checks: DestinationCheck[] | null };

export type BackupMethod = G.Policy["method"];
export type Retention = G.BackupRetention;
export type BackupPolicy = G.Policy;
export type PolicyInput = Omit<BackupPolicy, "inherited" | "nextRunAt" | "detected">;

export type BackupState = G.Backup["state"];
export type BackupTrigger = G.Backup["trigger"];
export type BackupTestResult = G.BackupTestResult;

export type Backup = Omit<G.Backup, "error" | "restoreTest" | "tiers"> & {
  error: Problem | null;
  restoreTest: BackupTestResult | null;
  /** Retention rules keeping it: last, hourly, daily, weekly, monthly (the store always sends a list). */
  tiers: string[];
};

export type PolicyRow = Omit<G.BackupPolicyRow, "lastBackup"> & { lastBackup: Backup | null };

export interface BackupPage {
  items: Backup[];
  next?: string | null;
}

export type RestoreState = G.Restore["state"];
export type StepState = G.RestoreStep["state"];
export type RestoreStep = G.RestoreStep;
export type Restore = Omit<G.Restore, "error" | "steps"> & { error: Problem | null; steps: RestoreStep[] | null };

/** Either a backup (backupId) or a moment (targetTime with its source). */
export type RestoreInput = G.RestoreInBody;

export type ExportState = G.ExportView["state"];
export type InstanceExport = G.ExportView;
export type SystemStore = G.StoreInfo;
