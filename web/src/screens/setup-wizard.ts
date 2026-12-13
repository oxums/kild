// The wizard's steps after the recovery key, and their state across a reload:
// kept in sessionStorage (this tab only, gone when it closes), cleared when
// the wizard ends. Before the recovery key nothing is stored: the server's
// session already says where the owner is (recoveryKeyPending).
import type { WizardChoices } from "./doctor-logic";

export const POST_STEPS = ["host", "reach", "storage", "summary", "first"] as const;
export type PostStep = (typeof POST_STEPS)[number];

export interface WizardState {
  step: PostStep;
  choices: WizardChoices;
  /** What is typed in the domain field (may not be chosen yet); unset until the user types, so server.public_url can prefill it. */
  domainInput?: string;
}

const KEY = "kild.setup.wizard";

export const initialWizard = (): WizardState => ({ step: "host", choices: { reach: "public" } });

export function loadWizard(): WizardState | null {
  try {
    const raw = sessionStorage.getItem(KEY);
    if (!raw) return null;
    const s = JSON.parse(raw) as Partial<WizardState>;
    if (!s || !POST_STEPS.includes(s.step as PostStep)) return null;
    return { ...initialWizard(), ...s, choices: { ...initialWizard().choices, ...s.choices } } as WizardState;
  } catch {
    return null; // storage blocked or garbage: start the post-recovery steps from the top
  }
}

export function saveWizard(s: WizardState) {
  try {
    sessionStorage.setItem(KEY, JSON.stringify(s));
  } catch {
    // storage full or blocked: a reload starts these steps again, nothing is lost on the server
  }
}

export function clearWizard() {
  try {
    sessionStorage.removeItem(KEY);
  } catch {
    // ignore
  }
}
