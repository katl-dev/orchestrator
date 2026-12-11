# Changes katl needs

seter is built in this repository. What `katl-dev/katl` changes so that seter can develop it, and what it removes once seter does, is a migration job on katl. This file records each such change in the change that creates the need, so the job starts from a complete list.

Paths are in `katl-dev/katl`.

## Before seter develops katl

| Change | Why |
| --- | --- |
| Add `.seter/target.toml` and the commands it names: the check with its report, the focused check, the context command and the gate wrappers | [The target contract](design/target-repository.md#the-file). katl's `scripts/check-fast` prints text and no command emits the check report |
| In `.seter/target.toml`, configure a CI gate that names `CI` on the default branch and `CI (release)` on release branches, with the `vmtest` label and the paths that select the affected VM suites, and a runner gate only for the targeted VM tests of changes to boot, installation, updates and disk layout, one per kernel flavour, marked `host`; mark the image-build gate and `journeys.build` `host` too, and leave the fast checks unmarked. Keep `vmtest-label.yml` | [Gates](design/target-repository.md#gates). katl's CI already runs the VM suites, so no runner repeats them. Image builds need the subordinate IDs, network and `NoNewPrivs` unset that no sandbox gives, and VM tests drive the system libvirt; they run as host units ([runner.md](design/runner.md#host-units)) |
| Set the development shell's variables as attributes of the shell instead of in its `shellHook` (`flake.nix`) | The runner reads a shell's exported variables and never runs its hook ([runner.md](design/runner.md#naming-the-environment)) |
| Remove from `AGENTS.md` the instructions to commit, push, label, call `katl-queue` and write `Fixes #N` ("Task and Delivery Workflow") | Every role reads the target's guidance, and the runner and control plane carry out those side effects ([delivery.md](design/delivery.md)) |
| Install the orchestrator and runner GitHub Apps, and add the ruleset that confines the runner App with Renovate, the release Apps and the kernel automation on its bypass list | [Repository settings](design/target-repository.md#repository-settings) |
| Name the milestone seter works as `scope.milestone` in `.seter/target.toml`, such as `v2026.12.0` or the `next-release` milestone of [#460](https://github.com/katl-dev/orchestrator/issues/460), and leave the release configuration out until seter is to cut releases | Without a named milestone seter admits every selected issue; with it and no release configuration seter works the milestone and cuts nothing ([releases.md](design/releases.md#working-a-named-milestone)) |
| Switch the `release` environment from a required reviewer to the App's deployment protection rule | The Release controller answers the environment, so a final needs no approval click ([releases.md](design/releases.md#answering-the-release-environment)) |
| Add the commands behind `journeys.build`, `journeys.up` and `journeys.clean` in `.seter/target.toml`, marked `build_host = true`, with `requires` naming the runner labels of a libvirt host. `build` writes the installer ISO and the `katlctl` and `katlc` the change builds (`katldev build iso`, `go build`) under the given output folder. `up` starts a world from those artifacts (`katldev world start --iso ... --nodes N`, then the install and `katldev world bootstrap` the setup asks for) and returns three positions: an operator position that runs the built `katlctl` and `katlc` with the world's `KATLCTL_CONFIG`, a world position over `katldev world add-node`, `start`, `stop`, `console`, `bootstrap` and `status`, and a root position over `katldev world ssh`; for `develop` it may also attach the given source to the nodes. `clean` runs `katldev world remove` for every world whose identifier is not live | [Journeys](design/target-repository.md#journeys) and [positions](design/journeys.md#positions). katldev's world is one per checkout today, and `up` runs from `trusted/main` for every journey |
| Let `katldev` keep a world's state in a directory it is given, the journey's `vm/<id>`, rather than in the checkout's `_build/katldev`, name its libvirt resources by that identifier, and let `clean` find a world's resources by its ownership metadata without the directory | Several journeys share one trusted checkout, and the disk reconcile releases an orphan whose directory may be gone ([runner.md](design/runner.md#worlds-on-the-host)) |
| Let `katldev` run without `sudo` as the runner's user with system libvirt access: a non-interactive `world nat` or a journey setup that does not need it, and a `world console` form that prints the serial log and returns | A host unit has no `sudo` and no terminal ([runner.md](design/runner.md#the-world-command)); `world nat` needs non-interactive `sudo` for iptables today |
| Set `journeys.passed_label = "journey: passed"` in `.seter/target.toml` while releases are cut by hand | `scripts/katl-release journeys` refuses a release with a merged `user-facing` pull request that lacks the label; the App writes it when a journey passes ([journeys.md](design/journeys.md#the-record)) |
| In `AGENTS.md` ("User-Journey Validation"), replace "whoever runs the journey records the commands and outcomes on the PR, then adds `journey: passed`" with the journey that seter runs and records | The App posts the record and the label ([journeys.md](design/journeys.md#the-record)) |

## Cleanups once seter develops katl

| Remove | Replaced by |
| --- | --- |
| `scripts/katl-queue`, `scripts/katl-issue`, and the queue watcher service and labels timer of the `katl-dev` Home Manager module | The `issues` package and the Merge controller |
| The issue and queue commands of `cmd/katl-queue`. Its CI upkeep (`prune-runs`, `ci-cost`, `cache`) moves to a command of katl's own first | The same. CI upkeep stays katl's ([issues.md](design/issues.md#ci-upkeep-stays-in-katl)) |
| The pull-request state labels (`automerge` and every `blocked/*`), the `Hold:` line convention, and the rules for stacks and auto-merge in `AGENTS.md` | Nothing: the Merge controller enqueues a checked head directly and keeps none of them ([control-plane.md](design/control-plane.md#the-merge-controller)). |
| `scripts/katl-release` and `cmd/katl-release` | The Release controller. The Cut release and Release workflows stay |
| `journeys.passed_label` in `.seter/target.toml`, once the Release controller cuts katl's releases and `scripts/katl-release journeys` is gone | The Release controller reads seter's own record of each journey |
| `katl-policy`, `policy.toml` and the spawn hook | Role templates and profiles |
| `scripts/codex-role` | The agent layer |
| The role files under `dev/agents/` | The role templates under `roles/` |
