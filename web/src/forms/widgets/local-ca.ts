// Trusting Kild's local CA (D125): domains under the router's internal suffixes
// (.localhost, .internal, .test…) or every domain when publicIssuer is
// "internal" get certificates from Kild's own CA, which browsers don't trust
// until it is installed. The domains widget asks the server about the CA
// (GET /v1/ingress/local-ca), probes each such host once per session with a
// no-cors HEAD (a TLS failure rejects; any HTTP answer resolves), and when it
// fails offers the certificate (GET /v1/ingress/local-ca.crt, no sign-in) and
// the command that trusts it on each OS, like mkcert -install does
// (https://github.com/FiloSottile/mkcert; Caddy's local HTTPS,
// https://caddyserver.com/docs/automatic-https#local-https; OrbStack,
// https://docs.orbstack.dev/features/https). Hosts under plainHttpSuffixes are
// also served over plain http://, which browsers treat as a secure context for
// *.localhost (W3C Secure Contexts §3.1, RFC 6761 §6.3).
// Mock (?mock=1): src/mock/localCa.ts.
// shortcut: hand-written while gen/api lags the server; swap for the generated sdk call and type after `just gen`.
import { useQuery } from "@tanstack/react-query";
import { call } from "@/imports/http";
import { getSetting } from "@/settings/store";
import { backendOf } from "@/traces/http";

export interface LocalCa {
  available: boolean;
  /** Where the PEM downloads from: /v1/ingress/local-ca.crt (no sign-in). */
  certificateUrl: string;
  internalSuffixes: string[];
  /** The router's publicIssuer is "internal": every host has a local-CA certificate. */
  allInternal: boolean;
  /** Hosts under these are also served over plain http:// with no redirect. */
  plainHttpSuffixes: string[];
  /** SHA-256 fingerprint, AA:BB:… */
  sha256?: string;
  routerId?: string;
  /** When !available: why, and how to fix it. */
  message?: string;
}

const live = { get: () => call<LocalCa>("/v1/ingress/local-ca") };
export type LocalCaApi = typeof live;
const b = backendOf<LocalCaApi>(live, () => import("@/mock/localCa").then((m) => m.mockLocalCa()));
export const localCaApi = b.api;
/** Tests: replace the backend. */
export const setLocalCaApi = b.setOverride;

/** The CA facts, once per session. An older server (404) or a signed-out page just shows no hint. */
export const useLocalCa = (enabled = true) => useQuery({ queryKey: ["ingress-local-ca"], queryFn: () => localCaApi.get(), enabled, staleTime: Infinity, retry: false });

const bare = (host: string) => host.toLowerCase().replace(/^\*\./, "").replace(/\.$/, "").replace(/:\d+$/, "");

/** host is one of suffixes (".localhost" also matches "localhost" itself) or under one, ignoring case, a port and a trailing dot. */
export function hostUnder(host: string, suffixes: readonly string[] | null | undefined): boolean {
  const h = bare(host);
  if (!h) return false;
  return (suffixes ?? []).some((s) => {
    const x = s.toLowerCase().replace(/^\.+/, "").replace(/\.$/, "");
    return !!x && (h === x || h.endsWith(`.${x}`));
  });
}

/** Its certificate comes from Kild's local CA. */
export const isInternalHost = (host: string, ca: LocalCa | undefined) => !!ca?.available && !!bare(host) && (ca.allInternal || hostUnder(host, ca.internalSuffixes));
/** Also served over plain http:// (no redirect). */
export const isPlainHttpHost = (host: string, ca: LocalCa | undefined) => !!ca && !host.startsWith("*.") && hostUnder(host, ca.plainHttpSuffixes);

/**
 * Whether this browser trusts host's certificate: a no-cors HEAD rejects on a
 * TLS failure (and when nothing answers, so a false means "not trusted, or not
 * reachable") and resolves on any HTTP answer, even an error page.
 */
export async function probeHttps(host: string, timeoutMs: number, f: typeof fetch = fetch): Promise<boolean> {
  const ctl = new AbortController();
  const t = setTimeout(() => ctl.abort(), timeoutMs);
  try {
    await f(`https://${bare(host)}/`, { mode: "no-cors", method: "HEAD", cache: "no-store", credentials: "omit", signal: ctl.signal });
    return true;
  } catch {
    return false;
  } finally {
    clearTimeout(t);
  }
}

/** One probe per host per session (staleTime Infinity) so the app isn't hammered; refetch() is "Check again". */
export const useTrustProbe = (host: string, enabled: boolean) =>
  useQuery({
    queryKey: ["tls-trust", bare(host)],
    queryFn: () => probeHttps(host, getSetting("ui.forms.domains.trust_probe_timeout")),
    enabled,
    staleTime: Infinity,
    retry: false,
  });

/** The trust hint shows only once a probe said no: while it runs, and when trusted or off, it takes no room at all. */
export const showTrustHint = (enabled: boolean, trusted: boolean | undefined) => enabled && trusted === false;

export type TrustOs = "windows" | "macos" | "debian" | "fedora" | "chrome-linux" | "firefox";
export const CA_FILE = "kild-local-ca.crt";

/** How to trust the CA, per system (the stores mkcert -install writes to). */
export const INSTALL: { os: TrustOs; label: string; command: string; note: string }[] = [
  { os: "windows", label: "Windows", command: `certutil -user -addstore Root ${CA_FILE}`, note: "In PowerShell or Command Prompt, in the folder you saved it to. Windows asks you to confirm; no admin needed. Chrome and Edge use this store." },
  { os: "macos", label: "macOS", command: `sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain ${CA_FILE}`, note: "In Terminal, in the folder you saved it to; asks for your password. Safari and Chrome use the system keychain." },
  { os: "debian", label: "Debian/Ubuntu", command: `sudo cp ${CA_FILE} /usr/local/share/ca-certificates/ && sudo update-ca-certificates`, note: "For curl and most apps. Chrome and Firefox on Linux keep their own store: see their tabs." },
  { os: "fedora", label: "Fedora/Arch", command: `sudo trust anchor ${CA_FILE}`, note: "p11-kit (Fedora, RHEL, Arch). Chrome and Firefox on Linux keep their own store: see their tabs." },
  {
    os: "chrome-linux",
    label: "Chrome on Linux",
    command: `certutil -d sql:$HOME/.pki/nssdb -A -t "C,," -n "Kild Local CA" -i ${CA_FILE}`,
    note: "Chrome's NSS store. certutil comes with libnss3-tools (Debian/Ubuntu) or nss-tools (Fedora).",
  },
  {
    os: "firefox",
    label: "Firefox",
    command: "security.enterprise_roots.enabled",
    note: "Windows and macOS: in about:config set this to true, and Firefox uses the system store (trust it there first). Linux: Settings › Privacy & Security › Certificates › View Certificates › Authorities › Import.",
  },
];

/** The likeliest place to trust it from this browser: Firefox needs its own step everywhere, Chrome on Linux its NSS store. */
export function osGuess(nav: { userAgent?: string; platform?: string; userAgentData?: { platform?: string } } | undefined = typeof navigator === "undefined" ? undefined : navigator): TrustOs {
  const ua = nav?.userAgent ?? "";
  const p = `${nav?.userAgentData?.platform ?? ""} ${nav?.platform ?? ""} ${ua}`.toLowerCase();
  if (/firefox\//i.test(ua)) return "firefox";
  if (p.includes("win")) return "windows";
  if (p.includes("mac") || p.includes("iphone") || p.includes("ipad")) return "macos";
  if (p.includes("linux") || p.includes("x11") || p.includes("cros")) return /chrome\/|chromium\//i.test(ua) ? "chrome-linux" : /fedora|red hat|arch/.test(p) ? "fedora" : "debian";
  return "debian";
}
