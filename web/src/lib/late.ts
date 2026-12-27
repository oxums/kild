import { useEffect, useState } from "react";
import { useSetting } from "@/settings/store";

/** True once something runs for longer than ui.feedback.spinner_delay: what is quick never flickers. */
export function useLate(on: boolean): boolean {
  const delay = useSetting("ui.feedback.spinner_delay");
  const [late, setLate] = useState(false);
  if (!on && late) setLate(false);
  useEffect(() => {
    if (!on) return;
    const t = setTimeout(() => setLate(true), delay);
    return () => clearTimeout(t);
  }, [on, delay]);
  return on && late;
}
