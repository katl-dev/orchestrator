# Spike 174: observe plan usage on the maintainer's accounts

## Question

The plan usage design ([budget.md](../design/budget.md#plan-usage)) chose one source of plan usage readings per harness from vendor documentation and source read on 2026-12-05. Does each check from the former Still to verify list hold on the maintainer's accounts?

- **Claude Code.** Does `/usage` in print mode return `usage_report` with `rate_limits` on the runner's browser sign-in? Does it make no model request and add nothing to the account's usage? Does it show the separate Fable limit as a `weekly_scoped` row naming the model? What is the minimum CLI version that attaches the field?
- **Codex.** Does a probe that writes `initialize`, `initialized` and `account/rateLimits/read` to `codex app-server`'s stdin get a non-empty answer and then exit? Which windows does the maintainer's plan report, and does any limit sit in `rateLimitsByLimitId`?
- **Both.** Does a reading taken before and after one recorded attempt move by an amount consistent with that attempt's priced usage? This tests the calibration rule on real numbers.

## Answer

**Answered for most checks. Four remain unresolved.** No check failed, but not every check passed, so this report does not clear either harness to declare the capability.

- **Passed, Claude Code.**
  - `/usage` in print mode returns `usage_report.rate_limits` on the browser sign-in.
  - It makes no model request.
  - It shows Fable as a `weekly_scoped` row naming the model.
  - Claude Code 2.1.273 is the first CLI to attach `usage_report`. Claude Code 2.1.277 is the first whose rows are only the server's current reply, so 2.1.277 is the minimum that meets the design.
- **Passed, Codex.**
  - The probe gets a non-empty answer and app-server then exits, provided stdin stays open until the answer arrives.
  - The plan reports one weekly window.
  - `rateLimitsByLimitId` holds no limit apart from the main one.
- **Unresolved, Claude Code: whether `/usage` adds account usage.** No change was visible in five seconds of readings. That cannot bound usage that would appear later.
- **Unresolved, Codex: whether `account/rateLimits/read` makes a model request on the backend.** The probe returned a reading, and the reference says only that the method will "fetch ChatGPT rate limits".
- **Unresolved, both: the single-attempt calibration check.** Over a series of attempts, readings moved by amounts consistent with the series' combined priced usage, but no reading pair isolates one attempt.
- **Eligibility.** The issue withholds the capability only from a harness whose check fails, and none failed. The checks that remain open bear on two of the design's requirements: that a reading is not an attempt, and that pacing calibrates from a reading. Whether #175 may declare the capability for either harness before those checks are settled is a decision the designs leave open. It is follow-up 2, and it blocks #175.

- **Claude Code holds.** `claude -p --output-format stream-json --verbose "/usage"` on 2.1.332, with the runner's browser sign-in, returned `usage_report.rate_limits.limits` in about 1.3 seconds.
  - **No model request.** The answering message has model `<synthetic>`. The result reports `num_turns` 0, `duration_api_ms` 0, `total_cost_usd` 0 and empty `modelUsage`. This establishes that `/usage` made no model request.
  - **Account usage: no change visible, not established.** Five readings taken within five seconds all gave the same percentages. That shows only that no change was visible during those five seconds. Readings lag usage (see below), so these readings cannot bound what the probes may add to the account later. The evidence that no model request was made is separate, and it stands.
  - **Rows.** The account reports two rows: `weekly_all`, and a `weekly_scoped` row with `scope.model.display_name` `Fable`.
  - **No session row.** No `session` row appeared, and the CLI's cached copy of the reply has `five_hour: null`.
  - **Minimum version.** `usage_report` first appears in Agent SDK 0.3.273, which bundles CLI 2.1.273. The current meaning arrived in 0.3.277 (CLI 2.1.277): the rows are only ever the server's current reply, and `null` while the fetch fails. Before 2.1.277, a failed fetch could yield one row that the CLI built from response headers. 2.1.277 is the minimum that matches the design.
- **Codex holds, with one condition.** With 0.172.0 on the maintainer's ChatGPT sign-in, the probe answers only if it keeps stdin open until the reply to `account/rateLimits/read` arrives.
  - **Early close loses the answer.** When all three lines are piped and stdin closes at once, app-server answers `initialize` and exits 0 without answering `account/rateLimits/read`. This happened in four of four runs.
  - **Open stdin works.** Holding stdin open gave a non-empty answer in under a second, and app-server then exited 0 when stdin closed.
  - **Model request: not observed either way.** The reference says only that the method will "fetch ChatGPT rate limits". The live probe shows that a reading comes back, but nothing visible from the sandbox shows whether the backend makes a model request to produce it.
  - **Windows.** The plan is `pro`. It reports one window, the weekly one: `windowDurationMins` 10080 in `primary`, with `secondary` null, as [openai/codex#32707](https://github.com/openai/codex/issues/32707) describes.
  - **`rateLimitsByLimitId`.** It holds one entry, `codex`. That entry repeats the main limit, so no limit is kept apart from it. An adapter that turned every entry of `rateLimitsByLimitId` into a scoped row would count the main limit twice. The adapter must skip the entry whose `limitId` equals `rateLimits.limitId`.
- **Calibration: consistent over a series of attempts, not isolated for one attempt.**
  - **Claude, 14 attempts.** Fourteen attempts, together $27.03 of Fable usage at list price, moved `weekly_all` from 23 to 27 and the Fable row from 16 to 22. That is 0.15 points per dollar on `weekly_all` (between 0.11 and 0.19 allowing for whole-percent rounding) and 0.22 points per dollar on Fable (0.19 to 0.26). Other runners' usage of the same account in that window was not excluded.
  - **Codex, 18 attempts.** Eighteen attempts priced at $19.53 ran alongside $1.07 of other Codex sessions on the host. Together they moved the weekly window from 31 to 34. A test attempt of $1.08 ended about 30 seconds before the first reading and may also be counted, giving $20.60 to $21.68 in all. That is 0.14 to 0.15 points per dollar (0.09 to 0.19 allowing for rounding).
  - **Single attempt: not established.** Each attempt cost about $1–2, under the roughly $7 that moves a point. Readings also lag usage, so a one-point move next to any single attempt in either timeline could come from earlier usage. No reading pair isolates one attempt's usage.
- **Facts the calibration rule has to handle.** [Pacing from a reading](../design/budget.md#pacing-from-a-reading) does not cover these yet, and design follow-up 1 takes them up. Each fact is tied to the surface and run that showed it.
  - **Whole percents, from both probes.** Claude's `percent` and Codex's `usedPercent` were whole numbers in every reading. One attempt therefore rarely moves a reading. In the runs above, a point took about $7 of usage on each account.
  - **Readings lag usage, seen in the Claude Code `/usage` run.** After $5.82 of usage the reading moved one point. It then held still for 50 seconds while another $11.61 was spent, and it settled 41 seconds after the last attempt ended. These runs establish no upper bound on the delay for either harness. The Codex run could not measure its delay, because nothing showed when each point was actually crossed.
  - **Reset times: jitter on the Claude probe, steady on the Codex probe.** Claude's `/usage` gave `resets_at` values for one window that differed by up to a second between readings: `…14:00:00.370476`, `…14:00:00.994198`, `…13:59:59.994336`. A rule that voids a calibration pair on any change of `resets at` would void nearly every Claude pair. The Codex app-server probe returned `resetsAt` 1796895314 in every reading. The one-second alternation (1796895314 and 1796895315) appears only in the Codex session logs, a surface the design rejects as a reading source.

## Evidence

All experiments ran on 2026-12-09 between 15:01 and 15:21 UTC, inside this attempt's sandbox. The runner supplied two credentials.

- **Claude.** The credential of this attempt's Claude Code session, copied to `/tmp/cc-home`. Its `claudeAiOauth` record has `subscriptionTypeSource` `sign_in`, `subscriptionType` `max`, `rateLimitTier` `default_claude_max_20x`, and scopes that include `user:profile` and `user:inference`. It is the browser sign-in, not a `setup-token` token.
- **Codex.** The maintainer's read-only Codex sign-in, copied to `/tmp/cx-home`. Its `auth_mode` is `chatgpt`, and the token's plan claim is `pro`.

Neither token was close to expiry, so no run refreshed a credential. The maintainer's live Codex session logs under the read-only `~/.codex/sessions` were read for `token_count` events only: timestamps, token totals and rate limit fields. Their message content was not read.

Executables:

- Claude Code: `/nix/store/pf3k881ck3v1r2sbk270yw1x4n0b7fir-claude-code-2.1.332/bin/claude` (2.1.332).
- Codex: `/nix/store/n4sbiqjcfq61y7jws8bq7k3bg4fmxcj8-codex-0.172.0/bin/codex` (`codex-cli 0.172.0`).

### Claude Code: `/usage` in print mode

```
$ CLAUDE_CONFIG_DIR=/tmp/cc-home claude -p --output-format stream-json --verbose "/usage"
real 0m1.257s, exit 0, 4 lines: system/init, system/commands_changed, assistant, result/success
```

The assistant line, abridged:

```json
{"local_command_run": {"command": "usage", "args": ""},
 "usage_report": {
   "session": {"total_cost_usd": 0, "total_api_duration_ms": 0, "model_usage": {}},
   "rate_limits": {
     "limits": [
       {"kind": "weekly_all", "group": "weekly", "percent": 23,
        "resets_at": "2026-12-12T14:00:00.370476+00:00", "scope": null,
        "severity": "normal", "is_active": true},
       {"kind": "weekly_scoped", "group": "weekly", "percent": 16,
        "resets_at": "2026-12-12T14:00:00.370641+00:00",
        "scope": {"model": {"display_name": "Fable"}, "surface": null},
        "severity": "normal", "is_active": false}],
     "extra_usage": {"is_enabled": false}}},
 "msg_model": "<synthetic>",
 "msg_usage": {"input_tokens": 0, "output_tokens": 0}}
```

The result line: `"duration_api_ms": 0, "num_turns": 0, "total_cost_usd": 0, "modelUsage": {}, "local_command": "usage"`. The init line: `"claude_code_version": "2.1.332", "apiKeySource": "none"`.

Five readings in a row, 15:04:45 to 15:04:49, each gave `weekly_all` 23 and Fable 16, with model `<synthetic>` and `total_api_duration_ms` 0. The synthetic model and zero API time establish that no model request was made. The unchanged percentages show only that no change was visible during those five seconds. Because readings lag usage, they cannot bound any usage the probes add that appears later.

After the runs, the CLI's cache in `/tmp/cc-home/.claude.json` (`cachedUsageUtilization`) held `"five_hour": null` and `"seven_day": {"utilization": 23, "utilization_precise": 23, …}`. The server gives no five-hour window for this account, and its precise figure is also whole.

**Minimum version.** The CLI changelog at tag v2.1.332 has no entry for `usage_report`. Source: https://raw.githubusercontent.com/anthropics/claude-code/v2.1.332/CHANGELOG.md, read 2026-12-09; `grep -i 'usage_report'` finds nothing. The version therefore comes from the Agent SDK's published type declarations. These were bisected over `https://cdn.jsdelivr.net/npm/@anthropic-ai/claude-agent-sdk@<version>/sdk.d.ts`, read 2026-12-09. Each SDK version's `package.json` gives its `claudeCodeVersion`, from https://registry.npmjs.org/@anthropic-ai/claude-agent-sdk, read 2026-12-09.

- 0.3.272 (Claude Code 2.1.272, published 2026-09-14) has no `usage_report`. 0.3.273 (Claude Code 2.1.273, published 2026-09-15) is the first to declare it.
- 0.3.273 describes `limits` this way: "When the usage fetch failed and the CLI fell back to rate-limit response headers, this holds at most the one row it synthesizes from them".
- 0.3.277 (Claude Code 2.1.277, published 2026-09-18) is the first to read: "Null too while the usage fetch is failing: the rows here are only ever the server's current reply, so neither the row the CLI builds from rate-limit response headers for its own screen nor its snapshot of an earlier reply appears here."
- 0.3.332 declares `usage_report?: SDKUsageReport` with: "Present only on /usage results from CLIs new enough to attach it and from claude.ai-subscriber sessions; the text in message.content remains the canonical fallback". It describes `SDKUsageReport` as "Experimental — the shape may change". On `kind` it says: "The server's meter kind, e.g. 'session', 'weekly_all' or 'weekly_scoped'. Classify a row on this, never on a label." On `rate_limits`: "null when the CLI could not fetch them (no plan on this lane, or a token without the profile scope)."

The same `describe` strings appear in the 2.1.332 binary. Command: `rg -a -o 'usage_report:Kca\(\).{0,400}' …/.claude-wrapped`.

### Codex: `account/rateLimits/read` on `codex app-server`

**Stdin closed straight after the three lines.**

```
$ printf '%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"probe","title":"probe","version":"0.0.0"}}}' \
  '{"jsonrpc":"2.0","method":"initialized"}' \
  '{"jsonrpc":"2.0","id":2,"method":"account/rateLimits/read"}' \
  | CODEX_HOME=/tmp/cx-home codex app-server
exit=0, real 0m0.132s
{"id":1,"result_keys":["codexHome","platformFamily","platformOs","userAgent"]}
```

Three more runs gave `{"id":1}` then a `remoteControl/status/changed` notification, exit 0, and never an `id` 2 reply.

**Stdin held open until the reply to `id` 2.** The script was `/tmp/probe/cxprobe.sh`, which starts app-server as a bash coprocess, writes the same three lines, reads until a line with `"id":2`, then closes stdin and waits:

```
app-server exit=0
real 0m0.928s
```

```json
{"id": 2, "result": {
  "ordinaryUsageAllowed": true,
  "rateLimits": {"limitId": "codex", "limitName": null,
    "primary": {"usedPercent": 31, "windowDurationMins": 10080, "resetsAt": 1796895314},
    "secondary": null,
    "credits": {"hasCredits": true, "unlimited": false, "balance": "62500.0000000000"},
    "individualLimit": null, "spendControlReached": false, "planType": "pro",
    "rateLimitReachedType": null},
  "rateLimitsByLimitId": {"codex": {"limitId": "codex", "limitName": null,
    "primary": {"usedPercent": 31, "windowDurationMins": 10080, "resetsAt": 1796895314},
    "secondary": null, "planType": "pro"}},
  "rateLimitResetCredits": {"availableCount": 2}}}
```

The answer is the reply to `account/rateLimits/read`, abridged. The account ID and reset-credit IDs are omitted.

The app-server reference says only that the method will "fetch ChatGPT rate limits" (https://learn.chatgpt.com/docs/app-server, the target of a 308 redirect from https://developers.openai.com/codex/app-server, read 2026-12-09). The page does not say what the server does when stdin closes.

At 15:03 the newest `token_count` event in the host's live Codex session log also showed `used_percent` 31.0 for the 10080-minute window. That matches the probe.

### Calibration: Claude Code

All attempts came from one Bash call, so this attempt's own session made no model request between the readings. Each attempt was one turn: `claude -p --model claude-fable-5-2 --tools "" --output-format stream-json --verbose`. Its stdin held a random nonce, the 578 kB concatenation of `docs/design/*.md`, and a request for a 200-word answer. Priced usage is the result's `total_cost_usd`, which has `"costBasis": "list"`. Each attempt cost $1.92 to $1.96: about 190,000 tokens of five-minute cache writes plus about 630 output tokens.

```
15:05:10 R0   weekly_all=23 Fable=16
             attempts 1-3: $1.9604 + $1.9288 + $1.9285            cum $5.82
15:05:35 R1   weekly_all=23 Fable=16
15:05:53 R    weekly_all=24 Fable=17
15:06:02 attempt4  cum=$7.75   weekly_all=24 Fable=17
15:06:10 attempt5  cum=$9.68   weekly_all=24 Fable=17
15:06:19 attempt6  cum=$11.61  weekly_all=24 Fable=17
15:06:27 attempt7  cum=$13.54  weekly_all=24 Fable=17
15:06:36 attempt8  cum=$15.47  weekly_all=24 Fable=17
15:06:45 attempt9  cum=$17.40  weekly_all=24 Fable=17
15:06:54 attempt10 cum=$19.33  weekly_all=26 Fable=20
15:07:01 attempt11 cum=$21.25  weekly_all=26 Fable=20
15:07:10 attempt12 cum=$23.18  weekly_all=26 Fable=20
15:07:19 attempt13 cum=$25.11  weekly_all=26 Fable=20
15:07:27 attempt14 cum=$27.03  weekly_all=26 Fable=20
15:07:37 R    weekly_all=26 Fable=20  resets=…14:00:00.701641 / …14:00:00.701792
15:08:08 R    weekly_all=27 Fable=22  resets=…14:00:00.615796 / …14:00:00.616041
15:08:39 … 15:11:12, six more readings 30 s apart: weekly_all=27 Fable=22
              resets_at fractions .938836, .364001, .866362
```

- **`weekly_all`.** From 23 to 27 over $27.03 is 4 points, or 3 to 5 once whole-percent rounding at both ends is allowed for. That gives 0.15 points per dollar (0.11 to 0.19).
- **Fable.** 6 points (5 to 7) over $27.03 gives 0.22 points per dollar (0.19 to 0.26).
- **Readings trail usage.** The reading did not move between 15:05:53 and 15:06:45, while $11.61 was spent. It settled at 15:08:08, 41 seconds after the last attempt ended.

The original plan was to stop at about $20. The loop ran eleven attempts instead of the ten intended, which made the total $27.03.

### Calibration: Codex

This run also came from one Bash call. Each attempt was `CODEX_HOME=/tmp/cx-home codex exec --json --skip-git-repo-check --sandbox read-only -`, with `model = "gpt-6.2-astra"` and `model_reasoning_effort = "low"` in `/tmp/cx-home/config.toml`, on the same kind of prompt.

Priced usage comes from `turn.completed.usage` at the `agent/roles.toml` rate for `gpt-6.2-astra`: input $8, cache read $0.40 and output $40 per million tokens. A typical attempt was `{"input_tokens":146457,"cached_input_tokens":13568,"output_tokens":256}`, which prices at $1.08.

```
15:12:08 R0  used=31 window=10080 resets=1796895314
15:12:26 cx2  cum=$1.09   used=31
15:13:02 cx4  cum=$3.26   used=31
15:13:16 cx5  cum=$4.35   used=32
15:14:37 cx10 cum=$9.79   used=32
15:14:54 cx11 cum=$10.88  used=33
15:16:35 cx17 cum=$17.37  used=33
15:16:53 cx18 cum=$18.44  used=34
15:17:09 cx19 cum=$19.53  used=34
15:17:40 … 15:20:13, six readings 30 s apart: used=34 resets=1796895314
```

These are selected lines. Every reading is in the run's output, and `resetsAt` from app-server never changed.

Other Codex sessions on the host ran during the interval and were priced from the session logs the same way: $1.07 between 15:12:08 and 15:20:13. One test attempt costing $1.08 ended about 30 seconds before R0. The total is therefore $20.60, or $21.68 with that attempt, for 3 points (2 to 4). That gives 0.14 to 0.15 points per dollar (0.09 to 0.19). This measures the 18 attempts together with the concurrent sessions, not any one attempt. How long the Codex reading lags usage is not measured by this run.

**History from the session logs (partial).** The script is `/tmp/calib/main.go`. It walks every `token_count` event in `~/.codex/sessions/2026/12/*/*.jsonl` since the window began, 2026-12-03T09:35:14Z. For each session it prices the change in `total_token_usage` at the `agent/roles.toml` rate for the model the session's `turn_context` names. It then prints the cumulative dollars at each new high of `used_percent`:

```
2026-12-03T16:38:38Z  2  $0.00
2026-12-05T00:29:27Z  3  $5.43
2026-12-05T10:30:59Z  4  $13.25
2026-12-05T14:45:03Z  5  $24.33
2026-12-05T22:42:02Z  6  $35.22
2026-12-06T09:26:47Z  7  $44.57
2026-12-06T22:04:24Z  8  $53.41
2026-12-06T23:44:29Z  9  $63.47
2026-12-08T19:07:08Z 17  $67.67
2026-12-08T19:20:40Z 18  $73.06
2026-12-08T19:49:24Z 19  $81.72
2026-12-08T20:05:09Z 20  $91.49
2026-12-08T20:30:00Z 21  $102.94
2026-12-08T20:50:56Z 22  $114.01
2026-12-08T21:20:13Z 23  $125.46
2026-12-08T21:47:48Z 24  $134.52
2026-12-08T22:44:03Z 25  $143.73
2026-12-09T09:50:49Z 26  $152.90
2026-12-09T10:37:39Z 27  $159.64
2026-12-09T11:23:08Z 28  $167.46
2026-12-09T13:47:35Z 29  $170.80
2026-12-09T14:22:38Z 30  $177.95
2026-12-09T15:02:08Z 31  $185.87
```

This history is partial, and it neither supports nor refutes the live runs:

- **Pricing coverage is incomplete.** The host logs include sessions on `codex-auto-review` (43 million tokens across the December logs read) and `gpt-6.1-terra` (1.1 million). Neither model has a rate in `agent/roles.toml`, so both are left out of the dollar totals. When that usage happened relative to each point was not broken down.
- **No stretch is known to be host-only.** Nothing in the logs shows usage from outside them, such as other machines, kindling's own `CODEX_HOME` or cloud tasks. No interval can therefore be called host-only.
- **Per-point costs vary widely.** Among the one-point steps between consecutive new highs, the priced cost runs from $3.34 (2026-12-09T11:23Z to 13:47Z) to $11.45 (2026-12-08T20:50Z to 21:20Z). That range covers only the one-point steps. The eight-point step below came to about $0.53 per point.
- **The eight-point rise is unattributed.** Between 2026-12-06T23:44Z and 2026-12-08T19:07Z the window rose 8 points against $4.20 of priced usage in these logs. Unpriced usage in the same logs or usage outside them could account for it, and neither is established.
- **Reset times jitter in the logs.** `resets_at` alternates between 1796895314 and 1796895315 from one event to the next. Over the same minutes, the app-server probe returned one value.
- **One dip.** An event at 15:02:11 shows 30 between two that show 31, because one session's snapshot was older than another's.

### Who supplied what

The maintainer supplied no evidence in a comment. Two things came from the maintainer's environment through the runner: the read-only Codex sign-in and session logs, and the Claude credential of this attempt.

## Not established

- **A `setup-token` credential.** Its `rate_limits` was not tried, because only the browser sign-in was available. The SDK text quoted above says the field is `null` for "a token without the profile scope". Running the same command with a `claude setup-token` token would settle it.
- **The `session` row.** No `session` row and no five-hour window was seen, so the decoding of a `session` row has no recorded probe output on this account. A recorded `/usage` reply from an account that has a five-hour limit would supply one. Until then, conformance fixtures can be taken from the SDK's declared shape.
- **The plan name.** This account's credential reads `subscriptionType` `max` with tier `default_claude_max_20x`. Whether that is the plan [budget.md](../design/budget.md) calls Ultra is not established. The Fable row is present either way.
- **Whether `/usage` adds account usage.** The probe made no model request, and readings showed no change during five seconds. Readings lag usage, so this places no bound on what the probes may add later. Settling this would take many probes with no other usage on the account, followed by a settled reading. Alternatively, the vendor could state it.
- **No model request from the Codex probe.** The reference says the method will "fetch ChatGPT rate limits", and the probe returned a reading in under a second. Nothing visible from the sandbox shows what the backend does to answer. Two questions are open here, and they need different evidence.
  - **Whether the probe adds visible usage.** Many probes on an otherwise idle account, followed by a settled reading, would show whether probing moves the reported limit.
  - **Whether the backend makes a model request.** A settled reading that stays flat would not answer this, because a request might not count toward the reported limit. Only a vendor statement or the backend's source would settle it.
- **The single-attempt calibration check.** No reading pair isolates one recorded attempt. Two things would establish it. The account must have no other usage. A single attempt must cost several points: on these accounts that is $20 or more at list price. Readings would be taken before the attempt and again once the reading has stopped moving after it ends, and the change compared with that attempt's priced usage. Once #175 lands, the orchestrator's own readings and attempt records can make the same comparison over longer spans.
- **How long readings lag usage.** The Claude run shows a lag of at least tens of seconds, and the Codex run does not measure one. Neither gives an upper bound. Settling it would take readings polled every few seconds around an isolated attempt.
- **Other runners.** Usage on the same accounts from other runners during the Claude window was not excluded, because only this sandbox's Claude sessions are visible. The Fable row rose with only this attempt's Fable usage and is consistent with it. Concurrent Codex usage was counted only where it happened in the host's `~/.codex`.
- **Calibration precision.** Each series rests on one live interval of 3 to 6 points, so each estimate carries a rounding error of ±17 to ±33%. An interval of 10 or more points would bring the rounding error under ±10%.
- **The Codex history.** Neither the per-point cost range nor the source of the eight-point rise between 2026-12-06 and 2026-12-08 is established. Pricing `codex-auto-review` and `gpt-6.1-terra` and knowing every place the account is used would settle both.

## Follow-ups

1. **Design: calibrate plan usage from whole-percent, lagging readings and Claude's jittering reset time** (`calibration-whole-percent-readings`, design).
   - **Why.** [Pacing from a reading](../design/budget.md#pacing-from-a-reading) takes a calibration from each consecutive pair of readings. A pair that straddles "a change of `resets at`" or has "too little spend between them to divide by" leaves the calibration as it was. Three facts from this spike leave that rule undecided. Each is tied to the surface and run that showed it:
     - **Whole percents, from both probes.** In the runs, about $7 moved a point on each account, so a pair taken 30 minutes apart typically differs by 0 or 1 point.
     - **Lag, from the Claude Code `/usage` run.** The reading held still for 50 seconds of usage and settled 41 seconds after the last attempt. No upper bound on the lag was established for either harness, and the Codex probe's lag was not measured.
     - **Reset-time jitter, from the Claude Code `/usage` probe.** The reset time of one window differed by up to a second between readings. The Codex app-server probe returned the same `resetsAt` throughout. The one-second Codex jitter appears only in the session logs, which are not a reading source.
   - **What it decides.**
     - Whether a pair is judged by a minimum change in points, a minimum spend, or a fit over a longer span of readings.
     - How attempts that ended in the last minutes before a reading count.
     - What tolerance makes two reset times the same window.
   - **Blocks.** #175 waits for it, because that issue builds the controller's calibration from readings.
   - **After.** No earlier follow-up has to land first.
   - **Revised.** The follow-up keeps its key and still blocks only #175. Its title and body now tie each fact to the surface and run that showed it: whole percents from both probes, lag and reset-time jitter from the Claude Code probe only.

2. **Design: decide whether plan usage may be declared while probe-cost and single-attempt checks are unresolved** (`plan-usage-eligibility-unresolved-checks`, design).
   - **Why.** #175 builds the capability "for each harness that passed the spike". No check failed, but four remain unresolved:
     - whether Claude Code's `/usage` adds account usage that shows up after the readings' lag;
     - whether Codex's `account/rateLimits/read` makes a model request on the backend;
     - the single-attempt calibration check, for both harnesses.
     These bear on the requirement that a reading is not an attempt, and on calibrating from readings. The designs do not say whether a harness may declare the capability while such a check is unresolved.
   - **What it decides.** For each harness, whether to:
     - declare the capability now on the evidence in this report;
     - declare it only after a named check is settled, and how that check is run;
     - keep the fallback.
   - **Blocks.** #175 waits for it, because #175 chooses which adapters gain the capability.
   - **After.** No earlier follow-up has to land first.
   - **Revised.** This follow-up is new in this revision.

No task is filed for the experiment code. `/tmp/probe/cxprobe.sh` is the probe that #175 builds as an adapter translation, and `/tmp/calib/main.go` was a one-off analysis of session logs that the orchestrator will not read. The rest of what #175 needs is recorded in the design in this change:

- the Codex probe keeps stdin open until its answer arrives;
- `rateLimitsByLimitId` repeats the main limit;
- the Claude adapter needs CLI 2.1.277 or later;
- both probes give whole percents, the Claude Code reading lags usage, and the Claude Code reset times jitter while the Codex probe's did not.
