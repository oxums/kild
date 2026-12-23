// GET /v1/setup/components for the in-browser backend: what the setup wizard
// and Components › Add know about each component on this host (mirrors
// core/api/ops_setup_components.go). The demo's host is a virtual server
// without nested virtualization, so c/microvm says that it has no KVM.
import type { ComponentProposal } from "@/screens/doctor-api";

const p = (kindTitle: string, component: string, name: string, why: string, more: Partial<ComponentProposal> = {}): ComponentProposal => ({
  kind: component.split("/")[0]!,
  kindTitle,
  component,
  name,
  why,
  available: true,
  ...more,
});
const needs = (reason: string): Partial<ComponentProposal> => ({ needsSetup: true, reason });

export const NO_KVM =
  "This server has no KVM (/dev/kvm is missing), so microVMs do not start on it. A dedicated server usually has it: run sudo modprobe kvm_intel || sudo modprobe kvm_amd. A virtual server has it only where its provider allows VMs inside (nested virtualization). Without it, c/gvisor isolates untrusted code. It can be added now, and starts once this server has KVM.";

const microvm = "Gives every service that uses it a virtual machine with its own kernel. v/image is added with it for their volumes.";
const image = "Only for services on c/microvm, and added together with it. Containers keep v/dir.";

export const mockProposals: ComponentProposal[] = [
  p("Builder", "b/railpack", "Railpack", "Detects how to build most apps without a Dockerfile; Dockerfiles work too.", { default: true, recommended: true }),
  p("Builder", "b/dockerfile", "Dockerfile", "Builds the repository's Dockerfile with BuildKit; services with a Dockerfile use it.", { recommended: true }),
  p("Containers", "c/container", "Containers", "Runs your services as containers on this host (crun or runc), no Docker needed.", { default: true, existing: "cmp_docker" }),
  p("Containers", "c/docker", "Docker", "Needs Docker or Podman running on this host, with its socket readable by kild.", needs("Needs Docker or Podman running on this host, with its socket readable by kild. Add it in Components once you have them.")),
  p("Containers", "c/microvm", "microVMs", microvm, needs(NO_KVM)),
  p("Volumes", "v/dir", "Local volumes", "Persistent storage as directories on this disk.", { default: true, existing: "agent:dir" }),
  p("Volumes", "v/image", "Disk image volumes", image, needs(image)),
];
