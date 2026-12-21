// Pure parts of personal git credentials (D306): the host as the server
// normalises it (core/coding GitHost, so the form can tell "replaces" from
// "adds" before saving and explain a bad host inline), how a credential is
// doing, the push state's banner and where to create a token. Local types
// only, so the tests run without codegen.
import { ago } from "@/lib/format";

/** The host as the server stores it: lowercase, no scheme, user, path, trailing dot or :443. */
export function gitHostOf(input: string): { host: string } | { error: string } {
  let s = input.trim();
  const bad = (why: string) => ({ error: `${why}. Give the host as in the repository's HTTPS address, like github.com or git.example.com:8443.` });
  if (!s) return bad("Empty");
  // eslint-disable-next-line no-control-regex
  if (/[^\x00-\x7f]/.test(s)) return bad("It has non-ASCII letters: use its punycode form (xn--…)");
  const scheme = /^([a-z][a-z0-9+.-]*):\/\//i.exec(s);
  if (scheme) {
    if (scheme[1]?.toLowerCase() !== "https") return bad("Not an https:// address: dev boxes hand tokens to git over HTTPS only");
    let u: URL;
    try {
      u = new URL("https://" + s.slice(scheme[0].length));
    } catch {
      return bad("Not a URL");
    }
    // URL drops :443 and lowercases; keep any other port as typed.
    s = u.host;
  } else {
    s = s.slice(s.lastIndexOf("@") + 1).split("/")[0] ?? "";
  }
  s = s.toLowerCase();
  let name = s;
  let port = "";
  const v6 = /^(\[[0-9a-f:.]+\])(?::(.*))?$/.exec(s);
  if (v6) [name, port] = [v6[1] ?? "", v6[2] ?? ""];
  else if (s.includes(":")) [name, port] = [s.slice(0, s.lastIndexOf(":")), s.slice(s.lastIndexOf(":") + 1)];
  if (name.includes(":") && !v6) return bad("Not a host name");
  name = name.replace(/\.$/, "");
  if (port) {
    if (!/^\d+$/.test(port)) return bad("Looks like an SSH address (git@host:owner/repo): dev boxes push over HTTPS, so give just the host");
    const n = Number(port);
    if (n < 1 || n > 65535) return bad("Its port is not 1 to 65535");
    port = String(n);
  }
  if (!v6) {
    if (!name || name.length > 253) return bad("Not a host name");
    for (const l of name.split(".")) {
      if (!/^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/.test(l)) return bad("Not a host name");
    }
  }
  return { host: !port || port === "443" ? name : `${name}:${port}` };
}

/** What a stored credential needs: when it was used or refused. */
export interface CredLike {
  host: string;
  lastUsedAt?: string;
  rejectedAt?: string;
}

/** A credential's state line: refused (replace it), used, or never used. */
export function credUse(c: CredLike, now = Date.now()): { text: string; tone: "danger" | "muted" | "subtle" } {
  if (c.rejectedAt) return { text: `Refused ${ago(c.rejectedAt, now)}: replace it`, tone: "danger" };
  if (c.lastUsedAt) return { text: `Used ${ago(c.lastUsedAt, now)}`, tone: "muted" };
  return { text: "Not used yet", tone: "subtle" };
}

export type PushState = "ready" | "rejected" | "no_credential" | "no_helper" | "off" | "unknown";

/** Whether the dev box shows a push banner, and its tone: nothing when pushes work or it cannot tell yet. */
export function pushBanner(state: PushState | undefined): "warning" | "danger" | null {
  switch (state) {
    case "rejected":
      return "danger";
    case "no_credential":
    case "no_helper":
    case "off":
      return "warning";
  }
  return null;
}

/** Push states the person fixes by adding or replacing their own token (the others need an admin). */
export const fixedByToken = (state: PushState | undefined) => state === "no_credential" || state === "rejected";

/** Where to create a token on well-known hosts (self-hosted ones vary). */
export function newTokenUrl(host: string): string | null {
  switch (host) {
    case "github.com":
      return "https://github.com/settings/personal-access-tokens/new";
    case "gitlab.com":
      return "https://gitlab.com/-/user_settings/personal_access_tokens";
    case "codeberg.org":
      return "https://codeberg.org/user/settings/applications";
  }
  return null;
}
