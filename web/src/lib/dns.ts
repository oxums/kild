// RFC 1123 §2.1 host labels, as core/domain.IsDNSLabel checks them: 1–63 of
// a–z 0–9 '-', not starting or ending with '-'.

export const DNS_LABEL_MAX = 63;

/** Why `s` is not a valid label, or null when it is. Written to be shown inline under the field. */
export function dnsLabelError(s: string): string | null {
  if (!s) return "Enter a hostname";
  if (s.length > DNS_LABEL_MAX) return `At most ${DNS_LABEL_MAX} characters (${s.length} now)`;
  const bad = [...new Set(s.replace(/[a-z0-9-]/g, ""))];
  if (bad.length) return `Only a–z, 0–9 and “-”: remove ${bad.map((c) => (c === " " ? "spaces" : `“${c}”`)).join(" ")}`;
  if (s.startsWith("-")) return "Can't start with “-”";
  if (s.endsWith("-")) return "Can't end with “-”";
  return null;
}

/** What the user most likely meant while typing: lowercase, spaces and underscores as '-'. */
export function normalizeLabel(s: string): string {
  return s.toLowerCase().replace(/[\s_]/g, "-");
}

/** A label from a display name ("Web app" → "web-app"), like core/domain.HostnameFor without the uniqueness suffix. */
export function slugLabel(name: string): string {
  let base = name.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 59).replace(/-+$/, "");
  if (!/^[a-z]/.test(base)) base = `svc${base}`;
  return base;
}
