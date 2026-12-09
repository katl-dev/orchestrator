# Spike #191: katl's release environment and the App's deployment protection rule

## Question

[releases.md](../design/releases.md#evidence) assumes that katl's `release` deployment environment drops its required reviewer for a custom deployment protection rule that the orchestrator App answers from the evidence the store recorded. The issue asks two questions:

1. Can the environment rely on that rule alone?
2. Which permissions does the App need for it, beyond those it already has?

The issue asked for confirmation on a private repository with a deployment environment and the App installed. The maintainer changed that requirement on the issue: the confirmation ran on a public scratch repository, which matches the visibility of `katl-dev/katl` (see Evidence).

## Answer

**1. Yes.** An environment can rely on an App's custom rule alone. The maintainer's live trial on a public scratch repository confirmed it. The environment had no required reviewer, no wait timer and no branch policy, and its only protection was the App's rule. The job waited until the App answered. It ran after `approved` and failed without running a step after `rejected`. Nobody approved by hand and no administrator bypass was used. While the run waited, `GET /actions/runs/{run_id}/pending_deployments` listed the environment, so katl's `approvalPending` check, which reads that endpoint, still sees a final that waits on the rule. GitHub's documentation agrees: a job "won't start until all of the environment's protection rules pass", and nothing requires a reviewer alongside a custom rule.

Relying on the rule alone has consequences for katl that the change must handle:

- **The App becomes the only gate.** katl's `release` environment turns off administrator bypass (katl's `docs/development/release-rulesets.md`). With no required reviewer, nobody but the App can let a job in the environment start. If the control plane is down, a final waits until the App answers, for at most 30 days, after which the job fails.
- **Every job in the environment is gated.** That includes `.github/workflows/release-credential.yml`, the maintainer's check of the publishing credential, as well as the `publish` job of `release.yml`. The App has to answer that check's runs too, or they fail after 30 days.
- **A request can be answered without its webhook arriving.** In the trial the webhook receiver returned HTTP 403 for both deliveries, and both answers still worked. The App can therefore find a missed request again from the waiting run and answer it.
- **The feature is in public preview.** GitHub marks custom rules "public preview and subject to change".

**2. The permission set.** Three things need to be kept apart.

| What | Grant | How it is established |
| --- | --- | --- |
| Authorizing the answer | Deployments: write | GitHub's permission data lists Deployments write as the permission for `POST /repos/{owner}/{repo}/actions/runs/{run_id}/deployment_protection_rule`. In the trial, both answers used installation tokens narrowed to `deployments: write` (plus Metadata read, which GitHub always adds), and both succeeded. |
| GitHub's documented App setup | Deployments: read and write, Actions: read, and a subscription to the `deployment_protection_rule` event | GitHub's how-to for creating an App that provides a rule. The trial App was registered this way. The event needs at least Deployments read, and only an App can receive it. |
| The supporting reads | Actions: read | GitHub's permission data for `GET .../actions/runs/{run_id}` and `.../pending_deployments`. In the trial, a separate token with `actions: read` read the waiting runs and their pending deployments. The App needs these reads to check that a request is the run it recorded evidence for, and to find a missed request on resync. |

The set to grant is GitHub's documented setup: Deployments read and write, Actions read and the event subscription. The App needs Actions read for its own reads anyway. Whether GitHub would offer the rule for an App registered without Actions read or without the event subscription was not tested. Nothing depends on that, because the App needs both. `docs/design/releases.md` now names this set and links to this report.

The App does **not** need Administration write. That permission only enables a rule on an environment through the API, and the maintainer enables it once in katl's environment settings.

**Which of these the orchestrator App already has is unknown.** The designs do not list the orchestrator App's permissions in full. [runner.md](../design/runner.md#pushes-and-fencing) gives "Issues, pull requests, contents, checks and the rest of what the controllers do", and [target-repository.md](../design/target-repository.md#repository-settings) adds Administration read. Neither design names Deployments, Actions or a webhook subscription. So all three must be checked, and granted where missing, when katl's environment switches to the rule. That switch is part of #204.

## Evidence

### Live trial on a public scratch repository (supplied by the maintainer)

The maintainer ran this trial and reported it in a comment on #191, read 9 December 2026. The comment states that "The maintainer approved using a public scratch repository for this spike. `katl-dev` is on GitHub Team, so GitHub makes the rule available on public repositories." The scratch repository is https://github.com/katl-dev/seter-release-spike.

The setup, as reported:

> I verified that the `seter-spike-release-gate` App (App ID `6141392`, installation `191042249`) is installed only on the scratch repository. GitHub reported Actions read, Deployments write, Metadata read, and a subscription to `deployment_protection_rule`. The `release-probe` environment had no required reviewer, wait timer or deployment branch policy, and listed one enabled custom rule, provided by this App (`75957642`).

The results, as reported:

| Trial | Before the App response | App response | Independently observed outcome |
| --- | --- | --- | --- |
| [Approve](https://github.com/katl-dev/seter-release-spike/actions/runs/48414491239) | Run `waiting`. `pending_deployments` returned `release-probe`, zero wait timer and no reviewers. App webhook delivery `3858713127342309376` recorded a request for this run. | HTTP `204` with `state: approved` | Run completed `success` and the `Release gate opened` step ran. `pending_deployments` returned `[]`. |
| [Reject](https://github.com/katl-dev/seter-release-spike/actions/runs/48414498236) | Run `waiting`. `pending_deployments` returned `release-probe`, zero wait timer and no reviewers. App webhook delivery `3858713127380066304` recorded a request for this run. | HTTP `204` with `state: rejected` | Run completed `failure` and the job reported no executed steps. `pending_deployments` returned `[]`. |

> Both responses used installation tokens explicitly narrowed to `deployments: write` (plus GitHub's Metadata read). A separate `actions: read` token read the waiting runs and `pending_deployments`. The administrator handled only setup, dispatch and observation. No administrator bypass or human approval was used. The webhook destination returned HTTP `403` for both deliveries. … both App answers worked without a successful inbound delivery.

> Whether GitHub offers the rule for a registration without Actions read or without the event subscription was outside these trials.

The comment does not record the commands that were run. This investigation checked the public pages of the trial on 9 December 2026:

- The workflow at commit `db4de0a3e0fb654564f081bd13844ee96d5f22c6` (https://github.com/katl-dev/seter-release-spike/blob/db4de0a3e0fb654564f081bd13844ee96d5f22c6/.github/workflows/release-gate.yml) is a `workflow_dispatch` workflow named "Release gate probe" with `permissions: {}`. It has one job, `probe`, with `environment: release-probe`, and one step that prints `Release gate opened`.
- Run 48414491239, "Release gate probe approval #1", shows "Status Success". Its deployment protection rules section lists the rule as "passed Dec 9, 2026".
- Run 48414498236, "Release gate probe rejection #2", shows "Status Failure". The rule entry for "Seter Spike Release Gate" shows "failed Dec 9, 2026", and the job annotation reads "The deployment was rejected or didn't satisfy other protection rules."

These pages agree with the maintainer's report. The `waiting` status, the `pending_deployments` responses and the scope of the answering tokens come from the maintainer's report alone.

### GitHub's documentation and katl's code

GitHub's documentation and katl were read on 9 December 2026. GitHub's documentation was read as Markdown source from `github/docs` at commit `ddb9a9ed85f810639b72ab1e72f16e41c0eecb5b`. The REST description was read from `github/rest-api-description` at commit `77ac49f6478ee7ad47a4e9aec147f8aba3ca5bb6`. katl was read at commit `c0179bf3f2335c9ddbbdebfd59b851822cfbaed3`.

#### A custom rule can be the only protection, and the App's answer releases the job

- `content/actions/how-tos/deploy/configure-and-manage-deployments/control-deployments.md` (https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/control-deployments): "When a workflow job references an environment, the job won't start until all of the environment's protection rules pass. A job also cannot access secrets that are defined in an environment until all the deployment protection rules pass." The same page says: "Approval or rejection of a workflow job is based on consumption of the `deployment_protection_rule` webhook."
- `content/actions/how-tos/deploy/configure-and-manage-deployments/create-custom-protection-rules.md` (https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/create-custom-protection-rules): "To approve or reject a request, send a `POST` request to `/repos/OWNER/REPO/actions/runs/RUN_ID/deployment_protection_rule`. In the request body, set the `state` property to either `approved` or `rejected`." It also says the App may first post up to 10 status reports of up to 1024 characters by omitting `state`.
- `data/reusables/actions/about-custom-deployment-protection-rules.md`: "you can use services such as Datadog, Honeycomb, and ServiceNow to provide automated approvals for deployments". Nothing in the environment pages requires a required reviewer alongside a custom rule. The rule types are described independently.
- `content/actions/how-tos/deploy/configure-and-manage-deployments/configure-custom-protection-rules.md`: "When a custom deployment protection rule is triggered it will wait for up to 30 days for a webhook event response before it times out and the workflow job fails."
- `data/reusables/actions/custom-deployment-protection-rules-limits.md`: "a maximum of 6 deployment protection rules can be enabled on any environment at the same time."
- `control-deployments.md`, on `deployment: false`: "If you set `deployment: false` on an environment that has custom deployment protection rules, the job will fail immediately". katl's `publish` job uses `environment: release` without `deployment: false`, so this does not apply.
- `data/reusables/actions/custom-deployment-protection-rules-beta-note.md`: "Custom deployment protection rules are currently in {% data variables.release-phases.public_preview %} and subject to change."

#### Only the App can answer its own rule

The REST description of `POST /repos/{owner}/{repo}/actions/runs/{run_id}/deployment_protection_rule` says: "Approve or reject custom deployment protection rules provided by a GitHub App for a workflow run. … GitHub Apps can only review their own custom deployment protection rules. To approve or reject pending deployments that are waiting for review from a specific person or team, see `POST /repos/{owner}/{repo}/actions/runs/{run_id}/pending_deployments`." That other endpoint is for people: "Approve or reject pending deployments that are waiting on approval by a required reviewer."

#### Availability: public repositories on every plan

- `data/reusables/actions/custom-deployment-protection-rules-availability.md`: "Custom deployment protection rules are available in public repositories for all plans. For access to custom deployment protection rules in private or internal repositories, you must use {% data variables.product.prodname_enterprise %}."
- `content/actions/reference/workflows-and-actions/deployments-and-environments.md`: "Custom deployment protection rules are only available for public repositories for users on {% data variables.product.prodname_free_user %}, {% data variables.product.prodname_pro %}, and {% data variables.product.prodname_team %} plans."
- https://github.com/katl-dev/katl shows the repository as "Public".

#### Permissions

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

#### katl's `release` environment and what reads it

- The `release` environment is used by two jobs. `grep -rn "environment" .github/workflows` in katl shows `environment: release` in `release.yml`, job `publish`, line 399. That job carries the comment "GitHub starts this budget when the job is assigned a runner, after the release environment's approval". It also shows `environment: release` in `release-credential.yml`, job `check`, line 18, which starts on `workflow_dispatch`. `cut-release.yml` uses a separate environment, `release-cut`.
- katl's `docs/development/release-rulesets.md` says: "`release` must admit only `release/[0-9]*`, require a reviewer, and disable administrator bypass." It also says `release` "stores the `katl-release` App's ID as the variable `KATL_RELEASE_APP_ID` and its private key as the secret `KATL_RELEASE_APP_PRIVATE_KEY`". An approval therefore releases the publishing key to the job.
- katl's `docs/internal/release-state-machine.md` defines its "Approval pending" input as "The active run has a pending deployment to the `release` environment." It says "Row 11 tells the reader to reject an approval that a new commit has superseded" and "Artifact retention for the final build must exceed the environment's approval timeout."
- katl's `cmd/katl-release/reader.go`, `approvalPending`, reads `actions/runs/%d/pending_deployments` and matches `releasestate.ReleaseEnvironment`. The REST description of that endpoint says: "Get all deployment environments for a workflow run that are waiting for protection rules to pass."
- katl's `cmd/katl-release/confirm_final.go` re-runs the release decision in the `publish` job after approval. It refuses unless the decision is still `final` for the same version and commit, with a `qualified` record of the same digest from this run. Whoever approves, a run that went stale between request and approval still cannot publish.

## Not established

- **Which grants the orchestrator App already holds.** Its settings page, or `GET /app` with its JWT (whose response lists `permissions` and `events`), would show this. Neither was available to this investigation. The switch of katl's environment in #204 checks and grants them.
- **Whether GitHub requires Actions read or the event subscription to offer the rule.** A trial that registers an App without one of them and looks for its rule in an environment's settings would settle it. No decision depends on it, because the App needs Actions read for its own reads and the event to hear requests promptly.
- **A private repository on GitHub Enterprise.** The trial ran on a public repository, as the maintainer decided. katl is public, so this matches its case. A private repository would need GitHub Enterprise for the rule to be offered at all.
- **The commands behind the trial.** The maintainer's comment reports results, not the commands. The public run pages confirm the outcomes, but the `waiting` status, the `pending_deployments` responses and the token scopes rest on the maintainer's report.
- **Preview changes.** The feature may change while in public preview. A later read of GitHub's documentation would show it.

## Follow-ups

1. **Design: how the App answers katl's release environment rule** (`release-protection-rule-answer`). releases.md says the App "answers from the evidence the store recorded" but leaves several points open:
   - what a request must match to be approved, and whether the App posts a status report linking the evidence;
   - what the App does with a stale or unrecognised request, including the maintainer's `release-credential.yml` runs, which nobody else can approve once administrator bypass is off;
   - how a request whose webhook was missed is found again on resync, which the trial showed is possible;
   - how the 30-day timeout relates to katl's artifact retention.

   The permission set is not part of this follow-up, because this change records it in `releases.md`. It blocks #204, because the Release controller cannot publish a final alone without it. It blocks #209, because that acceptance checks that releases.md states the decisions of #170's sub-issues. No earlier follow-up has to land first.

The earlier draft's other two follow-ups are dropped:

- **`confirm-app-protection-rule-live`.** The maintainer's trial on the public scratch repository did this confirmation, and this report records it.
- **`katl-release-environment-app-rule`.** The switch of katl's `release` environment to the App's rule is not filed as a separate issue. It must not happen before the Release controller can answer the rule (#43). Otherwise removing the required reviewer would leave katl with no way to approve a final. A follow-up can only wait on earlier follow-ups, not on #43, so as a separate issue it could have become ready while #43 was still open. #204 already holds this change ("Before the controller publishes a final alone, katl's `release` environment answers its approval through the App's deployment protection rule"), and #43 blocks #204, which keeps the switch behind the controller. Whoever works #204 finds here what the switch involves:
  - check the orchestrator App's grants and add Deployments read and write, Actions read and the `deployment_protection_rule` subscription where they are missing;
  - enable the App's rule on `release` and remove the reviewer;
  - keep the `release/[0-9]*` branch policy and keep administrator bypass off;
  - apply the design's decision for `release-credential.yml`;
  - update katl's `release-rulesets.md` and its release procedure.
