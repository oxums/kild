package cow

import (
	"fmt"

	"github.com/lu2000luk/kild/plugins/volume/dir"
)

// Schema is an instance schema with the Common properties first, then extra
// (a JSON object's members, without braces; "" for none). rootHelp describes root.
func Schema(title, rootHelp, extra string) []byte {
	if extra != "" {
		extra = ",\n    " + extra
	}
	return fmt.Appendf(nil, `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": %q,
  "properties": {
    "root": {"type": "string", "default": "", "title": "Volume directory", "description": %q,
      "x-ui": {"group": "Storage", "order": 1}},
    "defaultSizeGiB": {"type": "number", "default": 10, "minimum": 0.01, "maximum": 1048576, "title": "Default size",
      "description": "Size of a volume created without one.", "x-ui": {"group": "Storage", "order": 2, "unit": "GiB"}},
    "maxSizeGiB": {"type": "number", "default": 1024, "minimum": 0.01, "maximum": 1048576, "title": "Largest volume", "x-ui": {"group": "Storage", "order": 3, "unit": "GiB"}},
    "minFreeGiB": {"type": "number", "default": 1, "minimum": 0, "maximum": 1048576, "title": "Free space floor",
      "description": "Create, Clone and Restore refuse new volumes when less than this is free.", "x-ui": {"group": "Storage", "order": 4, "unit": "GiB", "advanced": true}},
    "usageCacheSeconds": {"type": "number", "default": 30, "minimum": 0, "maximum": 86400, "title": "Usage cache",
      "description": "When usage has to be measured by walking the volume, results are reused for this long.", "x-ui": {"group": "Storage", "order": 5, "unit": "s", "advanced": true}},
    "commandTimeoutSeconds": {"type": "number", "default": 120, "minimum": 1, "maximum": 86400, "title": "Command timeout",
      "description": "Longest a filesystem command (create, snapshot, destroy) may run before it is reported as stuck.", "x-ui": {"group": "Advanced", "order": 1, "unit": "s", "advanced": true}},
    "setOwnerProgressMs": {"type": "integer", "default": 1000, "minimum": 0, "maximum": 600000, "title": "Permission fix progress interval",
      "description": "How often \"Fix volume permissions\" reports how far it is (0: only when done).", "x-ui": {"group": "Advanced", "order": 2, "unit": "ms", "advanced": true}},
    %s%s
  }
}`, title, rootHelp, dir.TransferProps, extra)
}
