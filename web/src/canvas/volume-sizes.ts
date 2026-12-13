// Volume sizes offered when adding or growing a volume (ui.add.volume_sizes, in GB).
// Growing offers only sizes above the current one: volumes never shrink.

/** Sizes in bytes above `above`, plus `keep` (the current pick) so a select always shows its value. */
export function sizeChoices(setting: string, above = 0, keep?: number): number[] {
  const out = new Set<number>();
  for (const part of setting.split(/[\s,]+/)) {
    const gb = Number(part);
    if (Number.isFinite(gb) && gb > 0 && gb * 2 ** 30 > above) out.add(Math.round(gb * 2 ** 30));
  }
  if (keep && keep > above) out.add(keep);
  return [...out].sort((a, b) => a - b);
}
