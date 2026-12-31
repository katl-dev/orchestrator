package sandboxlayout

import (
	"fmt"
	"path/filepath"
	"strings"
)

// FixedEnvironment gives the variables every command receives, with paths
// and the user supplied by its launcher.
func FixedEnvironment(home, user, caBundle string) map[string]string {
	return map[string]string{
		"HOME":              home,
		"USER":              user,
		"LOGNAME":           user,
		"LANG":              "C.UTF-8",
		"TZ":                "UTC",
		"TMPDIR":            TmpDir,
		"TERM":              "dumb",
		"SSL_CERT_FILE":     caBundle,
		"NIX_SSL_CERT_FILE": caBundle,
		// Nix compiler wrappers need a writable build directory.
		"NIX_BUILD_TOP": TmpDir,
	}
}

// ValidateCacheVariable keeps the cache setting from replacing a fixed
// variable or a launcher setting.
func ValidateCacheVariable(name string) error {
	if _, fixed := FixedEnvironment("", "", "")[name]; fixed || name == "PATH" || name == "XDG_RUNTIME_DIR" || name == RequestWaitEnv {
		return fmt.Errorf("environment.cache_variable %q is reserved", name)
	}
	return nil
}

// ValidateDevicePath checks the part of the device contract independent of the runner.
func ValidateDevicePath(path string) error {
	if !strings.HasPrefix(path, "/dev/") || filepath.Clean(path) != path || strings.ContainsRune(path, 0) {
		return fmt.Errorf("%q must be a clean absolute path under /dev", path)
	}
	return nil
}
