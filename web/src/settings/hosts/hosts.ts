// The hosts of coding.egress.allow, grouped by what they are for, and reading
// what a person types or pastes. The value stays a flat list of strings, by the
// rules of core/egress/allow: a name, "*.name" (every name below it, not
// itself), an address or a range.
//
// Sources: the default lists of Claude Code on the web
// (code.claude.com/docs/en/cloud-environments) and Codex
// (learn.chatgpt.com/docs/cloud/internet-access), each host asked on 2026-12-30.

export interface HostGroup {
  name: string;
  /** "svgl:<slug>" or the name of a Lucide icon (iconOf). */
  icon: string;
  hosts: string[];
}

export const GROUPS: HostGroup[] = [
  { name: "Git", icon: "svgl:git", hosts: ["github.com", "*.github.com", "*.githubusercontent.com", "gitlab.com", "codeberg.org", "bitbucket.org"] },
  { name: "JavaScript", icon: "svgl:javascript", hosts: ["registry.npmjs.org", "registry.yarnpkg.com", "repo.yarnpkg.com", "nodejs.org", "jsr.io", "npm.jsr.io", "bun.sh", "bun.com", "deno.land", "dl.deno.land", "binaries.prisma.sh"] },
  { name: "Python", icon: "svgl:python", hosts: ["pypi.org", "files.pythonhosted.org", "bootstrap.pypa.io", "www.python.org", "astral.sh", "releases.astral.sh"] },
  {
    name: "Java, Kotlin and Scala",
    icon: "svgl:java",
    hosts: ["repo.maven.apache.org", "repo1.maven.org", "maven.google.com", "dl.google.com", "plugins.gradle.org", "plugins-artifacts.gradle.org", "services.gradle.org", "downloads.gradle.org", "repo.spring.io", "repo.scala-sbt.org", "scala.jfrog.io", "download.jetbrains.com", "download-cdn.jetbrains.com", "api.foojay.io", "api.adoptium.net"],
  },
  { name: "C and C++", icon: "svgl:c-plusplus", hosts: ["center2.conan.io", "cmake.org", "gitlab.kitware.com", "gitlab.freedesktop.org", "ftp.gnu.org", "sourceware.org", "archives.boost.io", "downloads.sourceforge.net", "*.dl.sourceforge.net", "apt.llvm.org"] },
  { name: "Go", icon: "svgl:go", hosts: ["proxy.golang.org", "sum.golang.org", "dl.google.com"] },
  { name: "Rust", icon: "svgl:rust", hosts: ["crates.io", "index.crates.io", "static.crates.io", "static.rust-lang.org", "sh.rustup.rs"] },
  { name: ".NET", icon: "svgl:dotnet", hosts: ["api.nuget.org", "www.nuget.org", "builds.dotnet.microsoft.com", "dot.net", "aka.ms"] },
  { name: "PHP", icon: "svgl:php", hosts: ["repo.packagist.org", "packagist.org", "getcomposer.org"] },
  { name: "Ruby", icon: "svgl:ruby", hosts: ["rubygems.org", "index.rubygems.org", "cache.ruby-lang.org"] },
  { name: "Swift", icon: "svgl:swift", hosts: ["swift.org", "www.swift.org", "download.swift.org"] },
  { name: "Dart", icon: "svgl:dart", hosts: ["pub.dev"] },
  { name: "Elixir and Erlang", icon: "svgl:elixir", hosts: ["hex.pm", "repo.hex.pm", "builds.hex.pm"] },
  { name: "Haskell", icon: "svgl:haskell", hosts: ["hackage.haskell.org", "downloads.haskell.org", "get-ghcup.haskell.org", "stackage-haddock.haskell.org", "www.stackage.org"] },
  { name: "Zig", icon: "svgl:zig", hosts: ["ziglang.org"] },
  { name: "Linux packages", icon: "svgl:linux", hosts: ["deb.debian.org", "security.debian.org", "archive.ubuntu.com", "security.ubuntu.com", "ports.ubuntu.com", "dl-cdn.alpinelinux.org"] },
  // Off by default from here. JitPack: it builds the repository of anybody who asks.
  { name: "JitPack", icon: "box", hosts: ["jitpack.io"] },
  { name: "Container images", icon: "svgl:docker", hosts: ["registry-1.docker.io", "auth.docker.io", "production.cloudflare.docker.com", "production.cloudfront.docker.com", "ghcr.io", "quay.io", "*.quay.io", "mcr.microsoft.com", "*.data.mcr.microsoft.com"] },
  { name: "Conda and PyTorch", icon: "flask-conical", hosts: ["conda.anaconda.org", "repo.anaconda.com", "download.pytorch.org"] },
  { name: "Browsers for tests", icon: "svgl:playwright", hosts: ["cdn.playwright.dev"] },
  { name: "R, Perl and Lua", icon: "package", hosts: ["cran.r-project.org", "cpan.metacpan.org", "www.cpan.org", "luarocks.org"] },
];

const known = new Set(GROUPS.flatMap((g) => g.hosts));

/** The entries that are in no group. */
export const ownOf = (list: readonly string[]) => list.filter((h) => !known.has(h));

/** The entry that already allows host: itself or a wildcard above it. */
export const allowedBy = (list: readonly string[], host: string): string | undefined =>
  list.find((e) => e === host) ?? list.find((e) => e.startsWith("*.") && host.endsWith(e.slice(1)));

/** A saved list as the server reads it: lowercase, each entry once. */
export const tidy = (value: unknown) => (Array.isArray(value) ? [...new Set(value.map((v) => String(v).trim().toLowerCase()))].filter(Boolean) : []);

/** The list with a whole group on or off. What another group that is fully on needs too stays. */
export function withGroup(list: readonly string[], g: HostGroup, on: boolean): string[] {
  if (on) return [...new Set([...list, ...g.hosts])];
  const needed = new Set(GROUPS.filter((o) => o.name !== g.name && o.hosts.every((h) => allowedBy(list, h))).flatMap((o) => o.hosts));
  return list.filter((h) => !g.hosts.includes(h) || needed.has(h));
}

const V4 = /^\d+(\.\d+){3}(\/\d+)?$/;
const LABEL = /^[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?$/;

function address(t: string): boolean {
  const [ip = "", bits] = t.split("/");
  const v6 = ip.includes(":");
  if (bits !== undefined && (!/^(0|[1-9]\d{0,2})$/.test(bits) || +bits > (v6 ? 128 : 32))) return false;
  return v6 ? URL.canParse(`http://[${ip}]`) : ip.split(".").every((n) => n.length < 4 && +n < 256 && String(+n) === n);
}

/** One typed or pasted piece as an entry: a URL or a git address becomes its host. */
export function toEntry(piece: string): string | undefined {
  const t = piece.trim().toLowerCase();
  if (V4.test(t) || /^[0-9a-f]*:[0-9a-f:.]*:[0-9a-f:.]*(\/\d+)?$/.test(t)) return address(t) ? t : undefined;
  const rest = t.replace(/^[a-z][a-z0-9+.-]*:\/\//, "").replace(/[/?#].*$/, "").replace(/^.*@/, "");
  const v6 = /^\[([^\]]+)\]/.exec(rest)?.[1];
  if (v6) return v6.includes(":") && address(v6) ? v6 : undefined;
  const host = rest.replace(/:.*$/, "").replace(/\.$/, "");
  if (V4.test(host)) return address(host) ? host : undefined;
  const labels = host.replace(/^\*\./, "").split(".");
  return host.length <= 253 && labels.length > 1 && labels.every((l) => LABEL.test(l)) ? host : undefined;
}

/** What was typed, one or several: the entries in it and the first piece that is none. */
export function readHosts(text: string): { hosts: string[]; bad?: string } {
  // A JSON list too (the row's own Copy value), whose brackets are not an IPv6 address.
  const pieces = text.replace(/\[(?=\s*")|(?<="\s*)\]/g, " ").split(/[\s,;"'`]+/).filter(Boolean);
  const read = pieces.map(toEntry);
  return { hosts: [...new Set(read.filter((h) => h !== undefined))], bad: pieces[read.indexOf(undefined)] };
}

// Where anybody can have a place of their own: storage, sites, functions, tunnels, builds.
const SHARED = [
  "storage.googleapis.com", "firebasestorage.googleapis.com", "amazonaws.com", "cloudfront.net", "r2.cloudflarestorage.com", "r2.dev", "workers.dev", "pages.dev", "trycloudflare.com",
  "blob.core.windows.net", "azurewebsites.net", "digitaloceanspaces.com", "backblazeb2.com", "run.app", "web.app", "firebaseapp.com", "fly.dev", "vercel.app", "netlify.app",
  "ngrok.io", "ngrok.app", "ngrok-free.app", "webhook.site", "jitpack.io",
];
// The addresses all buckets of a service share.
const ENDPOINT = /^((firebase)?storage\.googleapis\.com|s3([.-][a-z0-9-]+)*\.amazonaws\.com|[a-z0-9]+\.digitaloceanspaces\.com|s3\.[a-z0-9-]+\.backblazeb2\.com|webhook\.site|jitpack\.io)$/;

/** Whether anybody can have a place of their own behind this entry, and receive code there. */
export function isShared(entry: string): boolean {
  if (/\/[0-7]$/.test(entry)) return true; // a large part of the internet
  if (!entry.startsWith("*.")) return ENDPOINT.test(entry);
  const below = entry.slice(1);
  return SHARED.some((s) => below === `.${s}` || s.endsWith(below) || below.endsWith(`.${s}`));
}
