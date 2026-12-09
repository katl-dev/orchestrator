# Runner kernel and GitHub ref behaviour

## Question

[Issue #188](https://github.com/katl-dev/orchestrator/issues/188) asks whether the behaviour that [the runner design](../design/runner.md) assumes holds on the runners' kernels and on a private repository with both Apps installed:

1. Can bubblewrap start inside the runner's Check sandbox on the runners' kernels? `TestSandboxHidesHost` needs this ([The test that holds it](../design/runner.md#the-test-that-holds-it)).
2. Can a runner App installation token push a ref outside `refs/heads` and `refs/tags`, and does that push start no workflow? ([Attempt refs](../design/runner.md#pushes-and-fencing))
3. Can GraphQL `updateRefs` move a branch to a commit reachable only from such a ref?
4. When the orchestrator App moves a branch this way, do the pull request's workflows run as they would for a push?

## Answer

All four assumptions held. No failed assumption needs a fallback or replacement in `docs/design/runner.md`.

| Assumption | Result |
| --- | --- |
| Nested bubblewrap in Check | **Holds on `gaming`**, the only runner in the maintainer's inventory (Linux `7.3.7`, bubblewrap `0.13.1`), and in the investigator sandbox on the same kernel. With Check-like flags on the outer sandbox, the inner sandbox started and passed its isolation assertions. It fails only when the outer sandbox adds `--disable-userns`, which no profile passes. |
| Runner App pushes to `refs/katl/attempts/...` | **Holds.** The confinement rulesets rejected the runner App's attempts to create a branch, create a tag, update `main` and update the PR branch. The same token created `refs/katl/attempts/188/<id>`, replaced it under a lease, and force-replaced it with a divergent commit. Git's `--force-with-lease` rejected both a create when the ref already existed and a replacement from a stale lease. |
| The attempt-ref push starts no workflow | **Holds.** The runner App made five pushes to the attempt ref. None created a workflow run in observation windows of 72 to 132 seconds. For comparison, the orchestrator App's branch pushes and ref moves each started a `push` run within 4 seconds and a `pull_request` run within 9 seconds. |
| `updateRefs` moves a branch to a commit held only by the attempt ref | **Holds**, both as a fast-forward and as a non-fast-forward move with `force: true`. Without `force`, a non-fast-forward move is rejected with `rejecting non-fast forward update`. A stale `beforeOid` left the branch unchanged in every trial, including with `force: true`. |
| The move runs the PR's workflows as a push does | **Holds.** Each `updateRefs` move by the orchestrator App started one `push` run and one `pull_request` run for the new head. The App was the actor, and the timing matched a Git push by the same App. The forced move also recorded a `head_ref_force_pushed` event on the PR. |

There is one finding that the design does not account for. Five requests had a stale `beforeOid`. Four returned the generic error `Something went wrong while executing your query…`, which has no error type. One returned `UNPROCESSABLE … rejecting non-fast forward update`. The exact repeat of a completed move was one of the four. The experiment produced no GitHub fault that could be identified on its own, so it cannot show which code path produced the generic message. It also cannot show whether a real fault returns the same message. A repeat and a failed compare did return the same response, and neither response names the compare. The design's push rule treats a branch already at the commit as moved, and it treats a failed compare as `fenced` without a retry. The control plane therefore cannot apply that rule from the response. Instead, it reads the branch back after any error and uses the branch's value to decide whether the move landed or can safely be retried. Follow-up 1 covers this.

## Evidence

### Maintainer-supplied evidence

The maintainer's comments on [#188](https://github.com/katl-dev/orchestrator/issues/188) were read on 2026-12-09.

- Setup: "I created the private `katl-dev/seter-runner-spike` repository with Actions enabled. The default branch has separate `push` and `pull_request` probes, including `synchronize`… The branch and tag rulesets are active for every branch and tag and restrict creation, updates and deletion."
- Apps: "`seter-spike-runner` and `seter-spike-orchestrator` are each installed only on `katl-dev/seter-runner-spike`. The Runner App has Contents write and Metadata read. The Orchestrator App additionally has Pull requests write and Actions read. Both active confinement rulesets allow bypass for repository administrators and the Orchestrator App. The Runner App is subject to both rulesets."
- Kernel on the runner: "I reran the report's kernel probe on `gaming`, the only host in the local Kindling machine inventory, as unprivileged UID 1000… Linux `7.3.7` on `x86_64`, bubblewrap `0.13.1`, util-linux `2.42.4` and `user.max_user_namespaces=2147483647`." The maintainer reported this output:

  ```text
  user namespace baseline exit=0
  outer user:[4026535121]
  inner user:[4026535203]
  inner assertions passed
  nested exit=0
  outer user:[4026535276]
  bwrap: Creating new namespace failed: nesting depth or /proc/sys/user/max_*_namespaces exceeded (ENOSPC)
  nested with outer --disable-userns exit=1
  ```

### Sources

- The GitHub GraphQL Git reference was read on 2026-12-09 at <https://docs.github.com/en/graphql/reference/git>. It says: "RefUpdate.beforeOid specifies that the given reference needs to point to the given value before performing any updates" and "If RefUpdate.force is set to true, a non-fast-forward updates for the given reference will be allowed." It also says: "All updates are performed atomically, meaning that if one of them is rejected, no other ref will be modified." It does not document which error a failed compare returns, or which workflow events a move triggers.
- The bubblewrap 0.13.1 manual (<https://github.com/containers/bubblewrap/blob/v0.13.1/bwrap.xml>) was read on 2026-12-09 in an earlier attempt at this spike. It describes `--disable-userns` as "Prevent the process in the sandbox from creating further user namespaces."
- `runner/sandbox/sandbox_test.go:81` in this checkout fails if any profile's arguments contain `--disable-userns`. That control is therefore the only configuration tested here that differs from the runner's.

### Kernel experiment

The probe script came from this spike's previous attempt. It runs `unshare --user` as a baseline. It then starts an outer bubblewrap with `--unshare-all --unshare-user --die-with-parent --new-session --uid 1000 --gid 1000 --clearenv --hostname seter`, an isolated `/proc` and `/dev`, a read-only `/nix/store` that holds only the needed closure, and binds for `/work`, `/cache` and `/tmp`. Inside it, the probe starts an inner bubblewrap with the same flags. The inner shell checks that its user namespace differs from the outer one, its UID is 1000, `HOME` is `/home/agent`, the host canary variable is absent, `/usr/bin` is absent, and `lo` is its only network interface. Finally the probe repeats the run with `--disable-userns` added to the outer sandbox as a control that must fail. The maintainer ran it on `gaming`, with the output quoted above. It was rerun at 21:49 UTC in the investigator sandbox with `bash /tmp/probe188.sh`. That sandbox is already inside a user namespace (`/proc/self/uid_map`: `1000 0 1`), so the inner sandbox ran three levels deep.

```text
Linux 7.3.7 x86_64 GNU/Linux
uid=1000 gid=100 groups=100,65534
2147483647
bubblewrap 0.13.1
unshare from util-linux 2.42.4
user namespace baseline exit=0
outer user:[4026535199]
inner user:[4026535287]
inner assertions passed
nested exit=0
outer user:[4026535363]
bwrap: Creating new namespace failed: nesting depth or /proc/sys/user/max_*_namespaces exceeded (ENOSPC)
nested with outer --disable-userns exit=1
script exit=0
```

The test itself was also tried in the investigator sandbox. The run used `go test -count=1 -tags runnerhost -run TestSandboxHidesHost -v ./runner/sandbox`, and the test failed before starting a sandbox with `runnerhost_test.go:290: exec: "nix-store": executable file not found in $PATH`. The test's helper calls `nix-store`, which the development shell does not provide. This is not a kernel result. [#398](https://github.com/katl-dev/orchestrator/issues/398) must either supply that tool or remove the call when it moves the test into the closed check. The design says the test "needs no … Nix daemon".

### GitHub experiment

The experiment ran on `katl-dev/seter-runner-spike` (node `R_kgDOWNbsuw`) between 21:46 and 21:49 UTC on 2026-12-09. It used the installation tokens at `/scratch/runner.token` and `/scratch/orchestrator.token`. API calls went through a small Go HTTP client at `/tmp/ghcbin`. The sandbox has no `curl`. Git used `/tmp/gitas <app>`, which passes the token as `x-access-token` basic auth through `http.extraHeader`. Through the orchestrator token, the ruleset API showed `Scratch branch confinement` and `Scratch tag confinement` with `"enforcement": "active"`, `"include": ["~ALL"]` and rules `creation`, `update` and `deletion`. That token cannot read `bypass_actors`, which came back `null`. The bypass list is the maintainer's statement above, and the results below are consistent with it.

**Controls with the orchestrator App and a Git push.** The orchestrator App pushed `spike/188-pr` at `c1aa3e9` and opened PR #1. It then pushed `8ca082f`. Both pushes printed `remote: Bypassed rule violations for refs/heads/spike/188-pr`.

**Runner App confinement.** All four writes were refused:

```text
$ gitas runner push origin HEAD:refs/heads/runner-new
 ! [remote rejected] HEAD -> runner-new (push declined due to repository rule violations)   # "Cannot create ref due to creations being restricted."
$ gitas runner push origin HEAD:refs/tags/runner-tag
 ! [remote rejected] HEAD -> runner-tag (push declined due to repository rule violations)   # "Cannot create ref due to creations being restricted."
$ gitas runner push origin HEAD:refs/heads/main
 ! [remote rejected] HEAD -> main (push declined due to repository rule violations)          # "Cannot update this protected ref."
$ gitas runner push origin HEAD:refs/heads/spike/188-pr
 ! [remote rejected] HEAD -> spike/188-pr (push declined due to repository rule violations)  # "Cannot update this protected ref."
```

When the runner token sent `updateRefs` for the PR branch, the response was `"message":"Branch 'refs/heads/spike/188-pr' is protected: Cannot update this protected ref.."`, and the branch was unchanged.

**Runner App pushes to the attempt ref.** `A=refs/katl/attempts/188/a7f3c2e9`:

```text
21:47:20 $ gitas runner push --force-with-lease=$A: origin HEAD:$A          # R1=75315ba, child of 8ca082f
 * [new reference]   HEAD -> refs/katl/attempts/188/a7f3c2e9                 exit=0
         $ gitas runner push --force-with-lease=$A: origin HEAD:$A          # create again
 ! [rejected]        HEAD -> refs/katl/attempts/188/a7f3c2e9 (stale info)    exit=1
         $ gitas runner push --force-with-lease=$A:$R1 origin HEAD:$A       # R2=289e16f
   75315ba..289e16f  HEAD -> refs/katl/attempts/188/a7f3c2e9                 exit=0
         $ gitas runner push --force-with-lease=$A:$R1 origin HEAD:$A       # stale lease
 ! [rejected]        HEAD -> refs/katl/attempts/188/a7f3c2e9 (stale info)    exit=1
21:47:31 $ gitas runner push --force-with-lease=$A:$R2 origin +HEAD:$A      # R3=125d9d3, child of 8ca082f
 + 289e16f...125d9d3 HEAD -> refs/katl/attempts/188/a7f3c2e9 (forced update) exit=0
```

The two `stale info` rejections came from commands without a leading `+` on the refspec, so the lease alone refused them. The last command's `+HEAD:$A` forces the update and can override a stale lease. That trial shows only that the runner token can force-replace the attempt ref with a divergent commit. It does not test the lease.

After fetching every branch and tag, `git branch -r --contains 125d9d3` and `git tag --contains 125d9d3` printed nothing. Two more runner pushes followed: `9b43db7` at about 21:47:55, a child of `c1aa3e9` that diverges from the PR head, and `7180295` at about 21:48:20.

**`updateRefs` by the orchestrator App.** Each call sent one `RefUpdate` for `refs/heads/spike/188-pr`. After each call, the branch was read through `GET /git/ref/heads/spike/188-pr`.

| Time (UTC) | `beforeOid` (branch held) | `afterOid` | `force` | Response | Branch after |
| --- | --- | --- | --- | --- | --- |
| 21:47:41 | `c1aa3e9` (`8ca082f`), stale | `125d9d3` | false | `Something went wrong while executing your query…` | `8ca082f` |
| 21:47:44 | `8ca082f` (`8ca082f`) | `125d9d3` | false | `{"data":{"updateRefs":{"clientMutationId":"spike-188"}}}` | `125d9d3` |
| 21:47:59 | `125d9d3` (`125d9d3`) | `9b43db7`, divergent | false | `UNPROCESSABLE … rejecting non-fast forward update` | `125d9d3` |
| 21:48:01 | `125d9d3` (`125d9d3`) | `9b43db7`, divergent | true | `{"data":{"updateRefs":{"clientMutationId":"spike-188"}}}` | `9b43db7` |
| 21:48:09 | `125d9d3` (`9b43db7`), stale | `8ca082f` | true | `Something went wrong…` | `9b43db7` |
| 21:48:13 | `8ca082f` (`9b43db7`), stale | `9b43db7` | false | `UNPROCESSABLE … rejecting non-fast forward update` | `9b43db7` |
| 21:48:25 | `c1aa3e9` (`9b43db7`), stale | `7180295`, fast-forward of both | false | `Something went wrong…` | `9b43db7` |
| 21:48:27 | `125d9d3` (`9b43db7`), repeat of the 21:48:01 move | `9b43db7` | true | `Something went wrong…` | `9b43db7` |

The PR's head followed the branch. `GET /pulls/1` returned `"head":"125d9d3…"` with `updated_at` `21:47:46Z` after the first move, and `9b43db7` after the forced move. The PR's issue events listed `{"event":"head_ref_force_pushed","actor":"seter-spike-orchestrator[bot]","commit_id":"9b43db7…"}`.

**Workflow runs.** `GET /actions/runs` was read at 21:48:36 and again at 21:49:32. The final read returned `total_count` 10, and no run had a `head_branch` other than `main` or `spike/188-pr`:

```text
pull_request  spike/188-pr 9b43db7 created 21:48:10 actor seter-spike-orchestrator[bot] success   # forced updateRefs at 21:48:01
push          spike/188-pr 9b43db7 created 21:48:05 actor seter-spike-orchestrator[bot] success
pull_request  spike/188-pr 125d9d3 created 21:47:50 actor seter-spike-orchestrator[bot] success   # updateRefs at 21:47:44
push          spike/188-pr 125d9d3 created 21:47:47 actor seter-spike-orchestrator[bot] success
pull_request  spike/188-pr 8ca082f created 21:47:17 actor seter-spike-orchestrator[bot] success   # Git push at 21:47:11
push          spike/188-pr 8ca082f created 21:47:14 actor seter-spike-orchestrator[bot] success
pull_request  spike/188-pr c1aa3e9 created 21:46:50 actor seter-spike-orchestrator[bot] success   # Git push and PR open at 21:46:46
push          spike/188-pr c1aa3e9 created 21:46:46 actor seter-spike-orchestrator[bot] success
push          main 22c64d5 / ca55f66 created 21:39:47 actor zariel                                 # maintainer's seed
```

The `pull_request` probe listens only for `opened`, `synchronize` and `reopened`. The PR was opened once and never reopened, so the runs for `8ca082f`, `125d9d3` and `9b43db7` are `synchronize` runs. The commits held only by the attempt ref (`75315ba`, `289e16f`, `125d9d3` while it was only on the attempt ref, `9b43db7` and `7180295`) never appear as a run's `head_sha` before a branch held them.

**Cleanup.** The orchestrator App deleted the attempt ref with `gitas orchestrator push origin :$A` (`- [deleted]`, exit 0). Repeating the delete also exited 0. Afterwards, `ls-remote origin 'refs/katl/*'` printed nothing. PR #1 and its branch remain in the scratch repository.

## Not established

- **Other kernels.** The maintainer's inventory names one runner, `gaming`. A runner added later on a different kernel or user-namespace policy, such as Ubuntu's AppArmor restriction or a VM runner for katl, is untested. The design already makes `TestSandboxHidesHost` fail rather than skip when it cannot nest. Running it in `scripts/check` ([#398](https://github.com/katl-dev/orchestrator/issues/398)) therefore detects such a host on its first check. No further spike is needed.
- **The test as written.** Nesting was shown with the probe, not with `TestSandboxHidesHost`, which currently needs `nix-store` on `PATH`. #398 establishes the test's own run.
- **The `updateRefs` error contract.** Of the five requests with a stale `beforeOid`, four returned the generic `Something went wrong…` message. One returned `rejecting non-fast forward update`: that request had a non-fast-forward `afterOid` and no `force`. GitHub documents neither response for a failed compare. The experiment did not identify a GitHub fault on its own, so it does not establish whether the generic message comes from a fault path, or whether a transient fault leaves the branch unchanged with the same message. GitHub would have to document the contract to establish it. Follow-up 1 makes the design independent of it.
- **Stability of undocumented behaviour.** GitHub does not document that pushes outside `refs/heads` and `refs/tags` start no workflows, or that `updateRefs` emits `push` and `pull_request` events. These results hold for GitHub.com on 2026-12-09, for a same-repository PR and for workflows without path or branch filters. The experiment did not test required status checks or a merge queue on the moved head. katl's own required checks would establish that the first time the orchestrator moves a katl PR branch.

## Follow-ups

1. **Read the branch back after a failed `updateRefs` (task, blocks #217).** The push rule in [Pushes and fencing](../design/runner.md#pushes-and-fencing) treats a branch already at the commit as a repeat, and it treats a failed compare as `fenced` without a retry. In this experiment, a stale `beforeOid` and an exact repeat of a completed move both returned the same generic error without an error type. Another stale request returned a non-fast-forward error instead. Neither response names the compare. The design must say that, after any error or lost response, the control plane reads the branch. If the branch is at the commit, the move landed. If it is still at the expected head, the compare has not failed, so the same move can be retried safely with backoff. Any other value is a failed compare. The rule does not need to know whether a fault caused the error. The control plane must never classify a failure by the error message. The runner design epic's acceptance (#217) must wait for this because it accepts the push rule. No earlier follow-up must land first.

No follow-up is needed for the attempt-ref fallback, the `updateRefs` replacement or the nesting assumption, because each held. #398 can proceed on the nesting result. Its only obstacle is the `nix-store` call recorded above, which is within that issue's scope.
