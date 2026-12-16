package component

import (
	"os/exec"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

func isolateTree(*exec.Cmd) {}

// treeKill puts the started process in a job object of its own, so a kill
// reaches what it started too (a node.cmd or mise shim runs the real node as a
// child, which would otherwise keep the pipes open and the host waiting). The
// job kills whatever is left when its handle closes: at release, or when kild exits.
// shortcut: a child spawned between Start and the assignment escapes the job; CREATE_SUSPENDED would close that gap.
func treeKill(cmd *exec.Cmd) (kill, release func()) {
	plain := func() { _ = cmd.Process.Kill() }
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return plain, func() {}
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	p, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err == nil {
		defer func() { _ = windows.CloseHandle(p) }()
		if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err == nil {
			err = windows.AssignProcessToJobObject(job, p)
		}
	}
	if err != nil {
		_ = windows.CloseHandle(job)
		return plain, func() {}
	}
	var mu sync.Mutex // a released handle may be reused by another job: never touch it again
	return func() {
			mu.Lock()
			if job != 0 {
				_ = windows.TerminateJobObject(job, 1)
			}
			mu.Unlock()
			plain()
		}, func() {
			mu.Lock()
			if job != 0 {
				_ = windows.CloseHandle(job)
				job = 0
			}
			mu.Unlock()
		}
}
