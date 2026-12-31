package api

const vmDocs = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/virtual-machines.mdx"

// vmSchema is the vm kind's settings form (P4, D368). Its system (image) is the
// resource's source, as a service's image is. The disk only grows (checkResize),
// and what is read once, when the machine is made, cannot change after that
// (checkVM in ops_vms.go).
var vmSchema = mustJSON(map[string]any{
	"type": "object",
	"x-ui": x{"groups": x{
		"System":     x{"icon": "monitor", "description": "What the machine is made from, and how you get in. Read once, when it is made.", "docs": vmDocs + "#add-a-machine", "order": 1},
		"Resources":  x{"icon": "cpu", "description": "Processors, memory and disk.", "docs": vmDocs + "#size", "order": 2},
		"Networking": x{"icon": "network", "description": "Addresses the machine answers on.", "docs": vmDocs + "#network", "order": 3},
		"Egress":     x{"icon": "shield-check", "description": "Where it may connect to on the internet.", "docs": docs + "#egress", "order": 4},
		"Simulation": simulationGroup,

		"Time travel": timeTravelGroup,
	}},
	"properties": map[string]any{
		"timeTravel": timeTravelProperty,

		"image": x{"x-kild-impact": "deploy", "type": "string", "title": "System", "description": "A system of the image server, such as debian/13/cloud. Names that end in /cloud take SSH keys and cloud-init.", "x-ui": x{"widget": "vmImage", "placeholder": "debian/13/cloud", "group": "System", "order": 1}},
		"sshKeys": x{"x-kild-impact": "deploy", "type": "array", "maxItems": 50, "items": x{"type": "string", "maxLength": 16384}, "title": "SSH keys", "description": "Public keys that may sign in as the system's own user (debian, ubuntu, alpine…), one per entry.",
			"x-ui": x{"widget": "stringlist", "placeholder": "ssh-ed25519 AAAA… you@laptop", "group": "System", "order": 2}},
		"cloudInit": x{"x-kild-impact": "deploy", "type": "string", "maxLength": 1 << 16, "title": "Cloud-init", "description": "User data for the first start: a #cloud-config document or a script that starts with #!.",
			"x-ui": x{"widget": "code", "placeholder": "#cloud-config\npackages:\n  - nginx", "group": "System", "order": 3, "advanced": true, "docs": vmDocs + "#cloud-init"}},
		"staticAddress": x{"x-kild-impact": "deploy", "type": "boolean", "title": "Static address", "description": "Write the address into the system through cloud-init. For systems that ask for none (DHCP) themselves.", "default": false,
			"x-ui": x{"group": "System", "order": 4, "advanced": true, "docs": vmDocs + "#it-has-no-address"}},
		"cpuLimit":    x{"x-kild-impact": "restart", "type": "integer", "title": "Processors", "minimum": 1, "maximum": 64, "default": 2, "x-ui": x{"widget": "slider", "unit": "vCPU", "group": "Resources", "order": 1, "help": "A change shuts the machine down and starts it again."}},
		"memoryLimit": x{"x-kild-impact": "restart", "type": "integer", "title": "Memory", "default": 2 * gib, "minimum": 256 * mib, "maximum": 256 * gib, "x-ui": x{"widget": "bytes", "group": "Resources", "order": 2, "help": "A change shuts the machine down and starts it again."}},
		"sizeBytes":   x{"x-kild-impact": "deploy", "type": "integer", "title": "Disk", "default": 20 * gib, "minimum": 1 * gib, "maximum": 8192 * gib, "x-ui": x{"widget": "bytes", "group": "Resources", "order": 3, "help": "A disk only grows. Cloud systems take the new space at their next start."}},
		"domains": x{"x-kild-impact": "deploy", "type": "array", "title": "Public domains", "items": x{"type": "object", "properties": x{
			"kind": x{"type": "string", "enum": []string{"generated", "custom", "tcp", "udp", "tunnel"}}, "host": x{"type": "string"}, "exposure": x{"type": "string"}, "via": x{"type": "string", "description": "TCP and UDP ports: the server the port opens on instead of this one. A node's id, or its name in a project file."},
			"port": x{"type": "integer", "minimum": 1, "maximum": 65535}, "publicPort": x{"type": "integer", "minimum": 1, "maximum": 65535},
			"targetPort": x{"type": "integer", "minimum": 0, "maximum": 65535, "description": "The port inside the machine this domain reaches. 0 or absent: 80."},
		}}, "x-ui": x{"widget": "domains", "group": "Networking", "order": 1}},
		"egressMode": x{"x-kild-impact": "deploy", "type": "string", "title": "Outbound connections", "enum": []string{"inherit", "open", "allowlist"}, "default": "inherit", "x-ui": x{"widget": "richselect", "group": "Egress", "order": 1, "options": []x{
			opt("inherit", "Project's policy", "Follow egress.mode of the project (Project → Egress).", "Default", "accent"),
			opt("open", "Anywhere public", "Any public address; private ranges and cloud metadata stay blocked. Not above a project allow-list: that is a hard limit."),
			opt("allowlist", "Allow-list only", "Only the names and ranges below. Under a project allow-list, only those inside it.", "Strict", "warn"),
		}}},
		"egressAllow": x{"x-kild-impact": "deploy", "type": "array", "items": x{"type": "string", "maxLength": 253}, "maxItems": 256, "title": "Allowed destinations", "description": "Names (api.stripe.com, *.github.com) and address ranges (203.0.113.0/24). A new machine needs its package servers here to install anything.",
			"x-ui": x{"widget": "stringlist", "placeholder": "Add a name or range, e.g. deb.debian.org", "group": "Egress", "order": 2, "showIf": x{"egressMode": []string{"inherit", "allowlist"}}}},
		"simulateCrash": x{"x-kild-impact": "restart", "type": "boolean", "title": "Simulate a crash", "description": "Fake backend only: the machine stops after starting.", "default": false, "x-ui": x{"group": "Simulation", "advanced": true}},
	},
})
