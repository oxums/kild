package api

import "encoding/json"

// Memory settings of services and databases (P2b, runops; docs/17 "Memory
// pressure policy" and "OOM kill threshold"), added to the Resources group
// of their config schemas. core/deploy/memory.go applies them.

var memoryProps = map[string]any{
	"memoryPriority": x{"x-kild-impact": "restart", "type": "string", "title": "Memory priority", "enum": []string{"auto", "critical", "normal", "low"}, "default": "auto",
		"x-ui": x{"widget": "richselect", "group": "Resources", "order": 3.1, "docs": docs + "#memory-priority", "options": []x{
			opt("auto", "By environment", "memory.priority.default; PR environments memory.priority.preview (low).", "Default", "accent", "", "sparkles"),
			opt("critical", "Critical", "Protected from reclaim, killed last, never put to sleep under host pressure.", "", "", "", "shield"),
			opt("normal", "Normal", "Put to sleep after low-priority services when the host runs short of memory.", "", "", "", "circle"),
			opt("low", "Low", "First to be reclaimed, put to sleep and killed when the host runs short of memory.", "", "", "", "arrow-down"),
		}}},
	"memoryKillThreshold": x{"x-kild-impact": "restart", "type": "boolean", "title": "OOM kill threshold", "default": false,
		"description": "Hold the service to its memory limit by slowing it down instead of killing it; kill it only past a higher kill line. Needs cgroup v2 (not Docker).",
		"x-ui":        x{"group": "Resources", "order": 3.2, "docs": docs + "#oom-kill-threshold"}},
	"memoryKillAt": x{"x-kild-impact": "restart", "type": "string", "title": "Kill at", "pattern": `^\s*(\+\d+(\.\d+)?%|\d+(\.\d+)?\s*([KkMmGgTt](i?[Bb])?|[Bb])?)\s*$`,
		"x-ui": x{"group": "Resources", "order": 3.3, "placeholder": "+25%", "showIf": x{"memoryKillThreshold": true},
			"help": "Above the memory limit: a size (1.5GiB) or a share over it (+25%). Empty: memory.kill_at.default (+25%). Past the limit the service is slowed and its cache reclaimed; past this line it is killed."}},
	"memorySizeRuntimes": x{"x-kild-impact": "restart", "type": "boolean", "title": "Size runtimes to the limit", "default": true,
		"description": "Tell Go, Node, Java and .NET how large their heap may grow: GOMEMLIMIT, NODE_OPTIONS, JAVA_TOOL_OPTIONS and DOTNET_GCHeapHardLimit, from the memory limit. Without a limit, Go is told what the machine can spare. Variables you or the image set win.",
		"x-ui":        x{"group": "Resources", "order": 3.4, "advanced": true, "docs": docs + "#what-programs-are-told"}},
	"memorySwap": x{"x-kild-impact": "restart", "type": "string", "title": "Swap", "default": "auto", "pattern": `^\s*([Aa][Uu][Tt][Oo]|[Oo][Ff][Ff]|\d+(\.\d+)?\s*([KkMmGgTt](i?[Bb])?|[Bb])?)?\s*$`,
		"description": "How much of its memory each replica may move to the machine's swap when memory runs low.",
		"x-ui": x{"widget": "swap", "group": "Resources", "order": 3.5, "advanced": true, "docs": docs + "#swap",
			"help": "auto: by memory priority, and none for databases. off: never. Or at most a size, such as 512MiB."}},
}

func withProps(schema json.RawMessage, props map[string]any) json.RawMessage {
	var s map[string]any
	if err := json.Unmarshal(schema, &s); err != nil {
		panic(err)
	}
	p, _ := s["properties"].(map[string]any)
	for k, v := range props {
		p[k] = v
	}
	return mustJSON(s)
}

func init() {
	serviceSchema = withProps(serviceSchema, memoryProps)
	databaseSchema = withProps(databaseSchema, memoryProps)
}
