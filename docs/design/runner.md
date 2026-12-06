# Runner

Status: draft · Part of [seter](../north-star.md)

A runner is a node-level control loop on each local machine, like a kubelet: the orchestrator decides what should run, and the runner makes it so locally. It pulls work by lease, like a CI runner, so the orchestrator never needs to reach into a laptop.

**Registration.** On start the runner calls the orchestrator with its name, labels and slots, then heartbeats. Registration, heartbeats, lease requests and renewals all travel in one periodic sync ([deployment.md](deployment.md#transport-and-routes)). Example labels: `kvm`, `vmtest`, `mkosi`, `disk-large`, the runner's Nix system such as `system/x86_64-linux`, and one label per harness the runner is signed in to and holds at the pinned version, such as `codex` and `claude` ([Hermetic environment](#the-harness)). Slots replace `implementation_jobs = 7` per host.

**Slots and priority.** A runner advertises capacity by resource, like a kubelet's allocatable, never a team size. Each task kind requests resources; giving each role its own slots would leave review slots idle while implementation queues.

| Task kind | Requests | Worktree | Batchable |
| --- | --- | --- | --- |
| Implement, fix round, debug | `agent`, plus `build` while the runner runs checks | The work item's, read and write | No |
| Mechanical step | `agent` | The work item's | Steps of one plan as one job |
| Review, re-check | `agent` | Shared read-only worktree per PR head | A stack's segments in one review |
| Journey | `vm` per VM, plus `agent` | The work item's, or the gate's | Failures of one gate run, judged together |
| Decision | `ask` | None | Yes, by kind |
| Groom, triage | `ask` | None | Already batched |

- `agent` is a harness session doing work; `build` is CPU-heavy work of the target's checks, gates and image builds; `vm` is KVM; `ask` is a short model call with no worktree, in its own larger pool so decisions never wait behind implementation.
- A slot is held only while an attempt runs. Waiting on CI, review or the queue holds nothing, so fewer slots carry today's throughput. Starting point: 4 `agent` slots across all runners.
- No preemption: a running attempt always finishes, and the round, compaction and spend limits keep attempts short. When a slot frees, the next task is a P0 if one is ready, otherwise the next ready task from the plan. A P0 waits only until the next slot frees.
- An account or model with its own allowance is a quota held by the Budget controller, not a slot type.
- Running attempts at any moment = the smallest of free slots, ready work and what the budget allows.

**Leases.** The runner asks for work matching its labels and free slots. The orchestrator grants an Attempt with a lease that the runner renews with each heartbeat. If renewals stop, the lease expires and the Runner controller reschedules the Attempt.

**Local loop.** The runner reconciles its leases against the agent processes it runs, every few seconds and on every process event:

- Lease held, no process: start the attempt, or resume its session.
- Process running, lease lost: stop it and push what it has to its own attempt ref, which moves nothing anyone reads ([Pushes and fencing](#pushes-and-fencing)).
- Process ended: classify the exit (done, failed, compaction limit, spend limit, timeout) and report it. The orchestrator decides what runs next.
- Usage over the attempt's spend cap, read from the output stream: stop the process with reason spend limit.

**Attempts are finite.** Each attempt is one bounded agent loop with a fixed profile, brief and limits. It never waits, and no other agent re-briefs it.

- The runner enforces every limit by stopping the unit: the spend cap from priced usage, the runtime limit, and a compaction limit where the harness reports compactions ([agent-layer.md](agent-layer.md#limits)).
- An attempt that stops returns a handover, and one that a limit stops is asked for it in one short resumed turn where the harness can resume; otherwise the handover is built without a model call, from the round reports and, where the harness exposes it, the last compaction summary. The work an unfinished attempt wrote is kept on its attempt ref ([delivery.md](delivery.md#handing-over)).
- The orchestrator dispatches the next attempt per the WorkItem rules: the same session where it can be resumed, else a fresh one with the handover, then a stronger profile or a debugger, then triage.

This way spend goes on the work itself. What remains as overhead is each attempt's startup, files re-read by a fresh attempt, and attempts that fail; [budget.md](budget.md) measures that share. Its [proposed definitions](budget.md#startup-and-reload-tokens) measure startup, the context reloaded after a resume or a compaction, and failed attempts, and say why re-read files cannot be told apart from work.

**Running an attempt.**

1. Create or reuse the worktree for the WorkItem from the mirror; the runner owns its lifecycle ([Disk lifecycle](#disk-lifecycle)).
2. Launch the worker through the adapter for the Attempt's profile: the adapter turns the role, brief and folders into a command, and the runner executes it in the sandbox ([agent-layer.md](agent-layer.md#interface)).
3. Send events, logs and usage to the orchestrator in batches; keep the session ID and transcript locally.
4. Push each passing round to the attempt ref and report its commit, so the control plane moves the PR's branch to it and the PR always holds enough to continue elsewhere ([Pushes and fencing](#pushes-and-fencing)).
5. Return the structured result and release the slot.

**Session affinity.** A harness that can resume keeps its session on the machine that ran it, so a fix round can resume only there. The scheduler prefers the runner that holds the session. If it is lost or busy past a short wait, the orchestrator starts a fresh attempt from the PR and the last result.

**Recovery.** Losing a runner loses its session, warm cache and uncommitted changes, whatever the orchestrator stores. The runner keeps that loss to one round:

- It pushes after each passing round, not only at the end, so a replacement starts from the branch the control plane moved to that round.
- After each round it sends the orchestrator the small files a replacement needs: the latest failure report, the last compaction summary and the hypotheses ruled out. They are a few KB each and live in the orchestrator's history. The runner also keeps them until the work item is released ([Disk lifecycle](#disk-lifecycle)), so a control plane that lost its store can ask for them again ([control-plane.md](control-plane.md#recovery-after-losing-the-store)).
- A lease that stops renewing gets a grace period by priority before reassignment: a few minutes for a P0, 30 to 60 minutes for plan work, set per lane. A laptop that sleeps and wakes inside the grace period resumes its own session.
- The scheduler avoids placing P0s on runners labelled `laptop`.
- After an orchestrator restart, runners report their running units and keep working; nothing restarts.

**Cache affinity.** A harness's prompt cache can be tied to the machine and working folder. Each runner starts all attempts of a role on a harness from one fixed folder and works in the worktree by absolute path. The scheduler places same-role attempts on the same runner within a few minutes when it can. This is a preference, never a reason to wait.

**Disk layout.** Worktrees belong to work items, not to slots or agents, and every worker starts from a fixed folder for its role.

```
~/.local/share/seter-runner/         # SETER_RUNNER_ROOT
├── mirror/target.git                # bare mirror of the target repository; every worktree comes from it
├── trusted/main/                    # read-only worktree at origin/main; the target's trusted commands run here
├── roles/<harness>/<role>/          # launch folder per harness and role; contents written by the adapter
├── work/wi-<n>/                     # one per work item
│   ├── src/                         # git worktree on the branch; its metadata stays in the mirror
│   ├── job.json                     # current lease and job spec
│   ├── reports/                     # check results, failure reports, bundles; written by the runner
│   │   ├── out/<attempt>/           # the one folder an attempt writes; only declared files are read
│   │   └── check/<run>/             # the one folder a check writes
│   ├── session/<harness>/           # this work item's harness sessions
│   ├── cache/agent/                 # written by this work item's attempts only
│   ├── cache/check/                 # written by this work item's fetch and checks only
│   └── context-pack.json            # files, dependencies, commands for the worker
├── review/<pr>-<sha>/               # shared read-only worktree per PR head
├── env/<tree>                       # Nix profile per realised shell, a GC root for its environment output
└── state/runner.db                  # leases, attempts, session index, worktree index
~/.cache/seter-runner/<identity>/    # the target's shared build cache per environment identity (for katl: Go, mkosi, VM images); written by trusted builds only; safe to delete
```

- Workers launch in `roles/<harness>/<role>/` with the worktree made available as an extra directory, so the launch folder and instructions match across attempts and the startup prefix is shared. Sessions are kept per work item, so no attempt reads another work item's transcripts, and a resume starts from the same launch folder.
- The runner owns the lifecycle: fetches the mirror, creates or rebuilds worktrees from the pushed branch, locks one active attempt per work item, releases everything a work item owns when it closes ([Disk lifecycle](#disk-lifecycle)), and runs the target's `journeys.clean` from `trusted/main` ([target-repository.md](target-repository.md#journeys)). Workers never create or delete worktrees.
- When the role instructions change on main, the runner has each adapter regenerate its role folders: one prefix rewrite per role, instead of every agent reading AGENTS.md and the 23 KB README.

**Supervision.** The runner is the `seter-runner` command, run by the system unit `seter-runner.service` ([human-interface.md](human-interface.md#commands)). Each attempt runs as its own transient systemd unit, named `seter-attempt-<id>`, not as a child of the runner. The unit belongs to systemd, so a runner restart or upgrade does not kill running agents.

- The runner runs as a system service under its own system user, and starts attempts and checks as transient units in that user's service manager (`systemd-run --user` against it), each in a slice named for what it runs ([Where attempts run](#where-attempts-run)). Everything that runs agent-written code is then in one predictable part of the cgroup tree, and the runner is not.
- On start, the runner lists its `seter-attempt-*`, `seter-fetch-*` and `seter-check-*` units and adopts them, then renews their leases before they expire.
- Output goes to files in the work item's `reports/` (the harness's raw stream and logs), not to a pipe, so the restarted runner picks up where it left off. The unit opens those files, and the attempt cannot write them ([The agent sandbox](#the-agent-sandbox)).
- Units carry resource limits (`CPUQuota`, `MemoryMax`, `TasksMax`) and a runtime limit, so one attempt cannot starve the machine or the other slots.
- Lingering is enabled for the runner's user, so its manager runs from boot and units survive logout.

**Sandbox.** Inside the unit, the agent runs under `bwrap`, so the boundary is enforced by the kernel and not by instructions or hooks. What an attempt and a check can see, write and reach, who restricts an attempt's network, and how a journey reaches its VM are in [Sandboxes](#sandboxes).

## Sandboxes

Journeys: the runner boots VMs outside the sandbox and gives the agent only a user shell into them, so the agent never needs `/dev/kvm` or root. Git pushes and GitHub calls happen outside the sandbox, in the runner and control plane, and no credential for either is inside it.

Status of this section: the boundaries are decided by the maintainer ([delivery.md](delivery.md#equipped-attempts), from [#75](https://github.com/katl-dev/orchestrator/pull/75)): an attempt that writes a change has the network and runs its own focused tests, no attempt holds authority, and checks are offline. Everything below is proposed, and none of it has been tried on a runner. Each claim marked *untested* is one the implementation ([#30](https://github.com/katl-dev/orchestrator/issues/30)) tests before anything relies on it.

**Requirement.** Whatever runs agent-written code (an attempt, the runner's fetch, a check) runs where the kernel keeps it from three things: authority, meaning any credential, socket or local service that acts on the target repository, the control plane or the runner; the runner's state and other work items; and anything that a check or a trusted build later reads. Inside those limits an attempt is equipped to finish (principle 10) and a check is closed and gives the same result on every runner (principle 9).

One builder makes two profiles, the agent sandbox and the check sandbox. Both run `bwrap` inside a transient unit, start from the environment the commit declares ([Hermetic environment](#hermetic-environment)) with the same fixed paths, user, hostname and variables, have their own PID, IPC, UTS and mount namespaces and a `/tmp` private to the unit, and see the Nix store read-only with no socket to the Nix daemon. The store is safe to share because the daemon builds every derivation in its own sandbox and checks fixed outputs against their hashes, and an attempt cannot ask it for anything.

### The agent sandbox

| | Agent sandbox | Check sandbox |
| --- | --- | --- |
| The work item's worktree | Read-write for a role whose template writes a change, read-only otherwise | Read-write |
| Output | `reports/out/<attempt>/`, read-write: the one folder where it writes declared result files | `reports/check/<run>/`, read-write, for the check's own report |
| Caches | The work item's agent cache, read-write ([Caches](#caches)) | The work item's check cache, read-write |
| Launch folder of its role | Read-only. The adapter writes it, outside any attempt | None |
| Harness session | The work item's session directory for its harness, read-write, so a resume works and no attempt reads or edits another work item's transcripts | None |
| Model sign-in | The credential paths the adapter declares ([agent-layer.md](agent-layer.md#interface)), writable where the harness refreshes in place. The Investigator also gets the other harnesses' and the scratch tokens ([issues.md](issues.md#what-this-accepts)) | None |
| Runner sockets | The tracker tools, and for a journey the VM command, each a Unix socket at a fixed path served by the runner for this attempt alone | None |
| The mirror | Read-only | None |
| Network | Its own network namespace with outbound connections through user-mode networking ([Network](#network)) | Its own network namespace with only its own loopback |
| Never visible | The runner's state, `job.json` and `reports/` beyond its own folder; other work items and their sessions; the shared cache; `trusted/main`; any GitHub credential; the rest of the runner user's home; the host's `/etc` beyond the CA bundle and the runner's fixed `resolv.conf` and `hosts`; `/run`, so no D-Bus, agent or container socket; `/dev/kvm` and the hypervisor's sockets | The same, and also every sign-in, session and runner socket |

The reports folder is closed to the attempt because the runner rereads the raw stream after a restart to price usage and decode the result. An attempt that could write it could forge its own usage, which is the one thing a spend cap must not depend on. Of the output folder the runner reads only the file names the role template declares ([delivery.md](delivery.md#review-findings), finding 3), as described under [What the runner does on the host](#what-the-runner-does-on-the-host).

The unit also refuses `AF_VSOCK` sockets with `RestrictAddressFamilies=`, so a guest VM cannot be reached around the network namespace. A per-user manager enforces this through seccomp, because `NoNewPrivileges=` is implied there (*untested*).

Runner commands an agent calls, such as the bridge from the harness's MCP client to the tracker socket and the journey command, are the runner's own static executables mounted read-only at a fixed path on `PATH`. They are not tools of the target repository, so they do not come from the commit's environment, and they carry no credential: the runner tells attempts apart by the socket a request arrives on.

### Caches

A cache that an agent wrote cannot be trusted by anything else. `go test` keeps test results in the build cache, so an entry written inside an attempt can make a failing test report a pass, and an image or module cache can be filled the same way. A check that read it would depend on what the agent did in its turn, not on the commit. So each cache has exactly one kind of writer:

| Cache | Written by | Read by |
| --- | --- | --- |
| Shared, per environment identity | Builds from `trusted/main` only, in a sandbox that mounts no work item | Trusted builds, and the seeds of the two below |
| The work item's check cache | The runner's fetch and the checks of that work item | Those alone |
| The work item's agent cache | That work item's attempts | Those alone |

Both caches of a work item are seeded from the shared one by a reflink clone when the work item is first prepared ([Disk lifecycle](#disk-lifecycle)), so each starts warm and costs no space until written. The cost is building twice: what the agent compiled in its turn the check compiles again into its own cache. That is the price of a check that does not depend on the turn, and it costs wall time on the runner, not tokens.

Kindling has one cache that attempts and checks share, the gap [#75](https://github.com/katl-dev/orchestrator/pull/75) recorded.

### The check sandbox

The runner's checks, gates and its fetch run commands of the target repository on agent-written code. They run from the trusted configuration on the default branch ([control-plane.md](control-plane.md#review-findings), proposal 3), each as its own unit, `seter-fetch-<id>` or `seter-check-<id>`, never as a child of the runner and never with the runner's access.

- **Fetch** runs the repository's refresh command on what the worktree declares, before each check ([finding 8](#8-an-attempt-cannot-add-a-tool-or-a-dependency)). It needs the network, so it uses the agent profile with no sign-in, no session, no runner socket, the worktree read-only and the check cache writable. It runs in the authoring roles' slice, since it reaches the network on agent-written declarations as they do.
- **Checks and gates** use the check profile: no network, no credential, no harness session and no runner socket, with the worktree and the check cache writable. What they need from the network is in the check cache already, put there by the fetch from what the commit declares.

### What the runner does on the host

The runner and the control plane hold the authority, so the runner touches agent-written files outside a sandbox in these ways only, each of which reads them as data. The harness's output stream, which the adapter decodes, and the check reports, which are parsed against the orchestrator's schemas, are read the same way.

- **Git.** The runner keeps each worktree's repository metadata outside the worktree and names it on every call (`--git-dir` and `--work-tree`), with system and global configuration off, hooks off and `core.fsmonitor` off. It never lets git discover a repository from the worktree, because an agent can replace the worktree's `.git` with a repository of its own whose configuration names a command (`core.fsmonitor`, a diff or filter driver), which git would run as the runner ([finding 9](#9-the-runner-runs-git-in-a-worktree-the-agent-can-write)).
- **Nix evaluation** of the work item's flake, which [Hermetic environment](#hermetic-environment) accepts, with configuration from the flake refused (`accept-flake-config` off).
- **Declared files.** A result file is read beneath the attempt's output folder without following a symbolic link, only when it is a regular file with a declared name, and up to its cap. Otherwise a link named `plan.md` pointing at a sign-in on the host would be read by the runner and posted.

Every other command on a worktree, the context pack's included, runs in the check sandbox.

### Network

**Proposed decision.** The orchestrator restricts no destination, for authoring and judging roles alike. Limiting where an attempt can connect is the operator's job, with tooling they already have; the runner builds no filtering proxy and filters no traffic. The runner provides three things for it:

1. **The machine's own endpoints are not shared.** Each attempt gets its own network namespace, connected outwards by `pasta`, the unprivileged user-mode networking of the passt project that rootless Podman uses. Every port forward is off and no address maps to the host's loopback (`-t none -u none -T none -U none --no-map-gw`), so the attempt has its own loopback and its own abstract Unix sockets and reaches nothing local to the host. DNS goes to a fixed address that `pasta` forwards to the host's resolver (`--dns-forward`), named in the `resolv.conf` the runner mounts (*untested*, as is running `bwrap` inside the namespace `pasta` makes).
2. **A place for the operator's rule.** Attempts and checks run under the runner user's manager in slices with fixed names, and the runner runs outside them ([Where attempts run](#where-attempts-run)).
3. **What the harnesses need.** The runner prints the destinations that each configured harness declares in `Launch.Needs`, so an operator who allows only some destinations knows what an attempt cannot work without.

The first is the runner's because it is about authority and not about destinations. With the host's network namespace shared, as kindling shares it, an attempt reaches every service listening on the host's loopback and every abstract Unix socket, and some of those trust any local caller or any caller with the same user ID: an X server that admits local connections by user, a `kubectl proxy` or port-forward to the cluster that runs the control plane, a browser's debugging port. An IP rule cannot reach an abstract socket, which belongs to the network namespace and has no address. A separate namespace closes all of these at once and needs no privilege. The connections `pasta` makes for the attempt are its own sockets in the host's namespace, made from inside the attempt's unit, so an operator's rule on that unit's slice still applies to them.

**Judging roles** (the reviewers, the scout, the architecture reviewer, the re-checker and the triager), and the other roles whose template leaves the web tools off (the journey roles and Decisions), have the same network as authoring roles, with their harness's web tools off.

- A judge needs the model API, which is a host name behind addresses that a content network shares with others. Narrowing a judge to it takes a proxy that reads host names, which is the mechanism the maintainer rejected for authoring roles and spikes as one to keep right for a boundary that side channels cross.
- What a steered author can pass to a judge is the diff and its result, which reach the judge whatever its network.
- A judge holds the same authority as any attempt, which is none.

"No web tools" is therefore a launch setting that keeps the harness's provider-side search and fetch off ([delivery.md](delivery.md#equipped-attempts)). A judge's shell can still fetch a page, and the designs do not call that contained. The runner keeps judging attempts in their own slice, so an operator who wants them narrower can do it there without a change here.

| Considered | Outcome |
| --- | --- |
| Share the host's network namespace and leave everything to the operator | Kindling does this. Rejected for the runner: local services that trust local callers become authority an attempt holds, and no IP rule reaches abstract sockets |
| Its own namespace with user-mode networking that filters nothing, and destinations left to the operator | Chosen |
| A filtering proxy with a list of allowed hosts, for every role or for judges only | Rejected, as for authoring roles and spikes ([delivery.md](delivery.md#equipped-attempts), [issues.md](issues.md#what-this-accepts)) |
| Judges with no network, and the model API reached through a forwarder the runner serves | A proxy for one host, with the same cost, and every harness's refresh and telemetry hosts to keep in step. Rejected |
| A VM per attempt | Rejected with spikes as the cost of full containment. An operator may still run the whole runner in one |

### Where attempts run

The runner runs as a system service, `seter-runner.service`, under its own system user. Attempts, fetches and checks are transient units in that user's manager:

```
user.slice/user-<uid>.slice/user@<uid>.service/   # the runner user's manager; the runner is not in it
└── seter.slice
    ├── seter-attempts.slice
    │   ├── seter-attempts-author.slice            # roles whose template turns web tools on, and the fetch
    │   │   ├── seter-attempt-<id>.service
    │   │   └── seter-fetch-<id>.service
    │   └── seter-attempts-judge.slice             # every other role
    │       └── seter-attempt-<id>.service
    └── seter-checks.slice
        └── seter-check-<id>.service
```

The role template's web setting ([roles.md](roles.md)) is the one owner of which slice an attempt joins, so no second list of judging roles exists. The runner starts the slices when it starts and never stops them, so their cgroups exist for as long as the manager runs, which a rule that names a cgroup by path needs. A user of its own also keeps the maintainer's session away from attempts on a laptop: their files, their agent and bus sockets, and any local service that admits callers by user ID. The maintainer signs each harness in once as that user, outside any attempt.

### What an operator can put there

| Mechanism | Reaches | Enforced | Notes |
| --- | --- | --- | --- |
| `IPAddressDeny=` and `IPAddressAllow=` in a drop-in for `user-<uid>.slice`, in the system manager | Every attempt, fetch and check, and never the runner | Yes: the system manager attaches a cgroup BPF filter there, and settings on a slice combine with those of the units below it (*untested* that it holds for the user manager's delegated subtree) | Allow `localhost`. The filter sees every socket in the cgroup, including the loopback inside an attempt's or a check's own namespace, which tests use. The host's loopback is out of an attempt's reach anyway |
| The same settings in a drop-in for one of the runner user's slices, such as `seter-attempts-judge.slice` | Nothing | No. A per-user manager cannot attach BPF programs, and the kernel's maintainers declined to let it ([sys_bpf() access control via /dev/bpf](https://lore.kernel.org/bpf/514D5453-0AEE-420F-AEB6-3F4F58C62E7E@fb.com/t/)). systemd documents the neighbouring IP accounting and `NFTSet=` as system-only | Use one of the two rows below |
| An nftables rule in the output chain matching `socket cgroupv2 level 6 "user.slice/user-<uid>.slice/user@<uid>.service/seter.slice/seter-attempts.slice/seter-attempts-judge.slice"`, or `level 5` for every attempt | One slice of attempts | Yes, from root, for every connection that leaves the host's namespace, which with `pasta` is all of an attempt's traffic | nftables resolves the path when the rule is loaded, so the rule is loaded after the runner has started and again after its manager restarts (*untested*). It never sees an attempt's own loopback |
| `NFTSet=` on `user@<uid>.service`, with nftables rules matching that set | Every attempt, fetch and check | Yes: a system unit, from systemd 255. systemd adds the cgroup to the set when the unit starts, which removes the ordering problem of the row above (*untested*) | The alternative to the first row for every attempt at once, when the operator writes nftables rules rather than systemd settings |
| `PrivateNetwork=` or `RestrictAddressFamilies=` | The unit the runner sets them on | Yes in user units, through a user namespace or seccomp | All or nothing for a whole address family. The runner already applies what it needs of these itself |
| A VM or a separate host for the runner, with a firewall at its edge | The runner and its attempts together | Yes | The runner's own destinations (GitHub, the control plane, Nix and module caches) must stay open, and attempts reach them too, which holds no authority because no attempt has a credential for them |

What an operator writing a rule needs to know:

- **DNS.** An attempt's queries leave through `pasta`, from the attempt's unit, to the host's first resolver. When that is a stub on loopback, such as systemd-resolved's `127.0.0.53`, a rule that denies loopback breaks DNS. When it is the router, a rule that denies the private ranges (RFC 1918, and IPv6 link-local for a resolver advertised that way) breaks DNS. Allow the resolver's address explicitly.
- **Localhost and abstract sockets** are the attempt's own, as above. Kindling's attempts share the host's: on a machine that runs kindling, every service on the host's loopback and every abstract Unix socket is within an attempt's reach, and no rule above changes that.
- **Journey VMs** are addresses on the host, and an attempt can reach them unless a rule denies their network. The journey allowlist does not depend on such a rule ([Journey commands](#journey-commands)).
- **Nothing here has been tried on a runner.** The rows marked *untested*, the levels in the nftables path, and the behaviour of each harness behind `pasta` are what [#30](https://github.com/katl-dev/orchestrator/issues/30) establishes, and this section is corrected with what it finds.

### The model credential in public text

An attempt can read its harness's sign-in and has the network, so a steered agent can send the sign-in anywhere. That is accepted ([delivery.md](delivery.md#equipped-attempts)): it acts on the model account alone and is revoked by signing in again. Public text adds nothing to that risk for an agent that means to leak, which needs no commit to do it. What public text adds is the accident: an agent that prints its environment while debugging and quotes it in a summary, or writes a fixture from a file it found. Once posted the value is public, and it is kept in a repository's history.

**Proposed.** The runner refuses to publish text that contains the exact value of any credential it exposes to an attempt. It is the one owner of the check because every public text from an attempt leaves through it, and because the control plane never holds a model credential to compare against.

- **What is secret.** From each credential path an adapter declares, and from the scratch tokens, the runner takes every JSON string value of at least 20 characters, or each whitespace-separated token of at least 20 characters in a file that is not JSON. It reads them when the attempt starts and when it ends, and keeps every value it saw until the attempt's output has left, so a token refreshed during the attempt is still found. No harness's file format is read for this.
- **Forms.** The value as it is, in base64 (standard and URL alphabets, at each of the three alignments), in hexadecimal and percent-encoded.
- **Where.** Every push, which means each new commit's message and the blobs it adds, attempt refs and kept work included. Every result field and declared file before it is reported. Everything else the runner sends off the machine: events, logs, check reports and journey evidence.
- **On a match in a commit, a result field or a file**, nothing is rewritten. The attempt ends `failed` with the reason `credential`. None of its output is pushed or reported, its worktree changes and kept work are discarded, and the next attempt starts fresh from the branch without resuming the session. A second such end on the same work item makes it Action needed ([issues.md](issues.md#action-needed)), because something in its inputs keeps leading there and only the maintainer can sign in again.
- **On a match in the runner's own text** (logs, events, check reports, evidence) the value is replaced by a marker that names the harness, since that text is a record the runner needs and it is not public until something posts it.

This does not find a value that was transformed in any other way, and it does not stop a deliberate leak. GitHub's secret scanning push protection stays on and is never bypassed, as a second check that is not relied on: it recognises only the formats that its partners register, which need not include a subscription's sign-in.

| Considered | Outcome |
| --- | --- |
| Accept it with the leak through the network | Rejected: an accident needs no steering and is the likelier way a sign-in reaches public text, and it is cheap to stop |
| Rely on push protection | Rejected as the only check, for the reason above |
| A rule in the instructions, or a model that reads outbound text | Rejected: a boundary held by instructions |
| Keep the sign-in out of the sandbox, behind a proxy that adds it to requests | Rejected: a proxy, and each harness refreshes its sign-in in its own process |
| An exact-value check in the runner on everything it sends off the machine | Chosen |

### Journey commands

The journey runner role uses the product as a user with a command allowlist ([journeys.md](journeys.md)). Today a harness hook enforces it, which holds only on that harness and only while the hook does. **Proposed.** The runner is the only way into the VM, and it applies the allowlist.

- The runner boots the VMs outside any sandbox, with the target repository's tooling, and holds the login to each guest's user account. The journey attempt holds no credential for a guest. It gets no worktree, no `/dev/kvm`, no hypervisor socket or console and no `AF_VSOCK`, only the user documentation the journey configuration names, mounted read-only.
- The agent runs `journey-exec [--vm <name>] -- <command> <args>`. The command sends the argument list over the attempt's journey socket. The runner checks the command name against the allowlist, runs the arguments as the guest's user with no terminal and no shell between them, under a time limit and an output cap, and returns the output and exit status. Pipes and filters run in the attempt's own sandbox on what comes back.
- The runner appends every request to the evidence record, refused ones included, with its arguments, output, exit status and time. The record and the restriction are one chokepoint, and the runner replays a surprise through the same path without a model.
- The allowlist comes from the journey configuration on the default branch ([control-plane.md](control-plane.md#review-findings), proposal 3), never from the work item's commit, so a change cannot widen what its own journey may run. A journey spec may name only sets that configuration defines, such as a debugging set.

This holds without a route rule. An attempt can reach a guest's addresses through `pasta`, so the target repository's VM tooling must give guests no login without the runner's key and no service that acts without credentials on an address the host can reach. That is a condition of the contract, not code here. What an allowed command can do inside the guest, such as a tool with its own way to run a shell, is the allowlist's content and the target repository's concern; the runner guarantees only that every command from the agent passes the check and the record. Harness hooks may still refuse commands as a convenience where a harness has them, and nothing relies on them.

## Hermetic environment

Status of this section: the requirement is decided ([north star](../north-star.md), principle 9); the mechanism below is proposed, except where a paragraph marks kindling's established behaviour. It settles [#45](https://github.com/katl-dev/orchestrator/issues/45). Which mounts each sandbox profile holds beyond the environment, and how devices reach them, stays the sandbox design's ([#18](https://github.com/katl-dev/orchestrator/issues/18)).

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

**Identity.** The environment's store path is its identity. It is recorded on every Attempt and in every check report, together with the commit, so two results can be compared only when both match. The runner then needs little itself: Nix, systemd, bubblewrap, `pasta` ([Network](#network)), the harness sign-ins and, for VM work, KVM.

The target configuration names the shell, and the commit declares it ([target-repository.md](target-repository.md#the-file)):

```toml
[environment]
shell = "default"                       # devShells.<system>.<shell> of the flake at the repository root
systems = ["x86_64-linux"]              # Nix systems the shell is declared for; absent means every system
cache_variable = "KATL_DEV_CACHE"       # set to the fixed cache path below
paths = ["/dev/kvm"]                    # devices; which profile gets them is #18's
```

- The flake is the one at the repository root, and `<system>` is the runner's Nix system (`nix config show system`). The runner advertises its system as a label, `system/<system>`, and the scheduler leases a work item only to a runner whose system is in `environment.systems`. Results of two systems never compare, because their store paths differ.
- The shell's variables are what the commit declares. A shell's `shellHook` is not run: the runner reads the shell's exported variables and never runs a script to enter it, so a target sets a variable as an attribute of the shell. A variable that only a hook sets is absent in every sandbox, on every runner alike.
- Every command of the target configuration runs in the shell of the commit it runs from, and the Host profile in the shell of `trusted/main` ([target-repository.md](target-repository.md#how-a-command-runs)). An attempt and its checks share one environment, so the focused check an agent runs and the runner's check see the same tools.

### Realising the shell

The runner realises a shell in Prepare, in the reload after each finished turn, and for `trusted/main` when it moves. Each holds the `build` slot ([finding 6](#6-an-attempt-holds-its-agent-slot-while-the-runner-checks)) and is bounded by `commands.timeout`.

1. **The source.** The runner gives Nix exactly the files the commit, or the round's commit to be, contains: in Prepare the commit itself; after a turn the tree of the worktree's tracked and untracked files that are not ignored, written through a temporary index, which is what the round would commit. Nix never sees ignored files, build outputs or caches in the worktree, so the identity is a function of a tree hash. The tree hash is the key of an evaluation cache in `runner.db`: a reload whose tree equals the last one evaluated reuses its result without calling Nix.
2. **Evaluate and build.** The runner calls Nix once per source with the shell's installable, `--no-update-lock-file` and the profile option that `nix develop` and `nix print-dev-env` share, pointed at `env/<tree>` under `SETER_RUNNER_ROOT`. Nix builds the shell's environment derivation, the modified copy of the shell that records the environment `stdenv` sets up, through the daemon, and the profile is a garbage-collection root for its output. `--no-update-lock-file` makes a missing or incomplete `flake.lock` an error, so an unlocked input is never resolved through the host's flake registry or the network's latest.
3. **The environment.** From the recorded output the runner takes the exported variables, drops those that describe the build rather than the shell (`HOME`, `TMPDIR` and its aliases, `NIX_BUILD_TOP`, `PWD`, `OLDPWD`, `SHLVL`, `TERM`, `SHELL`, `out`, `outputs`, `NIX_LOG_FD`, `builder`), and computes the closure of the output with `nix path-info --recursive`. The closure is what the sandbox mounts.

**What the runner's Nix must be.** The machine's Nix configuration is the one host setting that reaches every result, so the runner checks it at start and does not advertise `agent` or `build` slots while it fails: the build sandbox is on (`sandbox = true`) and `accept-flake-config` is false, so a flake's `nixConfig` cannot add substituters, turn the sandbox off or set options on the runner's behalf, even where the runner's user is a trusted Nix user. No sandbox reaches the daemon, so the runner's own calls are the only ones that carry that trust. Substituters are the machine's and are trusted to return the path they are asked for; a substituted path is the same store path as a built one.

**Untrusted flakes.** A flake in a pull request is code an agent wrote. Flake evaluation is pure: it reads no host path outside the source and its locked inputs, no environment variable and no current time. It fetches only inputs the lock file names, checked against their hashes, and every build, including an import from a derivation, runs in the daemon's build sandbox. What the evaluation can cost is time and store space, both bounded by the timeout and the disk lifecycle. Its output is used only inside the work item's own sandboxes.

**Failures.** In Prepare at a commit the default branch already holds, a shell that does not evaluate or build is a defect of the target and not of the work item: the runner reports an environment error on its status, the attempt does not start and counts against no limit, and the control plane leases no work of that system until the default branch's shell realises. At a commit of the work item's own branch, or in a reload after a turn, the change broke its own environment: the runner reports it as it reports a command that could not run, with the last 40 lines of Nix's log ([target-repository.md](target-repository.md#how-a-command-runs)), to the agent through the [environment need](issues.md#the-environment-need) report when the turn asked for a reload and as the round's failure otherwise.

### Turning it into a sandbox

The environment is mounted, not copied, and nothing else of the host's software is visible.

- **The store.** The sandbox's `/nix/store` is an empty tmpfs onto which each path of the closure is bound read-only, one bind per path. The agent sandbox adds the closure of the harness (below). No other store path is visible, so a script that names a store path by its absolute path finds it only when the commit's closure holds it, and the daemon's socket and database are absent: no sandbox can build or add to the store.
- **Interpreter paths.** `/usr/bin/env` and `/bin/sh` are symlinks to the `env` and `bash` the shell's `PATH` provides, so scripts that name their interpreter by those paths run the commit's. A shell that provides neither fails at the runner, before any command runs.
- **Host files.** One CA bundle at `/etc/ssl/certs/ca-certificates.crt`, from the runner's own pinned closure and never from the host, in every sandbox, because some tools refuse to start without trust roots and a check that has no network cannot use them to change a result. A generated `/etc/passwd` and `/etc/group` holding only the fixed user, and `/etc/hostname`. A sandbox that has the network also gets the host's `/etc/resolv.conf` and `/etc/hosts`, which choose where names resolve and cannot change an offline check. Nothing else under `/etc`.

**Fixed paths.** Every sandbox has the same layout, and the roles package renders these paths into the instructions ([roles.md](roles.md#what-code-derives-from-it)), so the role's attempts share them as a prefix. One package owns the constants, and both the runner's sandbox and the roles package import it, so a path is never spelled twice.

| Path | What | Access |
| --- | --- | --- |
| `/work` | The worktree: the work item's, the shared review worktree, or `trusted/main` for the Host profile | As the profile and the role's access say |
| `/launch` | The adapter's files for the attempt and the brief's material | Read-only |
| `/out` | The attempt's output folder, in the work item's `reports/` ([roles.md](roles.md#results-and-files)) | Read-write |
| `/tmp` | The scratch folder: a directory of the unit on disk, not memory, removed when the unit stops | Read-write |
| `/cache` | The work item's cache, which `environment.cache_variable` names ([Disk lifecycle](#disk-lifecycle)) | Read-write; absent in the Host profile |
| `/home/agent` | `HOME`, empty for each unit except the harness's own session paths, which the adapter declares under it | Read-write |
| `/nix/store` | The closure | Read-only |

The working directory is `/work`, the user is `agent` with uid and gid 1000, and the hostname is `seter`.

**Fixed variables.** The environment is the shell's variables, then these, which override them: `HOME=/home/agent`, `USER` and `LOGNAME=agent`, `LANG=C.UTF-8`, `TZ=UTC`, `TMPDIR=/tmp`, `TERM=dumb`, `SSL_CERT_FILE` and `NIX_SSL_CERT_FILE` naming the CA bundle, `NIX_BUILD_TOP=/tmp` because Nix's compiler wrappers fail without it, and the target's `environment.cache_variable=/cache`. An agent sandbox then adds the adapter's `Launch.Env` ([agent-layer.md](agent-layer.md#interface)). Nothing else: no variable names a target's language or tool, so a setting such as Go's `GOTOOLCHAIN=local` is the target's to make in its shell.

### Identity and caches

**Identity.** An environment's identity is the store path of the shell's environment output. It covers every input of the shell, the system included, and it is what Nix already computes, so the runner derives no hash of its own. Every Attempt and every command run records it, together with the commit and the runner's version, which fixes the variables and paths above; two results compare only when all three match ([target-repository.md](target-repository.md#how-a-command-runs)).

**Caches by environment.** The shared cache root holds one cache per identity, `~/.cache/seter-runner/<identity>/`, written only by builds from `trusted/main` in that environment. A work item's cache is cloned from the shared cache of its own identity, or starts empty when there is none. It is never seeded from a cache of another identity, even the previous one, because the requirement must not rest on each tool keying its cache by its own version. The cost is a cold cache for the first work items after a toolchain update and for a pull request that changes the flake; it is measured as the cache hit share by identity age with the disk metrics ([Disk lifecycle](#disk-lifecycle)).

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

### Kindling

**Established.** Kindling evaluates the shell with `nix print-dev-env --json` on the worktree as a `path:` flake, on the host, before each attempt and after each turn, drops the same build-only variables, and runs every command under bubblewrap with the shell's variables plus a fixed set, `/work`, `/launch` and `/home/agent` as fixed paths and `kindling` as the hostname. It differs from the proposal above in five ways, each of which the runner does not copy:

- It binds the whole of `/nix/store`, so a store path outside the commit's closure is reachable by its absolute path.
- Its identity is a hash of the shell's variables, not the store path, and it records no machine.
- It binds the host's CA bundle, and its fixed set includes Go's `GOTOOLCHAIN` and `GOTELEMETRY`, which name the target's language.
- `path:` on the worktree copies ignored files and build outputs into the store and into the identity, and an unlocked input would resolve through the host's registry.
- It looks a harness up on the host's `PATH`, requires only that it resolve into `/nix/store`, and pins no version.

None of these has caused an observed failure; they are listed so that a kindling change that meets one knows the target.

### Open questions

- Does the evaluation cache's key need narrowing to the files the flake reads? Copying the whole tree into the store on every reload whose tree changed costs time on a large repository, and the reload's duration, measured with the slot waits, decides it.
- Should a target be able to declare its caches content-addressed, so a new identity's cache is seeded from the previous one? Only if the cold-cache cost measured above is large.
- Nested bubblewrap inside the check sandbox, which the test needs, is assumed to work wherever unprivileged user namespaces are allowed; it is unverified on the runners' kernels.

## Disk lifecycle

Status of this section: proposed.

**Requirement.** A runner's disk use stays bounded without anyone cleaning up after it. Every byte the runner or an attempt writes has an owner with a release condition, and a runner that has run for months holds what its live work needs, its caches up to their limit, and nothing else.

**Evidence.** On the agent team's host, 264 worktrees held 523G. 298G of that was gate builds, each worktree's starting from an empty mkosi cache. Another 40G was Go caches duplicated per worktree. Logs, scratch files and abandoned directories also collected under `~/.local/state/katl-dev`. Nothing owned removal, so removal happened only when someone noticed the disk filling.

**Ownership is derived from the layout.** Every directory under `SETER_RUNNER_ROOT` maps to one record in `runner.db`: `work/wi-<n>` to a WorkItem, `review/<pr>-<sha>` to a PR head, and the caches to their environment identity. The runner does not keep a separate list of things to delete. A reconcile pass compares the directories with the live records and removes every directory whose owner is gone, so a crash between creating a directory and recording it leaves an orphan the next pass finds. The same pass covers what lives outside the filesystem but follows the same owner: libvirt domains, networks and volumes created for a work item are released through the target's `journeys.clean` from `trusted/main`, given the identifiers still live ([target-repository.md](target-repository.md#journeys)).

**Release conditions.**

| Owner | Released when | Kept until then |
| --- | --- | --- |
| Work item | It closes, and the control plane has acknowledged every result of its attempts; a runner reports a commit only after pushing it to its attempt ref ([Pushes and fencing](#pushes-and-fencing)) | Worktree, reports, build outputs |
| Review worktree | The PR's head moves or the PR closes | Everything |
| Attempt reports | They reach the orchestrator, and the work item closes | Raw stream and logs in `reports/` |
| Attempt scratch | The attempt's unit stops | Nothing: the sandbox's `/tmp` is private to the unit |
| Cache | It is the least recently used and the cache is over its limit, or its environment identity is no longer in use | Everything; deleting a cache never changes a result |
| Environment root (`env/<tree>`) | No work item, review worktree or cache uses its environment | The profile; its store paths stay until the machine's Nix collects them ([Hermetic environment](#identity-and-caches)) |

**Disk pressure.** The runner reports free space and usage per owner in its heartbeat. Below a low watermark it stops advertising `mkosi` and `vm` capacity, so no new large work lands on it, and evicts in this order: caches by least recent use, review worktrees, then build outputs (`_build`) of work items with no running attempt. It never deletes a work item's worktree while the item is open. The source is small, and a worktree with unpushed commits would lose work. If the runner is still below the watermark after eviction, it reports `disk-pressure` and the orchestrator stops leasing to it.

**Caches are shared by cloning.** The target repository owns how its tools share and clone build data (katl-dev/katl#1486). The runner points that tooling at one cache root through the single variable the repository names in its target configuration, `environment.cache_variable` (`KATL_DEV_CACHE` for katl; [target-repository.md](target-repository.md#the-file)). Agent-written code must not write a cache that trusted builds or checks later read ([Caches](#caches)), so each work item gets two caches, one its attempts write and one its fetch and checks write, each seeded from the shared cache of its environment identity ([Hermetic environment](#identity-and-caches)) by a reflink clone where the filesystem supports it. Only builds from `trusted/main` write the shared cache. On btrfs, XFS or ZFS the seed costs no space until a build changes it. Elsewhere both start empty, as a work item does today. `SETER_RUNNER_ROOT` and the cache root must be on one filesystem for clones to work. The runner checks this at start and reports a runner that cannot clone, rather than refusing to run.

**Measured, not assumed.** Usage per owner kind and the count of orphans found are recorded with the runner's metrics ([budget.md](budget.md)). An orphan means some path writes outside its owner, which is a defect to root-cause, not a routine sweep result.

## Pushes and fencing

Status of this section: proposed. It takes up [review findings 1 and 2](#review-findings) and rests on the ledger of [control-plane.md](control-plane.md#the-ledger), which is itself proposed and supplies the generations and the fence on results. Kindling's established behaviour is different and stays so: it is one process that holds every lock, and it pushes a pull request's branch itself, with the maintainer's sign-in and `--force-with-lease` against the head it expects. With no second writer it needs no fence, and nothing in this section applies to it.

**Requirement.** Only a WorkItem's current lease changes what its pull request shows, whatever any runner's clock says and whether or not the store survived. A runner that lost its lease keeps its work, and that work changes nothing anyone reads. No credential a runner holds can write the default branch, a release branch, a tag or a WorkItem's branch. The control plane can tell, from what it recorded, which heads a runner produced under a lease, because the delivery design admits a head's diff and CI logs only then ([delivery.md](delivery.md#what-a-model-may-read)).

**Generations.** A lease's generation is its ledger line's: one more than the highest in the item's ledger, written to GitHub before the lease is granted ([control-plane.md](control-plane.md#the-ledger)). The runner receives it with the lease and reports it in every sync. Nothing pushes without a lease, so a job that writes the branch without a model, such as a clean rebase, is leased like an attempt and gets a line with no usage, whose role counts toward no attempt limit.

**Attempt refs.** Each lease has one ref, `refs/katl/attempts/<issue>/<generation>`. It lies outside `refs/heads` and `refs/tags`, so it is no branch, opens no pull request and starts no workflow. A runner pushes only to the refs of generations it was granted, and it may do so at any time, including after it lost the lease: that is where a late runner's work lands. The first push creates the ref and fails if it exists. Later pushes use `--force-with-lease` against the commit the runner last pushed there, so a passing round or a salvage replaces the ref's value. A repeat is detected by the ref already holding the commit, which makes it a no-op.

**The push rule.** The runner pushes, and only after GitHub accepted the push does it report the generation, the commit, the head that commit replaces (the head its lease started from, or its own commit the branch was last moved to) and whether it is a passing round or a salvage. The report rides in every sync until acknowledged. The ledger writer for the item's issue, the one worker that writes its lines ([control-plane.md](control-plane.md#the-ledger)), then:

1. Records the commit on the line, read from GitHub and not the cache, so the line names a commit before any branch shows it.
2. For a passing round whose line is `open` and the latest among the item's lines whose roles write the branch, moves the branch in one GraphQL `updateRefs` call: the expected value is the replaced head (all zeros when the branch must not exist yet), the new value is the commit, and the update may be a non-fast-forward, as a rebase needs. A branch already at the commit is a repeat and counts as moved.
3. Otherwise moves nothing. The commit is the salvage copy.
4. Acknowledges the report, saying whether the branch moved, which tells the runner the head its next round replaces.

Whether a line is `open` is the control plane's decision on its own clock, made when it expires the line; the runner's view of its lease never enters the rule. Because one worker per issue writes the lines and moves the branch, a move never interleaves with an expiry or a grant for the same item, and the expected head stops any writer the ledger does not know of.

A failed compare means an account with the ruleset's bypass, in practice the maintainer, moved the branch. The control plane does not retry: it tells the runner to stop the attempt, settles the result that follows as `fenced`, and the next attempt starts from the new head with the stopped attempt's commit applied. A maintainer who pushes to a branch under work costs that attempt.

**Salvage.** The next attempt applies, uncommitted, the commit recorded on the latest of the item's lines that write the branch, when the branch does not already contain it ([delivery.md](delivery.md#handing-over)). It is taken from the line and fetched by its hash, never from whatever the ref holds now, so a ref overwritten later does not change what the next attempt receives. Earlier generations' refs stay until the item closes but are not applied. When the item is closed and none of its lines is `open` or `ended`, the control plane deletes its attempt refs, and it deletes them again after settling a late runner's report for the closed item, which may have pushed one anew. Deleting a ref that is already gone is a no-op, so a repeat costs nothing. No runner needs a ref after that: a result for a settled line is acknowledged and never applied.

**The push token.** Two GitHub Apps are installed on the target repository, and the control plane holds both private keys:

| App | Permissions | Used by |
| --- | --- | --- |
| Orchestrator | Issues, pull requests, contents, checks and the rest of what the controllers do | The control plane, which moves branches and merges |
| Runner | Contents write and metadata read, nothing else | Runners, for pushes to attempt refs |

The control plane mints a runner App installation token narrowed to the target repository and to contents write, and hands it to a runner in a sync answer when the runner reports something to push, with its time left as a duration, as for a lease. A runner holds at most one, asks for the next before it runs out, and keeps it in memory: never on disk, never in the mirror's configuration and never in a sandbox, and it hands it to `git` for one push through a credential helper. A push that GitHub rejects for an expired token waits for the next sync. The token is not bound to a lease, because GitHub cannot bind it to anything narrower than the App and the repository, and a runner that lost its lease needs it to push its salvage. What confines it is the ruleset.

**Protecting branches and tags.** The target repository carries two rulesets, which the maintainer creates once:

- *Confinement*: every branch and every tag; creation, update and deletion restricted; the bypass list holds the orchestrator App, the repository administrator role and any other automation that writes branches, and never the runner App. A runner token can then write only refs outside `refs/heads` and `refs/tags`.
- *The default and release branches*: a pull request with the required checks, no force push and no deletion, as the target repository already requires. The orchestrator App is not on its bypass list either, so the control plane, too, changes them only by merging a pull request that passed.

The control plane reads the target repository's rulesets at start and on every resync and mints no runner token while the confinement ruleset is missing, not active, or lists the runner App. A runner then cannot push, its rounds wait, and the maintainer is notified: a misconfigured repository is theirs to fix, and failing closed costs time and not branches.

**What the runner token can still do.** Contents write cannot be narrowed further. Beyond attempt refs it can edit draft or mutable releases, send a repository dispatch event and overwrite another lease's attempt ref. The target-repository contract ([control-plane.md](control-plane.md#review-findings), proposal 3) therefore requires immutable releases and no workflow that publishes or acts with authority on `repository_dispatch`. An overwritten attempt ref changes no line, so it can spoil a salvage copy and admit nothing. The token never enters the sandbox, so reaching it takes a compromised runner host, which also holds that runner's harness sign-ins; it is the host's trust, not the agent's.

**Which account pushed a head.** The admission rule's case "a runner pushed the head under a lease" is read from the ledger, not from GitHub's record of the pusher: a head is a runner's when its hash is the commit a ledger line records. The commit reached that line through the runner's authenticated sync ([deployment.md](deployment.md#transport-and-routes)), and its hash names its content, so the rule needs no runner identity on GitHub and no attempt ref's current value. GitHub's pusher field is needed only to admit a head that the maintainer pushed, which [#65](https://github.com/katl-dev/orchestrator/issues/65) establishes; the repository activity listing, which names the actor of each push and force push to a ref, is the candidate. Until then such a head is not admitted, as the rule already fails closed.

**Two runners, one branch.** Runner A holds generation 4 of item *n* and its laptop sleeps.

1. The grace period passes on the control plane's clock. The ledger writer marks line 4 `expired`, writes line 5 `open` with the branch's head *H*, and the lease goes to runner B.
2. B pushes `refs/katl/attempts/n/5` and reports a passing round replacing *H*. Line 5 is open and the latest, so the branch moves from *H* to B's commit.
3. A wakes. Its token may still be valid, since a token lasts an hour, so it may push before it syncs; it can only push to `refs/katl/attempts/n/4`, which nobody reads. A round it reports finds line 4 not `open`, and nothing moves.
4. A's next sync tells it to stop attempt 4. It stops the process, pushes the salvage to its ref and reports the result. Line 4 records its usage and is settled `fenced`, and the report is acknowledged.

The branch holds only B's work, A's work stays on its ref until the item closes, and the attempt counts as failed. The outcome is the same if A reports before any line 5 exists, because line 4 is no longer open, and if the store was lost in between, because the generations and states are on GitHub. Had A woken inside the grace period, its sync would have renewed line 4 and it would have carried on.

| Considered | Outcome |
| --- | --- |
| Runners push the pull request's branch with `--force-with-lease` against the head they expect | Rejected as the fence, kept as the compare. A compare stops a writer that did not see the current head, not a stale lease: runner B granted at head *H* has not pushed yet, a woken A pushes over *H* and succeeds, and B's push then fails. Kindling is safe with it only because it is the one writer. |
| The runner declines to push once it believes its lease ran out | Rejected. It rests on the runner's clock, and a laptop that slept cannot know for how long. |
| Revoke a runner's token when its lease expires | Rejected. The fence would need the store to remember the tokens it minted, so after a loss it would hold only once they expired an hour later, and a runner that lost its lease could not push its salvage. |
| One App, its runner tokens narrowed to contents write | Rejected. A ruleset's bypass names an App, not a token, and the orchestrator App must move branches and merge, so its runner tokens could write any WorkItem's branch. The second App costs one registration and one key. |
| A deploy key or fine-grained token per runner | Rejected. Each is a standing secret on a laptop that the maintainer creates and rotates, and a runner's identity on GitHub adds nothing the authenticated sync does not already give. |
| Attempt refs as branches under a prefix that the confinement ruleset excludes | The fallback if GitHub refuses pushes outside branches and tags. Its costs are push workflows on every round, which the target-repository contract would have to make ignore the prefix, and the refs in the branch list. |

## Credentials and isolation

- Harness sign-ins stay on the runners, under the runner's own user. The orchestrator never holds them and never sees prompts beyond the brief it wrote. An attempt reads its own harness's sign-in, and the runner keeps it out of public text ([The model credential in public text](#the-model-credential-in-public-text)).
- GitHub: a GitHub App for the orchestrator (issues, PRs, labels, webhooks, moving branches); runners push with a short-lived token of a second App that a ruleset confines to attempt refs, and hold no standing GitHub credential ([Pushes and fencing](#pushes-and-fencing)).
- Release tags and publication stay with the target's Release action, which the Release controller drives on recorded evidence ([releases.md](releases.md#candidates-and-the-final)). No worker can publish.
- Secret scanning push protection is never bypassed; a worker that hits it stops and reports.

**Isolation.** Workers get no `sudo` and run no clean-up; the target repository's commands run in the sandbox profiles of [target-repository.md](target-repository.md#how-a-command-runs), and VM clean-up runs only through `journeys.clean` from the trusted checkout. The runner enforces the boundary with the agent and check sandboxes ([Sandboxes](#sandboxes)), and none of it rests on a rule the agent is told.

## Open questions

- How long should a fix round wait for the runner that holds the session before starting fresh?
- What are the cache limit and the low watermark, and are they per runner or a share of the filesystem?
- Are runners ever pods? The design assumes local machines, and the home cluster has no sandboxed runtime ([deployment.md](deployment.md)).
- [Pushes and fencing](#pushes-and-fencing) assumes three GitHub behaviours that no experiment has confirmed: that an installation token may push a ref outside `refs/heads` and `refs/tags` and that such a push starts no workflow; that `updateRefs` moves a branch to a commit reachable only from such a ref; and that a branch the orchestrator App moves this way runs the pull request's workflows as a push would. The first has a fallback in that section; the others have none, and are checked on a private repository with both Apps installed before the runner pushes.
- Does each harness work behind `pasta`, inside a `bwrap` sandbox nested in its namespace, and does an IP filter on `user-<uid>.slice` reach the user manager's delegated subtree? [#30](https://github.com/katl-dev/orchestrator/issues/30) tries both, and [What an operator can put there](#what-an-operator-can-put-there) is corrected from what it finds.
- How does each harness refresh a sign-in that sandboxes of several work items share, when each work item has its own session directory? This is the refresh question of [finding 5](#5-the-model-credential-is-inside-the-sandbox), and its answer decides whether the credential is mounted as one file or as a directory.

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. Unless a finding is marked resolved, its proposal is not yet agreed and is not reflected in the text above. A resolved finding's resolution is itself proposed, as the text above is.

### 1. A runner whose lease has expired can still write to the branch

A sleeping laptop loses its lease, the attempt is rescheduled elsewhere, and the laptop wakes and follows "lease lost: stop it and push what it has". Two runners then push to one branch, and the orchestrator cannot stop it because pushes go from the runner to GitHub directly.

**Proposed.** Runners never push to the PR branch. Each lease carries a generation that increases per WorkItem, and a runner pushes only to its own attempt ref, named by WorkItem and generation. The control plane moves the PR branch to an attempt's commit through the GitHub API, and only for the current generation. The fence is then enforced in the one place that knows which lease is current, a late runner's push lands on a ref nobody reads and serves as the salvage copy, and CI runs when the PR branch moves and not on every intermediate push. The cost is attempt refs to delete when the WorkItem closes.

**Taken up** in [Pushes and fencing](#pushes-and-fencing), which is part of the text above and is itself proposed. The generation is the ledger line's, the branch moves only for an `open` line that is the latest, with the expected head as a compare, and the outcome for two runners on one branch is stated there.

### 2. GitHub has no token scoped to branches

Fine-grained tokens and App installation tokens are scoped to repositories and permissions, and the credentials section relies on "a narrower token scoped to branches".

**Proposed.** The orchestrator mints a short-lived installation token for each lease, limited to the target repository and to writing contents, and hands it over with the lease; the runner holds no standing GitHub credential. Repository rulesets, with the App outside their bypass lists, keep it off the default and release branches. With proposal 1, a runner's token is only ever used on attempt refs. It could still write another WorkItem's branch if the runner itself misbehaved; the agent cannot, because the token never enters the sandbox. A second App for runners, confined by ruleset to attempt refs, closes that if it is wanted.

**Taken up** in [Pushes and fencing](#pushes-and-fencing), with the second App required rather than optional: a ruleset's bypass names an App and not a token, so only a separate App keeps a runner's token off every branch. The token is minted per runner on demand rather than per lease, because a runner that lost its lease still pushes its salvage.

### 3. The Check step runs agent-written code outside the agent's sandbox

The runner runs the checks on code the agent just wrote, with the runner's own access to credentials, state and the network.

**Proposed.** Checks run in a second sandbox profile: the worktree and a build cache writable, no network, no credentials and no harness session. The agent's own focused runs happen in its own sandbox through the focused check, which is the target repository's quiet check command ([target-repository.md](target-repository.md#the-focused-check)) and no client of the runner; an earlier form of this proposal ran them in the check sandbox through a socket, which an agent that may run its own code no longer needs. Their result is never evidence ([delivery.md](delivery.md#the-inner-loop)). Agent-written code must not write a build cache that trusted builds later read, so each work item writes to its own cache layered over a shared read-only one.

**Resolved** in [The check sandbox](#the-check-sandbox) and [Caches](#caches), which are part of the text above. Each work item has a check cache that only its fetch and checks write and an agent cache that only its attempts write, both seeded from the shared cache that only trusted builds write, so a check does not read what an agent wrote either.

### 4. bubblewrap cannot restrict the network to one destination

A network namespace is all or nothing, so "only the model API" needs a mechanism the design does not mention, and builds need their downloads done before the network is cut.

**Withdrawn for authoring roles.** The proposal was a forward proxy that allows only the hosts the adapter declares. The maintainer has decided that every role that writes a change has the whole network ([delivery.md](delivery.md#equipped-attempts)), so those attempts share the host's network and no proxy is built for them. For the judging roles, which need only the model API, the proxy remains possible and is an open question of the sandbox design ([#18](https://github.com/katl-dev/orchestrator/issues/18)). Checks have no network at all, and the runner fetches what the commit declares before each one.

**Resolved** in [Network](#network), which is part of the text above. No proxy is built for judging roles either: they have the same network as authoring roles with their web tools off, an operator restricts destinations for any slice of attempts, and the runner gives each attempt its own network namespace so that nothing local to the host is shared with it.

### 5. The model credential is inside the sandbox

A harness signed in with a subscription reads its credential from disk, so the agent can read it too, while the design says agents hold no credentials.

**Proposed.** Accept it as a stated exception and bound it. Principle 3 is about authority over the repository and the control plane, and the north star should say so and name the model credential as the exception. The adapter declares the credential path and the sandbox exposes only that path. With the network in the attempt nothing confines where it could be sent, which the north star lists as an accepted risk: it acts on the model account alone and is revoked by signing in again. Each adapter's issue must also establish how its harness refreshes a sign-in when several sandboxes share it.

**Resolved** in [Sandboxes](#sandboxes), which is part of the text above, except for the refresh, which stays an [open question](#open-questions). Principle 3 of the north star names the sign-in as readable, the sandbox exposes only the declared paths, and the runner refuses to publish text that contains a credential's value ([The model credential in public text](#the-model-credential-in-public-text)).

### 6. An attempt holds its `agent` slot while the runner checks

During Check the model is idle but its `agent` slot is taken, and the attempt then also needs a `build` slot, which it can wait for while it holds the first. An earlier form of this proposal kept that and avoided deadlock by acquiring slots in one order. That still leaves a job holding a slot it does not use while it waits for another, and it never says which slots each step holds ([#24](https://github.com/katl-dev/orchestrator/issues/24)).

**Requirement.** Every step of every task kind states the slots it holds, and no step waits for a slot while it holds one.

**Proposed.** Slots belong to steps, and leases belong to jobs. A lease lasts from its grant to its result and carries the work item, its worktree and its session, and it holds no capacity. Before a step starts, the runner grants all of the step's slots at once or none of them. The step then runs and releases them when it ends, before the job's next step waits. A step never asks for a slot after it starts. Between steps a job holds its lease and nothing else. A waiting job therefore holds no slot, so no cycle of waits can form, and no acquisition order is needed.

| Task kind | Step | Run by | Holds |
| --- | --- | --- | --- |
| Delivery job: implement, fix round, mechanical step, debug | Prepare: worktree, environment, what the commit declares, context pack | Runner | `build` |
| | Implement or fix turn, including the agent's own focused runs | Model | `agent` |
| | Reload after an `environment` need ([finding 8](#8-an-attempt-cannot-add-a-tool-or-a-dependency)) | Runner | `build` |
| | Check, and the rerun of a failing test | Runner | `build` |
| | Handover turn after a limit stops the turn ([delivery.md](delivery.md#handing-over)) | Model | `agent` |
| | Keep the work on the attempt ref, commit and push, evidence and report | Runner | None |
| Rebase ([delivery.md](delivery.md#review-findings), finding 5) | Rebase | Runner | None |
| | Check | Runner | `build` |
| | Resolver or fixer turn | Model | `agent` |
| Review, re-check | Shared worktree for the head | Runner | None |
| | Review turn | Model | `agent` |
| Journey | Boot the VMs and run the turn, as one step | Runner, then model | `vm` per VM and `agent`, together |
| Decision, groom, triage | The call | Model | `ask` |

A journey is one step because its agent works in the VMs the runner boots for it. As two steps, the booted VMs would hold `vm` while the turn waited for `agent`. The cost is an `agent` slot that sits idle while the VMs boot, which the per-commit image cache of [journeys.md](journeys.md) keeps short.

**Who gets a freed slot.** The runner grants its own slots, and the control plane only places new leases. A freed slot goes first to the waiting steps of jobs the runner already holds, ordered by their work item's priority and then by how long they have waited. A slot of a kind that a higher-ranked waiting step needs is not given to a lower-ranked one, so a step that needs several slots, such as a journey, is not starved by steps that need one. The sync advertises only free slots that no waiting step needs. Grants are local, so a step never waits for a sync to start, and a runner that is off the network carries its jobs on within the grace period.

**Admission.** The runner asks for a lease of a task kind only when two conditions hold. The slots that the task kind's model steps need must be free and not needed by any of its own waiting steps. And, for a kind with a `build` step, none of its own steps may be waiting for `build`. The second condition is the back-pressure: when `build` is the bottleneck, a new job would only join its queue and hold a lease and a worktree, so the runner takes none until the queue drains. The jobs a runner holds are therefore bounded without a separate limit.

**What it costs.** When a check ends, every `agent` slot on its runner may be taken. The job's fix turn then waits until the next agent step there ends, because its session lives on that runner. That wait happens only when the slot the check freed did other work in the meantime, so it trades the fix turn's latency for an agent turn that would not otherwise have run. Holding the slot would not have kept the session's prompt cache warm, because a cache expires with the time since its last request whether a slot is held or not. Only the added wait matters, and where it pushes a resume past the provider's retention it shows in the reload share ([budget.md](budget.md#startup-and-reload-tokens)).

A P0 placed as a new lease waits for a slot that no waiting step on that runner needs. The bound of "until the next slot frees" becomes "until the next slot frees that no running job's next step needs". That is at most until a job on that runner finishes, since admission stops while its jobs wait and each job's steps are bounded by its round and runtime limits. The scheduler also places a P0 on another runner when one has a free slot.

**What this changes above.** The first row of the slots table becomes the delivery rows here. "A slot is held only while an attempt runs" becomes "a slot is held only while a step that uses it runs, and a lease holds none". The P0 bullet takes the bound above. A runner asks for leases by the admission rule. In the local loop, a held lease with no process starts its next step once that step's slots are granted. The last step of running an attempt releases the lease, because its slots were released when each step ended.

**Measured.** For each step and slot kind, the slot wait: the time from the step being ready to its slots being granted, recorded with the runner's metrics. A long wait before fix turns says the runner has too few `agent` slots for the jobs it admits. A long wait before checks says it has too few `build` slots. This replaces check wait per job, which measured an idle slot that no job now holds.

**Evidence.** In kindling a rebase held a slot while it ran git and the checks, and after `main` moved, rebases filled the slots while agent work waited ([#123](https://github.com/katl-dev/orchestrator/issues/123)). Since [#127](https://github.com/katl-dev/orchestrator/pull/127), kindling takes a slot only around an agent's attempt. A job that needs one partway through waits holding none, and its claim ranks ahead of issues waiting to start. That is the rule above for kindling's single slot kind. Kindling has no `build` slot, so its agent jobs, which hold their slot for their whole run, do not hold one kind while waiting for another.

| Considered | Outcome |
| --- | --- |
| Hold `agent` for the whole job and take `build` after it, always in one order | Rejected. It cannot deadlock, but a job waits for `build` while holding an `agent` slot it does not use, and no other job can use that slot either. |
| Grant `agent` and `build` together for the whole job | Rejected. No step waits while holding, but `build`, the slot for the heaviest work, sits idle through every model turn. |
| Count each delivery lease against an `agent` slot for its whole life | Rejected. It is the first row under another name: the capacity is held through the check and idles the same way. |
| A ready P0 takes a freed slot ahead of a running job's next step | Rejected. The runner would have to ask the control plane before each local grant, so every step would wait for a sync, and a runner off the network would stall its own jobs. |
| Slots per step, granted all at once, released between steps, waiting steps of held jobs first, admission held back while `build` is queued | Chosen. |

### 7. The journey command allowlist is enforced by a harness hook

That is an instruction-level control on one harness.

**Proposed.** The agent's sandbox has no route to the VM. The runner provides one command that runs a single command in the VM as the user, and that command applies the allowlist and writes the evidence record. The allowlist is the `tools` list and the way into a VM is the `exec` prefix that the target's `journeys.up` returns ([target-repository.md](target-repository.md#journeys)). The restriction and the recording then share one chokepoint that no harness can bypass.

**Resolved** in [Journey commands](#journey-commands), which is part of the text above, with one correction. An attempt that has the network can have a route to the VM, so what keeps it out is that only the runner holds the guest's login.

### 8. An attempt cannot add a tool or a dependency

Dependencies are fetched and the environment is evaluated in Prepare, from the commit the attempt starts at. An attempt whose change needs a new module or tool therefore cannot obtain it: the agent has no network and the checks run in the old environment. kindling's first attempt at katl-dev/orchestrator#70 ended with a question to the maintainer for this reason.

**Proposed.** The agent has the network ([delivery.md](delivery.md#equipped-attempts)) and adds a module itself with the repository's own tool, which records it in the repository's module files. After each agent turn and before Check the runner re-evaluates the environment from the worktree and fetches what the worktree declares, with the target repository's command, as kindling does with its `refresh` command. A tool is added to the environment's declaration by the turn, which then ends with an `environment` need naming the commands it expects; the runner reloads, verifies them and resumes the session, at the cost of no check, commit or round ([issues.md](issues.md#the-environment-need)). There is no preflight, no list of modules for the runner to fetch, and no command inside the sandbox that makes the runner act while the agent waits.

The fetch runs on agent-written declarations with network and holds no credential. It needs no tighter containment than the attempt had, which ran its own code with the same network. What it must not do is write a cache that trusted builds read, so it sees only the worktree and the work item's check cache ([The check sandbox](#the-check-sandbox)), which no agent writes.

### 9. The runner runs git in a worktree the agent can write

An attempt writes its worktree, including the `.git` entry at its root. Kindling runs git there by discovery (`git -C <worktree>`, `kindling/internal/control/workspace.go`), with hooks off but with the repository's configuration otherwise read. An agent that replaces `.git` with a repository of its own, whose configuration sets `core.fsmonitor` or a diff or filter driver to a command, has that command run by kindling, outside the sandbox, as the maintainer, with their `gh` sign-in. That is authority, and the sandbox does not stop it, because it is the runner that runs the command. Nothing observed this; it was found while designing the sandboxes for [#18](https://github.com/katl-dev/orchestrator/issues/18).

**Resolved** in [What the runner does on the host](#what-the-runner-does-on-the-host), which is part of the text above: the runner names the repository's metadata on every git call and never discovers it from the worktree, and turns off system and global configuration, hooks and `core.fsmonitor`. Kindling does not do this yet, and the change it needs is a follow-up task.
