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

**The user's position.** The agent gets the user tools in the VM (for katl, `katlctl` and `katlc`), their help and the user docs: the `tools` and `docs` that the target's `journeys.up` returned for the journey. It gets no source, no diff and no tool that `journeys.up` did not list: its sandbox mounts no worktree, and the runner refuses every program not in `tools` that the agent asks to run in a VM ([runner.md](runner.md#the-journey-command-allowlist)). No spec changes that list ([The allowlist](#the-allowlist)).

**Result**: pass or fail per expected outcome, a list of surprises (command, observed, expected, severity), and the evidence path.

**Surprises**

1. The runner replays the recorded commands. No reproduction: marked as a possible flake, no model call.
2. Reproduces and blocks the change: a fix round on the same work item. Reproduces but does not block: a follow-up issue.
3. A clean reproduction becomes a vmtest: the control plane files an issue labelled `journey: gap` with the replayed commands, and a later job writes the vmtest.

**When.** The WorkItem controller adds a journey step for `user-facing` work. Those changes need a recorded journey before the next release candidate, so the controller blocks the next candidate until each one passes, not every merge. Journeys run per PR when slots are free, or catch up before a cut. Release qualification runs its own set on the candidate.

**A built-in task kind.** Proposed in [target-repository.md](target-repository.md#journeys): the sequence above is the orchestrator's code, and only the steps that touch the target's VM tooling (build, boot, tear down) are configured commands. A journey is not a gate with a model step, which would put the model and the replay inside a target's command.

**Cost.** A journey takes one `vm` slot per VM and an `agent` slot. Boot time, not tokens, dominates, so per-commit image caching on each runner matters most.

## The allowlist

One rule serves every journey: the allowlist is exactly what `journeys.up` returned for it, and the journey spec neither narrows nor widens it. The target keeps it in its trusted tooling, which reads the journey's setup, so a journey that needs another user, such as an operator with root on a node, says so in its setup and `journeys.up` decides which tools that user has.

- **Not widened by the spec.** The spec is text an agent wrote, in a plan or an implementer's result. If it could add a program, agent-written text would choose what runs through the way into a VM, which only merged code chooses ([target-repository.md](target-repository.md#trust)).
- **Not narrowed by the spec.** Narrowing guards nothing: the VMs are thrown away and every command is recorded, so the judge already sees which tools were used. It would add a way for a journey to fail on its spec's list rather than on the product, and a cheap profile carrying out a full spec would stop on a tool its author forgot.

| Considered | Outcome |
| --- | --- |
| The spec lists the tools it needs, and the runner allows their intersection with `tools` | Rejected, for the second reason above. |
| The spec may add debugging or root tools from a second list that `journeys.up` returns | Rejected. Which tools a user has is the target's to decide from the setup, and a second list is a second place to keep it. |
| One allowlist per journey, returned by `journeys.up` from its setup | Chosen. |
