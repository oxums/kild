// A choice somebody makes once for everywhere, such as the language of code examples: kept in this browser.
import { useState } from "react";

export function useChoice<T extends string>(name: string, all: readonly T[], first: T): [T, (v: T) => void] {
  const key = `kild.choice.${name}`;
  const [v, setV] = useState<T>(() => {
    try {
      return all.find((x) => x === localStorage.getItem(key)) ?? first;
    } catch {
      return first; // storage is blocked
    }
  });
  return [
    v,
    (next) => {
      setV(next);
      try {
        localStorage.setItem(key, next);
      } catch {} // then only until the page is closed
    },
  ];
}
