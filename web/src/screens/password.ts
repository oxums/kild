// A small password-strength estimate for the setup screen. Not zxcvbn (that is
// ~400 kB of dictionaries); it rewards length most, penalises repeats,
// sequences and common words, and always says what would help, which matters
// more than the bar (Ur et al., CHI 2017: https://www.andrew.cmu.edu/user/nicolasc/publications/Ur+-CHI17.pdf).
// Length and other words, never "add a digit" (NIST SP 800-63B). With its label every tip fits on one line of
// the 372 px card, so that nothing moves while somebody types.
// shortcut: heuristic estimate; swap in zxcvbn-ts on the server-side check if a real policy is needed.

const COMMON = ["password", "123456", "qwerty", "letmein", "welcome", "admin", "kild", "iloveyou", "monkey", "dragon", "abc123", "111111"];

/** Mirrors the default of the server setting auth.password.min_length; the server has the final say. */
export const MIN_PASSWORD = 8;

export interface Strength {
  score: 0 | 1 | 2 | 3 | 4;
  label: string;
  tip: string;
}

export function passwordStrength(pw: string, personal: string[] = []): Strength {
  if (!pw) return { score: 0, label: "", tip: "12 or more characters, or a few random words." };
  const lower = pw.toLowerCase();
  let bits = 0;
  const pool = (/[a-z]/.test(pw) ? 26 : 0) + (/[A-Z]/.test(pw) ? 26 : 0) + (/\d/.test(pw) ? 10 : 0) + (/[^a-zA-Z0-9]/.test(pw) ? 33 : 0);
  bits = pw.length * Math.log2(Math.max(pool, 2));
  let tip = "";
  if (/(.)\1{2,}/.test(pw)) {
    bits *= 0.6;
    tip = "Avoid repeated characters.";
  }
  if (/(?:abc|bcd|cde|123|234|345|456|567|678|789|qwe|wer|asd)/i.test(pw)) {
    bits *= 0.75;
    tip ||= "Avoid sequences like abc or 123.";
  }
  const hit = [...COMMON, ...personal.map((p) => p.toLowerCase()).filter((p) => p.length >= 3)].find((w) => lower.includes(w));
  if (hit) {
    bits *= 0.45;
    tip ||= "Avoid common words and your name.";
  }
  if (pw.length < 8) tip ||= "Make it longer.";
  else if (pool <= 26) tip ||= "Add another word.";
  const score = (bits < 28 ? 0 : bits < 40 ? 1 : bits < 60 ? 2 : bits < 80 ? 3 : 4) as Strength["score"];
  const label = ["Too weak", "Weak", "Fair", "Strong", "Very strong"][score]!;
  return { score, label, tip: tip || (score >= 3 ? "Keep it in a password manager." : "Longer is stronger: add another word.") };
}
