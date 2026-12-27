# Journeys

Status: draft · Part of [seter](../north-star.md)

A journey boots the change in a throwaway world of VMs and uses it as its user would, to catch what a VM test does not: a change that passes its tests but that a user cannot use, or that does not work the way a user expects, because its front end was never built or behaves surprisingly. It does not repeat VM tests, and a surprise that reproduces becomes one. The runner does the scripted part, and a model does only the using and noticing.

A **development world** is the same world opened for an implementer or a debugger, who explores and debugs its change there with the source and root on the nodes, because that loop is much cheaper than iterating through VM tests. Nothing observed in it is evidence ([Development worlds](#development-worlds)).

## Requirement

- A journey is judged from the user's position, through the product's public interface, with no source and no diff. A passing VM test does not show that an operator can do the thing.
- The world may be driven during a journey as its environment would drive it: adding a machine, cutting power, reading a console. A journey may reach into a node with root to set up the state it needs, such as a masked unit, a broken link or a wiped disk. Neither kind of command decides an outcome.
- A failed world is kept and read before it is wiped, so recreating it does not hide the defect.
- Every command, its position and its outcome are recorded and posted on the pull request.
- The target's tooling builds and runs the world. seter runs the sequence around it and knows no tool of the target ([target-repository.md](target-repository.md#journeys)).

## The sequence

| Step | Done by |
| --- | --- |
| Build the change: what the nodes boot and the user's tools, from the runner's image cache | Runner, with the target's `journeys.build` |
| Bring the world up, one node or several, and wait until it is ready | Runner, with the target's `journeys.up`, before the agent starts |
| Use the product as the user, driving the world and setting up states as the spec needs | Journey runner role: its cheap profile when the journey is specified, its stronger one when exploratory |
| Record every call, its position and its output | Runner, at the world command: the evidence record |
| Read a failed world, and judge every surprise | Journey judge role, in the kept world |
| Post the record on the pull request | Control plane, through the App |
| Tear down | Runner, with the target's `journeys.clean` from `trusted/main`, then its one remover for the world's state ([runner.md](runner.md#removing-a-tree)) |

**A built-in task kind.** The sequence is seter's code, and only the steps that touch the target's tooling (build, up, clean, and the commands behind each position) are configured. A journey is not a gate with a model step, which would put the model and the judging inside a target's command.

### The journey spec

The [intended operator workflow](delivery.md#operator-workflows) gives authors and reviewers the public commands. Authors express the same goal, actions and observable results in the spec without prescribing commands, even for `full`. Build the journey brief from the spec and world positions alone. Never append the workflow, issue, plan, pull request or their comments. The journey runner uses public documentation and help to find the commands. It reports a gap if it cannot discover a required step.

The WorkItem controller tells the Planner and implementer in their briefs whether the change is [user-facing](#when) and gives them any spec in force. For marked work the Planner supplies the [structured `journey` group](roles.md#the-journey-spec) alongside its plan. The implementer supplies it if there is none, including on work that skips planning, or replaces it if the workflow changed. Otherwise the role returns null for `journey`. Keeping the spec separate from the plan file lets code read the setup and pick a profile without parsing prose.

**Which spec applies.** The latest valid, non-null spec wins as a whole, in WorkItem attempt generation order. Count the plan in force, accepted deliveries of the change including fix rounds, and a spec requested on its own. A later implementer can replace the plan's setup and outcomes together. Combining fields could ask the runner to observe an outcome in the wrong starting state. Null keeps the previous spec within that plan cycle, including when there was no plan. A new plan supersedes the old cycle. Rejected, fenced or superseded attempts cannot replace a spec. The controller keeps the spec and its source in the store and records which spec and head each run used. Carrying a spec forward to a new head carries no evidence with it.

**A changed route.** Bind the spec to the workflow revision it describes. A replacement workflow needs a corresponding spec, supplied with the replacement plan or by the next implementer. A spec or pass for a superseded workflow cannot satisfy the new route. A new label alone leaves an existing workflow intact.

**No spec.** Once a marked change has a head to test and no spec, the controller asks the read-only Planner just for the spec, with the admitted issue, current workflow and change, even after merge. If the workflow itself is missing, obtain it [first](delivery.md#from-filing-to-delivery). It records the request and requeues so a repeat finds the same request. The answer applies only while that head and workflow still need a spec. It leaves the implementation plan and risk alone and starts no delivery. A stop follows the [rules for a need](issues.md#why-an-attempt-stops) and a malformed result goes through [result repair](roles.md#what-code-derives-from-it). Until there is a valid spec the controller leases no world and the candidate still waits.

**What runs.** The controller fills the lease's setup and the journey runner's brief from the same spec. [`journeys.up`](target-repository.md#journeys) receives `nodes` as an integer and `config` as written. The brief gives the goal, setup, any `before` state to arrange, actions, ordered expectations and things to try. The runner finds commands through the public documentation and help. The controller chooses the [profile](roles.md#profiles) by `mode` alone. A `full` spec gives the route and selects the cheap profile. An `exploratory` spec leaves the route to the stronger profile. Both need a starting point and observable outcomes, so “check it works” alone suffices for neither.

## Positions

`journeys.up` returns the world as a set of **positions**: each a name, a kind, an `exec` prefix that runs on the runner's host, and the `tools` that may follow it ([target-repository.md](target-repository.md#journeys)). The agent calls `world <position> <tool> [args...]`, the runner's world command, and the runner runs the position's `exec` followed by the tool and its arguments in a host unit of the journey, records the call and returns its output ([runner.md](runner.md#the-world-command)). A position belongs to the world, not to one VM, so a command that addresses the world has a place, and a target whose user works inside a node returns one user position per node.

| Kind | What its calls do | Example for katl | May decide an outcome |
| --- | --- | --- | --- |
| `user` | What the user runs, from where the user stands | The operator's workstation: `katlctl` and `katlc`, as the change built them, with the world's `katlctl` configuration | Yes, and only this kind |
| `world` | What the user's environment does to the world: power, hardware, a new machine, the console | `katldev world add-node`, `start`, `stop --force`, `console`, `bootstrap`, `status` | No |
| `setup` | Reach into a node to set up a state or read one | `katldev world ssh NODE -- COMMAND`, a root command on the node | No |

**An example.** For a katl change to node recovery the implementer's `journey` could be

```json
{
  "goal": "Recover a worker after a power cut.",
  "nodes": "1",
  "config": "One installer, no cluster yet.",
  "before": null,
  "steps": ["Install the first node.", "Add a worker.", "Cut its power and start it again.", "Check its status."],
  "expect": ["The worker joins the cluster.", "The same worker returns to Ready without another install."],
  "try": ["Repeat the status check.", "Reboot the recovered worker and check it again."],
  "mode": "full"
}
```

With the positions of [target-repository.md](target-repository.md#journeys), the journey runner's calls for the main steps could be

```sh
world operator katlctl ...          # install the first node, as its installer's printed command says
world world bootstrap               # what katldev does for the operator's network: CNI, wait for Ready
world world add-node worker-1       # a new machine boots its installer
world operator katlctl config add-node ...   # then the install and join steps it prints
world world stop --force worker-1   # power cut
world root ssh cp-1 -- journalctl -b -u kubelet   # read the state, not judged
world world start worker-1
world operator katlctl ...          # the outcome: the node recovers, as the operator sees it
```

**The user's position.** The user position of a target whose user works from a workstation runs on the runner's host, on the workstation side of the world's network, with the journey's own home and configuration; for katl it is where an operator runs `katlctl` against the nodes. The user's tools are the ones the change built, taken from `journeys.build`'s artifacts, so the journey judges the change's front end and not the default branch's. The agent gets the user documentation that `up` returned and the tools' own help, and no source, no diff and no worktree.

**Judged through the public interface.** The journey runner's result gives each expected outcome as pass, fail or unreached, and cites the calls that show it by their number in the record. The runner validates the result: a pass or a fail must cite at least one call of a `user` position and may cite no other kind. A `world` or `setup` call shows how a state was reached and what the node held, never what the user saw. An outcome the agent could reach or observe only through a `world` or `setup` call is unreached, and an unreached outcome is a gap: the user has no way to do or see it, and it is handled as a surprise that blocks.

**Setting up a state.** Inside the world the agent may do anything that serves the journey, including masking or killing units, injecting faults, breaking links and wiping disks, through the `setup` and `world` positions, as the target's guidance permits. The permission ends at the world: every position runs only the prefix the trusted tooling returned, and a target's `exec` reaches only the world it was given.

### The allowlist

One rule serves every journey: the positions are exactly what `journeys.up` returned for it, and the journey spec neither narrows nor widens them. The target keeps them in its trusted tooling, which reads the journey's setup, so a journey that needs another user, such as an operator with root on a node, says so in its setup, and `journeys.up` decides which positions and tools that journey has.

- **Not widened by the spec.** The spec is text an agent wrote, in a plan or an implementer's result. If it could add a program or a position, agent-written text would choose what runs on the runner's host, which only merged code chooses ([target-repository.md](target-repository.md#trust)).
- **Not narrowed by the spec.** Narrowing guards nothing: the world is thrown away and every call is recorded with its position, so the judge already sees what was used and how. It would add a way for a journey to fail on its spec's list rather than on the product, and a cheap profile carrying out a full spec would stop on a tool its author forgot.

| Considered | Outcome |
| --- | --- |
| One list of tools, run in each VM as the user (the earlier contract) | Rejected. It has no place for the workstation a katl operator works from or for a command that addresses the world, and it cannot tell a command that set up a state from one whose outcome is judged. |
| The world's lifecycle tool in the same list as the user's tools | Rejected. A journey could then pass on what `katldev world ssh` showed, which a user never sees. |
| The spec lists the tools it needs, and the runner allows their intersection with the positions' | Rejected, for the second reason above. |
| Positions of a fixed kind, returned by `journeys.up` from the setup, with outcomes citing only `user` calls | Chosen. |

## The network

Every position runs in a host unit, so its calls have the runner host's network: the world's networks that the target's tooling created, the host's loopback and whatever the host reaches outward. A katl bootstrap therefore fetches Flannel from the network, and the nodes reach what the target's tooling connects their network to, for katl a NAT network with egress, from which they pull images. seter neither adds nor narrows that.

The agent's own sandbox has the Agent profile's network ([runner.md](runner.md#where-the-network-comes-from)) and no route into the world: the way in is a position's `exec`, which needs a key or socket in the journey's state directory that no sandbox mounts. A node therefore accepts no session from the host's network without that key, which the target's `journeys.up` ensures. The journey runner and the judge have no web tools ([delivery.md](delivery.md#equipped-attempts)).

## Failure and surprises

**Result**: pass, fail or unreached per expected outcome with the calls that show it, a list of surprises (the call, observed, expected, severity, and whether it was repeated in place and reproduced), and what the agent read of the failed state.

**Read before wiping.** A journey whose outcome failed, was unreached, or that reported a surprise, is a failed journey, and its world is kept. The journey runner's instructions have it gather read-only evidence of the failed state (status, logs, the console) before any further lifecycle change, and repeat the user's step that surprised it where the state allows, reporting whether it reproduced. The world then stays up, holding its `vm` slots, until the Journey judge's attempt on it ends, or for the world hold of two hours, a setting of the control plane's configuration, after which the runner cleans it up and the judge reads the record alone.

**Judged by a model, every time.** The Journey judge reads every failed journey: the spec, the record, the runner's report and its diagnosis, with the kept world's positions open to it through the same world command, so it can read what the runner did not capture. Its calls are recorded beside the runner's. It answers per surprise from its set: `real`, `flake` or `environment` ([roles.md](roles.md)). No surprise is set aside without a model reading it.

**What each answer causes.**

1. `real`, and it blocks the change: a fix round on the same work item, with the record and the judge's reason in the brief.
2. `real`, and it does not block: a follow-up issue holding the recorded calls.
3. `flake`, on a surprise that blocks: the journey runs once more in a fresh world from the same spec, with the surprise among its things to try. A second surprise at the same step is `real` whatever the judge said. A `flake` on a surprise that does not block files a flake issue and the journey passes on its other outcomes.
4. `environment`: file the machine's fault as an issue, then run the journey again. Prefer another healthy runner with the required labels and configured slot capacity, even while its slots are occupied.
5. A `real` surprise that a VM test could catch becomes an issue for that VM test, with the recorded calls, written by a later job.

**No replay by the runner.** The runner does not replay recorded calls in a second world. For a stateful journey that cuts power and wipes disks, a replay is a second world whose outcome turns on timing, and comparing its output with the first needs judgement that a mechanical diff does not have. Repeating the step in the kept world, and running the journey again after a judge's `flake` on a blocking surprise, cost one world where it decides something.

| Considered | Outcome |
| --- | --- |
| Replay every reported surprise in a fresh world, and mark one that does not reproduce a possible flake with no model reading it (the earlier design) | Rejected. A second world per surprise, a diff that cannot judge output, and a real defect that does not reproduce on the first try set aside unread. |
| Wipe the world when the turn ends, and judge from the record | Rejected. katl requires a failed state to be read before it is wiped, so recreation does not hide the defect. |
| Keep a failed world for the judge, repeat in place, and run the journey again only after a `flake` on a blocking surprise | Chosen. |

## The record

The judge's and fixer's lease files preserve the record as valid JSON. When it exceeds the lease's evidence budget, cited calls take priority. Oversized cited calls retain a numbered summary, and the brief says when the file has been limited.

The runner keeps the evidence record whole: each call's number, position and kind, tool, arguments, standard input, output, exit status and time, the setup, the tested head and the machine record's digest. The control plane posts it on the pull request through the App, rendered by code: the verdict, the tested head, the starting state, each call with its position marked as the user's, the world's or a setup, and each outcome with the calls it cites. A long record is posted as a summary with the full record attached to the journey's check run. The control plane's own record of the journey is what its controllers read ([control-plane.md](control-plane.md#resources-and-data-model)).

**A label for a pass.** When `journeys.passed_label` is set, the App adds that label to the pull request once a journey passes for its change, and seter never reads it back. It exists for a target whose own release tooling counts passing journeys by label, as katl's hand release does with `journey: passed` until the Release controller cuts its releases ([releases.md](releases.md)). The target removes the key when it no longer has such tooling ([katl-migration.md](../katl-migration.md)). A pass counts for the change when the journey ran on the pull request's final head, or on a commit containing its merge on the default branch or, for a backport, the release branch.

| Considered | Outcome |
| --- | --- |
| Write no label, and let the Release controller read seter's own record | Rejected while releases are cut by hand: katl's release refuses a merged `user-facing` pull request without `journey: passed`, and nobody else would write it. |
| A fixed label name | Rejected. The name is the target's, as the CI gate's label is. |
| An optional label the target configures, written by rule and never read | Chosen. |

## When

The WorkItem controller adds a journey step when it observes a [user-facing label](issues.md#labels) on the issue or its pull request. An empty or absent `labels.user_facing` list matches nothing. A spec alone requests nothing. The controller records the requirement once for the change, so losing a label or closing the issue on merge cannot cancel a journey. A [backport](releases.md#after-the-cut) inherits the mark and can reuse the spec, but needs its own pass even when the patch is identical.

Journeys run per pull request when slots are free, or catch up after merge on the branch that took the change. The merge queue can proceed while the journey is outstanding. The [next candidate](releases.md#evidence) waits for a recorded pass for each such change it contains. Release qualification runs its own set on the candidate.

**Cost.** A journey takes one `vm` slot per VM and an `agent` slot, and keeps the `vm` slots while a failed world waits for its judge. Boot time, not tokens, dominates, so per-commit image caching on each runner matters most.

## Development worlds

**Requirement.** An implementer or a debugger can boot its change in a world and explore it with the source and root, without a journey and without the round trip of a VM test, and nothing it sees there stands as evidence.

**What it is.** A role whose template allows it, the implementers and the debugger, calls `world open` from its sandbox, with an optional node count and a setup in prose. Over the attempt's socket the runner runs `journeys.build` on the worktree as it stands, uncommitted edits included, then `journeys.up` from `trusted/main` with the purpose `develop` and the worktree's path as the source, and returns the positions. The target's tooling decides what a developer gets: for katl, every position of a journey, and the `setup` position is root on each node. The attempt calls `world <position> <tool> [args...]` as a journey's agent does, and copies a rebuilt file onto a node through a call's standard input. `world close` tears the world down; opening it again rebuilds from the worktree.

**Not evidence.** The runner records the calls in the attempt's reports, marked as a development world's, and never posts them as a journey record, writes the pass label from them or counts them towards a journey. A change still needs its journey, run by the journey runner from the user's position on a pushed head.

**Slots and lifetime.** A development world holds `build` while it builds and one `vm` per VM while it is up, granted only from free slots that no waiting step of the runner's jobs needs. When they are not free, `world open` fails at once with a one-line message, so a turn never waits on a slot while it holds `agent`. One world is open per attempt at a time. It lives no longer than the attempt: the runner closes it when the attempt's unit stops, for any reason, and the disk reconcile releases the world of an attempt that is no longer live. The time a turn waits for `world open` does not count against its runtime limit, since the runner and not the model is working; the target's `journeys.timeout` bounds it, and it counts against the role's request limit as a build or gate request does ([runner.md](runner.md#the-request-command)).

**How it relates to the other requests.** A development world is one of the requests an attempt makes of the runner over its socket, beside the tracker tools and the build or targeted gate an attempt asks for ([runner.md](runner.md#the-request-command)). It shares their way in, their host units and their rule that the runner, not a harness, serves them. It differs in holding its slots for the rest of the attempt rather than for one request.

| Considered | Outcome |
| --- | --- |
| The implementer asks for a journey and reads its record | Rejected. A journey has no source and no root, and each question would cost a boot and a model attempt. |
| `katldev` inside the implementer's sandbox | Rejected. The world's tooling drives the system libvirt and its state holds the way into the nodes, which no sandbox mounts. |
| A world the runner opens on the attempt's request, built from its worktree, served through the same world command, closed with the attempt and never evidence | Chosen. |
