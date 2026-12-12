package sandbox

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// Host describes the environment of a target command that needs host services.
type Host struct {
	Env                                                         Env
	EnvBin, CABundle, Home, Runtime, User, Cache, CacheVariable string
	Path                                                        []string
}

// Argv launches the command with only the realised shell and fixed variables.
func (h Host) Argv(cmd []string) ([]string, error) {
	if len(cmd) == 0 || cmd[0] == "" || strings.Contains(cmd[0], "=") {
		return nil, fmt.Errorf("host command requires an executable name without '='")
	}
	for _, path := range []string{h.EnvBin, h.CABundle, h.Home, h.Runtime, h.Cache} {
		if !absolutePath(path) {
			return nil, fmt.Errorf("host command requires absolute paths, got %q", path)
		}
	}
	for _, dir := range h.Path {
		if !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("host tool directory must be absolute, got %q", dir)
		}
	}

	extra := []string{"XDG_RUNTIME_DIR=" + h.Runtime}
	if len(h.Path) > 0 {
		path := strings.Join(h.Path, ":")
		if shellPath := h.Env.Vars["PATH"]; shellPath != "" {
			path = shellPath + ":" + path
		}
		extra = append(extra, "PATH="+path)
	}
	vars, err := commandEnv(h.Env.Vars, h.Home, h.User, h.CABundle, h.Cache, h.CacheVariable, extra)
	if err != nil {
		return nil, err
	}
	args := []string{h.EnvBin, "-i"}
	for _, key := range slices.Sorted(maps.Keys(vars)) {
		args = append(args, key+"="+vars[key])
	}
	return append(args, cmd...), nil
}
