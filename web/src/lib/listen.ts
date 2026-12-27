// A deployment that runs while nothing listens on its port (core/deploy/listen.go, D400): it stays
// "active", and the server's message starts with "Starting: ", or with "Not answering: " and what
// to do once that takes longer than its health check timeout, or when the app stopped listening.
const STARTING = /^starting:\s*/i;
const SILENT = /^not answering:\s*/i;

export const isStarting = (state: string | undefined, message: string | undefined) => state === "active" && STARTING.test(message ?? "");

/** Why it takes no connections and how to fix it; undefined while it does, or only starts. */
export const silentReason = (state: string | undefined, message: string | undefined): string | undefined =>
  state === "active" && SILENT.test(message ?? "") ? message!.replace(SILENT, "").replace(/^./, (c) => c.toUpperCase()) : undefined;

/** What it waits for, as a sentence. */
export const startingStep = (message: string | undefined) => (message ?? "").replace(STARTING, "").replace(/^./, (c) => c.toUpperCase()).replace(/\.?\s*$/, ".");
