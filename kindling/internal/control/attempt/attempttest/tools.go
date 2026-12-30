// Package attempttest stands in for the Nix and bubblewrap that attempts run
// under, so that tests run commands without evaluating Nix or needing
// namespaces.
package attempttest

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// InstallTools puts stub nix and bwrap programs ahead of the others on this
// process's PATH and returns what removes them. A package's TestMain calls it.
//
// The development shell's SHELL_SETTING is "old", or "new" when the source has
// an updated-shell file, and a broken-shell file stops it loading. A sandboxed
// command sees its reference mounts in KINDLING_TEST_REFERENCES.
func InstallTools() (remove func(), err error) {
	bin, err := os.MkdirTemp("", "kindling-attempt-tools-")
	if err != nil {
		return nil, err
	}
	remove = func() { _ = os.RemoveAll(bin) }
	path := os.Getenv("PATH")
	if err := writeTools(bin, path); err != nil {
		remove()
		return nil, err
	}
	if err := os.Setenv("PATH", bin+string(os.PathListSeparator)+path); err != nil {
		remove()
		return nil, err
	}
	return remove, nil
}

func writeTools(bin, path string) error {
	quotedPath, err := json.Marshal(path)
	if err != nil {
		return err
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		return err
	}
	env, err := exec.LookPath("env")
	if err != nil {
		return err
	}
	bashRoot := filepath.Dir(filepath.Dir(bash))
	envRoot := filepath.Dir(filepath.Dir(env))
	nix := fmt.Sprintf(`#!%s
case "$1" in
  config) printf 'fixture-linux\n' ;;
  --version) printf 'nix fixture\n' ;;
  hash) printf 'sha256-fixture\n' ;;
  path-info) printf '%%s\n' %q %q ;;
  print-dev-env)
    shift
    while (( $# )); do
      case "$1" in
        --profile) profile=$2; shift ;;
        --expr)
          [[ "$2" == 'builtins.getFlake "path:'* ]] || exit 1
          source=${2#*path:}; source=${source%%\?*}; shift ;;
      esac
      shift
    done
    if [[ ! -f "$source/flake.lock" || -e "$source/.git" ]]; then
      echo 'error: expected a source snapshot' >&2
      exit 1
    fi
    if [[ -e "$source/broken-shell" ]]; then
      echo 'error: Cannot build the shell' >&2
      exit 1
    fi
    ln -s %q "$profile-1-link" && ln -s profile-1-link "$profile" || exit 1
    setting=old
    if [[ -e "$source/updated-shell" ]]; then setting=new; fi
    printf '{"variables":{"PATH":{"type":"exported","value":%s},"SHELL_SETTING":{"type":"exported","value":"%%s"}}}\n' "$setting"
    ;;
  *) exit 1 ;;
esac
`, bash, bashRoot, envRoot, bashRoot, quotedPath)
	bwrap := "#!" + bash + "\n" + `
[[ "$1:$2:$3" == '--args:3:--' ]] || exit 1
shift 3
mapfile -d '' -t options <&3
exec 3<&-
for ((i = 0; i < ${#options[@]}; i++)); do
  case "${options[i]}" in
    --bind|--ro-bind)
      if [[ "${options[i+2]}" == /work ]]; then work=${options[i+1]}; export KINDLING_TEST_WORK_MOUNT=${options[i]}; fi
      if [[ "${options[i+2]}" == /references/* ]]; then export KINDLING_TEST_REFERENCES="${KINDLING_TEST_REFERENCES:+$KINDLING_TEST_REFERENCES }${options[i]}:${options[i+1]}:${options[i+2]}"; fi
      if [[ "${options[i+2]}" == /scratch/* || "${options[i+2]}" == /sign-in/* ]]; then export KINDLING_TEST_MOUNTS="${KINDLING_TEST_MOUNTS:+$KINDLING_TEST_MOUNTS }${options[i]}:${options[i+2]}"; fi
      if [[ "${options[i+2]}" == /nix/store/* ]]; then export KINDLING_TEST_STORE_BINDS="${KINDLING_TEST_STORE_BINDS} ${options[i]}:${options[i+2]} "; fi
      ((i += 2)) ;;
    --setenv) export "${options[i+1]}=${options[i+2]}"; ((i += 2)) ;;
  esac
done
cd "$work" && exec "$@"
`
	for name, script := range map[string]string{"nix": nix, "bwrap": bwrap} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			return err
		}
	}
	return nil
}
