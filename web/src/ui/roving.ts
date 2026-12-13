import type { KeyboardEvent } from "react";

/** Arrow/Home/End selection for a row of segments or tabs; skips disabled ones. */
export function rovingKeys<T>(
  e: KeyboardEvent,
  items: { value: T; disabled?: string | false }[],
  value: T,
  select: (v: T) => void,
) {
  const enabled = items.filter((i) => !i.disabled);
  const i = enabled.findIndex((x) => x.value === value);
  let next: T | undefined;
  if (e.key === "ArrowRight" || e.key === "ArrowDown") next = enabled[(i + 1) % enabled.length]?.value;
  else if (e.key === "ArrowLeft" || e.key === "ArrowUp") next = enabled[(i - 1 + enabled.length) % enabled.length]?.value;
  else if (e.key === "Home") next = enabled[0]?.value;
  else if (e.key === "End") next = enabled.at(-1)?.value;
  if (next === undefined) return;
  e.preventDefault();
  select(next);
  const root = e.currentTarget as HTMLElement;
  requestAnimationFrame(() => root.querySelector<HTMLElement>('[aria-checked="true"],[aria-selected="true"]')?.focus());
}
