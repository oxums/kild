import { getSetting } from "./settings/store";

export const scaled = (n: number) => n * Number(getSetting("ui.scale"));
export const orDefault = (k: string, v = getSetting(k)) => v;
export const viaGetter = (k: string, get = getSetting) => get(k);
export const later = (k: string) => () => getSetting(k);
