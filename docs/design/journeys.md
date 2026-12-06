# Journeys

Status: draft · Part of [seter](../north-star.md)

A journey boots the branch in temporary VMs and uses it as a user would, to catch surprises a vmtest would not. It does not repeat vmtests; reproducible surprises become new vmtests. The runner does the scripted part, and a model does only the using and noticing.

| Step | Done by |
| --- | --- |
| Build images from the branch, from the runner's image cache | Runner, with the target's `journeys.build` |
| Boot the VM, or several for a cluster, and wait until ready | Runner, with the target's `journeys.up`, before the agent starts |
| Use the product as a user | Journey runner role: its cheap profile when the journey is specified, its stronger one when exploratory |
| Record every command and its output | Runner, from the agent's shell: the evidence record |
| Replay a reported surprise to check it reproduces | Runner, no model |
| Judge surprises that reproduce | Journey judge role |
| Tear down | Runner, with the target's `journeys.clean` from `trusted/main` |

**Journey spec**, written in the plan or in the implementer's result for user-facing work: the goal in user terms, the setup (one node or a cluster, starting config), steps as actions not commands, what the user should see, and two or three things to try that could go wrong. A full spec lets the cheap profile carry it out; "check it works" goes to the stronger one or back for a proper spec.

**The user's position.** The agent gets the user tools in the VM (for katl, `katlctl` and `katlc`), their help and the user docs, as the target's `journeys.up` lists them. It gets no source, no diff, no root or debugging tools unless the spec says so, enforced by a command allowlist. The runner applies it: the agent reaches the VM only through the runner's `journey-exec`, which checks each command, runs it as the user and records it as evidence, and the allowlist comes from the journey configuration on the default branch, so a change cannot widen its own ([runner.md](runner.md#journey-commands)). The VM tooling must give guests no login without the runner's key.

**Result**: pass or fail per expected outcome, a list of surprises (command, observed, expected, severity), and the evidence path.

**Surprises**

1. The runner replays the recorded commands. No reproduction: marked as a possible flake, no model call.
2. Reproduces and blocks the change: a fix round on the same work item. Reproduces but does not block: a follow-up issue.
3. A clean reproduction becomes a vmtest: the control plane files an issue labelled `journey: gap` with the replayed commands, and a later job writes the vmtest.

**When.** The WorkItem controller adds a journey step for `user-facing` work. Those changes need a recorded journey before the next release candidate, so the controller blocks the next candidate until each one passes, not every merge. Journeys run per PR when slots are free, or catch up before a cut. Release qualification runs its own set on the candidate.

**A built-in task kind.** Proposed in [target-repository.md](target-repository.md#journeys): the sequence above is the orchestrator's code, and only the steps that touch the target's VM tooling (build, boot, tear down) are configured commands. A journey is not a gate with a model step, which would put the model and the replay inside a target's command.

**Cost.** A journey takes one `vm` slot per VM and an `agent` slot. Boot time, not tokens, dominates, so per-commit image caching on each runner matters most.

## Open questions

- Journey allowlist: proposed, the target repository maintains it, as the `tools` and `docs` that `journeys.up` returns. Does one list serve every journey, or does a spec narrow it, and which named sets, such as debugging tools, may a spec ask for? The list is the target repository's configuration on its default branch.
