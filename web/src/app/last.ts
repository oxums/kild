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

export function lastLocation(): Last {
  return read();
}
