package filebrowser

import "github.com/lu2000luk/kild/core/terminal"

// WorkloadTarget is the file target of a workload outside the canvas (a
// sandbox, core/sandbox): its whole filesystem, nothing persistent marked.
func WorkloadTarget(wl *terminal.Workload, id, name string) *Target {
	return &Target{Kind: "sandbox", ID: wl.Replica.Handle, BackendID: wl.BackendID, ResourceID: id, Name: name, Replica: &wl.Replica, Replicas: wl.Replicas,
		files: wl.Backend.Files, read: wl.Backend.ReadFile, write: wl.Backend.WriteFile}
}
