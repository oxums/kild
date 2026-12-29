// Remembers where the user was, so "/" reopens the last project and each
// project reopens its last environment.
const KEY = "kild.last";

interface Last {
  projectId?: string;
  envByProject: Record<string, string>;
}

function read(): Last {
  try {
    const v = JSON.parse(localStorage.getItem(KEY) ?? "") as Last;
    return { ...v, envByProject: v.envByProject ?? {} };
  } catch {
    return { envByProject: {} };
  }
}

export function rememberLocation(projectId: string, envId: string) {
  const l = read();
  l.projectId = projectId;
  l.envByProject[projectId] = envId;
  localStorage.setItem(KEY, JSON.stringify(l));
}

/** The environment a page stands for: its own, else (pages of a whole project name none) the one last used in the project, or its first. */
export function envHere(c: { projectId?: string; envId?: string }, environments: readonly { id: string; projectId: string }[] | undefined): string | undefined {
  if (!c.projectId) return undefined;
  const mine = (id: string | undefined) => !!id && (environments?.find((e) => e.id === id)?.projectId ?? c.projectId) === c.projectId;
  if (mine(c.envId)) return c.envId;
  const last = read().envByProject[c.projectId];
  return mine(last) ? last : environments?.find((e) => e.projectId === c.projectId)?.id;
}

export function lastLocation(): Last {
  return read();
}
