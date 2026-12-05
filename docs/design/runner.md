# Runner

Status: draft · Part of [katl-orchestrator](../north-star.md)

A runner is a node-level control loop on each local machine, like a kubelet: the orchestrator decides what should run, and the runner makes it so locally. It pulls work by lease, like a CI runner, so the orchestrator never needs to reach into a laptop.

**Registration.** On start the runner calls the orchestrator with its name, labels and slots, then heartbeats. Registration, heartbeats, lease requests and renewals all travel in one periodic sync ([deployment.md](deployment.md#transport-and-routes)). Example labels: `kvm`, `vmtest`, `mkosi`, `disk-large`, and one label per harness the runner is signed in to, such as `codex` and `claude`. Slots replace `implementation_jobs = 7` per host.

**Slots and priority.** A runner advertises capacity by resource, like a kubelet's allocatable, never a team size. Each task kind requests resources; giving each role its own slots would leave review slots idle while implementation queues.

| Task kind | Requests | Worktree | Batchable |
| --- | --- | --- | --- |
| Implement, fix round, debug | `agent`, plus `build` while the runner runs checks | The work item's, read and write | No |
| Mechanical step | `agent` | The work item's | Steps of one plan as one job |
| Review, re-check | `agent` | Shared read-only worktree per PR head | A stack's segments in one review |
| Journey | `vm` per VM, plus `agent` | The work item's, or the gate's | Failures of one gate run, judged together |
| Decision | `ask` | None | Yes, by kind |
| Groom, triage | `ask` | None | Already batched |

- `agent` is a harness session doing work; `build` is CPU-heavy Go and `mkosi` work; `vm` is KVM; `ask` is a short model call with no worktree, in its own larger pool so decisions never wait behind implementation.
- A slot is held only while an attempt runs. Waiting on CI, review or the queue holds nothing, so fewer slots carry today's throughput. Starting point: 4 `agent` slots across all runners.
- No preemption: a running attempt always finishes, and the round, compaction and spend limits keep attempts short. When a slot frees, the next task is a P0 if one is ready, otherwise the next ready task from the plan. A P0 waits only until the next slot frees.
- An account or model with its own allowance is a quota held by the Budget controller, not a slot type.
- Running attempts at any moment = the smallest of free slots, ready work and what the budget allows.

**Leases.** The runner asks for work matching its labels and free slots. The orchestrator grants an Attempt with a lease that the runner renews with each heartbeat. If renewals stop, the lease expires and the Runner controller reschedules the Attempt.

**Local loop.** The runner reconciles its leases against the agent processes it runs, every few seconds and on every process event:

- Lease held, no process: start the attempt, or resume its session.
- Process running, lease lost: stop it and push what it has.
- Process ended: classify the exit (done, failed, compaction limit, spend limit, timeout) and report it. The orchestrator decides what runs next.
- Usage over the attempt's spend cap, read from the output stream: stop the process with reason spend limit.

**Attempts are finite.** Each attempt is one bounded agent loop with a fixed profile, brief and limits. It never waits, and no other agent re-briefs it.

- The runner enforces every limit by stopping the unit: the spend cap from priced usage, the runtime limit, and a compaction limit where the harness reports compactions ([agent-layer.md](agent-layer.md#limits)).
- An attempt that stops returns a handover, and one that a limit stops is asked for it in one short resumed turn where the harness can resume; otherwise the handover is built without a model call, from the round reports and, where the harness exposes it, the last compaction summary. The work an unfinished attempt wrote is kept on its attempt ref ([delivery.md](delivery.md#handing-over)).
- The orchestrator dispatches the next attempt per the WorkItem rules: the same session where it can be resumed, else a fresh one with the handover, then a stronger profile or a debugger, then triage.

This way spend goes on the work itself. What remains as overhead is each attempt's startup, files re-read by a fresh attempt, and attempts that fail; [budget.md](budget.md) measures that share. Its [proposed definitions](budget.md#startup-and-reload-tokens) measure startup, the context reloaded after a resume or a compaction, and failed attempts, and say why re-read files cannot be told apart from work.

**Running an attempt.**

1. Create or reuse the worktree for the WorkItem, using `scripts/worktree-clean` rules.
2. Launch the worker through the adapter for the Attempt's profile: the adapter turns the role, brief and folders into a command, and the runner executes it in the sandbox ([agent-layer.md](agent-layer.md#interface)).
3. Send events, logs and usage to the orchestrator in batches; keep the session ID and transcript locally.
4. Push to the branch early and often, so the PR always holds enough to continue elsewhere.
5. Return the structured result and release the slot.

**Session affinity.** A harness that can resume keeps its session on the machine that ran it, so a fix round can resume only there. The scheduler prefers the runner that holds the session. If it is lost or busy past a short wait, the orchestrator starts a fresh attempt from the PR and the last result.

**Recovery.** Losing a runner loses its session, warm cache and uncommitted changes, whatever the orchestrator stores. The runner keeps that loss to one round:

- It pushes after each passing round, not only at the end, so a replacement starts from the branch.
- After each round it sends the orchestrator the small files a replacement needs: the latest failure report, the last compaction summary and the hypotheses ruled out. They are a few KB each and live in the orchestrator's history. The runner also keeps them until the work item is released ([Disk lifecycle](#disk-lifecycle)), so a control plane that lost its store can ask for them again ([control-plane.md](control-plane.md#recovery-after-losing-the-store)).
- A lease that stops renewing gets a grace period by priority before reassignment: a few minutes for a P0, 30 to 60 minutes for plan work, set per lane. A laptop that sleeps and wakes inside the grace period resumes its own session.
- The scheduler avoids placing P0s on runners labelled `laptop`.
- After an orchestrator restart, runners report their running units and keep working; nothing restarts.

**Cache affinity.** A harness's prompt cache can be tied to the machine and working folder. Each runner starts all attempts of a role on a harness from one fixed folder and works in the worktree by absolute path. The scheduler places same-role attempts on the same runner within a few minutes when it can. This is a preference, never a reason to wait.

**Disk layout.** Worktrees belong to work items, not to slots or agents, and every worker starts from a fixed folder for its role.

```
~/.local/share/katl-runner/          # KATL_RUNNER_ROOT
├── mirror/katl.git                  # bare mirror; every worktree comes from it
├── trusted/main/                    # read-only worktree at origin/main; trusted scripts run here
├── roles/<harness>/<role>/          # launch folder per harness and role; contents written by the adapter
├── work/wi-<n>/                     # one per work item
│   ├── src/                         # git worktree on the branch
│   ├── job.json                     # current lease and job spec
│   ├── reports/                     # check results, failure reports, bundles
│   └── context-pack.json            # files, dependencies, commands for the worker
├── review/<pr>-<sha>/               # shared read-only worktree per PR head
└── state/runner.db                  # leases, attempts, session index, worktree index
~/.cache/katl-runner/                # go-build, gomod, mkosi, vmtest images; safe to delete
```

- Workers launch in `roles/<harness>/<role>/` with the worktree made available as an extra directory, so the launch folder and instructions match across attempts and the startup prefix is shared. Sessions collect per role, and a resume starts from the same folder.
- The runner owns the lifecycle: fetches the mirror, creates or rebuilds worktrees from the pushed branch, locks one active attempt per work item, releases everything a work item owns when it closes ([Disk lifecycle](#disk-lifecycle)), and runs `vmtest-clean` from `trusted/main`. Workers never create or delete worktrees.
- When the role instructions change on main, the runner has each adapter regenerate its role folders: one prefix rewrite per role, instead of every agent reading AGENTS.md and the 23 KB README.

**Supervision.** Each attempt runs as its own transient systemd unit, started with `systemd-run --user` and named `katl-attempt-<id>`, not as a child of the runner. The unit belongs to systemd, so a runner restart or upgrade does not kill running agents.

- On start, the runner lists `katl-attempt-*` units and adopts them, then renews their leases before they expire.
- Output goes to files in the work item's `reports/` (the harness's raw stream and logs), not to a pipe, so the restarted runner picks up where it left off.
- Units carry resource limits (`CPUQuota`, `MemoryMax`, `TasksMax`) and a runtime limit, so one attempt cannot starve the machine or the other slots.
- Lingering is enabled for the runner's user, so units survive logout.

**Sandbox.** Inside the unit, the agent runs under `bwrap` (or `unshare` namespaces), so the boundary is enforced by the kernel, not by instructions or hooks:

- Read-write: the work item's worktree, its `reports/`, the role folder and the agent's session directory.
- Read-only: the environment the commit declares (see Hermetic environment), the mirror and shared build caches. The host system is not visible.
- Not visible: the runner's state and credentials, other work items, `trusted/main` write access, the rest of the home directory.
- Network: an attempt of a role that writes a change has the network, by principle 10 of the north star ([delivery.md](delivery.md#equipped-attempts)). The check sandbox has none. Git pushes and GitHub calls happen outside the sandbox, in the runner and control plane, and no credential for either is inside it.
- Journeys: the runner boots VMs outside the sandbox and gives the agent only a user shell into them, so the agent never needs `/dev/kvm` or root.

Harness hooks may still block banned commands as a convenience where a harness has them; the sandbox is what makes the agent boundary hold even when an agent ignores its instructions, and it is the only enforcement the design relies on.

## Hermetic environment

Status of this section: the requirement is decided; the mechanism is proposed.

**Requirement.** A build or check gives the same result on every runner. The environment an attempt runs in is a function of the commit it works on and of nothing on the machine, so a check that passes on one runner and fails on another is a defect in the runner, never a fact about the change.

**What makes results differ, and what fixes each.**

| Source of difference | Fixed by |
| --- | --- |
| Tools and their versions | The environment comes from the target repository at the work item's commit, never from the host. The sandbox exposes that environment's closure and no host `PATH`, `/usr` or home directory |
| Environment variables | The process starts from an empty environment plus the declared one. Locale and time zone are set to fixed values |
| Paths | The worktree, reports and caches are mounted at the same fixed paths inside every sandbox, so no output or prompt carries a runner's home directory |
| Network | Checks have none. What the commit's lock files declare is fetched by the runner before each check, so a check never depends on what an agent fetched for itself |
| Caches | A cache is keyed by the environment's identity, so a cache can make a build faster but cannot change its result |
| User and host identity | A fixed user, home and hostname inside the sandbox |
| The harness itself | Configuration pins a version per harness. A runner whose installed version differs does not advertise that harness |

**Mechanism.** The target repository declares its environment as a Nix flake development shell, which both `katl-dev/katl` and this repository already have. In Prepare the runner evaluates the shell at the work item's commit, builds it through the Nix daemon and records the environment's store path. The agent sandbox and the check sandbox mount the store read-only and start from that environment. Nix is delegated to because it already gives a content-addressed identity for a toolchain and builds it in its own sandbox; the alternative of a container image pinned by digest would add a registry and a second definition of the toolchain next to the flake.

A change to the flake or its lock in a PR produces a different environment for that work item, which is how toolchain updates are tested. Evaluating a flake from a PR is evaluating untrusted code; Nix evaluates it without network or write access and builds it sandboxed, and the result is used only inside the work item's sandboxes.

**Identity.** The environment's store path is its identity. It is recorded on every Attempt and in every check report, together with the commit, so two results can be compared only when both match. The runner then needs little itself: Nix, systemd, bubblewrap, the harness sign-ins and, for VM work, KVM.

**What stays outside.** The kernel, the CPU and KVM belong to the machine, so VM tests and journeys are hermetic in their user space only. The runner reports its kernel and architecture, they are recorded with each result, and a difference that follows them is attributed to the machine. The number of cores and the load affect timing, which tests must not depend on.

## Disk lifecycle

Status of this section: proposed.

**Requirement.** A runner's disk use stays bounded without anyone cleaning up after it. Every byte the runner or an attempt writes has an owner with a release condition, and a runner that has run for months holds what its live work needs, its caches up to their limit, and nothing else.

**Evidence.** On the agent team's host, 264 worktrees held 523G. 298G of that was gate builds, each worktree's starting from an empty mkosi cache. Another 40G was Go caches duplicated per worktree. Logs, scratch files and abandoned directories also collected under `~/.local/state/katl-dev`. Nothing owned removal, so removal happened only when someone noticed the disk filling.

**Ownership is derived from the layout.** Every directory under `KATL_RUNNER_ROOT` maps to one record in `runner.db`: `work/wi-<n>` to a WorkItem, `review/<pr>-<sha>` to a PR head, and the caches to their environment identity. The runner does not keep a separate list of things to delete. A reconcile pass compares the directories with the live records and removes every directory whose owner is gone, so a crash between creating a directory and recording it leaves an orphan the next pass finds. The same pass covers what lives outside the filesystem but follows the same owner: libvirt domains, networks and volumes created for a work item are released through `vmtest-clean` from `trusted/main`.

**Release conditions.**

| Owner | Released when | Kept until then |
| --- | --- | --- |
| Work item | It closes, its branch or attempt ref holds every commit the runner made, and the control plane has acknowledged every result of its attempts | Worktree, reports, build outputs |
| Review worktree | The PR's head moves or the PR closes | Everything |
| Attempt reports | They reach the orchestrator, and the work item closes | Raw stream and logs in `reports/` |
| Attempt scratch | The attempt's unit stops | Nothing: the sandbox's `/tmp` is private to the unit |
| Cache | It is the least recently used and the cache is over its limit, or its environment identity is no longer in use | Everything; deleting a cache never changes a result |

**Disk pressure.** The runner reports free space and usage per owner in its heartbeat. Below a low watermark it stops advertising `mkosi` and `vm` capacity, so no new large work lands on it, and evicts in this order: caches by least recent use, review worktrees, then build outputs (`_build`) of work items with no running attempt. It never deletes a work item's worktree while the item is open. The source is small, and a worktree with unpushed commits would lose work. If the runner is still below the watermark after eviction, it reports `disk-pressure` and the orchestrator stops leasing to it.

**Caches are shared by cloning.** The target repository owns how its tools share and clone build data (katl-dev/katl#1486). The runner points that tooling at one cache root through the single variable the repository defines, `KATL_DEV_CACHE`. Agent-written code must not write a cache that trusted builds later read (review finding 3), so each work item gets its own cache, seeded from the shared one by a reflink clone where the filesystem supports it. Only builds from `trusted/main` write the shared cache. On btrfs, XFS or ZFS the seed costs no space until a build changes it. Elsewhere the work item starts empty, as it does today. `KATL_RUNNER_ROOT` and the cache root must be on one filesystem for clones to work. The runner checks this at start and reports a runner that cannot clone, rather than refusing to run.

**Measured, not assumed.** Usage per owner kind and the count of orphans found are recorded with the runner's metrics ([budget.md](budget.md)). An orphan means some path writes outside its owner, which is a defect to root-cause, not a routine sweep result.

## Credentials and isolation

- Harness sign-ins stay on the runners. The orchestrator never holds them and never sees prompts beyond the brief it wrote.
- GitHub: a GitHub App for the orchestrator (issues, PRs, labels, webhooks); runners push with a narrower token scoped to branches.
- Release tags and publication stay with the Release action and Approvals, as today. No worker can publish.
- Secret scanning push protection is never bypassed; a worker that hits it stops and reports.

**Isolation.** Workers keep today's rules: no `sudo`, `scripts/hermetic` for tests, clean-up only through the trusted scripts. The runner enforces the boundary with a bwrap sandbox per attempt.

## Open questions

- How long should a fix round wait for the runner that holds the session before starting fresh?
- What are the cache limit and the low watermark, and are they per runner or a share of the filesystem?
- Are runners ever pods? The design assumes local machines, and the home cluster has no sandboxed runtime ([deployment.md](deployment.md)).

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. The proposals are not yet agreed and are not reflected in the text above.

### 1. A runner whose lease has expired can still write to the branch

A sleeping laptop loses its lease, the attempt is rescheduled elsewhere, and the laptop wakes and follows "lease lost: stop it and push what it has". Two runners then push to one branch, and the orchestrator cannot stop it because pushes go from the runner to GitHub directly.

**Proposed.** Runners never push to the PR branch. Each lease carries a generation that increases per WorkItem, and a runner pushes only to its own attempt ref, named by WorkItem and generation. The control plane moves the PR branch to an attempt's commit through the GitHub API, and only for the current generation. The fence is then enforced in the one place that knows which lease is current, a late runner's push lands on a ref nobody reads and serves as the salvage copy, and CI runs when the PR branch moves and not on every intermediate push. The cost is attempt refs to delete when the WorkItem closes.

### 2. GitHub has no token scoped to branches

Fine-grained tokens and App installation tokens are scoped to repositories and permissions, and the credentials section relies on "a narrower token scoped to branches".

**Proposed.** The orchestrator mints a short-lived installation token for each lease, limited to the target repository and to writing contents, and hands it over with the lease; the runner holds no standing GitHub credential. Repository rulesets, with the App outside their bypass lists, keep it off the default and release branches. With proposal 1, a runner's token is only ever used on attempt refs. It could still write another WorkItem's branch if the runner itself misbehaved; the agent cannot, because the token never enters the sandbox. A second App for runners, confined by ruleset to attempt refs, closes that if it is wanted.

### 3. The Check step runs agent-written code outside the agent's sandbox

The runner runs the checks on code the agent just wrote, with the runner's own access to credentials, state and the network.

**Proposed.** Checks run in a second sandbox profile: the worktree and a build cache writable, no network, no credentials and no harness session. The agent's own focused runs happen in its own sandbox through `katl-check`, which is the target repository's quiet check command and no client of the runner; an earlier form of this proposal ran them in the check sandbox through a socket, which an agent that may run its own code no longer needs. Their result is never evidence ([delivery.md](delivery.md#the-inner-loop)). Agent-written code must not write a build cache that trusted builds later read, so each work item writes to its own cache layered over a shared read-only one.

### 4. bubblewrap cannot restrict the network to one destination

A network namespace is all or nothing, so "only the model API" needs a mechanism the design does not mention, and builds need their downloads done before the network is cut.

**Withdrawn for authoring roles.** The proposal was a forward proxy that allows only the hosts the adapter declares. The maintainer has decided that every role that writes a change has the whole network ([delivery.md](delivery.md#equipped-attempts)), so those attempts share the host's network and no proxy is built for them. For the judging roles, which need only the model API, the proxy remains possible and is an open question of the sandbox design ([#18](https://github.com/katl-dev/orchestrator/issues/18)). Checks have no network at all, and the runner fetches what the commit declares before each one.

### 5. The model credential is inside the sandbox

A harness signed in with a subscription reads its credential from disk, so the agent can read it too, while the design says agents hold no credentials.

**Proposed.** Accept it as a stated exception and bound it. Principle 3 is about authority over the repository and the control plane, and the north star should say so and name the model credential as the exception. The adapter declares the credential path and the sandbox exposes only that path. With the network in the attempt nothing confines where it could be sent, which the north star lists as an accepted risk: it acts on the model account alone and is revoked by signing in again. Each adapter's issue must also establish how its harness refreshes a sign-in when several sandboxes share it.

### 6. An attempt holds its `agent` slot while the runner checks

During Check the model is idle but the slot is taken, and the attempt then also needs a `build` slot.

**Proposed.** Keep it, and state the rule that makes it safe. A delivery job holds its `agent` slot from start to finish, because giving it up between rounds would make a fix round queue behind other work while its session's cache goes cold. Slots are always acquired in one order (`agent`, then `build`, then `vm`) and a holder of a later one never waits for an earlier one, so there is no deadlock. The cost is an idle `agent` slot during a check, which the measures should report as check wait per job.

### 7. The journey command allowlist is enforced by a harness hook

That is an instruction-level control on one harness.

**Proposed.** The agent's sandbox has no route to the VM. The runner provides one command that runs a single command in the VM as the user, and that command applies the allowlist and writes the evidence record. The restriction and the recording then share one chokepoint that no harness can bypass.

### 8. An attempt cannot add a tool or a dependency

Dependencies are fetched and the environment is evaluated in Prepare, from the commit the attempt starts at. An attempt whose change needs a new module or tool therefore cannot obtain it: the agent has no network and the checks run in the old environment. kindling's first attempt at katl-dev/orchestrator#70 ended with a question to the maintainer for this reason.

**Proposed.** The agent has the network ([delivery.md](delivery.md#equipped-attempts)) and adds a module itself with the repository's own tool, which records it in the repository's module files. After each agent turn and before Check the runner re-evaluates the environment from the worktree and fetches what the worktree declares, with the target repository's command, as kindling does with its `refresh` command. A tool is added to the environment's declaration by the turn, which then ends with an `environment` need naming the commands it expects; the runner reloads, verifies them and resumes the session, at the cost of no check, commit or round ([issues.md](issues.md#the-environment-need)). There is no preflight, no list of modules for the runner to fetch, and no command inside the sandbox that makes the runner act while the agent waits.

The fetch runs on agent-written declarations with network and holds no credential. It needs no tighter containment than the attempt had, which ran its own code with the same network. What it must not do is write a cache that trusted builds read, so it sees only the worktree and the work item's own cache ([Disk lifecycle](#disk-lifecycle)).
