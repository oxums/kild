// Stand-in for src/settings/store.ts (the scanner knows its getters by path).
const values = new Map<string, unknown>();
export const getSetting = (k: string) => values.get(k);
export const useSetting = (k: string) => values.get(k);
