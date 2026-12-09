# Agent Guidelines

seter (pronounced *SAY-ter*) replaces the long-lived agent team that develops `katl-dev/katl` with control loops in code, calling a model only for bounded jobs that need judgment. It is a control plane that runs in Kubernetes, runners on local machines, and an agent layer that drives existing harnesses behind one interface.

Read [docs/north-star.md](docs/north-star.md) before changing anything; its principles bind every change. Each part has a design under [docs/design/](docs/design/).

## State of the repository

The repository holds documentation, the development shell, the orchestrator's Go packages and, under [kindling/](kindling/README.md), a single-process orchestrator that develops this repository from its issues. Run every check with:

```
nix develop path:. -c scripts/check
```

CI runs the same command. `path:.` is required because the repository uses Git's SHA-256 object format, which Nix cannot open; plain `nix develop` fails here. When you add a build or test command, record it in this file in the same change and add it to `scripts/check`.

Build the control plane OCI layout with `nix build path:.#seter-control-plane-image`. The closed check, `nix develop path:. -c scripts/check`, builds the static binary and runs the same image assembler before inspecting the layout. Run the image with a read-only root filesystem and a writable mount at `/data` that grants UID and GID 65532 access to the database and SQLite sidecar files. CI runs `scripts/verify-control-plane-image <docker-image-ref>` against the built image on every run and against the GHCR image after each main push. The script needs Docker and passwordless sudo, so `scripts/check` does not run it.

`scripts/check` lints and renders the control plane chart with its default and example values, then runs its unit tests. Run the chart's unit tests alone with `nix develop path:. -c helm unittest charts/seter-control-plane`.

Run the sandbox integration suite on a runner with `nix develop path:. -c go test -tags runnerhost ./runner/sandbox`. It needs unprivileged user namespaces, `/dev/net/tun`, and working DNS (`SETER_SANDBOX_TEST_NAME` defaults to `github.com`). The controlled TCP listener uses a non-loopback IPv4 address that pasta has not copied into the guest, so a runner with a single IPv4 address needs an additional local address for the test. The KVM test also needs a usable `/dev/kvm` and skips when it is unavailable. On Ubuntu, AppArmor must allow user namespaces for bwrap and pasta. From this suite, `scripts/check` runs `TestSandboxHidesHost`, so the check environment must allow nested unprivileged user namespaces.

The designs are held to the Documentation rules by `internal/designcheck`, a Go test that `scripts/check` runs with the other tests; `nix develop path:. -c go test ./internal/designcheck` runs it alone.

After editing a Protocol Buffers schema under `api/`, run `nix develop path:. -c scripts/generate-api` and include the generated Go files in the change. `scripts/check` regenerates them in a temporary directory and fails if they differ.

The orchestrator builds three commands, each a thin `main` under `cmd/<name>/`: `seter`, the maintainer's CLI, which also serves MCP as `seter mcp` and holds the commands that need no control plane (`seter attempt` and the commands that replace `katl-queue`); `seter-control-plane`, the only command in the image `ghcr.io/katl-dev/seter-control-plane`; and `seter-runner`, the runner on each local machine. The names, and the identities that carry the project's name, are fixed in [docs/design/human-interface.md](docs/design/human-interface.md#names). Add a command or rename one only by changing that design first. The repository, the Go module, the schema package `orchestrator.v1` and the `katl_orchestrator_` metric prefix keep their current names until the rename that design proposes.

Build the maintainer's CLI with `nix develop path:. -c go build -o ~/.local/bin/seter ./cmd/seter`. The `seter issue decide` command decides a draft against an issue snapshot with the target's `[intake]` configuration and prints the outcome as JSON. `scripts/check` builds the CLI and runs the command on a fixture. The `seter decide`, `seter approve`, and `seter logs` commands read the internal gateway's host and port from `SETER_ADDRESS` and the maintainer token from `SETER_TOKEN`.

Install Kindling from the flake's `kindling` package, which supplies its pinned runtime. [Kindling's README](kindling/README.md#running-it) gives the installation steps. `scripts/check` covers its tests. Kindling is not a throwaway and is not frozen: what it has was enough to start on the orchestrator, and it is improved as running it shows what is missing. Each such lesson is filed as an issue that names the design it bears on, which is how it reaches the orchestrator (see Documentation). Code outside `kindling/` never imports it, and it fixes no interface for the real packages. Inside it, only `kindling/internal/agent` may name a harness.

## Product boundaries

- When drafting or reviewing a design or issue, identify the behaviour seter must deliver. Where it depends on the deployment, state the capability seter needs and verify its behaviour at that boundary. The operator owns the choice, configuration and validation of deployment tooling. File a spike about the environment only when its answer changes a decision seter owns. If an existing requirement assigns an operator decision to seter, raise the scope decision with the maintainer.
- The orchestrator drives harnesses such as Claude Code and Codex. It never implements its own tool loop and never calls a model API from the control plane.
- Only the agent layer (`docs/design/agent-layer.md`) may know a harness's command line, files, output format or hooks. Controllers, scheduling, budgets and briefs are written against roles and profiles (`harness/model/effort`). A harness name in any other package is a defect.
- A capability one harness lacks gets a defined fallback in the agent layer or runner, never a branch in a controller.
- Agents hold no authority: they return a structured result, and the runner and control plane carry out every side effect from it. An attempt never holds anything that can push, merge, label, comment, file or change the control plane.
- Agents are equipped to finish: an attempt has the access its job needs, including the network, web tools and read access to the target repository and its tracker (`docs/design/delivery.md`, Equipped attempts). Withholding access needs a stated reason tied to that role's job, and a way through that needs no maintainer. Roles that judge a code change (the reviewers, the scout, the re-checker, the triager) get no web tools, so the check has not read the page that may have steered the author.
- Enforce boundaries with the sandbox, not with instructions or harness hooks. An attempt with the network is not contained beyond holding no authority: its model sign-in can leak and what it reads can steer it. Do not describe it as contained.
- Checks are closed: they run without network, from what is committed, in the environment the commit declares. An agent's own test run inside its turn is never evidence that a check passed.
- An attempt's environment comes from the commit it works on, never from the runner's machine. Do not read a tool, a path or a variable from the host inside an attempt. A tool an agent needs is added to `flake.nix`, and the shell is reloaded between turns.
- seter is built to develop `katl-dev/katl` (https://github.com/katl-dev/katl). A design or mechanism that works for this repository's workflow and rules out katl's is a defect, and work that katl's workflow needs and nothing yet carries is filed as an issue. katl's image builds, VM tests on capable hosts, hands-on user journeys, review of risky changes, merge queue and releases ask far more than this repository's Go tests in a Nix shell.
- The orchestrator calls the target repository's tools for building, checking and releasing the product (gates, journeys, release tooling) and does not replace them. What it calls is configuration, not code in this repository, and a design names such a tool only as an example (`docs/design/target-repository.md`).
- katl's tooling that runs its development workflow, rather than building, checking or releasing the product, is the orchestrator's to take over wherever the orchestrator does the same job, instead of running beside it: issue intake, the issue graph and the merge queue (`katl-queue`, its watcher service included), agent policy (`katl-policy`) and agent launch (`scripts/codex-role`). `docs/design/migration.md` maps what replaces each and when katl's copy goes. katl keeps its contributor tooling (the `katl-dev` Home Manager module, `katl-dev-run`, the VM and worktree tools), less what the orchestrator takes over: the module's queue watcher service and labels timer go, and `scripts/katl-queue` and `scripts/katl-issue` may remain as wrappers around the orchestrator's command, never as a second implementation.
- What `katl-queue` does moves here, into top-level packages that kindling may import (`docs/design/issues.md`). Do not add a call to `katl-queue`. When work here needs something it does, copy that code into this repository then, without waiting for its slice of the move, and name the file it came from in a comment. A copy of katl's code is not a second implementation in the sense below: katl's copy is removed at its slice's cut-over, which may wait until the orchestrator develops katl.
- `kindling/action-needed` is the one label that is state: the only one whose presence code reads to decide what happens next. Only the maintainer removes it, and no code path may.
- While its configuration sets `self.maintainer_merges`, the default, kindling never merges a pull request whose diff touches `kindling/`, role instructions and configuration included. The maintainer merges those, and the check reads the pull request's changed paths. `kindling/maintainer-merge` on such a pull request is a display that kindling writes and no code reads, so removing it makes nothing mergeable; the pull request is otherwise checked, reviewed, fixed and rebased like any other. With `self.maintainer_merges = false`, kindling merges such a pull request like any other.
- One maintainer and one target repository. Do not add multi-tenant structure.
- This repository publishes the control plane image and the Helm chart from `charts/seter-control-plane/` at `oci://ghcr.io/katl-dev/charts/seter-control-plane`. The maintainer's cluster repository holds the HelmRelease that installs it along with the ExternalSecret, network policies, persistent volume claim, and GrafanaDashboard. Those resources use the cluster's secret store, Cilium baselines, storage and Grafana instance.

## Engineering

- Write Go. Keep shell to small glue.
- When code requires exact wording or structure in what a model writes, such as a heading, a marker or a field's format, the instructions of every role whose output reaches that code state the exact form, or the role is given a template to copy. A model cannot follow a format it was never shown.
- Get tools through the flake's development shell, never through `go install`, `pip` or `npm -g`. Add a tool by adding it to `flake.nix`.
- The development shell holds tools only. It never builds or references an output of this repository, such as the control plane or its image, because the shell must load whatever state the code is in: a change that breaks the build would otherwise break the shell an author needs to repair it. Run such an output through a package or an app of the flake instead.
- Give every decision one owner within this repository. Before adding code that parses, renders, derives, resolves, retries, times out or names a fixed identity, search for the code that already owns it and call or extend that. Search by the value's nouns and by its literal or command, not by the name you mean to give it.
- Joining two similar things is a choice with a cost, and leaving them apart can be the right one. When you knowingly write something that does what other code already does and keep it separate, put a comment that begins `Deliberate duplication:` at the new site and at each existing one, naming the others and what would make joining them worth it. The architectural review (`docs/design/delivery.md`) is shown these, and a third instance reopens the question.
- Every reconcile step is safe to repeat. A side effect outside process memory (a GitHub write, a push, a file another process reads) states in a comment how a repeat is detected.
- Assume calls to external resources can fail or stall. Give each call a timeout. Retry transient failures with capped exponential backoff and jitter while the operation remains live. For a write whose response was lost, retry the observation of its outcome. Repeat the write only when it is safe to do so.
- Controllers never block on a model, a runner or CI. They record what they wait for and requeue.
- Rare failures ship. A failure that an operator step or a later pass settles is not designed out in review, and one that then occurs is a bug in its own issue: triaged, root-caused, labelled `bug`, and put ahead of other work when it holds up several issues. A failure that breaks the default branch or fails the checks of several pull requests is top priority (p0).
- Keep the API surface small: package-private by default, concrete types from constructors, interfaces accepted only where substitution is needed. The harness interface is such a place; most others are not.
- Names distinguish desired state, observed state, configuration and runtime state.
- Comments state intent, constraints and invariants of the current code, never its history.

## Testing

- Test behaviour and contracts, not implementation details. Before writing a non-trivial test, name the incorrect implementation it must reject.
- Every harness adapter passes the shared conformance suite. Runner and controller tests use the fake harness and never a real one.
- Tests make no network calls and need no harness sign-in.
- A check that fails on an unrelated change is a defect to root-cause, not noise to rerun.

## Documentation

- The north star states purpose and principles and names no mechanism. A mechanism belongs in a design.
- A design says what the mechanism is and why. Work lives in issues: what is built, pending, blocked or undecided. A design holds no list of built or missing pieces, no plan of work, no open questions and no review findings.
- Before making a guarantee, identify which required behaviour would fail if the assumption behind it were false. If the design can deliver that behaviour with the fact unknown, choose that approach. A blocking investigation must name the decision the work depends on, how the possible answers would change it and what evidence can distinguish them.
- When removing work from a design, name the issue that carries each outstanding requirement or defect. When revising a mechanism removes the need for an assumption it introduced, explain in the change why the requirement still holds. That resolves the assumption without a successor issue. Changing a maintainer requirement still needs the maintainer’s decision.
- Keep proposed behaviour and established behaviour distinct. A design's status line, and a section's where it differs, is one status word from [docs/README.md](docs/README.md) and nothing else. Change it only when that status changes, not with a change that builds part of the design. `scripts/check` fails on a status line, or a section for an implementation plan, build order, open questions or review findings, that breaks this rule.
- A change that contradicts a design's mechanism updates the design in the same change. A change that only builds part of a design leaves the design alone.
- A kindling change prompted by its observed behaviour files the lesson as an issue that names the design it bears on, with the issue or pull request as evidence, or says in its description why the lesson is kindling-only.

## Version control

- The repository is a `jj` repository; use `jj`, not `git`.
- Work is tracked in GitHub issues on `katl-dev/orchestrator`. Reference the issue in the change description: `Closes #N` when the change finishes it, a design issue included once its design merges with its work filed, and `Refs #N` when it only contributes. Nothing else will close an issue that a change made by hand finishes.
- What kindling writes for its own bookkeeping is marked as kindling's: a `kindling:` comment marker, or a `Kindling-` trailer such as `Kindling-Refs: #N`, with which kindling names the issue its pull request works without closing it, because kindling closes the issue itself once the change's drafts are filed. Never copy one into a change made by hand.
- A pull request not opened by kindling labels each issue it works `kindling/skip` when it is opened, and the label stays until it merges or closes. Kindling reads the label only on issues and otherwise works the issue too, unaware of the pull request.
- An epic groups the issues of one deliverable as its sub-issues and names the designs it builds. It has the issue type Epic and the label `kind/epic`, and is never worked itself.
