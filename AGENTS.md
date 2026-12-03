# Agent Guidelines

katl-orchestrator replaces the long-lived agent team that develops `katl-dev/katl` with control loops in code, calling a model only for bounded jobs that need judgment. It is a control plane that runs in Kubernetes, runners on local machines, and an agent layer that drives existing harnesses behind one interface.

Read [docs/north-star.md](docs/north-star.md) before changing anything; its principles bind every change. Each part has a design under [docs/design/](docs/design/).

## State of the repository

The repository holds documentation, the development shell and, under [kindling/](kindling/README.md), a single-process orchestrator that develops this repository from its issues. The real orchestrator has no packages yet. Run every check with:

```
nix develop path:. -c scripts/check
```

CI runs the same command. `path:.` is required because the repository uses Git's SHA-256 object format, which Nix cannot open; plain `nix develop` fails here. When you add a build or test command, record it in this file in the same change and add it to `scripts/check`.

Build kindling with `nix develop path:. -c go build -o ~/.local/bin/kindling ./kindling`; `scripts/check` covers its tests. Code outside `kindling/` never imports it, and it fixes no interface for the real packages. Inside it, only `kindling/internal/agent` may name a harness.

## Product boundaries

- The orchestrator drives harnesses such as Claude Code and Codex. It never implements its own tool loop and never calls a model API from the control plane.
- Only the agent layer (`docs/design/agent-layer.md`) may know a harness's command line, files, output format or hooks. Controllers, scheduling, budgets and briefs are written against roles and profiles (`harness/model/effort`). A harness name in any other package is a defect.
- A capability one harness lacks gets a defined fallback in the agent layer or runner, never a branch in a controller.
- Agents hold no authority: they return a structured result, and the runner and control plane carry out side effects. Do not add a path by which an agent process reaches GitHub or the control plane.
- Enforce boundaries with the sandbox, not with instructions or harness hooks.
- An attempt's environment comes from the commit it works on, never from the runner's machine. Do not read a tool, a path or a variable from the host inside an attempt.
- The orchestrator calls the target repository's tools (`katl-queue`, gates, journeys, release tooling) and does not replace them. What it calls is configuration, not code in this repository.
- One maintainer and one target repository. Do not add multi-tenant structure.
- The control plane's Kubernetes manifests live in the maintainer's cluster repository. This repository publishes an image.

## Engineering

- Write Go. Keep shell to small glue.
- Get tools through the flake's development shell, never through `go install`, `pip` or `npm -g`. Add a tool by adding it to `flake.nix`.
- Give every decision one owner. Before adding code that parses, renders, derives, resolves, retries, times out or names a fixed identity, search for the code that already owns it and call or extend that.
- Every reconcile step is safe to repeat. A side effect outside process memory (a GitHub write, a push, a file another process reads) states in a comment how a repeat is detected.
- Controllers never block on a model, a runner or CI. They record what they wait for and requeue.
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
- Keep proposed behaviour, established behaviour and open questions distinct, and keep a design's status line true.
- A change that contradicts a design updates the design in the same change.
- A kindling change prompted by its observed behaviour records the lesson as a review finding in the design it bears on, in the same change, with the issue or pull request as evidence, or says in its description why the lesson is kindling-only.

## Version control

- The repository is a `jj` repository; use `jj`, not `git`.
- Work is tracked in GitHub issues on `katl-dev/orchestrator`. Reference the issue in the change description.
