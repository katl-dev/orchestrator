# Spike #2: Do the harness plans' terms cover an unattended headless fleet?

## Question

seter runs many unattended, headless harness sessions on several runners, all signed in to one subscription per harness: Claude Code on a Claude plan and Codex on a ChatGPT plan. Do the current terms of each plan in use allow this? If one does not, what is the fallback: another harness, or API billing? The answer bears on the cost case and on the Budget design ([budget.md](../design/budget.md)), and the issue asks for it to be recorded there with the date it was read.

## Answer

All sources were read on 2026-12-09. The dated findings for each account are recorded in [budget.md](../design/budget.md#plan-terms).

**The deployment these terms are read against.** One maintainer runs seter for their own development: the control plane in their private Kubernetes cluster, and runners on machines they control, such as a desktop and a virtual machine on a home server. Each runner signs in to each harness on its own machine through the vendor's sign-in flow, and every attempt does the maintainer's work on the maintainer's own subscriptions. There is no hosted CI, no third party's use, no delegated credential and no service offered to anyone else. The report below asks whether the vendors' passages reach that personal development automation, as distinct from operating agent infrastructure as a service.

**The maintainer's decision after this report.** Neither vendor was asked. On 2026-12-09 the maintainer decided to run both subscription pools without confirmation, reading the Commercial Terms requirement as concerning products or services offered to others, the public-repository exclusion as confined to the CI/CD guide's copied-`auth.json` workflow that seter's runners do not use, and the extraction clause as not covering Codex's documented interfaces on a plan that lists them ([#356](https://github.com/katl-dev/orchestrator/issues/356)). These are the maintainer's interpretations, not vendor positions, so the questions stay in [Not established](#not-established). The readings, the conditions they rest on and when they are revisited are in [budget.md](../design/budget.md#plan-terms).

**Claude Code on the Claude Ultra plan: the scripted use is permitted, but which terms govern the runners is not established.**

The Consumer Terms forbid automated access to the Services, "except when you are accessing our Services via an Anthropic API Key or where we otherwise explicitly permit it". Anthropic's own documentation gives that explicit permission for scripted use of Claude Code on a subscription:

- the subscription token exists "for CI pipelines, scripts, or other environments where interactive browser login isn't available";
- signed in with the plan, "`claude -p` still draw[s] from your subscription limits";
- the terms do not prevent "an end user from signing in to the unmodified Claude Code binary with their own Claude subscription".

seter meets the conditions those passages set. It runs the unmodified `claude` binary, sign-in goes through Anthropic's own flow, and it serves the one maintainer on their own account. It does not offer Claude to anyone else or route anyone else's requests through the account.

The same page also says that "preinstalling or running Claude Code in your products or services (e.g. in hosted sandboxes or other agent infrastructure) requires agreeing to our Commercial Terms of Service". The passage states no exception for infrastructure that serves only its operator, and the end-user sign-in passage refers back to these hosting conditions. seter's runners run Claude Code in sandboxes, as agent infrastructure the maintainer operates. No source read says whether infrastructure that one person runs for their own account counts as "your products or services". So it is **not established** whether the fleet falls under this requirement.

If it does, the maintainer must agree to the Commercial Terms as the operator of the runners. As the passage reads, the sign-in itself would still be the maintainer's own Ultra subscription ("Each end user must authenticate with their own … Claude subscription plan credentials"). This reading has not been confirmed by Anthropic.

The size of the allowance is a separate question. Anthropic says "advertised usage limits for Pro, Max, and Ultra plans assume ordinary, individual usage of Claude Code and the Agent SDK". It may also "limit your usage in other ways … at our discretion". It also announced a change that would move `claude -p` off the subscription limits onto a separate monthly credit; that change is paused "for now", not withdrawn.

**Codex on the ChatGPT Pro plan: not confirmed for this use.**

Codex's pricing page lists "Codex SDK, `codex exec`, and scriptable workflows" as available on Pro. That establishes that scripted Codex is a plan feature. It does not establish that unattended automation on public repositories under a ChatGPT sign-in is covered:

- OpenAI says "Use API key authentication for programmatic Codex CLI workflows, such as CI/CD jobs", and "API keys are still the recommended default for automation".
- Its guide for running a ChatGPT sign-in in automation calls it "an advanced workflow for enterprise and other trusted private automation". It sets conditions, including "only one machine or serialized job stream will use a given `auth.json` copy", and says "Do not use this workflow for public or open-source repositories".
- The repositories seter works on are public. [runner.md](../design/runner.md#the-model-credential) treats what an attempt pushes as public text.

seter's runners are private machines that hold the sign-in outside any repository or CI job. Even so, no source read says whether the public-repository exclusion covers that setup. Beyond that, the Terms of Use forbid "automatically or programmatically extracting data or Output", and no OpenAI page reconciles that clause with the plan's scripted features. Pro's allowance is also "subject to abuse guardrails".

**Fallbacks.** There are two cases, and they have different fallbacks.

*When the subscription is allowed but its allowance runs out*, these options add capacity. The API-key routes in the second table are also available in this case, billed apart from the subscription:

| Account | Fallback | Billing | Reading a runner can get | Renewal |
| --- | --- | --- | --- | --- |
| Either | The other harness's subscription pool, if its terms cover the use | That plan | That pool's plan usage | That pool's windows |
| Claude | Usage credits on the plan, under the same sign-in | Standard API rates after the plan's limits, up to a monthly spend limit | `extra_usage` in Claude Code's usage report: `is_enabled`, `monthly_limit`, `used_credits`, `utilization` for the billing period | The spend limit is per billing period. Credits bought from 2026-12-07 expire 12 months after purchase |
| Codex | Credits bought on Pro, under the same sign-in | Spent after the plan's limits | `credits` in the `account/rateLimits/read` response: `hasCredits`, `unlimited`, `balance` | Not found in the sources read |

*When the terms rule out subscription use for the fleet*, top-ups do not help. They run under the same sign-in and the same terms: buying Pro credits, for example, leaves the public-repository exclusion in place if it applies. The routes in this case are:

| Account | Route | Billing | Reading a runner can get | Renewal |
| --- | --- | --- | --- | --- |
| Claude | Claude Code with an API key from the linked Console organisation, covered first by Ultra's $200 monthly API credit | The monthly credit, then purchased Console credits. Without purchased credits, requests stop until the next grant | None from the harness. An API-key session gets no `usage_report`. The balance is shown on the Console billing page | The grant refreshes each billing cycle and does not roll over |
| Codex | Codex with an API key | Standard API rates | None. The probe refuses an API key | None |
| Codex | A ChatGPT Business or Enterprise workspace. "Codex access tokens for trusted automation" are offered there and not on Pro | That workspace's plan | Not found in the sources read | Not found in the sources read |
| Either | The other harness's subscription, but only if its own terms cover the use | That plan | That pool's plan usage | That pool's windows |

**What the answer changes.** Whether the terms cover the fleet is not established for either account, and neither vendor confirms it:

- **Claude.** The scripted use is permitted, but whether the Commercial Terms requirement for agent infrastructure applies is unknown.
- **Codex.** OpenAI's guide expressly excludes public and open-source repositories from its account-auth workflow. Whether that exclusion reaches seter's private runners is unknown. So it is not established that the Codex terms allow the fleet.

The Budget design therefore treats each subscription pool's allowance as capacity the vendor can reduce or withdraw, and never as a figure the cost case relies on.

- A reduced allowance is paced as before, with headroom measured against what remains.
- An exhausted or withdrawn allowance, or subscription use ruled out by the terms, leaves the pool with no headroom. Work then steps to another pool, or to a route from the second table.

Fallbacks also differ in what a runner can read. Plan top-ups come with a reading in the same response as the plan's bars. API-key routes have no harness reading.

For seter itself, each runner must hold a sign-in made on that machine, never a credential file copied from another.

## Evidence

Each source below was fetched on 2026-12-09 and quoted from the page as fetched. Downloads were made with a small Go client in `/tmp/fetch` (see [Experiments](#experiments)), and the passages were found by `grep` over the text.

### Which plans are in use

- **Claude: Ultra.** Stated by the maintainer in the design ([budget.md](../design/budget.md), first paragraph): "Today that is one Claude account on the Ultra plan, whose weekly allowance has a separate limit for Fable." No Claude sign-in was available in this sandbox, so this was not checked independently.
- **Codex: ChatGPT Pro.** Checked by experiment 1 against the Codex sign-in supplied to this sandbox, which is the `chatgpt` auth mode the runner uses ([agent-layer.md](../design/agent-layer.md)). Pro has $100, $200 and $500 tiers. Which tier this account is on was not read; the terms quoted below are the same for all three.

### Anthropic

**Claude Code: Legal and compliance**, <https://code.claude.com/docs/en/legal-and-compliance.md>:

- Which terms apply: "[Consumer Terms of Service](https://www.anthropic.com/legal/consumer-terms) - for Free, Pro, Max, and Ultra users".
- The usage condition: "Advertised usage limits for Pro, Max, and Ultra plans assume ordinary, individual usage of Claude Code and the Agent SDK."
- What OAuth is for: "**OAuth authentication** is intended exclusively for purchasers of Claude Free, Pro, Max, Ultra, Team, and Enterprise subscription plans and is designed to support ordinary use of Claude Code and other native Anthropic applications."
- What developers may not do: "Anthropic does not permit third-party developers to offer Claude.ai login into their own applications, or to route requests through Free, Pro, Max, or Ultra plan credentials on behalf of their users. Moreover, developers may not collect, store, or intermediate Claude.ai credentials or session tokens — sign-in to a Claude account must complete through Anthropic's own flow."
- What that does not prevent: "Nor does it prevent an end user from signing in to the unmodified Claude Code binary with their own Claude subscription, including where a platform hosts Claude Code as described under *Can customers offer Claude Code in their products?* above."
- Enforcement: "Anthropic reserves the right to take measures to enforce these restrictions and may do so without prior notice."
- Running Claude Code in agent infrastructure, under the heading "Can customers offer Claude Code in their products?": "Unless we've mutually agreed otherwise, preinstalling or running Claude Code in your products or services (e.g. in hosted sandboxes or other agent infrastructure) requires agreeing to our [Commercial Terms of Service](https://www.anthropic.com/legal/commercial-terms) and complying with the conditions below". The conditions include "The Claude Code binary must not be modified" and "Each end user must authenticate with their own Anthropic API key, Claude subscription plan credentials, or 3P inference provider credential". The passage does not define "your products or services", and it gives no exception for infrastructure that serves only its operator. The end-user sign-in passage quoted below refers back to this heading. A web search on 2026-12-09 for an Anthropic statement on self-operated agent infrastructure found none.

**Consumer Terms of Service**, <https://www.anthropic.com/legal/consumer-terms>, effective date "Oct 8, 2025". The copy served to this sandbox names the United Kingdom in its export clause, so it may be a regional version.

- Section 3 lists what users may not do, opening with "You may not access or use, or help another person to access or use, our Services in the following ways:". One item reads: "Except when you are accessing our Services via an Anthropic API Key or where we otherwise explicitly permit it, to access the Services through automated or non-human means, whether through a bot, script, or otherwise."
- Section 2: "You may not share your Account login information, Anthropic API key, or Account credentials with anyone else or make your Account available to anyone else."
- Section 4, Limitations: "Different types of Service (including paid-for Services under a Subscription) may have technical restrictions associated with them, for example, the number of Prompts you may submit to the Service or the number of Outputs you may receive within a certain period of time".

**Claude Code: Authentication**, <https://code.claude.com/docs/en/authentication.md>. This is the explicit permission the Consumer Terms' exception refers to:

- "For CI pipelines, scripts, or other environments where interactive browser login isn't available, generate a one-year OAuth token with `claude setup-token`"
- "This token authenticates with your Claude subscription and requires a Pro, Max, Ultra, Team, or Enterprise plan."

**Help centre, "Use the Claude Agent SDK with your Claude plan"**, <https://support.claude.com/en/articles/15036540-use-the-claude-agent-sdk-with-your-claude-plan>, dated "October 30, 2026":

- "Update October 7, 2026: Claude Max, Ultra, and Team plans now include monthly API credits. They cover the Claude API, Claude Managed Agents, and the Claude Agent SDK and `claude -p` when you run them with an API key from your linked Claude Console organization. Nothing changes for your plan: when you're signed in with your Claude plan, the Claude Agent SDK and `claude -p` still draw from your subscription limits."
- "Update June 15, 2026: We've paused the previously-announced changes to Claude Agent SDK usage. For now, nothing has changed: Claude Agent SDK, `claude -p`, and third-party app usage still draw from your subscription limits."
- A web search on 2026-12-09 found secondary coverage of the change that was paused, for example <https://the-decoder.com/claude-subscriptions-get-separate-budgets-for-programmatic-use-billed-at-full-api-prices/>. It reports that from June 15 the Agent SDK and `claude -p` would have drawn on a separate monthly credit instead of the plan's limits. This report relies on the help-centre article above for the current position.

**Pricing**, <https://claude.com/pricing>, FAQ:

- "Ultra gives you 10x the weekly usage of Pro, with no 5-hour limit for verified accounts. Both plans include Fable, our top model, for up to half your weekly limit, and a monthly API credit to build on the Claude Platform: $100 on Max, $200 on Ultra."
- "To manage capacity and make sure all users have fair access, we may limit your usage in other ways, such as weekly and monthly caps or model and feature usage, at our discretion. When you reach a limit, you can wait for it to reset, move to a higher plan, or, on paid plans, turn on usage credits to keep working at standard API rates."

**Help centre, "Usage credits for paid Claude plans"**, <https://support.claude.com/en/articles/12429409-extra-usage-for-paid-claude-plans>:

- "Your subsequent usage will be billed at standard API pricing rates."
- "Your usage continues until you reach your monthly spend limit, or your balance runs out with auto-reload off."
- "Usage credits are separate from the monthly API credits included with Max and Ultra plans."
- "Generally, usage credits purchased on or after December 7, 2026 expire 12 months after the purchase date."

**Help centre, "Monthly API credits for Max, Ultra, and Team plans"**, <https://support.claude.com/en/articles/17154008-monthly-api-credits-for-max-ultra-and-team-plans>, `dateModified` "2026-11-17T17:25:39Z":

- The plan table gives Ultra "$200".
- The credits cover "The Claude Agent SDK" and do not apply to "Interactive Claude Code in the terminal, IDE, desktop, or web". The Agent SDK article above says they cover "`claude -p` when you run them with an API key from your linked Claude Console organization".
- "Refreshes each billing cycle." "Doesn't roll over. Unused credits expire at the end of each billing cycle."
- "Visible in the Console. All credits appear on the Billing page (platform.claude.com/settings/billing) in the Claude Console with their amount and expiry date."
- "If the organization has no other credits, API requests stop until your next monthly credits arrive. Usage is never charged to your Claude plan."

**Agent SDK TypeScript reference**, <https://code.claude.com/docs/en/agent-sdk/typescript.md>. This is the source the plan usage reading already uses ([budget.md](../design/budget.md#plan-usage)):

- `usage_report` is attached only when "The session authenticates with a claude.ai credential", "The credential shows a known plan type or carries the `user:profile` scope" and "The account isn't on usage-based billing". Also: "Other sessions, such as API-key sessions, deliver the text without the field".
- `rate_limits` carries "the plan's usage rows in `limits` and usage-credits spend in `extra_usage`".
- The type declares `extra_usage?: { is_enabled: boolean; monthly_limit: number | null; used_credits: number | null; utilization: number | null; currency?: string | null; }`.
- "`extra_usage` is the usage credits spend and cap for the billing period as the server reports them, present when the plan has usage credits."

**Usage Policy**, <https://www.anthropic.com/legal/aup>:

- "Agentic use cases must comply with the Usage Policy. Users are responsible for ensuring that agents they build or deploy, including actions those agents take through tools, browsers, or connected systems, comply with this Usage Policy."
- The policy forbids creating multiple accounts "to avoid detection, circumvent product guardrails". This rules out spreading the fleet over extra Claude accounts to get around one account's limits.

### OpenAI

**Terms of Use**, <https://openai.com/policies/terms-of-use/>, "Updated: January 16, 2026":

- "You may not share your account credentials or make your account available to anyone else and are responsible for all activities that occur under your account."
- Under what users may not do: "Automatically or programmatically extracting data or Output (defined below)." and "Interfering with or disrupting our Services, including circumventing any rate limits or restrictions or bypassing any protective measures or safety mitigations we put on our Services."

**Codex pricing**, <https://learn.chatgpt.com/docs/pricing.md> (redirected from `developers.openai.com/codex/pricing`). The plan feature table in the page source:

```
name: "Codex SDK, `codex exec`, and scriptable workflows",
...
  plus: "available",
  pro: "available",
...
name: "Codex access tokens for trusted automation",
...
  plus: "unavailable",
  pro: "unavailable",
  business: "available",
  enterprise: "available",
```

- The API key card: "Great for automation in shared environments like CI."
- "Pro plans currently have no five-hour limit."
- "ChatGPT Plus and Pro users who reach their usage limit can purchase additional credits to continue working without needing to upgrade their existing plan."
- "All users may also run extra local chats using an API key, with usage charged at [standard API rates]".

**Codex authentication**, <https://learn.chatgpt.com/docs/auth.md>:

- "Use API key authentication for programmatic Codex CLI workflows, such as CI/CD jobs. Don't expose Codex execution in untrusted or public environments."
- "API keys are still the recommended default for automation."
- "Access tokens are intended for trusted scripts, schedulers, and private CI runners." This is under "Use Codex access tokens for enterprise automation".

**Maintain Codex account auth in CI/CD (advanced)**, <https://learn.chatgpt.com/docs/auth/ci-cd-auth.md>:

- "The right way to authenticate automation is with an API key. Use this guide only if you specifically need to run the workflow as your Codex account."
- "This is an advanced workflow for enterprise and other trusted private automation. API keys are still the recommended option for most CI/CD jobs."
- It applies only when "the runner is trusted private infrastructure" and "only one machine or serialized job stream will use a given `auth.json` copy".
- "Do not use this workflow for public or open-source repositories."

  The guide is written for copying `auth.json` onto CI runners. seter's runners are the maintainer's own machines, and the file never enters a repository or a CI job. However, the repositories seter works on are public, and the guide's sentence has no qualification. No source read says whether it covers a private machine doing unattended work on a public repository. This report therefore does not treat the Codex use as covered.

**About ChatGPT Pro**, <https://help.openai.com/en/articles/9793128-about-chatgpt-pro-plans>, showing "Updated: 2 days ago":

- "Any unlimited access included with Pro is subject to abuse guardrails."
- "Pro use is subject to our Terms of Use. Sharing account credentials, reselling access and automatically extracting data are prohibited. We may restrict access for misuse."

**Using Codex with your ChatGPT plan**, <https://help.openai.com/en/articles/11369540-using-codex-with-your-chatgpt-plan>. The article says nothing about `codex exec`, automation or CI. Its only point on terms is that the ChatGPT Terms of Use apply when the user signs in with a ChatGPT account.

### Experiments

**1. Which ChatGPT plan the Codex sign-in carries.** This decodes the plan claim from the JWTs in the read-only sign-in and prints only that claim:

```
$ for k in id_token access_token; do jq -r ".tokens.$k // empty" /home/agent/.codex/auth.json | cut -d. -f2 \
    | tr '_-' '/+' | awk '{n=length($0)%4; if(n==2)$0=$0"=="; else if(n==3)$0=$0"="; print}' \
    | base64 -d 2>/dev/null | jq -c '{plan:."https://api.openai.com/auth".chatgpt_plan_type}'; done
{"plan":"pro"}
{"plan":"pro"}
```

**2. Fetching the sources verbatim.** WebFetch returns summaries, so the pages were also downloaded with a minimal Go client, `/tmp/fetch/src/main.go`. It does one `http.Get` with a browser-like user agent and writes the body to a file. HTML pages had their tags stripped before `grep`; the Markdown pages were searched as they were. Status lines as observed:

```
200 https://code.claude.com/docs/en/legal-and-compliance.md 7142
200 https://www.anthropic.com/legal/consumer-terms 243106
200 https://learn.chatgpt.com/docs/pricing.md 50200
200 https://learn.chatgpt.com/docs/auth/ci-cd-auth.md 8871
200 https://openai.com/policies/terms-of-use/ 437240
200 https://support.claude.com/en/articles/15036540-use-the-claude-agent-sdk-with-your-claude-plan 200898
200 https://help.openai.com/en/articles/11369540-using-codex-with-your-chatgpt-plan 142101
200 https://www.anthropic.com/legal/aup 250059
200 https://code.claude.com/docs/en/authentication.md 37985
200 https://learn.chatgpt.com/docs/auth.md 17334
200 https://help.openai.com/en/articles/9793128-about-chatgpt-pro-tiers 81667
200 https://claude.com/pricing 1464175
200 https://code.claude.com/docs/en/agent-sdk/typescript.md 342781
200 https://support.claude.com/en/articles/17154008-monthly-api-credits-for-max-ultra-and-team-plans 239851
200 https://support.claude.com/en/articles/12429409-extra-usage-for-paid-claude-plans (size not recorded)
```

**3. What Codex's usage response carries about credits.** This generates the app-server protocol schema from the pinned Codex binary, offline, and lists the fields of the rate-limit snapshot:

```
$ codex app-server generate-json-schema --out /tmp/schema
$ jq -c '.definitions.RateLimitSnapshot.properties | keys' /tmp/schema/v2/GetAccountRateLimitsResponse.json
["credits","individualLimit","limitId","limitName","normalModelSlug","planType","primary","rateLimitReachedType","secondary","spendControlReached"]
$ jq -c '.definitions.CreditsSnapshot.properties' /tmp/schema/v2/GetAccountRateLimitsResponse.json
{"balance":{"type":["string","null"]},"hasCredits":{"type":"boolean"},"unlimited":{"type":"boolean"}}
```

`CreditsSnapshot` has no expiry or reset field. The schema's separate `RateLimitResetCredit`, with `grantedAt` and `expiresAt`, describes credits that reset a rate limit, not purchased usage credits. The schema shows what the response can carry; no live call was made, so the values an account returns were not observed.

## Not established

- **Whether Anthropic's Commercial Terms requirement for running Claude Code "in hosted sandboxes or other agent infrastructure" applies to runners one maintainer operates for their own account.** If it applies, the maintainer must agree to the Commercial Terms as the operator. It would also mean Consumer Terms are not the only terms governing the fleet. A written answer from Anthropic would establish it; the legal page points such questions to its sales contact. The maintainer reads it as not applying and proceeds without an answer ([budget.md](../design/budget.md#plan-terms)).
- **Whether OpenAI's "Do not use this workflow for public or open-source repositories" covers private runners doing unattended work on public repositories under a ChatGPT sign-in.** A written answer from OpenAI support would establish it. The maintainer reads it as confined to the guide's copied-`auth.json` workflow and proceeds without an answer.
- **Whether OpenAI reads "programmatically extracting … Output" as covering `codex exec` on a plan that lists it as available.** No OpenAI page addresses the two passages together. A written answer from OpenAI support would establish it. The maintainer reads it as not covering Codex's documented interfaces and proceeds without an answer.
- **What "ordinary, individual usage" allows.** Anthropic does not define it, so it is unknown whether a continuous fleet of one maintainer's sessions on several runners counts. Only a written answer from Anthropic would establish it. The plan usage bars ([budget.md](../design/budget.md#plan-usage)) can show that the available allowance fell. They cannot show how Anthropic reads "ordinary, individual usage", or whether that condition caused a reduction.
- **Where the "abuse guardrails" on Pro sit.** They are unpublished. Only a restriction observed on the account, or OpenAI's statement, would show them.
- **Whether the paused Agent SDK change returns.** If it does, `claude -p` would draw on a separate monthly credit instead of the plan's limits. Only Anthropic's announcement would settle this.
- **How the readings of the fallbacks behave in practice.** The `extra_usage` block and Codex's `credits` snapshot are documented fields. Neither was observed on a live account, because no probe was run. How long Codex purchased credits last was not found in the sources read.
- **The Claude plan was taken from the design, not read from a sign-in**, because no Claude credential was available in this sandbox.

Every answer here is as of 2026-12-09. All of these documents change without notice, several of them within the last few months.

## Follow-ups

The Budget design records the dated findings for each account in this same change ([budget.md](../design/budget.md#plan-terms)). The earlier follow-up that would have recorded them, `record-plan-terms-in-budget-design`, is therefore dropped, and #23 no longer waits on any follow-up of this spike.

1. **Decide whether and how pacing may spend beyond the subscriptions** (design, `pacing-beyond-subscription-usage-billed-pools`). The fallbacks are billed in three different ways, and what is known differs for each:
   - **Plan top-ups.** These are Claude usage credits and Codex purchased credits. Each has a reading in the same response as its plan's bars: Claude's `extra_usage` gives the monthly limit and the credits used in the billing period, and Codex's `credits` gives the balance. Claude's spend limit renews per billing period. Renewal or expiry of Codex credits is not established.
   - **The Ultra monthly API credit.** It is used through a Console API key, refreshes each billing cycle, does not roll over, and stops requests when spent unless purchased credits exist. The harness gives no reading for it.
   - **API keys at standard rates.** There is no harness reading and no renewal.

   Plan top-ups add capacity only while subscription use is allowed, because they run under the same sign-in and terms. The monthly API credit and API keys are also the routes left if the terms rule subscription use out. Whether seter may draw on any of these is a spend decision for the maintainer. So is how each is limited and paced, and where each sits in the step-down order, both for an exhausted allowance and for subscription use that is ruled out. That decision builds on the pool model #23 defines, so it blocks no listed issue and waits on no other follow-up.
2. **Require each runner to hold a sign-in made on that machine** (task, `runner-signs-in-on-its-own-machine`). OpenAI's guide for ChatGPT sign-ins in automation requires that "only one machine or serialized job stream will use a given `auth.json` copy". Anthropic requires that "sign-in to a Claude account must complete through Anthropic's own flow". [runner.md](../design/runner.md#the-model-credential) says that "a runner holds one sign-in per harness" and shares it among that runner's sandboxes, but not that each runner signs in by itself. The task states the rule in the runner design and the runner's setup instructions. It blocks no listed issue and needs nothing to land first.
3. **Settle the open terms questions with each vendor, or decide to run without confirmation** (design, `confirm-fleet-terms-with-vendors`). Three questions in Not established decide which terms govern the fleet, not just how much allowance it gets:
   - Anthropic's Commercial Terms requirement for agent infrastructure;
   - OpenAI's public-repository exclusion;
   - OpenAI's programmatic-extraction clause.

   Only the maintainer can ask the vendors, and only the maintainer can accept the risk of running without an answer. If an answer rules subscription use out, plan top-ups do not help: the account moves to an API-key route, a Business or Enterprise workspace for Codex, or the other subscription if its terms cover the use. The decision, and any vendor reply, is recorded in the Plan terms section of the Budget design. Pools are defined independently of whether a given account is confirmed, so this blocks no listed issue and waits on no other follow-up. The maintainer decided on 2026-12-09 to proceed without asking, on the readings recorded in the Budget design ([#356](https://github.com/katl-dev/orchestrator/issues/356)).
