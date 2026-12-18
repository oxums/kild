// Self-check for tools/store-reads/scan.ts: Bad* must be found, Good* must not.
import { useEffect } from "react";
import { getSetting, useSetting } from "./settings/store";
import { later, orDefault, scaled, viaGetter } from "./helpers";

export function BadDirect() {
  return <div>{String(getSetting("ui.a"))}</div>;
}
export function BadHelper({ n }: { n: number }) {
  return <div>{scaled(n)}</div>;
}
export function BadDefaultInMap({ keys }: { keys: string[] }) {
  return <div>{keys.map((k) => String(orDefault(k)))}</div>;
}
export function useBadGetterDefault() {
  return viaGetter("ui.a");
}
export function BadLocalHelper() {
  const label = () => String(getSetting("ui.a"));
  return <div>{label()}</div>;
}

export function GoodPassed() {
  const v = useSetting("ui.a");
  return <div>{String(orDefault("ui.a", v))}</div>;
}
export function GoodHandler() {
  return <button onClick={() => getSetting("ui.a")}>x</button>;
}
export function GoodEffect() {
  useEffect(() => void getSetting("ui.a"));
  return null;
}
export function GoodMarked() {
  const v = getSetting("ui.a"); // store-read-ok: fixture
  return <div>{String(v)}</div>;
}
export function GoodGetterPassed({ get }: { get: typeof getSetting }) {
  return <div>{String(viaGetter("ui.a", get))}</div>;
}
export function GoodDeferred() {
  const f = later("ui.a");
  return <button onClick={f}>x</button>;
}
