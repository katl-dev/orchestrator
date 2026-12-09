# Spike #2: Do the harness plans' terms cover an unattended headless fleet?

## Question

seter runs many unattended, headless harness sessions on several runners, all signed in to one subscription per harness: Claude Code on a Claude plan and Codex on a ChatGPT plan. Do the current terms of each plan in use allow this? If one does not, what is the fallback: another harness, or API billing? The answer bears on the cost case and on the Budget design ([budget.md](../design/budget.md)), and the issue asks for it to be recorded there with the date it was read.

## Answer

All sources were read on 2026-12-09.

**Claude Code on the Claude Ultra plan: covered, with one condition that only Anthropic interprets.** The Consumer Terms forbid automated access to the Services, "except when you are accessing our Services via an Anthropic API Key or where we otherwise explicitly permit it". Anthropic's own documentation gives that explicit permission for this use:

- the subscription token exists "for CI pipelines, scripts, or other environments where interactive browser login isn't available";
- signed in with the plan, "`claude -p` still draw[s] from your subscription limits";
- the terms do not prevent "an end user from signing in to the unmodified Claude Code binary with their own Claude subscription".

seter meets the conditions those passages set. It runs the unmodified `claude` binary, sign-in goes through Anthropic's own flow, and it serves the one maintainer on their own account. It does not offer Claude to anyone else or route anyone else's requests through the account.

The condition is that "advertised usage limits for Pro, Max, and Ultra plans assume ordinary, individual usage of Claude Code and the Agent SDK". Anthropic may also "limit your usage in other ways, such as weekly and monthly caps or model and feature usage, at our discretion". Nothing published says whether a continuous fleet of one person's sessions counts as "ordinary". So the use is permitted, but the allowance a fleet actually gets is the vendor's to set and may shrink without notice. Anthropic also announced a change that would move `claude -p` off the subscription limits onto a separate monthly credit. That change is paused "for now", not withdrawn.

**Fallback for the Claude account:**

1. Move work to the Codex pool.
2. Turn on usage credits on the plan, billed "at standard API rates".
3. Run Claude Code with an API key from the Claude Console organisation linked to the plan. Ultra includes a $200 monthly API credit that covers `claude -p` run this way.

Under fallbacks 2 and 3 the pool is billed by usage. [budget.md](../design/budget.md#plan-usage) already records that Claude Code's plan usage reading is attached only "on an account not billed by usage", so such a pool has no plan usage bars. It would be paced on priced usage against a dollar limit.

**Codex on the ChatGPT Pro plan: covered by the product documentation, though OpenAI advises against it for automation.** Codex's pricing page lists "Codex SDK, `codex exec`, and scriptable workflows" as available on Pro. That is the surface the adapter runs. The general Terms of Use forbid "automatically or programmatically extracting data or Output" and "circumventing any rate limits or restrictions". A scripted `codex exec` run that a plan explicitly includes is not, on its face, extraction or circumvention. However, no OpenAI document reconciles the two passages in so many words.

OpenAI also says what it prefers. "Use API key authentication for programmatic Codex CLI workflows, such as CI/CD jobs", and "API keys are still the recommended default for automation". Running a ChatGPT sign-in in automation is documented as "an advanced workflow for enterprise and other trusted private automation", with conditions. One of them applies directly to seter: "only one machine or serialized job stream will use a given `auth.json` copy". Pro's allowance "is subject to abuse guardrails". So the use is allowed and documented but not recommended, and the vendor may restrict it.

**Fallback for the Codex account:**

1. Move work to the Claude pool.
2. Buy credits on Pro, which "continue working without needing to upgrade".
3. Sign Codex in with an API key, "with usage charged at standard API rates". [budget.md](../design/budget.md#plan-usage) records that `account/rateLimits/read` refuses an API key, so this pool would also have no plan usage reading.
4. A further option, outside the current plan: "Codex access tokens for trusted automation" are offered on Business and Enterprise and not on Pro.

**What the answer changes.** Neither plan rules the fleet out, so the cost case keeps subscription pools as the primary source of capacity. Each pool's real allowance is set at the vendor's discretion. That fits the design's existing choice to calibrate against the vendor's bars rather than a published number. The fallbacks add one kind of pool the Budget design does not yet have: one billed by usage, with a dollar limit and no plan usage reading. For seter itself, each runner must hold a sign-in made on that machine, never a credential file copied from another.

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
- Offering Claude Code inside a product: "preinstalling or running Claude Code in your products or services (e.g. in hosted sandboxes or other agent infrastructure) requires agreeing to our [Commercial Terms of Service]…". This applies only if seter ran Claude Code for someone other than the account holder. It does not: the project has one maintainer and one target repository.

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

  This guide is about copying `auth.json` into CI jobs, which is where a public repository's workflows could expose the file. seter's runners are the maintainer's own machines, and the file never enters a repository or a CI job. However, the repositories seter works on are public. No source says whether OpenAI means this sentence to cover a private machine working on a public repository.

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
```

## Not established

- **What "ordinary, individual usage" allows.** Anthropic does not define it, so it is unknown whether a continuous fleet of one maintainer's sessions on several runners counts. The answer affects the size of the allowance, not whether the use is permitted. A written answer from Anthropic support or sales would establish it. So would observation: the design's weekly calibration against the plan usage bars ([budget.md](../design/budget.md#plan-usage)) shows any discretionary cut as an allowance that shrinks.
- **Whether the paused Agent SDK change returns.** The help centre says the change is paused "for now". If it returns, `claude -p` would draw on a separate monthly credit instead of the plan's limits, and the Claude pool would become two pools. Only Anthropic's announcement would settle this.
- **Whether OpenAI reads "programmatically extracting … Output" as covering `codex exec` on a plan that lists it as available.** No OpenAI page addresses the two passages together. A written answer from OpenAI support would establish it.
- **Where the "abuse guardrails" on Pro sit.** They are unpublished. Only a restriction observed on the account, or OpenAI's statement, would show them.
- **Whether the CI guide's "public or open-source repositories" sentence covers a private runner working on a public repository.** A written answer from OpenAI would establish it.
- **The Claude plan was taken from the design, not read from a sign-in**, because no Claude credential was available in this sandbox.

Every answer here is as of 2026-12-09. All of these documents change without notice, several of them within the last few months.

## Follow-ups

1. **Record the plan-terms finding in the Budget design** (task). The issue's "done when" asks for the answer in [budget.md](../design/budget.md), and an investigator writes only this report. The task adds one short passage: per harness account, whether the use is covered, the conditions found above, the fallbacks and the date the terms were read, linking to this report. It blocks #23, whose pool design must start from which accounts are usable and which fallbacks exist. Nothing must land first.
2. **Decide whether and how pacing may spend beyond the subscriptions** (design). Both vendors' fallbacks are billed by usage: plan usage credits and API keys. A pool billed by usage has no plan usage reading and no reset, only a dollar limit. Whether seter may ever turn such a pool on is a spend decision for the maintainer. So is what limits it and where it sits in the step-down order. #23 defines pools and the step-down order across them. This decision refines #23's result rather than gating it, so it blocks no listed issue. It should follow #23 and does not wait on the other follow-ups.
3. **Require each runner to hold a sign-in made on that machine** (task). OpenAI's guide for ChatGPT sign-ins in automation requires that "only one machine or serialized job stream will use a given `auth.json` copy". Anthropic requires that "sign-in to a Claude account must complete through Anthropic's own flow". [runner.md](../design/runner.md#the-model-credential) says that "a runner holds one sign-in per harness" and shares it among that runner's sandboxes, but not that each runner signs in by itself. The task states that rule in the runner design and in the runner's setup instructions. It blocks no listed issue and needs nothing to land first.
