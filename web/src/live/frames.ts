// Protobuf framing for /v1/live: one ClientFrame or ServerFrame per binary
// WebSocket message (proto/kild/live/v1/live.proto).
import { create, fromBinary, toBinary, type MessageInitShape } from "@bufbuild/protobuf";
import {
  ClientFrameSchema,
  ServerFrameSchema,
  type ClientFrame,
  type ServerFrame,
} from "@/gen/kild/live/v1/live_pb";

export type ClientFrameInit = MessageInitShape<typeof ClientFrameSchema>;
export type ServerFrameInit = MessageInitShape<typeof ServerFrameSchema>;

export function encodeClient(frame: ClientFrameInit): Uint8Array {
  return toBinary(ClientFrameSchema, create(ClientFrameSchema, frame));
}

export function decodeClient(bytes: Uint8Array): ClientFrame {
  return fromBinary(ClientFrameSchema, bytes);
}

export function encodeServer(frame: ServerFrameInit): Uint8Array {
  return toBinary(ServerFrameSchema, create(ServerFrameSchema, frame));
}

export function decodeServer(bytes: Uint8Array): ServerFrame {
  return fromBinary(ServerFrameSchema, bytes);
}

const enc = new TextEncoder();
const dec = new TextDecoder();

/** JSON payload helpers for Event.json and JsonMergePatch.patch. */
export const jsonBytes = (v: unknown): Uint8Array => enc.encode(JSON.stringify(v));
export const parseJsonBytes = <T = unknown>(b: Uint8Array): T => JSON.parse(dec.decode(b)) as T;
