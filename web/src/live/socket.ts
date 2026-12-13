// The transport seam: the real WebSocket in production, an in-browser fake in
// mock mode (src/mock/socket.ts) and in tests. Only the WebSocket subset the
// LiveClient uses.

export interface LiveSocket {
  binaryType: string;
  readonly readyState: number;
  send(data: Uint8Array): void;
  close(code?: number, reason?: string): void;
  onopen: ((ev?: unknown) => void) | null;
  onmessage: ((ev: { data: unknown }) => void) | null;
  onclose: ((ev: { code: number; reason: string }) => void) | null;
  onerror: ((ev?: unknown) => void) | null;
}

/** The live endpoint for the current origin. */
export function liveUrl(): string {
  return `${location.protocol === "https:" ? "wss" : "ws"}://${location.host}/v1/live`;
}

/** A factory of real WebSockets. Binary frames arrive as ArrayBuffer. */
export function wsSocketFactory(url?: string): () => LiveSocket {
  return () => {
    const ws = new WebSocket(url ?? liveUrl());
    ws.binaryType = "arraybuffer";
    return ws as unknown as LiveSocket;
  };
}
