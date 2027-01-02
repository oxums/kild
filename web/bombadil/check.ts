// A property from a sentence that must never come (page.ts), and actions that judge their own outcome.
import { always, type Formula } from "@antithesishq/bombadil";
import { actions, extract, registerCustomAction } from "@antithesishq/bombadil/browser";
import { calm, say, seen, take, type Win } from "./page.ts";

/** Holds while nobody says a sentence for it. `look`, if given, runs in every state and may say one. */
export function never(name: string, look?: (w: Win, lastAction: string | undefined) => void): Formula {
  const sentence = extract((s) => {
    const w = s.window as Win;
    seen(w);
    look?.(w, JSON.stringify(s.lastAction));
    return take(w, name);
  });
  (sentence as unknown as { named(n: string): void }).named(`=${name}`);
  return always(() => sentence.current === null);
}

// A run can only be repeated if the same page offers the same actions. So no action picks with Math.random: it is
// offered once per number, Bombadil picks the number, and the trace has it.
const PICKS = [0, 1, 2, 3, 4, 5, 6, 7];

/** An action of ours. `pick` is its number, for page.ts `any`. */
export function act(name: string, when: (d: Document, w: Win) => boolean, run: (d: Document, w: Win, pick: number) => Promise<void>, picks = PICKS) {
  const can = extract((s) => when(s.document, s.window as Win));
  const go = registerCustomAction(name, async (d, w, pick: number) => {
    const s = seen(w as Win);
    s.acting = true;
    await run(d, w as Win, pick).finally(() => (s.acting = false));
  });
  return actions(() => (can.current ? picks.map((n) => go(n)) : []));
}

/**
 * An action that judges its own outcome: it does something, waits until the page is calm, and returns what is wrong, or
 * null. It waits for calm first, so that it only answers for itself. `when` says whether it can be done on this page now.
 */
export function check(name: string, when: (d: Document, w: Win) => boolean, run: (d: Document, w: Win, pick: number) => Promise<string | null>) {
  const action = act(name, when, async (d, w, pick) => {
    await calm(w);
    // Bombadil says nothing of an action that throws: a check that is broken would always hold.
    if (!when(d, w)) return;
    const from = w.performance.now();
    const wrong = await run(d, w, pick).catch((e) => `this check is broken: ${e}`);
    if (seen(w).still < from) say(w, name, wrong);
  });
  return { property: never(name), action };
}
