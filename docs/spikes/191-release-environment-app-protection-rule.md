# Spike #191: katl's release environment and the App's deployment protection rule

## Question

[releases.md](../design/releases.md#evidence) assumes that katl's `release` deployment environment drops its required reviewer for a custom deployment protection rule that the orchestrator App answers from the evidence the store recorded. The issue asks two questions:

1. Can the environment rely on that rule alone?
2. Which permissions does the App need for it, beyond those it already has?

The issue asked for confirmation on a private repository with a deployment environment and the App installed.

## Answer

**1. Yes, according to GitHub's documentation.** An environment may have a custom rule as its only protection rule. A job that references the environment does not start until all of the environment's rules pass. A GitHub App approves or rejects with one REST call made with its installation token. `katl-dev/katl` is public, and custom rules are available to public repositories on every plan. The rule waits up to 30 days for the App's answer, after which the job fails.

Relying on the rule alone has consequences for katl that the change must handle:

- **The App becomes the only gate.** katl's `release` environment turns off administrator bypass (katl's `docs/development/release-rulesets.md`). With no required reviewer, nobody but the App can let a job in the environment start. If the control plane is down, a final waits until the App answers, for at most 30 days.
- **Every job in the environment is gated.** That includes `.github/workflows/release-credential.yml`, the maintainer's check of the publishing credential, as well as the `publish` job of `release.yml`. The App has to answer that check's runs too, or they fail after 30 days.
- **katl's "Approval pending" check needs confirming.** katl's release tooling detects a waiting final through `GET /actions/runs/{run_id}/pending_deployments`. GitHub documents that endpoint as listing environments "waiting for protection rules to pass", which suggests a wait on a custom rule appears there, but this is not confirmed.
- **The feature is in public preview.** GitHub marks custom rules "public preview and subject to change".

**2. The permission set.** An installation token reaches the review endpoint only if the App has these repository permissions and webhook subscription:

| Permission or subscription | Access | Why |
| --- | --- | --- |
| Deployments | Read and write | `POST /repos/{owner}/{repo}/actions/runs/{run_id}/deployment_protection_rule` needs Deployments write. Subscribing to the event needs at least Deployments read. |
| Actions | Read | GitHub's how-to requires it. It also covers reading the run, its pending deployments and its approvals (`GET .../actions/runs/{run_id}`, `.../pending_deployments`, `.../approvals`). The App uses these to check that a request is the run it recorded evidence for, and to find requests again on resync. |
| Webhook event `deployment_protection_rule` | Subscribed | GitHub sends the request, with its `deployment_callback_url`, only to an App subscribed to this event. The event is offered only to Apps. |

The App does **not** need Administration write. That permission is only for enabling a rule on an environment through the API, and the maintainer enables it once in katl's environment settings.

**What "beyond those it has" means here.** The designs do not list the orchestrator App's permissions in full. [runner.md](../design/runner.md#pushes-and-fencing) gives "Issues, pull requests, contents, checks and the rest of what the controllers do", and [target-repository.md](../design/target-repository.md#repository-settings) adds Administration read. Neither design names Deployments or Actions. Deployments read and write, and the event subscription, are additions in any case. Actions read is an addition unless the App is already granted it for reading CI runs.

**What a live run still has to confirm.** No experiment was run (see Not established). Confirmation must be on a public repository, not a private one. On Free, Pro and Team plans custom rules are available only on public repositories, so on those plans a private scratch repository cannot host the rule at all.

## Evidence

All sources were read on 9 December 2026. GitHub's documentation was read as Markdown source from `github/docs` at commit `ddb9a9ed85f810639b72ab1e72f16e41c0eecb5b`. The REST description was read from `github/rest-api-description` at commit `77ac49f6478ee7ad47a4e9aec147f8aba3ca5bb6`. katl was read at commit `c0179bf3f2335c9ddbbdebfd59b851822cfbaed3`. None of the evidence was supplied by the maintainer.

### A custom rule can be the only protection, and the App's answer releases the job

- `content/actions/how-tos/deploy/configure-and-manage-deployments/control-deployments.md` (https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/control-deployments): "When a workflow job references an environment, the job won't start until all of the environment's protection rules pass. A job also cannot access secrets that are defined in an environment until all the deployment protection rules pass." The same page says: "Approval or rejection of a workflow job is based on consumption of the `deployment_protection_rule` webhook."
- `content/actions/how-tos/deploy/configure-and-manage-deployments/create-custom-protection-rules.md` (https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/create-custom-protection-rules): "To approve or reject a request, send a `POST` request to `/repos/OWNER/REPO/actions/runs/RUN_ID/deployment_protection_rule`. In the request body, set the `state` property to either `approved` or `rejected`." It also says the App may first post up to 10 status reports of up to 1024 characters by omitting `state`.
- `data/reusables/actions/about-custom-deployment-protection-rules.md`: "you can use services such as Datadog, Honeycomb, and ServiceNow to provide automated approvals for deployments". Nothing in the environment pages requires a required reviewer alongside a custom rule. The rule types are described independently.
- `content/actions/how-tos/deploy/configure-and-manage-deployments/configure-custom-protection-rules.md`: "When a custom deployment protection rule is triggered it will wait for up to 30 days for a webhook event response before it times out and the workflow job fails."
- `data/reusables/actions/custom-deployment-protection-rules-limits.md`: "a maximum of 6 deployment protection rules can be enabled on any environment at the same time."
- `control-deployments.md`, on `deployment: false`: "If you set `deployment: false` on an environment that has custom deployment protection rules, the job will fail immediately". katl's `publish` job uses `environment: release` without `deployment: false`, so this does not apply.
- `data/reusables/actions/custom-deployment-protection-rules-beta-note.md`: "Custom deployment protection rules are currently in {% data variables.release-phases.public_preview %} and subject to change."

### Only the App can answer its own rule

The REST description of `POST /repos/{owner}/{repo}/actions/runs/{run_id}/deployment_protection_rule` says: "Approve or reject custom deployment protection rules provided by a GitHub App for a workflow run. … GitHub Apps can only review their own custom deployment protection rules. To approve or reject pending deployments that are waiting for review from a specific person or team, see `POST /repos/{owner}/{repo}/actions/runs/{run_id}/pending_deployments`." That other endpoint is for people: "Approve or reject pending deployments that are waiting on approval by a required reviewer."

### Availability: public repositories on every plan

- `data/reusables/actions/custom-deployment-protection-rules-availability.md`: "Custom deployment protection rules are available in public repositories for all plans. For access to custom deployment protection rules in private or internal repositories, you must use {% data variables.product.prodname_enterprise %}."
- `content/actions/reference/workflows-and-actions/deployments-and-environments.md`: "Custom deployment protection rules are only available for public repositories for users on {% data variables.product.prodname_free_user %}, {% data variables.product.prodname_pro %}, and {% data variables.product.prodname_team %} plans."
- https://github.com/katl-dev/katl shows the repository as "Public".

### Permissions

- `create-custom-protection-rules.md` gives the registration steps: "To the right of "Actions," click the drop down menu and select **Access: Read-only**." Then: "To the right of "Deployments," click the drop down menu and select **Access: Read and write**." Then: "Under "Subscribe to events," select **Deployment protection rule**." Its token example narrows the installation token to `"permissions": { "deployments": "write" }`.
- The REST description's webhook `deployment-protection-rule-requested` says: "To subscribe to this event, a GitHub App must have at least read-level access for the "Deployments" repository permission." Its `x-github` block gives `"supported-webhook-types": [ "app" ]`. The payload's properties are `action`, `deployment`, `deployment_callback_url`, `environment`, `event`, `installation`, `organization`, `pull_requests`, `ref`, `repository`, `sender` and `sha`.
- GitHub's server-to-server permission data is `src/github-apps/data/fpt-2022-11-28/server-to-server-permissions.json` in `github/docs`. It was fetched with a small Go HTTP client built in `/tmp/fetch`, because the sandbox has neither `curl` nor Python, and then filtered:

  ```
  $ jq -r 'to_entries[] | .key as $p | .value.permissions[]? | select((.requestPath|tostring)|test("deployment_protection_rule|pending_deployments|/approvals$|actions/runs/\\{run_id\\}$")) | "\($p)\t\(.verb)\t\(.requestPath)\t\(.access)"' server-to-server-permissions.json
  actions	get	/repos/{owner}/{repo}/actions/runs/{run_id}	read
  actions	delete	/repos/{owner}/{repo}/actions/runs/{run_id}	write
  actions	get	/repos/{owner}/{repo}/actions/runs/{run_id}/approvals	read
  actions	get	/repos/{owner}/{repo}/actions/runs/{run_id}/pending_deployments	read
  actions	get	/repos/{owner}/{repo}/environments/{environment_name}/deployment_protection_rules	read
  actions	get	/repos/{owner}/{repo}/environments/{environment_name}/deployment_protection_rules/{protection_rule_id}	read
  administration	post	/repos/{owner}/{repo}/environments/{environment_name}/deployment_protection_rules	write
  administration	get	/repos/{owner}/{repo}/environments/{environment_name}/deployment_protection_rules/apps	read
  administration	delete	/repos/{owner}/{repo}/environments/{environment_name}/deployment_protection_rules/{protection_rule_id}	write
  deployments	post	/repos/{owner}/{repo}/actions/runs/{run_id}/deployment_protection_rule	write
  deployments	post	/repos/{owner}/{repo}/actions/runs/{run_id}/pending_deployments	write
  ```

  The file's SHA-256 was `5918f12ee57005e4eaf465e651cf2efd448acb40699be4d94fce4b4cba6e95fb`.
- The orchestrator App's stated permissions are in [runner.md](../design/runner.md#pushes-and-fencing), in the table under "The push token": "Issues, pull requests, contents, checks and the rest of what the controllers do". [target-repository.md](../design/target-repository.md#repository-settings), "Who checks them", adds: "with the orchestrator App's administration read permission". `grep -rn -i "Deployments\|deployment_protection" docs/design` finds no other mention.

### katl's `release` environment and what reads it

- The `release` environment is used by two jobs. `grep -rn "environment" .github/workflows` in katl shows `environment: release` in `release.yml`, job `publish`, line 399. That job carries the comment "GitHub starts this budget when the job is assigned a runner, after the release environment's approval". It also shows `environment: release` in `release-credential.yml`, job `check`, line 18, which starts on `workflow_dispatch`. `cut-release.yml` uses a separate environment, `release-cut`.
- katl's `docs/development/release-rulesets.md` says: "`release` must admit only `release/[0-9]*`, require a reviewer, and disable administrator bypass." It also says `release` "stores the `katl-release` App's ID as the variable `KATL_RELEASE_APP_ID` and its private key as the secret `KATL_RELEASE_APP_PRIVATE_KEY`". An approval therefore releases the publishing key to the job.
- katl's `docs/internal/release-state-machine.md` defines its "Approval pending" input as "The active run has a pending deployment to the `release` environment." It says "Row 11 tells the reader to reject an approval that a new commit has superseded" and "Artifact retention for the final build must exceed the environment's approval timeout."
- katl's `cmd/katl-release/reader.go`, `approvalPending`, reads `actions/runs/%d/pending_deployments` and matches `releasestate.ReleaseEnvironment`. The REST description of that endpoint says: "Get all deployment environments for a workflow run that are waiting for protection rules to pass."
- katl's `cmd/katl-release/confirm_final.go` re-runs the release decision in the `publish` job after approval. It refuses unless the decision is still `final` for the same version and commit, with a `qualified` record of the same digest from this run. Whoever approves, a run that went stale between request and approval still cannot publish.

## Not established

No live experiment was run, and no scratch repository is configured. Running one needs a public repository and a GitHub App registered for the test, with a webhook receiver the App's events reach. The maintainer has to provide both. A live run on such a repository would settle these points:

1. **The rule alone releases the job.** A job in an environment whose only rule is the App's starts after the App's `approved` call and fails after `rejected`. The run's status while it waits is `waiting`.
2. **katl's detection still works.** `GET /actions/runs/{run_id}/pending_deployments` lists the environment while the run waits on the custom rule alone. If it does not, katl's `approvalPending` would report no pending approval, and katl's state machine would need another signal, for example the run's `waiting` status.
3. **Without the event subscription.** It is not established whether an App without the `deployment_protection_rule` subscription is offered as a rule in the environment settings at all. It is also not established whether its rule can be answered by polling waiting runs alone.
4. **The minimal set is enough.** An installation token narrowed to Deployments write and Actions read is enough for every call the App makes, as the permission data says.
5. **Preview changes.** The feature may change while in public preview. A later read of GitHub's documentation would show it.

## Follow-ups

1. **Design: how the App answers katl's release environment rule** (`release-protection-rule-answer`). releases.md says the App "answers from the evidence the store recorded" but leaves several points open:
   - what a request must match to be approved;
   - what it does with a stale or unrecognised request, such as the maintainer's `release-credential.yml` runs, which nobody else can approve once administrator bypass is off;
   - how a request whose webhook was missed is found again on resync;
   - how the 30-day timeout relates to katl's artifact retention.

   The design change also names the permission set in releases.md, which this spike's Done-when asks for, as a recorded finding linked to this report. It blocks #204, because the Release controller cannot publish a final alone without it. It blocks #209, because that acceptance checks that releases.md states the decisions of #170's sub-issues. No earlier follow-up has to land first.
2. **Task: confirm the App-only rule on a public scratch repository** (`confirm-app-protection-rule-live`). It runs the five checks under Not established. The maintainer first provides a public scratch repository and a test App, because custom rules need a public repository unless the account is on GitHub Enterprise. It blocks #204, because katl's change should not remove its reviewer on documentation alone while the feature is in preview and katl's pending-approval detection is unconfirmed. It does not depend on follow-up 1.
3. **Task: switch katl's `release` environment to the App's rule** (`katl-release-environment-app-rule`). This is the change in `katl-dev/katl` that releases.md names:
   - grant the App the permissions above;
   - enable its rule on `release` and remove the required reviewer;
   - keep the branch policy and keep administrator bypass off;
   - apply follow-up 1's decision for `release-credential.yml`;
   - update katl's `release-rulesets.md` and release procedure.

   It blocks #204. It comes after follow-ups 1 and 2, and after the Release controller (#43) answers the rule, because until then a final in katl could not publish at all.
