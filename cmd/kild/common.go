package main

// Helpers shared by the client and the host commands. They live here, not in
// a !usercli file, so the slim CLI build (go build -tags usercli) has them too.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/core/config"
)

func defaultDataDir() string {
	if runtime.GOOS == "linux" {
		return "/var/lib/kild"
	}
	if d, err := os.UserConfigDir(); err == nil {
		return filepath.Join(d, "Kild")
	}
	return "kild-data"
}

// loadFile reads instance.yaml into dotted keys. A missing file is fine.
func loadFile(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return config.Flatten(m), nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
