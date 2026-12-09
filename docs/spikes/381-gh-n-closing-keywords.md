# GitHub closing keywords with `GH-N` references

## Question

Can a closing keyword followed by `GH-N` close an issue when it appears in a pull request body or in a commit message that reaches the default branch? The answer determines which text `field.Neutralise` and `field.NewCommitMessage` must catch to enforce the [delivery boundary](../design/delivery.md#what-a-result-may-cause). [Issue #381](https://github.com/katl-dev/orchestrator/issues/381).

## Answer

Yes. GitHub closed an issue when `Fixes GH-N` appeared only in the pull request body, and closed a separate issue when it appeared only in the squash commit message. The `Fixes #N` positive controls closed their issues through the same two paths.

Both forms are closing directives. A plain `GH-N` autolink can still be useful in model-written text, while a closing directive can choose an issue that the control plane did not name. The shared detector needs to recognise the directive so `field.Neutralise` breaks it and `field.NewCommitMessage` refuses it with `ErrClosing`. [Follow-up #427](https://github.com/katl-dev/orchestrator/issues/427).

## Evidence

The live experiment ran on 9 December 2026 in a [private scratch repository](https://github.com/katl-dev/seter-closing-keyword-spike), using the alternative authorised in the [action-needed comment](https://github.com/katl-dev/orchestrator/issues/381#issuecomment-7562824832). This allowed an explicit squash message for each trial. `queue-lab` requires its merge queue and is configured to copy the pull request body into the squash message, which would put the same directive in both places.

Each trial opened a distinct issue and targeted `main`, the default branch. In the two pull request trials the body contained the directive and the resulting commit carried a neutral message. In the two commit trials the title and body of the pull request carried no issue reference. The REST squash request supplied the directive as the commit body, and the commits read back from `main` contained the submitted text.

| Location | Exact directive | Target | GitHub-recorded closer |
| --- | --- | --- | --- |
| Pull request body | `Fixes GH-1` | [Issue 1](https://github.com/katl-dev/seter-closing-keyword-spike/issues/1) | [Pull request 2](https://github.com/katl-dev/seter-closing-keyword-spike/pull/2) |
| Pull request body, control | `Fixes #3` | [Issue 3](https://github.com/katl-dev/seter-closing-keyword-spike/issues/3) | [Pull request 4](https://github.com/katl-dev/seter-closing-keyword-spike/pull/4) |
| Squash commit body | `Fixes GH-5` | [Issue 5](https://github.com/katl-dev/seter-closing-keyword-spike/issues/5) | [Commit `e09c8e5`](https://github.com/katl-dev/seter-closing-keyword-spike/commit/e09c8e513e289b68a45bea626a4bcec4c3faccd9) |
| Squash commit body, control | `Fixes #7` | [Issue 7](https://github.com/katl-dev/seter-closing-keyword-spike/issues/7) | [Commit `27c6a81`](https://github.com/katl-dev/seter-closing-keyword-spike/commit/27c6a816ad6119b9e7f11e908a09d9c8f6f96e4c) |

Before merging, GraphQL `closingIssuesReferences` listed the target for each pull request body trial and was empty for each commit body trial. After merging, the REST issue records showed all four targets `closed` with reason `completed`. GraphQL `ClosedEvent.closer` attributed the first two closures to their pull requests and the last two to their commits. The fixtures establish behaviour for pull request bodies and squash commit messages. Comments were outside the experiment. [Live observations](https://github.com/katl-dev/orchestrator/issues/381#issuecomment-7568021208).
