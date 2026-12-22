package component

import "os/exec"

// IsolateTree and KillTree are how process components are started and killed
// together with everything they start, for other programs Kild runs:
// IsolateTree before Start, KillTree right after it (call release when it ended).
func IsolateTree(cmd *exec.Cmd) { isolateTree(cmd) }

func KillTree(cmd *exec.Cmd) (kill, release func()) { return treeKill(cmd) }
