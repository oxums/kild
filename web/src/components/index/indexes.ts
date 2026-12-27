// component.index.urls as a list (core/component/index/settings.go parseSources): "official",
// or an address and its public key, separated by commas or new lines.
import type { IndexSource } from "./api";

export interface IndexEntry {
  official: boolean;
  /** https address of an index.json, or a folder on the server. Empty for the official one. */
  location: string;
  key: string;
}

export const INDEXES_KEY = "component.index.urls";
const OFFICIAL: IndexEntry = { official: true, location: "", key: "" };

export function parseIndexes(v: string): IndexEntry[] {
  return v
    .split(/[,\r\n]+/)
    .map((s) => s.trim())
    .filter(Boolean)
    .map((s) => {
      if (s === "official") return OFFICIAL;
      const at = s.search(/[ \t]\S*$/);
      return at < 0 ? { official: false, location: s, key: "" } : { official: false, location: s.slice(0, at).trim(), key: s.slice(at + 1) };
    });
}

export const joinIndexes = (l: readonly IndexEntry[]) => l.map((e) => (e.official ? "official" : `${e.location} ${e.key}`.trim())).join(", ");
export const withOfficial = (l: readonly IndexEntry[]) => [OFFICIAL, ...l];

export const sourceOfEntry = (e: IndexEntry, sources: readonly IndexSource[]) => sources.find((s) => (e.official ? s.official : !s.official && s.location === e.location));

/** What to call one before it was read: its host, or its folder's name. */
export function entryName(e: IndexEntry): string {
  if (e.official) return "Kild's index";
  if (URL.canParse(e.location) && e.location.startsWith("https:")) return new URL(e.location).host;
  return e.location.split(/[\\/]/).filter(Boolean).at(-1) ?? e.location;
}

/** Takes what people paste: "<address> <key>" in one go, or a whole .pub file with its comment line. */
export function readPaste(text: string): { location?: string; key?: string } {
  const key = text.match(/(?:^|\s)(RW[A-Za-z0-9+/]{54})(?:\s|$)/)?.[1];
  const location = text.trim().match(/^(https:\/\/\S+|\/\S+|[A-Za-z]:\\\S+)/)?.[1];
  return { location, key };
}

/** The server checks the same and has the last word. */
export function checkEntry(location: string, key: string, have: readonly IndexEntry[]): { location?: string; key?: string } {
  const out: { location?: string; key?: string } = {};
  const folder = /^(\/|[A-Za-z]:[\\/])/.test(location);
  if (!location) out.location = "Enter the address of its index.json, or a folder on this server.";
  else if (location.includes(",")) out.location = "It cannot contain a comma, because commas separate the indexes. Rename the file or folder.";
  else if (location.startsWith("http://")) out.location = "Kild only reads indexes over https. Change http:// to https://.";
  else if (!folder && !(location.startsWith("https://") && URL.canParse(location))) out.location = "Start with https://, or write the full path of a folder on this server, like /srv/index.";
  else if (!folder && /[?#]/.test(location)) out.location = "It must end with the file: Kild adds .minisig to it to read the signature. Remove everything from ? or # on.";
  else if (have.some((e) => e.location === location)) out.location = "This index is in the list already.";
  if (!key) out.key = "Paste the public key its owner publishes. It starts with RW.";
  else if (!/^RW[A-Za-z0-9+/]{54}$/.test(key)) out.key = "This is not a whole minisign public key: that is 56 characters and starts with RW. Copy the second line of its .pub file.";
  else if (have.some((e) => e.key === key)) out.key = "Another index in the list has the same key.";
  return out;
}
