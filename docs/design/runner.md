# Runner

Status: draft · Part of [seter](../north-star.md)

A runner is a node-level control loop on each local machine, like a kubelet: the orchestrator decides what should run, and the runner makes it so locally. It pulls work by lease, like a CI runner, so the orchestrator never needs to reach into a laptop.

**Registration.** On start the runner calls the orchestrator with its name, labels and slots, then heartbeats. Registration, heartbeats, lease requests and renewals all travel in one periodic sync ([deployment.md](deployment.md#transport-and-routes)). Example labels: `kvm`, `vmtest`, `mkosi`, `disk-large`, the runner's Nix system such as `system/x86_64-linux`, and one label per harness the runner is signed in to and holds at the pinned version, such as `codex` and `claude` ([Hermetic environment](#the-harness)). Slots replace `implementation_jobs = 7` per host.

**Slots and priority.** A runner advertises capacity by resource, like a kubelet's allocatable, never a team size. Each task kind requests resources; giving each role its own slots would leave review slots idle while implementation queues.

| Task kind | Requests | Worktree | Batchable |
| --- | --- | --- | --- |
| Implement, fix round, debug | `agent` for the model's turns and `build` for prepare and checks, each held only by the step that uses it ([Slots and leases](#slots-and-leases)); `vm` per VM while a development world is open ([The world command](#the-world-command)) | The work item's, read and write | No |
| Mechanical step | `agent` | The work item's | Steps of one plan as one job |
| Review, check, re-check | `agent` | Shared read-only worktree of the work item at the lease's start head | A stack's segments in one review |
| Journey | `vm` per VM, plus `agent` | The work item's, or the gate's | Failures of one gate run, judged together |
| Decision | `ask` | `trusted/main`, read-only | Yes, by kind |
| Groom, triage | `ask` | `trusted/main`, read-only | Already batched |
| Diagnosis | `ask` | `trusted/main`, read-only | No, the evidence belongs to one stop |

- `agent` is a harness session doing work; `build` is CPU-heavy work of the target's checks, gates and image builds; `vm` is KVM; `ask` is a short read-only attempt of one turn that needs no work item's worktree ([agent-layer.md](agent-layer.md#asks)), in its own larger pool so decisions never wait behind implementation.
- A slot is held only while a step that uses it runs, and a lease holds none ([Slots and leases](#slots-and-leases)). Waiting on CI, review or the queue holds nothing, so fewer slots carry today's throughput. Starting point: 4 `agent` slots across all runners.
- No preemption: a running attempt always finishes, and the round, compaction and spend limits keep attempts short. When a slot frees, it goes to the highest-ranked ready work in the work order ([control-plane.md](control-plane.md#the-work-order)). A P0 waits only until the next slot frees that no running job's next step needs, as [Slots and leases](#slots-and-leases) bounds it.
- An account or model with its own allowance is a quota held by the Budget controller, not a slot type.
- Running attempts at any moment = the smallest of free slots, ready work and what the budget allows.

**Leases.** The runner asks for work matching its labels and the admission rule of [Slots and leases](#slots-and-leases). The orchestrator grants an Attempt with a lease that the runner renews with each heartbeat. If renewals stop, the lease expires and the controller reschedules work within its allowance. An expired [diagnosis](issues.md#diagnosis) consumes its one grant.

**Local loop.** The runner reconciles its leases against the agent processes it runs, every few seconds and on every process event:

- Lease held, no process: start the job's next step once that step's slots are granted, or resume its session. The last step of a job releases the lease, because its slots were released when each step ended.
- Process running, lease lost: stop it and push what it has to its own attempt ref, which moves nothing anyone reads ([Pushes and fencing](#pushes-and-fencing)).
- Process ended: classify the exit (done, failed, compaction limit, spend limit, timeout) and report it. The orchestrator decides what runs next.
- Usage over the attempt's spend cap, read from the output stream: stop the process with reason spend limit.

**Attempts are finite.** Each attempt is one bounded agent loop with a fixed profile, brief and limits. It never waits, and no other agent re-briefs it.

- The runner enforces every limit by stopping the unit: the spend cap from priced usage, the runtime limit, and a compaction limit where the harness reports compactions ([agent-layer.md](agent-layer.md#limits)).
- An attempt that stops returns a handover, and one that a limit stops is asked for it in one short resumed turn where the harness can resume; otherwise the handover is built without a model call, from the round reports and, where the harness exposes it, the last compaction summary. The work an unfinished attempt wrote is kept on its attempt ref ([delivery.md](delivery.md#handing-over)).
- The orchestrator dispatches the next attempt per the WorkItem rules: the same session where it can be resumed, else a fresh one with the handover, then a stronger profile or a debugger, then triage.

This way spend goes on the work itself. What remains as overhead is each attempt's startup, files re-read by a fresh attempt, and attempts that fail; [budget.md](budget.md) measures that share. Its [proposed definitions](budget.md#startup-and-reload-tokens) measure startup, the context reloaded after a resume or a compaction, and failed attempts, and say why re-read files cannot be told apart from work.

**Running an attempt.**

1. Create or reuse the worktree for the WorkItem from the mirror. Review and check attempts use the clean, read-only checkout at their start head. The runner owns their lifecycle ([Disk lifecycle](#disk-lifecycle)).
2. Launch the worker through the adapter for the Attempt's profile: the adapter turns the role, brief and folders into a command, and the runner executes it in the sandbox ([agent-layer.md](agent-layer.md#interface)).
3. Send events, logs and usage to the orchestrator in batches; keep the session ID and transcript locally.
4. Push each passing round to the attempt ref and report its commit, so the control plane moves the PR's branch to it and the PR always holds enough to continue elsewhere ([Pushes and fencing](#pushes-and-fencing)).
5. Return the structured result and release the slot.

**Session affinity.** A harness that can resume keeps its session on the machine that ran it, so a fix round can resume only there. The scheduler prefers the runner that holds the session. If it is lost or busy past a short wait, the orchestrator starts a fresh attempt from the PR and the last result.

**The session wait.** The wait is set by priority in the target configuration's `[work]` table, as the grace period is, and counts from the moment the attempt is ready to be leased. Until it ends, only the runner that holds the session may take the attempt, and it takes it as a resume; after it, any runner may take it as a fresh attempt, the holder included. One rule covers a holder that is busy and one that is offline, because the control plane cannot tell a laptop that will wake in a minute from one that will not. Starting values: 15 minutes for plan work, and none for a P0, which resumes only when its holder has a free slot when it is placed and otherwise starts fresh on the first runner with one.

The 15 minutes come from what a resume saves and how long a slot takes to free. A resume skips the fresh attempt's startup and its rediscovery of the work, and its reload is mostly cache reads while the provider's cache entry lives, an hour for the entries the recorded streams write ([budget.md](budget.md#cache-writes-by-retention)). A held session waits for the next `agent` step on its runner to end ([Slots and leases](#slots-and-leases)), which with four slots is usually a fraction of one turn. A wait of a quarter of an hour covers that and keeps the session well inside the cache's life.

**What decides it.** For each fix attempt the control plane records whether it resumed or started fresh and, for one that resumed, how long it waited for its holder. Read together with the spend of resumed and fresh fix attempts by role and the fresh starts per PR ([budget.md](budget.md#measures)), they move the value: when resumed fix attempts cost no less than fresh ones, the wait buys nothing and drops to none; when a fifth or more of the attempts that waited the full time saw their holder free a slot within the following five minutes, the wait is lengthened by five minutes. A change is a change to configuration.

**Recovery.** Losing a runner loses its session, warm cache and uncommitted changes, whatever the orchestrator stores. The runner keeps that loss to one round:

- It pushes after each passing round, not only at the end, so a replacement starts from the branch the control plane moved to that round.
- After each round it sends the orchestrator the small files a replacement needs: the latest failure report, the last compaction summary and the hypotheses ruled out. They are a few KB each and live in the orchestrator's store with the attempt ([control-plane.md](control-plane.md#fields-and-where-they-live)). The runner also keeps them until the work item is released ([Disk lifecycle](#disk-lifecycle)).
- A lease that stops renewing gets a grace period by priority before reassignment: a few minutes for a P0, 30 to 60 minutes for plan work, set by priority in the same table. A laptop that sleeps and wakes inside the grace period resumes its own session.
- The scheduler avoids placing P0s on runners labelled `laptop`.
- After an orchestrator restart, runners report their running units and keep working; nothing restarts.

**Cache affinity.** A harness's prompt cache can be tied to the machine and working folder. Each runner starts all attempts of a role on a harness from one fixed folder and works in the worktree by absolute path. The scheduler places same-role attempts on the same runner within a few minutes when it can. This is a preference, never a reason to wait.

**Disk layout.** Worktrees belong to work items, not to slots or agents, and every worker starts from a fixed folder for its role.

```
~/.local/share/seter-runner/         # SETER_RUNNER_ROOT
├── mirror/target.git                # bare mirror of the target repository; every worktree comes from it
├── trusted/main/                    # read-only worktree at origin/main; the target's trusted commands run here
├── roles/<harness>/<role>/          # launch folder per harness and role; contents written by the adapter
├── sandbox-etc/                     # generated /etc files every sandbox mounts read-only
├── services/<attempt>/              # per-attempt services socket, bound at /run/seter while the unit runs
├── signin/<harness>/                # a harness's sign-in directory, shared by its attempts; bound only where the launch needs it
├── work/wi-<n>/                     # one per work item
│   ├── src/                         # git worktree on the branch
│   ├── cache/                       # the work item's private build cache, mounted in its sandboxes
│   ├── tmp/<attempt>/               # an attempt's scratch, its /tmp; removed when it ends
│   ├── job.json                     # current lease and job spec
│   ├── reports/                     # check results, failure reports, bundles
│   └── context-pack.json            # files, dependencies, commands for the worker
├── review/<n>-<sha>/                # shared read-only worktree per work item and head
├── vm/<id>/                         # a world's state, a journey's or a development world's: disks, sockets, keys; written only by its host units
├── env/<tree>                       # Nix profile per realised shell, a GC root for its environment output
└── state/runner.db                  # leases, attempts, work items held, session index, worktree index
~/.cache/seter-runner/<identity>/    # the target's shared build cache per environment identity (for katl: Go, mkosi, VM images); safe to delete
```

- Workers launch in `roles/<harness>/<role>/` with the worktree made available as an extra directory, so the launch folder and instructions match across attempts and the startup prefix is shared. Sessions collect per role, and a resume starts from the same folder.
- The runner owns the lifecycle: fetches the mirror, creates or rebuilds worktrees from the pushed branch, locks one active attempt per work item, releases everything a work item owns when it closes ([Disk lifecycle](#disk-lifecycle)), and runs the target's `journeys.clean` from `trusted/main` ([target-repository.md](target-repository.md#journeys)). Workers never create or delete worktrees.
- When the role instructions change on main, the runner has each adapter regenerate its role folders: one prefix rewrite per role, instead of every agent reading AGENTS.md and the 23 KB README.

**Supervision.** The runner is the `seter-runner` command, run by the user systemd unit `seter-runner.service` ([human-interface.md](human-interface.md#commands)). Each attempt runs as its own transient systemd unit, started with `systemd-run --user`, named `seter-attempt-<id>` and placed in `seter-attempt.slice` ([Where attempts run](#where-attempts-run)), not as a child of the runner. The unit belongs to systemd, so a runner restart or upgrade does not kill running agents.

- On start, the runner lists `seter-attempt-*` units and adopts them, then renews their leases before they expire.
- Output goes to files in the work item's `reports/` (the harness's raw stream and logs), not to a pipe, so the restarted runner picks up where it left off.
- Units carry resource limits (`CPUQuota`, `MemoryMax`, `TasksMax`) and a runtime limit, so one attempt cannot starve the machine or the other slots.
- Lingering is enabled for the runner's user, so units survive logout.

**Sandbox.** Inside the unit, the agent runs under `bwrap` in its own namespaces, so the boundary is enforced by the kernel, not by instructions or hooks. An attempt sees its worktree, its work item's own cache, its output and scratch folders, the commit's environment and its harness's sign-in, and nothing else of the machine; no credential that pushes or reaches the control plane is inside it. Each profile, where its network comes from and who may restrict that network are in [Sandboxes](#sandboxes). A target command that cannot run under `bwrap`, such as an image build or a VM test, runs as a host unit instead ([Host units](#host-units)).

Harness hooks may still block banned commands as a convenience where a harness has them; the sandbox is what makes the agent boundary hold even when an agent ignores its instructions, and it is the only enforcement the design relies on.

## Hermetic environment

Status: proposal

The requirement is decided ([north star](../north-star.md), principle 9); the mechanism below is proposed. Which mounts each sandbox profile holds beyond the environment, and how devices reach them, are in [Sandboxes](#sandboxes).

**Requirement.** A build or check gives the same result on every runner. The environment an attempt runs in is a function of the commit it works on and of nothing on the machine, so a check that passes on one runner and fails on another is a defect in the runner, never a fact about the change. What cannot be made a function of the commit (the kernel, the CPU, KVM) is recorded with every result so that a difference that follows it is attributed to the machine.

**What makes results differ, and what fixes each.**

| Source of difference | Fixed by |
| --- | --- |
| Tools and their versions | The environment comes from the target repository's development shell at the work item's commit, never from the host. The sandbox exposes only that shell's closure in the Nix store, and no host `PATH`, `/usr`, `/etc` or home directory |
| Environment variables | The process starts from an empty environment plus the shell's variables and a fixed set (below). Nothing of the runner's own environment is inherited |
| Paths | The worktree, output, scratch, cache and home are at the same fixed paths in every sandbox (below), so no output, log or prompt carries a runner's home directory |
| Network | Checks have none. What the commit's lock files declare is fetched by the target's `prepare` and `refresh` before each check, so a check never depends on what an agent fetched for itself |
| Caches | A cache is keyed by the environment's identity and seeded only from a cache of the same identity, so a cache can make a build faster but cannot change its result |
| User and host identity | A fixed user, uid, home and hostname inside the sandbox |
| The harness itself | Pinned by version in configuration and supplied by the runner's own Nix closure. A runner whose harness differs from the pin does not advertise that harness |
| The machine | Kernel, architecture, CPU, KVM and the runner's own version are recorded with each result |

| Considered | Outcome |
| --- | --- |
| A container image per target, pinned by digest | Rejected. It adds a registry and a second definition of the toolchain beside the flake both `katl-dev/katl` and this repository already have, and an attempt that needs a tool would have to build and publish an image. |
| The host's tools, with versions checked against a list | Rejected. It checks what it lists and nothing else, and a runner then differs from another in everything unlisted. |
| The target's Nix flake development shell, evaluated at the commit, its closure mounted read-only, its store path as the identity | Chosen. Nix gives a content-derived identity for a toolchain and builds it in its own sandbox, and the shell is the declaration the target already maintains. |

### Naming the environment

The target configuration names the shell, and the commit declares it ([target-repository.md](target-repository.md#the-file)):

```toml
[environment]
shell = "default"                       # devShells.<system>.<shell> of the flake at the repository root
systems = ["x86_64-linux"]              # Nix systems the shell is declared for; absent means every system
cache_variable = "KATL_DEV_CACHE"       # set to the fixed cache path below
paths = ["/dev/kvm"]                    # character devices the VM tooling needs; see Devices
```

- The flake is the one at the repository root, and `<system>` is the runner's Nix system (`nix config show system`). The runner advertises its system as a label, `system/<system>`, and the scheduler leases a work item only to a runner whose system is in `environment.systems`. Results of two systems never compare, because their store paths differ.
- The shell's variables are what the commit declares. A shell's `shellHook` is not run: the runner reads the shell's exported variables and never runs a script to enter it, so a target sets a variable as an attribute of the shell. A variable that only a hook sets is absent in every sandbox, on every runner alike.
- Every command of the target configuration runs in the shell of the commit it runs from, in a sandbox or as a host unit, so `journeys.up` and `journeys.clean` run in the shell of `trusted/main` ([target-repository.md](target-repository.md#how-a-command-runs)). A host unit takes its tools from that shell and reaches the host's services, which are facts of the machine ([Host units](#host-units)). An attempt and its checks share one environment, so the focused check an agent runs and the runner's check see the same tools.

### Realising the shell

The runner realises a shell in Prepare, in the reload after each finished turn, and for `trusted/main` when it moves. Each holds the `build` slot ([Slots and leases](#slots-and-leases)) and is bounded by `commands.timeout`.

1. **The source.** The runner gives Nix exactly the files the commit, or the round's commit to be, contains: in Prepare the commit itself; after a turn the tree of the worktree's tracked and untracked files that are not ignored, written through a temporary index, which is what the round would commit. Nix never sees ignored files, build outputs or caches in the worktree, so the identity is a function of a tree hash. The tree hash is the key of an evaluation cache in `runner.db`: a reload whose tree equals the last one evaluated reuses its result without calling Nix.
2. **Evaluate and build.** The runner calls Nix once per source with the shell's installable, `--no-update-lock-file` and the profile option that `nix develop` and `nix print-dev-env` share, pointed at `env/<tree>` under `SETER_RUNNER_ROOT`. Nix builds the shell's environment derivation, the modified copy of the shell that records the environment `stdenv` sets up, through the daemon, and the profile is a garbage-collection root for its output. `--no-update-lock-file` makes a missing or incomplete `flake.lock` an error, so an unlocked input is never resolved through the host's flake registry or the network's latest.
3. **The environment.** From the recorded output the runner takes the exported variables, drops those that describe the build rather than the shell (`HOME`, `TMPDIR` and its aliases, `NIX_BUILD_TOP`, `PWD`, `OLDPWD`, `SHLVL`, `TERM`, `SHELL`, `out`, `outputs`, `NIX_LOG_FD`, `builder`), and computes the closure of the output with `nix path-info --recursive`. The closure is what the sandbox mounts.

**The evaluation cache's key is the whole tree.** A reload whose tree changed but whose shell did not still calls Nix, because any tracked file may be one the flake reads. That costs one evaluation and no build: the environment output is already in the store. Each realisation records its duration, its `build` slot wait, whether the evaluation cache answered it, and whether the identity it produced equals the one before for that work item. The key narrows only when the share of a runner's `build` slot time spent on reloads that produced the identity they started from exceeds 10% over a week while the median `build` slot wait of that runner's checks exceeds one minute ([Slots and leases](#slots-and-leases)). A reload that finds `build` free delays nothing but its own turn, so the duration alone does not decide it; short of both, the whole tree is the key that cannot be wrong. Narrowed, the key is the hash of the files the target declares its shell's evaluation reads, a list of paths in the target configuration such as `flake.nix`, `flake.lock` and `nix/`, and the runner gives Nix a source holding those files alone. An evaluation that reads an undeclared file then fails at the runner rather than going stale, so the narrowing cannot change a result, and it costs the target a list to keep right.

**What the runner's Nix must be.** The machine's Nix configuration is the one host setting that reaches every result, so the runner checks it at start and does not advertise `agent` or `build` slots while it fails: the build sandbox is on (`sandbox = true`) and `accept-flake-config` is false, so a flake's `nixConfig` cannot add substituters, turn the sandbox off or set options on the runner's behalf, even where the runner's user is a trusted Nix user. No sandbox reaches the daemon, so the runner's own calls are the only ones that carry that trust. Substituters are the machine's and are trusted to return the path they are asked for; a substituted path is the same store path as a built one.

**Untrusted flakes.** A flake in a pull request is code an agent wrote. Flake evaluation is pure: it reads no host path outside the source and its locked inputs, no environment variable and no current time. It fetches only inputs the lock file names, checked against their hashes, and every build, including an import from a derivation, runs in the daemon's build sandbox. What the evaluation can cost is time and store space, both bounded by the timeout and the disk lifecycle. Its output is used only inside the work item's own sandboxes.

**Failures.** In Prepare at a commit the default branch already holds, a shell that does not evaluate or build is a defect of the target and not of the work item: the runner reports an environment error on its status, the attempt does not start and counts against no limit, and the control plane leases no work of that system until the default branch's shell realises. At a commit of the work item's own branch, or in a reload after a turn, the change broke its own environment: the runner reports it as it reports a command that could not run, with the last 40 lines of Nix's log ([target-repository.md](target-repository.md#how-a-command-runs)), to the agent through the [environment need](issues.md#the-environment-need) report when the turn asked for a reload and as the round's failure otherwise.

### Turning it into a sandbox

The environment is mounted, not copied, and nothing else of the host's software is visible.

- **The store.** The sandbox's `/nix/store` is an empty tmpfs onto which each path of the closure is bound read-only, one bind per path. The agent sandbox adds the closure of the harness (below). No other store path is visible, so a script that names a store path by its absolute path finds it only when the commit's closure holds it, and the daemon's socket and database are absent: no sandbox can build or add to the store.
- **Interpreter paths.** `/usr/bin/env` and `/bin/sh` are symlinks to the `env` and `bash` the shell's `PATH` provides, so scripts that name their interpreter by those paths run the commit's. A shell that provides neither fails at the runner, before any command runs.
- **Host files.** One CA bundle at `/etc/ssl/certs/ca-certificates.crt`, from the runner's own pinned closure and never from the host, in every sandbox, because some tools refuse to start without trust roots and a check that has no network cannot use them to change a result. A generated `/etc/passwd` and `/etc/group` holding only the fixed user, and `/etc/hostname`. A sandbox that has the network also gets a generated `/etc/resolv.conf` naming the DNS address its own network namespace forwards to the host's resolver ([Where the network comes from](#where-the-network-comes-from)), and the host's `/etc/hosts`; both choose where names resolve and cannot change an offline check. Nothing else under `/etc`.

**Fixed paths.** Every sandbox has the same layout, and the roles package renders these paths into the instructions ([roles.md](roles.md#what-code-derives-from-it)), so the role's attempts share them as a prefix. One package owns the constants, and both the runner's sandbox and the roles package import it, so a path is never spelled twice.

| Path | What | Access |
| --- | --- | --- |
| `/work` | The worktree: the work item's, the shared review worktree, or `trusted/main` for an `ask` | As the profile and the role's access say |
| `/launch` | The adapter's files for the attempt and the brief's material | Read-only |
| `/out` | The attempt's output folder, in the work item's `reports/` ([roles.md](roles.md#results-and-files)) | Read-write |
| `/requests` | The folders of the attempt's builds and gate runs, in the attempt's reports; present where the request command is served ([The request command](#the-request-command)) | Read-only |
| `/tmp` | The scratch folder: a directory of the unit on disk, not memory, removed when the unit stops | Read-write |
| `/cache` | The work item's cache, which `environment.cache_variable` names ([Disk lifecycle](#disk-lifecycle)) | Read-write; absent for an `ask` |
| `/home/agent` | `HOME`, empty for each unit except the harness's own session paths, which the adapter declares under it | Read-write |
| `/nix/store` | The closure | Read-only |

The working directory is `/work`, the user is `agent` with uid and gid 1000, and the hostname is `seter`.

**Fixed variables.** The environment is the shell's variables, then these, which override them: `HOME=/home/agent`, `USER` and `LOGNAME=agent`, `LANG=C.UTF-8`, `TZ=UTC`, `TMPDIR=/tmp`, `TERM=dumb`, `SSL_CERT_FILE` and `NIX_SSL_CERT_FILE` naming the CA bundle, `NIX_BUILD_TOP=/tmp` because Nix's compiler wrappers fail without it, and the target's `environment.cache_variable=/cache`. An agent sandbox then adds the adapter's `Launch.Env` ([agent-layer.md](agent-layer.md#interface)), and, where the request command is served, `SETER_REQUEST_WAIT`, the longest one of its calls waits ([The request command](#the-request-command)). Nothing else: no variable names a target's language or tool, so a setting such as Go's `GOTOOLCHAIN=local` is the target's to make in its shell.

### Identity and caches

**Identity.** An environment's identity is the store path of the shell's environment output. It covers every input of the shell, the system included, and it is what Nix already computes, so the runner derives no hash of its own. Every Attempt and every command run records it, together with the commit and the runner's version, which fixes the variables and paths above; two results compare only when all three match ([target-repository.md](target-repository.md#how-a-command-runs)).

**Caches by environment.** The shared cache root holds one cache per identity, `~/.cache/seter-runner/<identity>/`, written only by builds from `trusted/main` in that environment. A work item's cache is cloned from the shared cache of its own identity, or starts empty when there is none. It is never seeded from a cache of another identity, even the previous one, because the requirement must not rest on each tool keying its cache by its own version. The cost is a cold cache for the first work items after a toolchain update and for a pull request that changes the flake; it is measured as the cache hit share by identity age with the disk metrics ([Disk lifecycle](#disk-lifecycle)).

**Seeding across identities.** A target cannot declare a cache content-addressed, and no cache is seeded from another identity's. The measure that would change this is the cold-cache cost: for each identity, the `build` slot time of checks and gates run on a work item's cache seeded from an empty shared cache, less the same commands' median on a warm cache of the same identity, summed over its first week. While that sum over a month stays under 10% of the month's `build` slot time, a cold cache is cheaper than the rule that would avoid it. Above it, the form is a list in the target configuration of subdirectories of the cache whose tool keys every entry by a hash that includes the tool's own version, such as Go's build and module caches, and only those are seeded from the previous identity's shared cache; a subdirectory listed wrongly would let a cache change a result, which is why it is not taken on before the cost is shown.

**Roots.** Each `env/<tree>` profile is owned by the work items and caches that use it, and the disk reconcile removes a root whose owners are gone. The runner never runs a store-wide garbage collection, because the store is the machine's and other users' roots live in it; collection is the machine's Nix configuration (`min-free`, a timer), and a collected path is rebuilt or substituted at the next realisation, at the same store path.

### The harness

The harness runs in the agent sandbox, beside the commit's tools but not from them.

- **Supplied by the runner, not the target.** Which harness runs is the orchestrator's choice of profile, so a pull request must not change it, and a target names no harness ([target-repository.md](target-repository.md#requirement)). Each harness is a Nix package pinned by this repository's `flake.lock`, part of the runner's closure, and launched by its absolute store path. The commit's `PATH` does not contain it, so an agent's tools stay the commit's.
- **Pinned in configuration.** The agent layer's configuration names a version per harness ([agent-layer.md](agent-layer.md#configuration)). At start the runner asks each adapter for its harness's version, which the adapter reads by a probe it owns run in a sandbox with no network and no sign-in, and advertises a harness's label only when the probe's version equals the pin. A mismatch is reported in the runner's status. Updating a harness is therefore a change to the lock and the pin, and a runner rollout.
- **No self-update.** The harness's store path is read-only and the adapter turns off its update check, so a harness cannot change between two attempts on one runner.
- **Recorded.** Every Attempt records the harness's store path and version with the environment's identity. A check runs no harness, so a check report does not.

### What stays with the machine

The kernel, the CPU and KVM belong to the machine, so VM tests and journeys are hermetic in their user space only, and timing depends on cores and load, which tests must not depend on. The runner sends a machine record at registration and whenever it changes: its name and version, its Nix version, its Nix system, the kernel release (`uname -r`), the CPU model, the core count, whether `/dev/kvm` is usable, and the filesystem of its cache root. Each result carries the digest of the record in force, and the control plane keeps every record by digest, so a result names its machine without repeating it. When two results of one commit, environment identity and runner version differ, the machine records are what the difference is attributed to; if they match too, it is a defect in the runner or a test that is not deterministic, and neither is evidence about the change.

### The test that holds it

`TestSandboxHidesHost`, in the runner's sandbox package and run by `scripts/check`, fails when a host tool or variable reaches a sandbox. It needs no network, no harness and no Nix daemon: it builds an environment from store paths already visible to it, and it fails, never skips, when it cannot start a sandbox, so a check environment that cannot nest user namespaces is found rather than hidden. Before starting the box it sets a canary variable in its own process environment and puts a canary executable in a temporary directory on its own `PATH`. Inside the box it runs a probe, the shell's `env` and a short `sh` script, and asserts:

- the environment inside equals exactly the shell's variables plus the fixed set, so the canary variable, the host's `PATH` and any other inherited variable fail it;
- the canary executable is not found, and `/usr`, the test's temporary directory and the host's home are absent;
- a store path that is visible to the test but left out of the closure is absent inside;
- the working directory, `HOME`, user, uid and hostname are the fixed ones.

It rejects an implementation that starts from the runner's environment and overrides some variables, one that leaves the command's environment unset and so inherits it, and one that binds the whole store or `/usr`. A second test covers realisation from the caller's side: given a recorded environment output, the variables dropped are exactly the build-only list and a shell without `PATH`, `env` or `bash` is refused.

## Disk lifecycle

Status: proposal

**Requirement.** A runner's disk use stays bounded without anyone cleaning up after it. Every byte the runner or an attempt writes has an owner with a release condition, and a runner that has run for months holds what its live work needs, its caches up to their limit, and nothing else.

**Evidence.** On the agent team's host, 264 worktrees held 523G. 298G of that was gate builds, each worktree's starting from an empty mkosi cache. Another 40G was Go caches duplicated per worktree. Logs, scratch files and abandoned directories also collected under `~/.local/state/katl-dev`. Nothing owned removal, so removal happened only when someone noticed the disk filling.

**Ownership is derived from the layout.** Every directory under `SETER_RUNNER_ROOT` maps to one record in `runner.db`: `work/wi-<n>` to the runner's row for that WorkItem ([Work items the runner holds](#work-items-the-runner-holds)), `review/<n>-<sha>` to the same work item's row with the checked-out head in the name, `vm/<id>` to a world, and the caches to their environment identity. The runner does not keep a separate list of things to delete. A reconcile pass compares the directories with the live records and removes every directory whose owner is gone through the one remover ([Removing a tree](#removing-a-tree)), so a crash between creating a directory and recording it leaves an orphan the next pass finds. The same pass covers what lives outside the filesystem but follows the same owner: libvirt domains, networks and volumes created for a work item are released through the target's `journeys.clean` from `trusted/main`, given the identifiers still live ([target-repository.md](target-repository.md#journeys)).

**Release conditions.**

| Owner | Released when | Kept until then |
| --- | --- | --- |
| Work item | It closes, which the runner learns from the sync answer, and the control plane has acknowledged every result of its attempts, which the runner learns from `runner.db` holding no attempt of it ([Work items the runner holds](#work-items-the-runner-holds)); a runner reports a commit only after pushing it to its attempt ref ([Pushes and fencing](#pushes-and-fencing)) | Worktree, reports, build outputs, its cache |
| Review worktree | The runner prepares a review of another head of the item and no live review or check lease names this head, or the item is released | Everything |
| Attempt reports | They reach the orchestrator, and the work item closes | Raw stream and logs in `reports/` |
| Attempt scratch | The attempt's unit stops | Nothing: the sandbox's `/tmp` is private to the unit |
| World (`vm/<id>`, the unit `seter-vm-<id>`) | Its owner is gone: a journey has passed, or failed and its judge's attempt has ended or the world hold has passed; a development world's attempt has stopped or closed it. Then `journeys.clean` has run with the identifier no longer live, and the runner has stopped the unit ([Worlds on the host](#worlds-on-the-host)) | The VMs and their state |
| Cache | It is the least recently used and the cache is over its limit, or its environment identity is no longer in use | Everything; deleting a cache never changes a result |
| Environment root (`env/<tree>`) | No work item, review worktree, world or cache uses its environment, and the usage probe has a newer usable environment or cannot use this one | The profile and its links keep the store paths rooted ([Hermetic environment](#identity-and-caches)) |

When an upgrade introduces environment-use records, each held work item retains the runner's existing environment roots until the item is forgotten. The earlier records cannot identify every tree an item used across its rounds.

**Disk pressure.** The runner reports free space and usage per owner in its heartbeat. Below a low watermark it stops advertising `mkosi` and `vm` capacity, so no new large work lands on it, and evicts in this order: caches by least recent use, review worktrees, then build outputs (`_build`) of work items with no running attempt. It never deletes a work item's worktree while the item is open. The source is small, and a worktree with unpushed commits would lose work. If the runner is still below the watermark after eviction, it reports `disk-pressure` and the orchestrator stops leasing to it.

**The values.** Both are set in each runner's configuration, as shares of the filesystem that holds `SETER_RUNNER_ROOT` and the cache root:

| Value | Starting value | Read as |
| --- | --- | --- |
| Cache limit | 20% of the filesystem's size | The shared caches of all identities together, each counted by the blocks it allocates. A reflinked block shared by two caches is counted in both, so the count errs high |
| Low watermark | 10% of the filesystem's size free | Free space as the filesystem reports it (`statfs`), which counts shared blocks once |
| Eviction target | 15% free | Eviction, once started, continues until free space reaches it, so the runner does not evict one cache per pass at the edge |

They are per runner because runners differ: a laptop's disk is a few hundred gigabytes shared with its user, a workstation's several terabytes. They are shares because one share fits both, and because the filesystem holds what its user and other programs write, which the runner neither owns nor counts. A share of the filesystem rather than of the runner's own use is what keeps the machine usable: free space is what fails a build or the user's work, whoever filled it. An operator sets other shares for a machine whose disk is the runner's alone.

**What decides them.** The cache limit is too low when a cache is evicted while its identity is in use, so that a later work item of that identity starts from an empty cache, which the cache hit share by identity age shows as a drop for identities still current. The watermark is too low when a build fails for lack of space before `disk-pressure` is reported, and too high when `disk-pressure` stops leases on a runner whose builds would have fitted. Each is counted per runner with the disk metrics below.

**Caches are shared by cloning.** The target repository owns how its tools share and clone build data (katl-dev/katl#1486). The runner points that tooling at one cache root through the single variable the repository names in its target configuration, `environment.cache_variable` (`KATL_DEV_CACHE` for katl; [target-repository.md](target-repository.md#the-file)). Agent-written code must not write a cache that trusted builds later read ([Checks run in their own sandbox](#checks-run-in-their-own-sandbox)), so each work item gets its own cache, mounted at `/cache` and seeded from the shared cache of its environment identity ([Hermetic environment](#identity-and-caches)) by a reflink clone where the filesystem supports it. Only builds from `trusted/main` write the shared cache. On btrfs, XFS or ZFS the seed costs no space until a build changes it. Elsewhere the work item starts empty, as it does today. `SETER_RUNNER_ROOT` and the cache root must be on one filesystem for clones to work. The runner checks this at start and reports a runner that cannot clone, rather than refusing to run.

**Measured, not assumed.** Usage per owner kind and the count of orphans found are recorded with the runner's metrics ([budget.md](budget.md)). An orphan means some path writes outside its owner, which is a defect to root-cause, not a routine sweep result.

### Removing a tree

**Requirement.** Whatever the runner, an attempt, a check or a host unit wrote, the runner can remove when its owner releases it, and a tree it cannot remove costs the runner some disk and a report, never a failed unit on the host. The trees are not tidy: Go's module cache, a copy out of the Nix store and an extracted image tree hold directories of mode `555`; an image build under the runner user's subordinate IDs, as katl's `scripts/mkosi-userns` runs it, leaves files and directories owned by mapped IDs; a world's state can hold files a hypervisor service owns.

**Evidence.** katl's development module expired its evidence store with a generic age rule of `systemd-tmpfiles`. One entry held a directory of mode `555`, the top of an extracted image tree, which `systemd-tmpfiles --clean` cannot change, so the clean failed the day the entry aged out, and the failed user unit failed the host's NixOS activation (katl-dev/katl#1556). katl's own removal (`internal/devclean/remove.go`) already removed such trees; expiry did not go through it.

**One remover.** Every removal of a directory under `SETER_RUNNER_ROOT`, the shared cache root or the runner's runtime directory goes through one function of the runner, the remover, and nothing else in the runner removes a directory. The runner installs no `systemd-tmpfiles` rule, timer or other age-based tool for its trees, and does not leave a tree for systemd to remove: a host unit's `XDG_RUNTIME_DIR` is a directory the runner creates under its own runtime directory and removes when the unit stops, not a unit's `RuntimeDirectory=`. What decides that a tree goes is its owner's release condition ([Release conditions](#disk-lifecycle)), never its age.

**What it does with a tree.**

1. **Refuse what is not the runner's.** The path is clean, absolute and below one of the runner's roots, or the remover refuses it. A path that does not exist is already removed. The only non-directory entries the remover accepts are a Nix profile's symlinks directly under `env/`, which it unlinks without following them.
2. **Move it to the trash.** The remover renames the tree into the trash of its root, `trash/` under `SETER_RUNNER_ROOT`, `.trash/` under the shared cache root, or `trash/` under the runner's runtime directory, under a name that keeps its kind and name, such as `wi-412-<random>`. The rename is atomic and needs write access only to the tree's top directory, which the runner created and gives owner access first. From then the owner's path is free, so a reopened work item or a rebuilt worktree never meets a half-removed tree, and the owner's record can go. Everything in a trash belongs to the remover, needs no record and is drained by the next step. A rename that fails, such as across a bind mount, leaves the tree in place to be removed there.
3. **Remove it as the runner user.** A walk that never follows a symbolic link and never crosses onto another filesystem: it gives each directory the runner user owns mode `0700` before reading it, then unlinks its entries and the directory. Unlinking a file needs only its directory, so files of any mode and owner go once their directory is the runner's. A Nix profile under `env/` is links, so the store paths it roots are never touched.
4. **Remove what remains inside the subordinate IDs.** When entries remain and the runner user has subordinate ID ranges, the remover runs the same walk again in a child process inside a user namespace. The namespace maps the runner user to root and brings the first subordinate UID and GID ranges into the namespace through the host's setuid `newuidmap` and `newgidmap` from the host-tool directories of the runner's configuration ([Host units](#host-units)). There the mapped root may change the mode of and unlink entries owned by any mapped ID, which is what an image build left. Entries owned by an unmapped ID, such as a hypervisor service's user, remain.
5. **Judge by the filesystem.** The removal succeeded when the tree is gone, whatever either walk reported.

Before step 3 the remover reads the host's mount table and refuses a tree that holds a mount point, because removing below it would remove the mounted filesystem's contents; nothing the runner starts should leave a mount behind, so such a tree is reported as a failure. Each tree's removal has a timeout, and one that runs out resumes on the next pass, since what it removed stays removed. Removal runs off the sync loop, so a large tree never delays a heartbeat or a lease.

**When a tree will not go.** The remover records the tree's path, up to five of the innermost entries still present and the first error, and carries on with the next tree and with every other release; a failure on one tree never stops another job's clean-up, the release of another owner or a unit's stop, and no unit's `ExecStop` or exit status depends on it. The runner retries the tree on later reconcile passes with capped exponential backoff, from one pass up to six hours. While it stays, the runner's status carries a `removal-failed` condition naming each such path and reason, the metrics count it, and its bytes are counted as the trash's in the usage per owner kind, so disk pressure acts on it as on anything else ([Disk lifecycle](#disk-lifecycle)). The runner service never exits or fails for it. The operator settles what the runner cannot, such as unmounting a leftover mount or removing a file another user owns, and the next pass finds the tree gone and clears the condition.

**What it removes.** The table holds every kind of directory the runner writes, and a change that adds one adds its row here: its owner and what triggers removal. Every row is removed through the remover.

| Directory | Owner | Removed when |
| --- | --- | --- |
| `work/wi-<n>/` with its worktree, `cache/`, `home/`, `reports/` and build outputs | The work item's row in `runner.db` ([Work items the runner holds](#work-items-the-runner-holds)) | The item is released; build outputs alone under disk pressure; a worktree that is not linked to the mirror or whose creation did not finish is replaced, and the mirror's worktree registrations are pruned after it |
| `work/wi-<n>/tmp/<attempt>/` | The attempt's unit | The unit stops |
| `review/<n>-<sha>/` | The work item's row in `runner.db` and the checkout's head | The runner prepares a review of another head of the item and no live review or check lease names this head, or the item is released, or disk pressure |
| `vm/<id>/` with its `home/` | The world ([Worlds on the host](#worlds-on-the-host)) | `journeys.clean` has released the identifier and the unit has stopped |
| A host unit's runtime directory | The unit | The unit stops |
| `env/<tree>` and its profile links | The work items and caches of its environment, and the usage probe for the newest usable one | No work item or cache uses it and the probe has a newer usable environment or cannot use this one |
| `env/.index-*`, `env/.src-*`, `env/.archive-*` and `mirror/target.git.partial` | The step that made it | The step ends, and any found while no such step runs |
| `env/.candidate-*/` | One delivery check or flake rerun | The step ends, or startup has stopped its Fetch and Check units. Git prunes the registration after the checkout is released |
| `~/.cache/seter-runner/<identity>/` | Its environment identity | Least recent use over the cache limit, or the identity is no longer in use |
| `mirror/target.git`, `trusted/main/`, `trusted/home/`, `roles/<harness>/<role>/`, `sandbox-etc/` | The runner | Rebuilt in place when its source changes or it is found damaged; a role folder whose role or harness is gone |
| `signin/<harness>/`, `state/` | The operator | Never by the runner |
| `trash/`, `.trash/` | The remover | Drained on every pass |

| Considered | Outcome |
| --- | --- |
| A `systemd-tmpfiles` age rule or a timer over the runner's roots | Rejected. It removes by age rather than by owner, cannot change a mode or enter the subordinate IDs, and its failure is a failed unit on the host, the failure of katl-dev/katl#1556. |
| `os.RemoveAll` at each site, as each needs it | Rejected. It cannot empty a directory of mode `555`, and a second site that removes would be a second owner of the same rule. |
| Removing as root, through `sudo` or a system unit | Rejected. Every machine would need root setup for the runner, and the subordinate IDs reach everything an unprivileged image build writes. |
| One remover in the runner that moves a tree to a trash, makes it writable, enters the subordinate IDs for what remains, and reports what it cannot remove | Chosen. |

### Work items the runner holds

**Requirement.** The reconcile pass tells three things apart: a work item that has closed, whose directory it removes; an open item that is idle between attempts, whose directory it keeps; and a directory no record owns, which it removes as an orphan. Attempt rows cannot carry this, because an attempt's row leaves `runner.db` when its result is acknowledged, so between attempts nothing else on the runner stands for the item, and only the control plane knows whether the item has closed.

**The record.** `runner.db` keeps one row per work item the runner holds a directory for, keyed by the lease's `work_item`, with a released mark.

- **Written** when the runner receives a lease that names a work item, in the transaction that records the attempt, and before it creates `work/wi-<n>` or a review checkout. A repeat for a recorded item is a no-op. Receiving a lease clears the released mark, so an item reopened after it closed is kept again.
- **Reported** in every sync: the request lists every work item `runner.db` records, and the answer names those that are released ([control-plane.md](control-plane.md#work-items-a-runner-holds)). The runner sets the released mark on each named row in the transaction that takes in the answer.
- **Removed** by the reconcile pass after it has removed `work/wi-<n>`, including the item's cache, and its review checkouts through the remover and pruned their mirror registrations ([Removing a tree](#removing-a-tree)). A crash in between leaves the row, and the next pass removes what is left and then removes the row. Once the row is gone the runner no longer reports the item.

**The pass.** It reads `runner.db` and the directories, and nothing else:

| Directory and record | Pass |
| --- | --- |
| `work/wi-<n>` or `review/<n>-<sha>` with no row | An orphan: removed and counted with the orphans. Nothing creates the directory before writing its row |
| A row with the released mark and no attempt row | Closed, and every result acknowledged: the work directory, its cache, the review checkouts and then the row are removed |
| A row without the released mark, or with an attempt row | Open, idle or at work, or not yet answered for: its work directory and review checkouts are kept |

A row the control plane has not yet answered for, as before the first sync after the runner starts, has no released mark and is kept, so the runner removes nothing on a guess. An attempt row outranks the mark, so a result not yet acknowledged, or a lease granted after the answer, keeps the directory. A wrong release costs little: between attempts every commit an attempt made is on its attempt ref or the branch ([Pushes and fencing](#pushes-and-fencing)), and the next lease rebuilds the worktree from the pushed branch, so what it loses is the build outputs and the item's cache.

**A runner that missed the close.** The control plane answers the list the runner sends rather than announcing a change, so a runner that was offline or restarting when an item closed hears it in its next sync, and the control plane records nothing about which runner holds which item.

| Considered | Outcome |
| --- | --- |
| Each sync lists the work items the runner holds, and the answer names those released | Chosen, for the reasons above |
| The answer carries an unprompted `released` list when an item closes | Rejected. A runner that is offline at that moment misses it unless the list is repeated, and repeating it until every runner has heard means tracking which runners hold each item, which the chosen form gets from the request |
| The runner reads the issue's state from GitHub | Rejected. It gives the runner a GitHub read dependency and a credential to hold for it. The control plane knows the [phase](control-plane.md#phase), including whether a merged report still needs grooming |
| Release the directory when the item's last attempt row is acknowledged | Rejected. It removes an open item's worktree, build outputs and cache between attempts, so each fix round on katl starts its image builds and gates cold, the cost the evidence above measured |

The runner's side depends only on the answer's form, so it is built and tested against a fake control plane that names released items. The control plane can give the real answer once WorkItems have a phase.

## Pushes and fencing

Status: proposal

This section rests on the attempt records of [control-plane.md](control-plane.md#attempts-and-leases), which supply the generations and the fence on results.

**Requirement.** Only a WorkItem's current lease changes what its pull request shows, whatever any runner's clock says. A runner that lost its lease keeps its work, and that work changes nothing anyone reads. No credential a runner holds can write the default branch, a release branch, a tag or a WorkItem's branch. The control plane can tell, from what it recorded, which heads a runner produced under a lease, because the delivery design admits a head's diff and CI logs only then ([delivery.md](delivery.md#what-a-model-may-read)).

**Generations.** A lease's generation is its attempt's: one more than the highest the store holds for the item, given in the transaction that grants the lease ([control-plane.md](control-plane.md#attempts-and-leases)). The runner receives the attempt ID and the generation with the lease and reports both in every sync. Nothing pushes without a lease, so a job that writes the branch without a model, such as a clean rebase, is leased like an attempt and gets a record with no usage, whose role counts toward no attempt limit.

**Attempt refs.** Each lease has one ref, `refs/katl/attempts/<issue>/<attempt ID>`. It lies outside `refs/heads` and `refs/tags`, so it is no branch, opens no pull request and starts no workflow. It is named by the attempt ID, which is random, so a store restored from backup that gives a generation out again names no ref an earlier lease created. A runner pushes only to the refs of attempts it was granted, and it may do so at any time, including after it lost the lease: that is where a late runner's work lands. The first push creates the ref and fails if it exists. Later pushes use `--force-with-lease` against the commit the runner last pushed there, so a passing round or a salvage replaces the ref's value. A repeat is detected by the ref already holding the commit, which makes it a no-op. A ref is a copy for salvage and never state: one that is deleted or overwritten changes no record.

**The push rule.** The runner numbers each attempt's pushes from 1 and keeps the count in `runner.db`. It pushes, and only after GitHub accepted the push does it report the attempt, the push's number, the commit, the head that commit replaces (the head its lease started from, or its own commit the branch was last moved to) and whether it is a passing round or a salvage. The report rides in every sync until acknowledged. The worker that reconciles the item, which the work queue hands its key alone ([control-plane.md](control-plane.md#attempts-and-leases)), then:

1. Records the push in the store, keyed by the attempt and the number, so the store names a commit before any branch shows it. A report whose key has a recorded outcome is a repeat and goes to step 4. A recorded push whose move is still pending resumes at step 2.
2. For a passing round whose attempt is `open`, the latest among the item's attempts whose roles write the branch, and whose push number is higher than every other push number recorded for that attempt, moves the branch in one GraphQL `updateRefs` call. The expected value is the replaced head. When the attempt checks out a commit of the default branch, the first move instead expects the WorkItem branch value observed at dispatch, all zeros when the branch was absent. The new value is the commit, and the update may be a non-fast-forward, as a rebase needs. A branch already at the commit is a repeat and counts as moved. A successful response also records the push as moved.
3. Otherwise moves nothing. The commit is the salvage copy.
4. Once the outcome is recorded with the push, acknowledges the report, saying whether the branch moved, which tells the runner the head its next round replaces.

A rebase pushed after its fixer failed is reported as a passing round with no check environment. The branch move lets CI start the ordinary fix round if its checks fail.

After any `updateRefs` error or lost response, the worker reads the branch again. Only that read determines the outcome. The error's message and type play no part. A stale `beforeOid` and an exact repeat of a completed move returned the same generic error in the [GitHub refs spike](../spikes/188-runner-kernel-and-github-refs.md).

- A branch at the commit counts as moved.
- A branch still at the expected head permits retrying the same move. The worker records the move as pending and requeues with capped exponential backoff and jitter, freeing the worker during the delay. Each pass reads the branch again before retrying and checks that the attempt is still `open` and the latest among those whose roles write the branch. If either eligibility check fails, the worker stops retrying and goes to step 3. Each pass holds the item's key exclusively.
- Any other value is a failed compare. An absent branch matches the expected head when the expected value is all zeros and counts as a failed compare when a head was expected.

If the read fails, the outcome remains pending. The worker requeues with the same backoff to read again and leaves both the branch and the compare outcome as they are.

Whether an attempt is `open` is the control plane's decision on its own clock, made when it expires the lease; the runner's view of its lease never enters the rule. Because one worker at a time reconciles an item, records its pushes and moves its branch, a move never interleaves with an expiry or a grant for the same item, and the expected head stops any writer the store does not know of. A report for an attempt the store does not hold, as after a restore from an older backup, is acknowledged, recorded nowhere and moves nothing, and the sync answer tells the runner to stop that attempt.

Only the branch read establishes a failed compare. This can happen when an account with the confinement ruleset's bypass, in practice the maintainer, changes the branch, when a runner token changes it while the ruleset has a gap, or when a restored store expects a head older than the branch's. The control plane does not retry: it tells the runner to stop the attempt, settles the result that follows as `fenced`, and the next attempt starts from the new head with the stopped attempt's commit applied. A maintainer who pushes to a branch under work costs that attempt.

**Approved [nits](delivery.md#nits).** The nit edit and any restoration use the push rule above. Keep the approved starting commit on an attempt ref if a rebase has yet to reach the branch. A restore lease checks out that saved commit by hash and reports it unchanged, replacing only the failed nit head. The control plane moves the branch. A failed compare never applies either change on top of a different head.

**Salvage.** Except for nit edits and restorations, the next attempt applies, uncommitted, the latest push recorded for the latest of the item's attempts that write the branch, when the branch does not already contain it ([delivery.md](delivery.md#handing-over)). It is taken from the store and fetched by its hash, never from whatever the ref holds now, so a ref overwritten later does not change what the next attempt receives. Earlier attempts' refs stay until the item closes but are not applied. When the item is closed and none of its attempts is `open` or `ended`, the control plane deletes every ref under `refs/katl/attempts/<issue>/`, and it deletes them again after a late runner's report for the closed item, which may have pushed one anew. Deleting a ref that is already gone is a no-op, so a repeat costs nothing. No runner needs a ref after that: a result for a settled attempt is acknowledged and never applied.

**The push token.** Two GitHub Apps are installed on the target repository, and the control plane holds both private keys:

| App | Permissions | Used by |
| --- | --- | --- |
| Orchestrator | Issues, pull requests, contents, checks and the rest of what the controllers do | The control plane, which moves branches and merges |
| Runner | Contents write and metadata read, nothing else | Runners, for pushes to attempt refs |

The control plane mints a runner App installation token narrowed to the target repository and to contents write, and hands it to a runner in a sync answer when the runner reports something to push, with its time left as a duration, as for a lease. A runner holds at most one, asks for the next before it runs out, and keeps it in memory: never on disk, never in the mirror's configuration and never in a sandbox, and it hands it to `git` for one push through a credential helper. A push that GitHub rejects for an expired token waits for the next sync. The token is not bound to a lease, because GitHub cannot bind it to anything narrower than the App and the repository, and a runner that lost its lease needs it to push its salvage. What confines it is the confinement ruleset.

**Protecting branches and tags.** The target repository carries these rulesets, which the maintainer creates once:

- *Confinement*: two rulesets, because a ruleset targets either branches or tags. One covers every branch and the other every tag (`~ALL`, nothing excluded), and each restricts creation, update and deletion. Their bypass list holds the orchestrator App, the repository administrator role, any other automation that writes branches or tags, and, where a branch requires a merge queue, GitHub's merge queue App. It never holds the runner App. A runner token can then write only refs outside `refs/heads` and `refs/tags`.
- *The default and release branches*: a pull request with the required checks, no force push and no deletion, as the target repository already requires. The orchestrator App is not on its bypass list either, so the control plane, too, changes them only by merging a pull request that passed.

**The merge queue's branches.** GitHub's merge queue tests each group on a branch it creates itself, `gh-readonly-queue/<base branch>/…`, and deletes it when the group is done. A branch ruleset that restricts creation of every branch covers those branches too, and the queue then cannot build its groups unless GitHub's merge queue App is on the ruleset's bypass list. GitHub's documentation does not state this; users of the queue report it, and report that the App is offered in the bypass picker only once a branch requires a merge queue ([community discussion 167530](https://github.com/orgs/community/discussions/167530), [github/docs#45334](https://github.com/github/docs/issues/45334), read 11 December 2026). Excluding `refs/heads/gh-readonly-queue/**` from the branch ruleset would also let the queue work, but it would let a runner token create, move and delete the branches the queue tests, and whether the queue then merges the commit it tested or whatever its branch holds is not established. The merge queue App's bypass needs neither answer, so it is the requirement, and an exclusion shows as a gap like any other.

**Checking the settings.** The control plane reads the target repository's rulesets, and whether its immutable releases are enabled, at start and on every resync ([target-repository.md](target-repository.md#repository-settings)). It finds a gap when no ruleset in `active` enforcement covers every branch, or every tag, with creation, update and deletion restricted and nothing excluded; when such a ruleset's bypass list names the runner App or cannot be read; or when immutable releases are off. A gap is a warning, not a stop. The control plane's status and `seter status` show each gap, naming the ruleset or setting and what it leaves open, and the maintainer is notified when the set of gaps changes, so a gap that persists notifies once ([human-interface.md](human-interface.md)). The warning clears at the first read that finds no gap. A read that fails is retried at the next resync and changes neither the warning nor any token.

**No repository setting withholds a runner token.** The control plane mints one for a runner that authenticates with a runner token the operator has not revoked and reports something to push, as above, whatever the settings read. A gap changes what that token could reach from a compromised runner host, not whether work runs. Such a host already holds its harness sign-ins and its own runner token, and under katl's agent team it held the maintainer's own GitHub token, which reaches everything a gap leaves open and more. Without confinement, a runner token can also create, move and delete branches and tags that no other ruleset protects. A WorkItem's branch moved that way fails the next compare and costs an attempt, and its head is not admitted, because the store records no runner push of it under a lease (Which account pushed a head, below). The default and release branches keep their own ruleset, and the target's release tags keep the rulesets the target gives them. Withholding tokens would stop every round of every item until the maintainer changes a setting, to narrow the reach of a host that is not known to be compromised. The maintainer, warned, fixes the setting, or revokes the runner token of a host they distrust ([deployment.md](deployment.md#transport-and-routes)).

**What the runner token can still do.** Contents write cannot be narrowed further. Beyond attempt refs it can edit draft or mutable releases, send a repository dispatch event and overwrite another lease's attempt ref. The target-repository contract ([target-repository.md](target-repository.md#repository-settings)) therefore requires immutable releases, a digest check before a draft is published, and no workflow that publishes or acts with authority on `repository_dispatch`. An overwritten attempt ref changes no record, so it can spoil a salvage copy and admit nothing. The token never enters the sandbox, so reaching it takes a compromised runner host, which also holds that runner's harness sign-ins; it is the host's trust, not the agent's.

**Which account pushed a head.** The admission rule's case "a runner pushed the head under a lease" is read from the store, not from GitHub's record of the pusher: a head is a runner's when its hash is the commit of a push the store records for an attempt. The commit reached that record through the runner's authenticated sync ([deployment.md](deployment.md#transport-and-routes)), and its hash names its content, so the rule needs no runner identity on GitHub and no attempt ref's current value. The control plane uses its record of [GitHub's repository activity](delivery.md#head-attribution) to admit a head whose commit the maintainer pushed, or one the App moved the branch to after the last backup. That record attributes the commit, never only the latest move. The App moves a WorkItem's branch only to a runner's push under a lease. Where no record attributes the commit, the head is not admitted, as the rule fails closed.

**Two runners, one branch.** Runner A holds generation 4 of item *n* and its laptop sleeps.

1. The grace period passes on the control plane's clock. The control plane marks attempt 4 `expired`, grants generation 5 with the branch's head *H* as its start, and the lease goes to runner B.
2. B pushes its attempt ref and reports push 1, a passing round replacing *H*. Attempt 5 is open and the latest, so the branch moves from *H* to B's commit.
3. A wakes. Its token may still be valid, since a token lasts an hour, so it may push before it syncs; it can only push to attempt 4's ref, which nobody reads. A round it reports finds attempt 4 not `open`, and nothing moves.
4. A's next sync tells it to stop attempt 4. It stops the process, pushes the salvage to its ref and reports the result. Attempt 4 records its usage and is settled `fenced`, and the report is acknowledged.

The branch holds only B's work, A's work stays on its ref until the item closes, and the attempt counts as failed. The outcome is the same if A reports before generation 5 exists, because attempt 4 is no longer open. Had A woken inside the grace period, its sync would have renewed the lease and it would have carried on.

| Considered | Outcome |
| --- | --- |
| Runners push the pull request's branch with `--force-with-lease` against the head they expect | Rejected as the fence, kept as the compare. A compare stops a writer that did not see the current head, not a stale lease: runner B granted at head *H* has not pushed yet, a woken A pushes over *H* and succeeds, and B's push then fails. A compare is enough only where there is one writer. |
| The runner declines to push once it believes its lease ran out | Rejected. It rests on the runner's clock, and a laptop that slept cannot know for how long. |
| Revoke a runner's token when its lease expires | Rejected. It adds nothing to the fence, which already moves nothing for an expired lease, and a runner that lost its lease could not push its salvage. |
| One App, its runner tokens narrowed to contents write | Rejected. A ruleset's bypass names an App, not a token, and the orchestrator App must move branches and merge, so its runner tokens could write any WorkItem's branch. The second App costs one registration and one key. |
| A deploy key or fine-grained token per runner | Rejected. Each is a standing secret on a laptop that the maintainer creates and rotates, and a runner's identity on GitHub adds nothing the authenticated sync does not already give. |
| Withhold runner tokens while the confinement ruleset has a gap or immutable releases are off | Rejected. It stops every round to narrow what a compromised runner host could reach, while that host keeps its harness sign-ins. The warning tells the maintainer the same thing and the work goes on. |
| Exclude the merge queue's `gh-readonly-queue/**` branches from the confinement ruleset instead of giving the merge queue App a bypass | Rejected. A runner token could then move a branch the queue tests, and what the queue merges after such a move is not established. |
| Attempt refs as branches under a prefix that the confinement ruleset excludes | The fallback if GitHub refuses pushes outside branches and tags. Its costs are push workflows on every round, which the target-repository contract would have to make ignore the prefix, and the refs in the branch list. |

## Where runners run

A runner is a machine the maintainer runs it on: a laptop, a workstation, or a virtual machine on either, each with a systemd user manager. A runner is never a pod in the control plane's cluster.

It runs there as `seter-runner`, or inside `seter local`, which puts a control plane beside it in the same process ([deployment.md](deployment.md#the-single-binary)). The runner is the same in both: it dials the API, keeps the same root and adopts the same units.

**One runner per user.** At start the runner takes an exclusive lock on `$XDG_RUNTIME_DIR/seter-runner/lock`, and it fails when another process holds it. Unit names belong to the user manager, so a second runner under one user, whatever its root, would adopt or stop the first one's units. The kernel releases the lock when the process ends, so a crash leaves nothing to clean up.

The runner rests on four things of the machine it runs on: a systemd user manager whose units outlive the runner ([Supervision](#runner)), unprivileged user namespaces in which `bwrap` and pasta build each sandbox ([Sandboxes](#sandboxes)), `/dev/kvm` and the host services the target's VM tests, image builds and journeys use ([Host units](#host-units)), and a local disk large enough for the target's image builds and their caches ([Disk lifecycle](#disk-lifecycle)). A pod has none of them by default, and the home cluster has no sandboxed runtime ([deployment.md](deployment.md)), so a runner pod would run code an agent wrote on a node's kernel beside the control plane, with the cluster's network around it.

| Considered | Outcome |
| --- | --- |
| Runners as pods, privileged enough for user namespaces, systemd and KVM | Rejected. The pod would need the node's devices and a second supervisor inside it, and agent-written code would share a kernel with the control plane and the cluster's other apps, which no profile in [Sandboxes](#sandboxes) assumes. |
| Runners as pods under a sandboxed runtime such as Kata Containers | Rejected. The cluster has none, and adding one to run what the maintainer's machines already run is a second platform for one job. |
| Runners on local machines or virtual machines with a systemd user manager | Chosen. A machine that should not run agent code beside its user's work runs a runner in a virtual machine, which needs nested KVM for the target's VM tests. |

## Credentials and isolation

- Harness sign-ins stay on the runners. The orchestrator never holds them and never sees prompts beyond the brief it wrote.
- GitHub: a GitHub App for the orchestrator (issues, PRs, labels, webhooks, moving branches); runners push with a short-lived token of a second App that a ruleset confines to attempt refs, and hold no standing GitHub credential ([Pushes and fencing](#pushes-and-fencing)).
- Release tags and publication stay with the target's Release action, which the Release controller drives on recorded evidence ([releases.md](releases.md#candidates-and-the-final)). No worker can publish.
- Secret scanning push protection is never bypassed; a worker that hits it stops and reports.

**Isolation.** Workers get no `sudo` and run no clean-up; the target repository's commands run in the sandbox profiles or as the host units of [target-repository.md](target-repository.md#how-a-command-runs), and VM clean-up runs only through `journeys.clean` from the trusted checkout. The runner enforces the boundary with a bwrap sandbox per attempt.

## Slots and leases

**Requirement.** Every step of every task kind states the slots it holds, and no step waits for a slot while it holds one.

Slots belong to steps, and leases belong to jobs. A lease lasts from its grant to its result and carries the work item, its worktree and its session, and it holds no capacity. Before a step starts, the runner grants all of the step's slots at once or none of them. The step then runs and releases them when it ends, before the job's next step waits. A step never asks for a slot after it starts. Between steps a job holds its lease and nothing else. A waiting job therefore holds no slot, so no cycle of waits can form, and no acquisition order is needed.

| Task kind | Step | Run by | Holds |
| --- | --- | --- | --- |
| Delivery job: implement, fix round, mechanical step, debug | Prepare: worktree, environment, what the commit declares, context pack | Runner | `build` |
| | Implement or fix turn, including the agent's own focused runs | Model | `agent` |
| | A development world the turn opens: its build, then the world while it is open | Runner | `build`, then `vm` per VM, granted only when free ([The world command](#the-world-command)) |
| | A build or a targeted gate the turn requests, while it runs | Runner | `build`, granted only when free ([The request command](#the-request-command)) |
| | Reload after an `environment` need ([Adding a tool or a dependency](#adding-a-tool-or-a-dependency)) | Runner | `build` |
| | Check, and the rerun of a failing test | Runner | `build` |
| | Handover turn after a limit stops the turn ([delivery.md](delivery.md#handing-over)) | Model | `agent` |
| | Keep the work on the attempt ref, commit and push, evidence and report | Runner | None |
| Rebase ([delivery.md](delivery.md#rebases)) | Rebase | Runner | None |
| | Prepare the resolver: worktree and base environment | Runner | `build` |
| | Resolver or fixer turn | Model | `agent` |
| | Check | Runner | `build` |
| [Change spread](delivery.md#how-far-a-change-spreads) | Read a head diff or a window of the default branch from the mirror | Runner | None |
| Review, re-check | Shared worktree for the head or window end | Runner | None |
| | Review turn | Model | `agent` |
| Journey | Boot the VMs and run the turn, as one step | Runner, then model | `vm` per VM and `agent`, together |
| Decision, groom, triage, diagnosis | The call | Model | `ask` |

A journey is one step because its agent works in the VMs the runner boots for it. As two steps, the booted VMs would hold `vm` while the turn waited for `agent`. The cost is an `agent` slot that sits idle while the VMs boot, which the per-commit image cache of [journeys.md](journeys.md) keeps short.

**Who gets a freed slot.** The runner grants its own slots, and the control plane only places new leases. A freed slot goes first to the waiting steps of jobs the runner already holds, ordered by their work item's place in the work order ([control-plane.md](control-plane.md#the-work-order)), which the lease carries and each sync refreshes, and then by how long they have waited. A slot of a kind that a higher-ranked waiting step needs is not given to a lower-ranked one, so a step that needs several slots, such as a journey, is not starved by steps that need one. For immediate grants the sync advertises free slots that no waiting step needs. A runner able to run jobs also advertises its configured capacity, so a journey retry can prefer another capable runner even while its slots are busy. Grants are local, so a step never waits for a sync to start, and a runner that is off the network carries its jobs on within the grace period.

**Admission.** The runner asks for a lease of a task kind only when two conditions hold. The slots that the task kind's model steps need must be free and not needed by any of its own waiting steps. And, for a kind with a `build` step, none of its own steps may be waiting for `build`. The second condition is the back-pressure: when `build` is the bottleneck, a new job would only join its queue and hold a lease and a worktree, so the runner takes none until the queue drains. The jobs a runner holds are therefore bounded without a separate limit.

**What it costs.** When a check ends, every `agent` slot on its runner may be taken. The job's fix turn then waits until the next agent step there ends, because its session lives on that runner. That wait happens only when the slot the check freed did other work in the meantime, so it trades the fix turn's latency for an agent turn that would not otherwise have run. Holding the slot would not have kept the session's prompt cache warm, because a cache expires with the time since its last request whether a slot is held or not. Only the added wait matters, and where it pushes a resume past the provider's retention it shows in the reload share ([budget.md](budget.md#startup-and-reload-tokens)).

A P0 placed as a new lease waits for a slot that no waiting step on that runner needs. The bound of "until the next slot frees" becomes "until the next slot frees that no running job's next step needs". That is at most until a job on that runner finishes, since admission stops while its jobs wait and each job's steps are bounded by its round and runtime limits. The scheduler also places a P0 on another runner when one has a free slot.

**Measured.** For each step and slot kind, the slot wait: the time from the step being ready to its slots being granted, recorded with the runner's metrics. A long wait before fix turns says the runner has too few `agent` slots for the jobs it admits. A long wait before checks says it has too few `build` slots. This replaces check wait per job, which measured an idle slot that no job now holds.

| Considered | Outcome |
| --- | --- |
| Hold `agent` for the whole job and take `build` after it, always in one order | Rejected. It cannot deadlock, but a job waits for `build` while holding an `agent` slot it does not use, and no other job can use that slot either. |
| Grant `agent` and `build` together for the whole job | Rejected. No step waits while holding, but `build`, the slot for the heaviest work, sits idle through every model turn. |
| Count each delivery lease against an `agent` slot for its whole life | Rejected. It is the first row under another name: the capacity is held through the check and idles the same way. |
| A ready P0 takes a freed slot ahead of a running job's next step | Rejected. The runner would have to ask the control plane before each local grant, so every step would wait for a sync, and a runner off the network would stall its own jobs. |
| Slots per step, granted all at once, released between steps, waiting steps of held jobs first, admission held back while `build` is queued | Chosen. |

## Sandboxes

Status: proposal

**Requirement.** The sandbox keeps credentials and the runner's state out of an attempt, and gives an attempt and its checks the commit's environment (principles 3, 9 and 10 of the [north star](../north-star.md)). Nothing that pushes, reaches the control plane or signs in to a harness other than the attempt's own is inside it, the runner's mirror, database and configuration cannot be changed from it, and a check's result depends on the commit and on the machine record that goes with it ([What stays with the machine](#what-stays-with-the-machine)). The kernel enforces this from data the runner holds, so it rests neither on what an agent was told nor on a feature that one harness has.

The sandbox is not a defence against the code an agent writes, because running that code is how the work gets done, and it is not hardened against an agent that sets out to defeat it. A restriction that stops the target's own tooling from running is a defect, so a target command that cannot run under `bwrap` runs as a host unit, with the commit's environment and limits but without the sandbox ([Host units](#host-units)). Agent turns and the fast checks stay in the sandbox.

### Profiles

Every agent turn and every target command that does not run as a host unit runs under `bwrap` in its own user, mount, PID, IPC and network namespaces, with the layout and variables of [Turning it into a sandbox](#turning-it-into-a-sandbox). The three profiles differ only in what is mounted and where the network comes from. One package builds all of them from one table, so a new profile is a row and never a second sandbox.

| Profile | Runs | `/work` | `/cache` | Also visible | Network |
| --- | --- | --- | --- | --- | --- |
| Agent | A model's turns, the focused check inside them, and the harness's usage probe | A role that writes: the work item's worktree, read-write. A role that reads: the shared review worktree, read-only. The journey runner: only the `docs` that `journeys.up` returned, read-only. An `ask` ([agent-layer.md](agent-layer.md#asks)): `trusted/main`, read-only. The usage probe: an empty folder, read-only | The work item's, read-write, when `/work` is its worktree or a review worktree; none for the journey runner, an `ask` or the usage probe | `/out`, `/launch`, the harness's closure, the sign-in and session paths the adapter declares ([agent-layer.md](agent-layer.md#interface)), the mirror read-only except for the journey runner, the journey runner's call records read-only at `/world`, the socket of the runner's services, and for a role that writes its requests' folders read-only at `/requests` ([The request command](#the-request-command)) | Its own namespace, connected by user-mode networking ([Where the network comes from](#where-the-network-comes-from)) |
| Fetch | `prepare`, `refresh` | The worktree, read-write | The work item's, read-write | The mirror read-only | As the Agent profile |
| Check | `fix`, `context`, `check`, and a gate or `journeys.build` the target configuration does not mark `host`, with the builds of such operations from `trusted/main` that fill the shared cache | The worktree, read-write | The work item's, read-write; for a build from `trusted/main` only, the shared cache of its environment identity | The mirror read-only; the devices of `environment.paths` for a gate or build that requires them ([Devices](#devices)) | Loopback only |

The usage probe has no commit, so it runs in the most recently stored environment whose profile still roots it and whose record can be read. It is skipped when there is no such environment. It receives only the sign-in paths its adapter declares and the adapter's own variables.

Every profile runs with no capability: `bwrap` is told to drop them all, because inside pasta's user namespace it starts as uid 0 and would otherwise hand the command a full ambient set, with which the command could remount a read-only bind of the mirror, `/launch` or a reading role's `/work` read-write. Those binds are how the runner's state stays out of reach, so they must be binds the kernel enforces, and one flag and a test that tries the remount cost little.

**What no profile sees.** The runner's state, configuration and tokens; other work items; the rest of `SETER_RUNNER_ROOT`; the host's home directory; `/run/user/<uid>`, and with it the session bus, the user's systemd manager and any SSH or GPG agent; the Nix daemon's socket; and every GitHub credential. Only the Agent profile sees a harness sign-in, and only the paths its adapter declares; the investigator's sandbox declares every configured harness's ([issues.md](issues.md#spikes)). A harness that refreshes its sign-in in place gets its declared paths read-write, so an attempt can spoil the sign-in it runs on; the runner then fails to start that harness, and the operator signs in again.

**Caches.** A sandbox that runs a work item's code writes only that work item's cache. The shared cache of an environment identity is never mounted into such a sandbox: a work item's cache is cloned from it outside every sandbox ([Disk lifecycle](#disk-lifecycle)), and only a build from `trusted/main`, in the Check profile, mounts it read-write. The store is read-only and the daemon unreachable ([Turning it into a sandbox](#turning-it-into-a-sandbox)), so no sandbox adds a path that a trusted build would later use. A host unit is pointed at the same caches by the same rule, which there keeps a tool from writing the shared cache by default and does not stop code that sets out to ([Host units](#host-units)).

**Services an attempt calls.** The tracker tools ([delivery.md](delivery.md#tracker-context)), the world command ([The world command](#the-world-command)) and the request command ([The request command](#the-request-command)) are served by the runner outside the sandbox. Each reaches an attempt through one Unix socket that the runner creates for that attempt and binds into its sandbox, never through a TCP port, so the runner knows the caller from the socket it accepted on and no token is in the sandbox. A socket is created for the services the attempt's role uses and for no other. The request command is served to an attempt whose `/work` is a work item's worktree read-write, which is what it builds and tests, and whose role's limits give it a `request_runtime` ([roles.md](roles.md#the-format)): the implementers, the fixer and the debugger to start. A role without that limit has no time to wait on a request, so it gets no command that could only refuse.

### Where the network comes from

The Agent and Fetch profiles each get a network namespace of their own, connected to the host by user-mode networking: `pasta`, from the runner's own closure, the same tool rootless Podman uses, started inside the attempt's unit. pasta relays the namespace's connections through ordinary sockets on the host. It is started with no port forwarded in either direction and without mapping the host's loopback to the namespace's gateway address. Hence:

- An attempt has outbound access through the deployment network, as principle 10 requires.
- It does not share the host's loopback or its abstract Unix sockets, which belong to a network namespace. A service that listens on the host's `127.0.0.1`, such as a port-forward to the cluster, a VM's forwarded SSH port or a desktop's X server, is out of its reach.
- Its name lookups go to the first resolver of the host's `/etc/resolv.conf` through pasta's DNS forward, and the sandbox's generated `/etc/resolv.conf` names the forwarded address.

The Check profile's namespace has loopback alone. A host unit has the host's network ([Host units](#host-units)).

A runner that cannot start pasta in a user namespace does not advertise `agent` or `build` slots and says why in its status, as for a wrong Nix configuration, because the fallback, the host's own namespace, would hand every attempt the host's loopback without anyone noticing.

| Considered | Outcome |
| --- | --- |
| The host's network namespace, as `bwrap` gives without a namespace of its own | Rejected. Attempts would share the host's loopback and abstract sockets, so any local service that trusts its caller's uid or its loopback address, which `bwrap`'s user namespace maps back to the runner's user, would treat the attempt as the user. |
| A filtering proxy with a list of allowed hosts | Rejected, as for authoring roles ([delivery.md](delivery.md#equipped-attempts)): a list to keep right for a boundary that side channels cross, which still fails every need outside it. |
| `slirp4netns` | Not chosen: rootless Podman replaced it with pasta as its default. Either gives the same boundary. |
| A namespace of its own, connected by pasta with no forwards and no loopback mapping | Chosen. |

### Judging roles

**Proposed.** Judging roles (the reviewers, the scout, the architecture reviewer, the re-checker and the triager), the journey runner and the `ask` calls (Decisions, grooming, triage, diagnosis) have the same network as authoring roles. What they lack is the harness's web search and fetch, which the agent layer leaves off at launch unless the role's template asks for them, and which its conformance check asserts ([delivery.md](delivery.md#equipped-attempts)).

The reason is the harness itself: every role's harness reaches its model provider from inside the sandbox, so a judge without the network needs a filter that lets the provider through and nothing else, which is the proxy rejected above. What withholding the web tools buys is that a judge is not offered the web; it keeps the purpose of the restriction, that the check on a change has not read the page that may have steered its author. A judge can still fetch a page with a shell command. It would have to be steered into that by the change it judges, which its brief already shows it, and what it can then cause is its typed result.

| Considered | Outcome |
| --- | --- |
| No network for judges, with the provider reached through a proxy the runner runs | Rejected: a filtering proxy under another name, to keep right per provider. |
| The harness's own command sandbox, which runs tools without the network while the harness keeps it | Rejected: a feature some harnesses have, configured through the harness, so it is a harness hook in effect and a branch per harness. |
| The network for judges, without the web tools | Chosen. |

### Where attempts run

Every unit the runner starts sits in a slice whose name is fixed, under one parent, `seter.slice`, that the runner itself is outside:

| Unit | Slice | Network |
| --- | --- | --- |
| `seter-runner.service` | The user manager's default; never under `seter.slice` | The host's |
| `seter-attempt-<id>.service` | `seter-attempt.slice` | Through pasta |
| `seter-fetch-<id>.service` | `seter-fetch.slice` | Through pasta |
| `seter-check-<id>.service` | `seter-check.slice` | Loopback only |
| `seter-host-<id>.service` | `seter-host.slice` | The host's |
| `seter-vm-<id>.service`, and the journey's later commands | `seter-vm.slice` | The host's |

Commands run as units so their resource limits apply. On start the runner adopts `seter-attempt-*` units, as Supervision above says, stops every `seter-fetch-*`, `seter-check-*` and `seter-host-*` unit it finds and runs that command again, which the contract makes safe ([target-repository.md](target-repository.md#how-a-command-runs)), and keeps `seter-vm-*` units whose identifier is live.

### Deployment network policy

The operator chooses and enforces the deployment's network policy. The runner reports the destinations each harness needs from its adapter's declaration and reports an attempt that cannot reach its model. The sandbox supplies the network access and isolation described above.

### Checks run in their own sandbox

The fast checks run without the network; a gate or build that must fetch, such as an image build, is marked `host` and has it ([Host units](#host-units)). The Check profile runs code an agent wrote, so it has the worktree and the work item's cache writable, loopback alone, no credential, no harness sign-in or session, no socket of the runner's services and no `/out` of an attempt. The agent's own focused runs happen in its own sandbox through the focused check, the target repository's quiet check command ([target-repository.md](target-repository.md#the-focused-check)), which is no client of the runner, and their result is never evidence ([delivery.md](delivery.md#the-inner-loop)). Whatever an agent fetched reaches a check only when the commit declares it and the Fetch profile fetched it before the check ([Adding a tool or a dependency](#adding-a-tool-or-a-dependency)).

### The model credential

The model credential is a stated exception, bounded. Principle 3 is about authority over the repository and the control plane, and the north star names the model credential as the exception. The adapter declares the credential paths and the sandbox exposes only those. With the network in the attempt nothing confines where it could be sent, which the north star lists as an accepted risk: it acts on the model account alone and is revoked by signing in again.

**Public text.** What an attempt produces becomes public once posted: a commit pushed to an attempt ref of a public repository, a result whose fields the App posts, a file from `/out` that a comment carries. A credential copied into one of them by mistake, a configuration file committed whole or a log pasted into a result, is then readable by anyone, and no rule about text prevents it. The runner therefore checks every outgoing text against the secret values it knows, before the text leaves the machine:

- **The values.** Each adapter that declares credential paths also gives a pure function from the contents of those files to the secret strings in them, because only the agent layer knows the format ([agent-layer.md](agent-layer.md#interface)). The runner reads the values when the attempt starts and again at each scan, since a harness may refresh its token during the attempt, and holds them in memory only. An attempt that sees several sign-ins is scanned for all of them.
- **What is scanned.** Before a push, the message and every blob a pushed commit adds or changes relative to the head the lease started from. Before a result goes to the control plane, its fields and every file of `/out` it returns. Each round's report is scanned before the runner stores it, uploads it or uses it as a brief. The runner screens the journey's world calls before upload, including the decoded raw request a refused call can carry. Journey leases require runners that advertise this screening. Each is searched for each value as it is, in standard and URL-safe base64 at each of the three alignments, and percent-encoded. The control plane never holds the values, so the runner, which does, is where this runs.
- **On a match.** A match in a candidate commit fails the round with a report that names the file and line, so the agent removes the value in the same session as for any failing check, within the round limit. A matching round report is replaced by one naming the operation and line. The round keeps its outcome. A match in a result makes it invalid and clears its text fields. The runner redacts any matching decoded event before upload and keeps its original sequence number for replay. A matching journey call is marked withheld and keeps only its number, attempt, purpose and kind, so citations still resolve. The runner withholds every call's details if it cannot recover or read the sign-in declaration. It retains a screened copy for replay and retries local read failures before reporting the result. The runner logs each match with its location and form and counts it in its metrics. The report, redacted event, withheld call and log omit the value.

The operator signs each runner in to each harness on the runner's own machine through the harness's sign-in flow, for example with `codex login --device-auth` or by running `claude` and entering `/login`. The credential directory is never copied from another machine or runner. Anthropic requires its own sign-in flow, and OpenAI's automation guide limits each `auth.json` copy to one machine or one serialised job stream ([budget.md](budget.md#plan-terms)). If two runners refresh copies of the same rotating refresh token, the refresh race can invalidate the sign-in on both.

**Shared sign-ins.** A runner holds one sign-in per harness, in a directory of its own for that harness, and every agent sandbox of that harness on the runner binds that same directory read-write. The runner binds the directory that holds a declared credential path, never the file alone: a harness that writes its credential by renaming a new file over the old one would leave a file bind on the old inode, so every other sandbox would keep a token the refresh had replaced, and with a provider that rotates refresh tokens, the next refresh from that sandbox would sign the runner out. With the directory shared, a lock file the harness keeps beside its credential is the same file in every sandbox, and an advisory file lock belongs to the file, not to a namespace, so the harness's own coordination across processes holds across sandboxes as it does on a host. A lock that names its holder by process ID does not, because each sandbox has its own PID namespace; each adapter states how its harness coordinates a refresh ([agent-layer.md](agent-layer.md#harness-notes)).

When a harness's refresh is lost to a race anyway, its sign-in stops working: its attempts fail at their first model request, the runner reports them as attempts that cannot reach their model, stops advertising that harness's label, and says why in its status. The operator signs in again. This is a rare failure, and it ships: serialising refreshes from outside the harness would need the runner to refresh tokens itself, which only the vendor's harness may do.

The check catches a value carried by mistake, not one hidden on purpose: an agent steered into leaking its sign-in sends it over the network, which the accepted risk already covers. GitHub's push protection for known token formats stays on as a second check ([Credentials and isolation](#credentials-and-isolation)). A round can fail before the commit scan, and its report can quote text the attempt wrote, so the runner scans the report itself.

### The world command

A journey's agent and an attempt with a development world reach the world one way: the positions that `journeys.up` returned ([target-repository.md](target-repository.md#journeys), [journeys.md](journeys.md#positions)). Each position's `exec` prefix runs only in the world's host units, so it needs a key or socket that no sandbox mounts: `vm/<id>` holds it, and the target's `journeys.up` must not let a node accept a session from the host's network without it. The journey runner's sandbox has no worktree, no route into the world and nothing that opens one.

The agent calls the world command: the `world` subcommand of `seter-runner`, from the static runner binary, on the sandbox's `PATH` as `world`, which sends `world <position> <tool> [args...]` and its standard input over the attempt's socket. The runner applies the allowlist and records every call at that one point, so no harness can go around it:

- The position must be one that `up` returned for the attempt's world, and the tool exactly one of that position's `tools`, with no `/`. Anything else is refused with a one-line message the agent reads, and the refusal is recorded too.
- The runner runs the position's `exec` prefix followed by the tool and its arguments as one argument vector, in a host unit of the world ([Worlds on the host](#worlds-on-the-host)), with a timeout and no terminal. The contract requires `exec` to run the arguments it is given verbatim, without a shell parsing them; a prefix through SSH, which joins its arguments into a remote shell line, quotes them in a wrapper in the trusted checkout. A command that needs a terminal, such as an interactive serial console, is offered by the target as one that prints and returns.
- Each call is written to the record whole (its number, position and kind, tool, arguments, standard input, output, exit status, time), and the agent gets the output capped as a focused check's is, with its number and the record's path. A journey's record is its evidence ([journeys.md](journeys.md#the-record)); a development world's is kept in the attempt's reports, marked as such, and is never evidence.

**Opening a development world.** A role whose template allows development worlds gets the world command with two more verbs. `world open [--nodes N] [--setup TEXT]` runs `journeys.build` on the work item's worktree as it stands, then `journeys.up` with the purpose `develop` and the worktree's path as `source`, and prints the positions. `world close` runs `journeys.clean` for it. The runner grants the build's `build` slot and the world's `vm` slots only from free slots that no waiting step of its jobs needs, and otherwise refuses at once, so a turn never waits on a slot while it holds `agent`. An attempt has at most one world open, and its world lives no longer than the attempt: when the attempt's unit stops, for any reason, the runner runs `journeys.clean` and stops the world's units. The turn's runtime limit pauses while it waits for `world open`, which the target's `journeys.timeout` bounds instead, and the wait counts against the turn's `request_runtime` as a request's does ([The request command](#the-request-command)).

### The request command

**Requirement.** An attempt that writes a change can have the runner build it and run a targeted gate on it inside one turn, and read the gate's own evidence, because the focused check cannot build an image or boot a VM and a round through the runner's gates costs a whole round and up to a gate's timeout. katl requires the author of a boot, install, update or disk-layout change to run the VM tests the change adds or modifies, on both kernel flavours, and to read which tests passed from that run's own summary (katl's `AGENTS.md`). Nothing the request returns is evidence ([delivery.md](delivery.md#the-inner-loop)).

**The command.** The runner binds its static executable at `/run/seter-bin/request` and puts that directory first on the sandbox's `PATH`. The executable runs the `request` subcommand of `seter-runner` and talks to the runner over the attempt's socket as the world command does ([Services an attempt calls](#sandboxes)). Its verbs:

| Verb | Does |
| --- | --- |
| `request list` | Prints what this attempt may request: `build` when the target configures journeys, and each requestable gate with its selector rule and timeout, and whether this runner has the labels it requires |
| `request build` | Runs `journeys.build` on the worktree as it stands |
| `request gate <name> [selector...]` | Runs the runner gate `<name>` on the worktree as it stands, narrowed to the selectors |
| `request wait <n>` | Waits for request `<n>` and prints its rendered report, or that it is still running |
| `request cancel <n>` | Stops request `<n>`'s unit |

`build` and `gate` print the request's number on their first line and then wait as `wait` does, so a call that a harness stops at its own tool-call limit loses nothing: the request runs on, and the agent calls `wait` with the number. `wait` returns within the bound the adapter declares for one command call of its harness (`Capabilities.CommandWait`, [agent-layer.md](agent-layer.md#capabilities-and-fallbacks)), or two minutes where it declares none, and the sandbox's variable `SETER_REQUEST_WAIT` says how long that is. One request is in flight per attempt; a second `build` or `gate` while one runs is refused.

**What the runner checks.** The attempt's socket names the caller, and the lease carries the target configuration the request is checked against, so nothing the agent sends chooses a program:

- The operation must be `journeys.build` or a runner gate whose configuration marks it requestable ([target-repository.md](target-repository.md#requests)). A CI gate is never requestable, because the orchestrator does not run it.
- Each selector must match the gate's `request.select` pattern, and there may be at most `request.max` of them. A gate without `request.select` takes none. Selectors reach the command as strings in its input document, never as arguments, so no selector can become a flag.
- The gate's `requires` must be labels this runner has. A request on a runner without them is refused with a line that names the missing labels, so the agent can say in its result which capability was missing, as katl asks its authors to.
- Anything else is refused with a one-line message the agent reads, and the refusal is recorded.

**How it runs.** The runner runs the operation as the step it already is, with the same command, profile or host unit, environment, resource limits and timeout ([Host units](#host-units)), from the work item's worktree as it stands, uncommitted edits included, as `world open` builds. A gate gets its usual input, with `changed` taken from the worktree against the merge base, plus the selectors and the evidence folder ([target-repository.md](target-repository.md#gates)). The runner records the worktree's tree, as it does to keep the work ([delivery.md](delivery.md#handing-over)), at the request's start, and prints it with the report, so the agent and the record say what the run read. A run reads the worktree while the agent's turn continues, and the role instructions tell the agent not to edit while a request runs; a run that reads a half-written edit fails or passes as any run does, and it is not evidence either way.

**What the agent gets back.** `wait` prints the report rendered as a fix round's is, at most about 40 lines, followed by the request's folder. The folder holds the check report as the command returned it, the command's full log, the tree it ran on, and the `evidence` folder in which the command left its own compact record, for katl the run's `test-summary.txt`, `run.json`, `go-test.log` and scenario results. A build request's folder also holds the artifacts `journeys.build` returned. The folder lies under the attempt's reports and is bound into the sandbox read-only at `/requests`, bound when the attempt starts, so a request's folder appears in it without a new mount. A build's artifacts are removed when the attempt ends or its next build starts, because an image is gigabytes; the report, log and evidence stay with the attempt's reports until the work item is removed ([Disk lifecycle](#disk-lifecycle)). Requests and their outcomes are recorded as events of the attempt, marked as requests, and are never posted as a gate's check run.

**Slots.** The turn keeps its `agent` slot. The request takes the slots its operation's step takes when the runner runs it, `build` for a gate and for `journeys.build`, granted only from free slots that no waiting step of the runner's jobs needs ([Slots and leases](#slots-and-leases)); when none is free the request is refused at once with a line that says so. A turn therefore never waits for a slot while it holds `agent`, which keeps the slot rule's requirement. The cost is that the `agent` slot is idle while the request runs, which is the price of keeping the session's context across a build and a VM run.

**Limits.** The request's unit has its operation's timeout. While a request is in flight, the turn's runtime limit does not run, because the runner and not the model is working. Instead, the time requests are in flight in one turn counts against the role's `request_runtime` limit ([roles.md](roles.md#the-format)), which `world open` also counts against ([The world command](#the-world-command)). The implementer's starting value is four hours, enough for a build and two runs of a 90-minute gate on both kernel flavours, and the measures tune it as they tune the turn's runtime ([delivery.md](delivery.md#handing-over)). A request that would start after the limit is spent is refused, and one in flight when it is reached is stopped. A turn is therefore bounded by its runtime limit plus its request limit, and the turn spend limit still applies to every token, polling included. When the turn ends, is stopped or the attempt's unit stops, the runner stops any request in flight.

**Placement.** The [control plane](control-plane.md#the-work-order) uses the lease's `plan_paths` to require a runner capable of serving the matching requestable gates. An empty list adds no such requirement. A plan can overstate the capabilities the change will need or miss a gate. The attempt can see what this runner can serve through `request list`, and the runner checks the actual labels on each request.

| Considered | Outcome |
| --- | --- |
| The agent ends its turn with a typed need for a gate, and the runner runs it and resumes the session, as for an `environment` need | Rejected. It frees the `agent` slot during the run, but each iteration costs a resume after the cache has expired, a VM gate outlasts every provider's cache retention, and a build, a test and a fix would no longer fit in one turn. |
| A round through the runner's gates, as before | Rejected. A round spends one of three, runs every required gate in full and returns a capped report without the run's own summary. |
| The image build and the VM tests inside the agent's sandbox | Rejected. katl's build needs the setuid `newuidmap` and the network and its VM tests the system libvirt ([Host units](#host-units)). |
| A requested gate's pass on a tree equal to the pushed head counts as the gate's run | Rejected. The run read a worktree the agent could still write, so its recorded tree does not prove what it read, and an agent's run inside its turn is never evidence. |
| Wait for the slot while the turn holds `agent` | Rejected. It is the wait while holding that the slot rule forbids. |
| A request command on the attempt's `PATH`, checked against the configuration, run as the operation's own step from the worktree, with its slot granted only when free, its wait counted against a request limit, and its evidence read-only in the sandbox | Chosen. |

### Devices

**What `environment.paths` may name.** Character devices under `/dev` and nothing else; the runner refuses a configuration that names anything else, such as a socket, a directory or a file, and reports it as a configuration error. A socket of a host service carries that service's authority, the user's: a session bus, a libvirt or container engine socket, an SSH agent. A sandbox therefore reaches devices, which the kernel bounds by the runner user's own permissions, and no service; a command that needs a host service is marked `host` instead ([Host units](#host-units)). A device is bound only where it exists and is usable on the runner, and the runner's labels say which it has (`kvm` when `/dev/kvm` is usable).

**A gate that requires `kvm`.** A gate or `journeys.build` that is not marked `host` and requires `kvm` gets `/dev/kvm` in the Check profile. Its VMs run with the check's limits, loopback alone and no credential, and die with the check's unit. `/dev/kvm` adds no authority: it lets the process run VMs as the runner's user, which any member of the `kvm` group already can. A VM test whose tooling drives a host service, as katl's does through the system libvirt, is marked `host`.

### Host units

Some of the target's tooling cannot run under `bwrap`, and making it do so would be a sandbox design per tool. For katl, as the example:

- An image build enters a user namespace with the runner user's subordinate ID ranges through the host's setuid `newuidmap`, and refuses to start when `NoNewPrivs` is set (katl's `scripts/mkosi-userns`). `bwrap` always sets it, and a user namespace that `bwrap` creates maps one ID.
- An image build fetches packages, and the Check profile has loopback alone.
- A VM test drives the system libvirt (`qemu:///system` in katl's `scripts/vmtest-run`), coordinates concurrent runs through files in the host's `/tmp`, and runs once per kernel flavour.
- A journey boots VMs that a hypervisor service holds, and bootstrapping a cluster in them fetches from the network.

**What runs as a host unit.** A gate or `journeys.build` that the target configuration marks `host`, the builds of such an operation from `trusted/main` that fill the shared cache, and always `journeys.up`, `journeys.clean` and the world command's calls ([target-repository.md](target-repository.md#how-a-command-runs)). The configuration is read from the default branch, so a pull request cannot move an operation onto the host. Every other command, and every agent turn, runs in a sandbox.

**The unit.** The runner starts the command as a transient unit of the user manager, as it starts a check: `seter-host-<id>.service` in `seter-host.slice`, or for a world the units of [Worlds on the host](#worlds-on-the-host). It runs as the runner's user, never root, in the host's namespaces: the host's filesystem, its `/tmp`, its devices, its network and loopback, and the host services the user may reach, such as the system libvirt. It holds the `build` slot, or `vm` for a journey, as its operation's step does ([Slots and leases](#slots-and-leases)).

- **Limits.** The unit carries the check's resource limits (`CPUQuota`, `MemoryMax`, `TasksMax`), a runtime limit of the operation's timeout, and stops its whole cgroup when it ends, so a build or test it started does not outlive it. For `journeys.up`, the timeout bounds the wait for the command to exit and the unit stays active until tear-down.
- **No systemd sandboxing.** The unit sets none of systemd's sandboxing options. A user manager lacks `CAP_SYS_ADMIN`, and the kernel installs a seccomp filter for such a process only once `no_new_privs` is set, so systemd sets `NoNewPrivileges` for every option it enforces with seccomp (`SystemCallFilter=`, `RestrictNamespaces=`, `RestrictAddressFamilies=`, `PrivateDevices=`, `ProtectKernelTunables=`, `ProtectClock=`, `LockPersonality=`, `MemoryDenyWriteExecute=`, `RestrictSUIDSGID=` and the like). Every option that needs a namespace (`PrivateTmp=`, `ProtectSystem=`, `ProtectHome=`, `PrivateNetwork=`, `PrivateMounts=`) makes a user manager enable `PrivateUsers=`, a user namespace that maps the user alone and not root, in which a setuid `newuidmap` gains nothing and no subordinate range can be mapped. Either breaks katl's image build as `bwrap` does, and a private `/tmp` would also split katl's VM runs from one another.
- **The environment.** The runner starts the command through `env -i` from its own closure, so nothing of the user manager's environment reaches it: not its `PATH`, the session bus address, an SSH agent or the user's runtime directory. The variables are the shell's of the commit the command runs from ([Realising the shell](#realising-the-shell)), then the fixed set of [Turning it into a sandbox](#turning-it-into-a-sandbox) with these differences, because the paths are the host's: `HOME` is a directory of the unit's owner, the work item's `work/wi-<n>/home`, the journey's `vm/<id>/home` or `trusted/home` for a build from `trusted/main`; `USER` and `LOGNAME` are the runner user's name, because host tools such as `newuidmap` look its ranges up by name; `XDG_RUNTIME_DIR` is a directory of the unit, mode 0700, under the runner's own runtime directory, which the runner removes when the unit stops ([Removing a tree](#removing-a-tree)); `SSL_CERT_FILE` and `NIX_SSL_CERT_FILE` name the CA bundle by its path in the runner's closure; `environment.cache_variable` names the work item's cache directory, the shared cache of the environment's identity for a build from `trusted/main`, or for a world the shared cache when configured and `vm/<id>/cache` otherwise; and `PATH` is the shell's followed by the directories that the runner's configuration names for host tools, such as the one that holds the setuid `newuidmap` (`/run/wrappers/bin` on NixOS, `/usr/bin` elsewhere). The working directory is the worktree, or `trusted/main` for world units.

**What it keeps out, and what it does not.** Nothing is handed to a host unit: no token, no sign-in path, no socket of the runner's services and no variable of the runner's, and its home, runtime directory and cache are its own, so a tool that writes where its defaults point writes there and not into the user's home, the runner's root or the shared cache. Its access is still the runner user's, so code in it that sets out to can read the harness sign-ins and the runner's configuration and token, and write the mirror and the shared caches. That is the gap that running the target's tooling costs, and it is accepted for the reasons the sandbox accepts code it does not defend against: the runner's push token is held only in the runner's memory ([Pushes and fencing](#pushes-and-fencing)), the runner's own token is one machine's and the operator revokes it, the confinement ruleset, while it has no gap, bounds what any token of the runner App can write, and what the unit prints reaches a model only as a report the runner validated and rendered ([target-repository.md](target-repository.md#the-check-report)). An operator who wants the user's own files out of reach runs the runner as a user of its own or in a virtual machine ([Where runners run](#where-runners-run)).

**Recorded.** A host unit's run is recorded as any command's, with the fact that it ran on the host. The machine record adds the directories the runner's configuration puts on a host unit's `PATH`. Its tools come from the commit; the host services it reached are machine facts, and the target's command records the versions of those it used in its own evidence, as katl's VM jobs record libvirtd, QEMU and OVMF, because only it knows which it used. Principle 9 holds for a host unit as it does for a VM test in a sandbox: in its user space, with the machine recorded.

**The test that holds it.** A runner-host test starts a host unit after setting a canary variable in the user manager's environment and in its own, and asserts inside it that the environment is exactly the shell's variables plus the fixed set and the configured `PATH` directories, that `NoNewPrivs` in `/proc/self/status` is 0, and that `HOME` and `XDG_RUNTIME_DIR` are the unit's. On a runner with a subordinate ID range it also maps that range with `unshare --map-auto --map-root-user`. It rejects a unit that inherits the manager's environment and one that gains a sandboxing option that sets `NoNewPrivileges` or `PrivateUsers=`.

| Considered | Outcome |
| --- | --- |
| A Check sandbox inside a user namespace the runner creates with the subordinate ranges | Rejected. `bwrap` run as root of that namespace keeps `CAP_SYS_ADMIN` over the mount namespace that holds the read-only binds, a launcher that avoids it is a second sandbox design for one tool, katl's build still refuses `NoNewPrivs`, and a VM test would still need the system libvirt. |
| A user unit with systemd's sandboxing options | Rejected: it sets `NoNewPrivileges` or `PrivateUsers=`, as above. |
| A system unit as a dedicated build user, started through a polkit rule | Rejected. Every machine would need root setup and a second user with its own subordinate ranges, libvirt access and caches, to keep the runner user's files from code that sets out to read them, which the sandbox does not defend against either. An operator who wants it runs the whole runner as such a user. |
| A unit of the user manager as the runner's user, with a cleared environment, its own home and runtime directory, and cgroup limits | Chosen. |

### Worlds on the host

**One unit per world.** `journeys.up` runs in `seter-vm-<id>.service` in `seter-vm.slice`, a host unit that stays active after its command returns, so what the tooling started in it lives on in the unit's cgroup. The world command's calls and `journeys.clean` for that identifier run as host units of their own in the same slice, from `trusted/main`, with the world's `HOME` and with `vm/<id>` as the state directory where the tooling keeps disks, sockets, the world's configuration and the keys its `exec` prefixes need. No sandbox mounts `vm/<id>`, so an agent reaches the world only through the world command ([The world command](#the-world-command)). A journey's identifier belongs to its work item and journey, a development world's to the attempt that opened it.

**Network.** These units have the host's network, so a position's calls reach the world's networks, the host's loopback and whatever the host reaches outward, such as the release a cluster's bootstrap fetches ([journeys.md](journeys.md#the-network)).

**A failed world is kept.** After a failed journey the runner does not tear down: the world keeps its unit, `vm/<id>` and its `vm` slots for the Journey judge's attempt, the next step of the same job on the same runner, which gets the world command for it. The runner tears it down when that attempt ends, or when the world hold that the lease carries has passed ([journeys.md](journeys.md#failure-and-surprises)).

**Tear-down.** The runner records the world and its owner before starting any units or creating its directory. An ordinary world is live while its starting attempt is held and the caller has not released it. The runner records a kept world's deadline in `runner.db` and treats it as live until that deadline, unless it is released or the attempt bound to it is no longer held. The release is recorded before cleanup so that a restart still excludes that identifier from the live list. An interrupted `journeys.up` is stopped before any cleanup can sweep its resources.

The runner calls `journeys.clean` with the live identifiers to release resources held by host services such as system libvirt. Then it stops the released world's units, removes `vm/<id>` through the remover ([Removing a tree](#removing-a-tree)), and drops the record. The disk reconcile follows the same sequence for records that are no longer live and retries failed cleanup on its next pass. Units and directories with no record are stopped and removed directly ([Disk lifecycle](#disk-lifecycle)).

## Adding a tool or a dependency

**Proposed.** The agent has the network ([delivery.md](delivery.md#equipped-attempts)) and adds a module itself with the repository's own tool, which records it in the repository's module files. After each agent turn and before Check the runner re-evaluates the environment from the worktree and fetches what the worktree declares, with the target repository's `refresh` command ([target-repository.md](target-repository.md#the-file)). A tool is added to the environment's declaration by the turn, which then ends with an `environment` need naming the commands it expects; the runner reloads, verifies them and resumes the session, at the cost of no check, commit or round ([issues.md](issues.md#the-environment-need)). There is no preflight and no list of modules for the runner to fetch, and no command inside the sandbox makes the runner fetch or reload the environment while the agent waits: the environment changes only between turns. The commands that do make the runner act inside a turn, `world open` and the request command, run the target's own operations on the worktree under the slot rule and a limit of their own ([The request command](#the-request-command)), and fetch nothing into the attempt's environment.

The fetch runs on agent-written declarations with network and holds no credential. It needs no tighter containment than the attempt had, which ran its own code with the same network. What it must not do is write a cache that trusted builds read, so it sees only the worktree and the work item's own cache ([Disk lifecycle](#disk-lifecycle)).
