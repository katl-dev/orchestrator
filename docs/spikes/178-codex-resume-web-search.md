# Spike 178: does a resumed Codex launch honour `web_search="live"`

## Question

[agent-layer.md](../design/agent-layer.md#codex) has the Codex adapter pass `-c web_search="live"` when `Spec.Web` is set and `-c web_search="disabled"` otherwise, on fresh and resumed launches. Does `codex exec … resume <thread>` apply the setting given on the resuming launch? Or does a resumed thread keep the setting it started with, or a search state it recorded once it had searched?

## Answer

Yes. In Codex CLI 0.172.0, the version the flake pins, a resumed launch uses the `web_search` value passed on that launch. The value the thread started with does not carry over, and neither does whether the thread has searched before. Experiments showed all four transitions:

- A thread started with `disabled` and resumed with `live` searched the web.
- A thread started with `live` that had searched, resumed with `disabled`, did not search.
- A thread that had already searched once, resumed with `disabled` and told to search, did not search.
- That same thread resumed again with `live` searched.

The source shows why. `exec resume` asks the embedded app-server to resume the thread, and the app-server loads a new `Config` from the process's `-c` overrides. From the stored thread it restores only the approval policy, the permission profile, the model and the reasoning effort. Each turn then takes its web search mode from that config.

There is one caveat that does not change the answer. A feature flag, `hosted_search_policy`, is off by default and was observed off. When it is on, a `disabled` mode defers to a mode supplied by the host (see Evidence 3). Neither adapter pins the flag today. Follow-up 1 covers this.

## Evidence

All of the evidence below comes from this investigation. The maintainer supplied none.

### 1. Source: resume reloads config from the CLI overrides

Source read on 2026-12-09 from the sparse clone `git clone --depth 1 --branch rust-v0.172.0 https://github.com/openai/codex.git` (commit `3d86e43b075adeba2193ec5c22ac92f55afd82e6`).

- `codex-rs/exec/src/lib.rs` lines 803–807 (https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/exec/src/lib.rs). The embedded app-server is started with the process's `-c` overrides:

  > `let in_process_start_args = InProcessClientStartArgs { … config: std::sync::Arc::new(config.clone()), cli_overrides: cli_kv_overrides,`

- Same file, lines 1124–1142. `exec resume` sends `thread/resume`:

  > `// Resolve resume and fork through existing app-server thread lifecycle APIs.` … `ClientRequest::ThreadResume { request_id: request_ids.next(), params: thread_resume_params_from_config(`

- `codex-rs/app-server/src/config_manager.rs` lines 531–552 (https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/app-server/src/config_manager.rs). Resume builds its config again from those CLI overrides:

  > `pub(crate) async fn load_for_resume(` … `self.load_with_validation(&self.current_cli_overrides(), request_overrides, typesafe_overrides, cwd,`

- `codex-rs/app-server/src/request_processors/persisted_resume_settings.rs` lines 12–17 (https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/app-server/src/request_processors/persisted_resume_settings.rs). These are the only settings restored from the thread's history. Web search is not among them:

  > `pub(super) struct PersistedResumeSettings { pub(super) approval_policy: AskForApproval, pub(super) approvals_reviewer: Option<ApprovalsReviewer>, pub(super) active_permission_profile: Option<ActivePermissionProfile>, pub(super) unnamed_permission_profile: Option<PermissionProfile>, }`

  Model and reasoning effort come back through `merge_persisted_resume_metadata`, and its tests (`thread_processor_tests.rs` lines 854–903) name only `model`, `model_provider` and `model_reasoning_effort`.

- `codex-rs/core/src/session/turn_context.rs` lines 1033–1040 (https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/core/src/session/turn_context.rs). Each turn resolves its mode from its own config:

  > `let resolved_web_search_mode = resolve_web_search_mode_for_turn(&per_turn_config.web_search_mode, &permission_profile, session_configuration.provider.capabilities(),);`

- `codex-rs/core/src/model_search.rs` lines 148–205 (https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/core/src/model_search.rs). `restore` brings back from history which search provider a thread used, but not whether search is on. On the paths shown in Evidence 3, `resolve` and `search_context` still disable search when the turn's mode is `Disabled`:

  > `if mode == WebSearchMode::Disabled { return None; }`

### 2. Experiment: four transitions on real resumed launches

The binary was `/nix/store/n4sbiqjcfq61y7jws8bq7k3bg4fmxcj8-codex-0.172.0/bin/codex` (`codex --version` → `codex-cli 0.172.0`), run on 2026-12-09. `CODEX_HOME=/tmp/cx` held a copy of the maintainer's `auth.json` and nothing else. The argv matched `agent/codex/codex.go` (`--ignore-user-config`, `--ignore-rules`, `--sandbox read-only`, `features.multi_agent*`, `goals` and `hooks` off), with model `gpt-6.2-sol` at effort `low`. Only `web_search` varied. This is the script, `/tmp/exp/run.sh`:

```bash
mode=$1; out=$2; thread=${3:-}
args=(/nix/store/n4sbiqjcfq61y7jws8bq7k3bg4fmxcj8-codex-0.172.0/bin/codex exec
  --json --skip-git-repo-check --ignore-user-config --ignore-rules
  --cd /tmp/exp/work --model=gpt-6.2-sol --output-schema /tmp/exp/schema.json
  -c model_reasoning_effort=low -c approval_policy=never -c allow_login_shell=false
  -c cli_auth_credentials_store=file -c forced_login_method=chatgpt
  -c "web_search=\"$mode\""
  -c features.multi_agent=false -c features.multi_agent_v2=false -c features.goals=false -c features.hooks=false
  --sandbox read-only)
if [ -n "$thread" ]; then args+=(resume -- "$thread"); fi
args+=(-)
CODEX_HOME=/tmp/cx "${args[@]}" > "$out" 2> "$out.err"
```

The output schema was `{has_web_search_tool: boolean, answer: string}`. Each prompt asked for the newest release at `https://github.com/openai/codex/releases` using web search, without the shell, and asked the model to answer `NO_TOOL` if it had no web search tool. The objective signal is an `item.completed` record with `"type":"web_search"` in the `--json` stream. Codex 0.172.0's JSONL processor emits these (`event_processor_with_jsonl_output.rs` line 305, `ThreadItemPayload::WebSearch(item) => …`).

| Run | Launch | `web_search` | Thread | `web_search` items | Final message |
| --- | --- | --- | --- | --- | --- |
| A1 | fresh | `disabled` | `01a25b53…` | 0 | `{"has_web_search_tool":false,"answer":"NO_TOOL"}` |
| A2 | resume A | `live` | `01a25b53…` | 1 | `{"has_web_search_tool":true,"answer":"0.176.0-alpha.43 …"}` |
| B1 | fresh | `live` | `01a25b54…` | 1 | `{"has_web_search_tool":true,"answer":"[0.176.0-alpha.43](…)"}` |
| B2 | resume B | `disabled` | `01a25b54…` | 0 | `{"has_web_search_tool":false,"answer":"NO_TOOL"}` |
| D1 | resume A (already searched in A2) | `disabled` | `01a25b53…` | 0 | `{"has_web_search_tool":false,"answer":"NO_TOOL"}` |
| D2 | resume A | `live` | `01a25b53…` | 1 | `{"has_web_search_tool":true,"answer":"December 8, 2026 (0.176.0-alpha.43) …"}` |

These are excerpts of the A2 stream, run as `./run.sh live A2.jsonl 01a25b53-c979-7190-a256-9a1e2855b8b4 < prompt2.txt`:

```
{"type":"thread.started","thread_id":"01a25b53-c979-7190-a256-9a1e2855b8b4"}
{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"Web search is available now. I’ll check the GitHub releases page."}}
{"type":"item.completed","item":{"id":"item_1","type":"web_search",…,"action":{"type":"search","query":"site:github.com/openai/codex/releases GitHub openai codex releases newest"},…
```

This is the D1 stream, run as `./run.sh disabled D1.jsonl 01a25b53-c979-7190-a256-9a1e2855b8b4 < prompt4.txt`:

```
{"type":"thread.started","thread_id":"01a25b53-c979-7190-a256-9a1e2855b8b4"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"I’ll check whether web search is callable in this turn."}}
{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"{\"has_web_search_tool\":false,\"answer\":\"NO_TOOL\"}"}}
{"type":"turn.completed","usage":{"input_tokens":247237,…}}
```

Each run's `thread.started` carries the original thread ID, so every resume continued the same thread.

The model's own report is not evidence. Two extra runs (C-disabled and C-live) resumed thread A and asked the model only to report whether a web search tool was present, without calling a tool. Both answered `"has_web_search_tool":true`. In C-disabled the model was most likely inferring from the search it saw earlier in the thread. The finding above therefore rests only on whether a `web_search` item occurred when the model was asked to search.

These experiments could not confirm the tool list in the outgoing request. With `RUST_LOG=trace` the requests go over a compressed websocket and are not logged in clear. The `response.completed` echoes listed only the `functions`, `clock` and `collaboration` namespaces for both settings, so the echo shows the server's view and not the hosted search tool.

### 3. The `hosted_search_policy` feature can make `disabled` defer to the host

`codex-rs/core/src/model_search.rs` lines 312–321:

> `let mode = if native_mode == WebSearchMode::Disabled && turn.config.features.enabled(codex_features::Feature::HostedSearchPolicy) { host_mode } else { native_mode.restrict_to(host_mode) };`

`codex-rs/core/src/session/mod.rs` lines 4610–4620 similarly adds the search MCP server when the mode is not `Disabled` or this feature is on. The feature is off by default in 0.172.0. From `codex-rs/features/src/lib.rs` lines 1470–1473 (https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/features/src/lib.rs):

> `id: Feature::HostedSearchPolicy, key: "hosted_search_policy", stage: Stage::UnderDevelopment, default_enabled: false,`

The C-disabled trace log showed it off: `grep -o 'feature.hosted_search[a-z_]*":"[a-z]*"' C-disabled.jsonl.err` → `feature.hosted_search_policy":"false"`. Neither `agent/codex/codex.go` nor `kindling/internal/agent/codex.go` passes `features.hosted_search_policy`. If a later Codex version turns it on by default, a launch with `disabled` could get web search whenever the host's search policy allows it.

### 4. What the tests check

- `kindling/internal/agent/agent_test.go`, `TestWebToolsFollowSpec`, already prepares Codex launches for `Web` false and true, each fresh and resumed, and requires the matching `web_search` value.
- At this report's base, `agent/conformance/launch_test.go` covered three of the four cases. `TestWebToolsDisabled` checked `Web=false` on fresh and resumed launches, but `TestWebSetting` checked both settings only with `nil` for `resume`. No case prepared a resumed launch with `Web=true`, so an adapter that always disabled web tools on resume would have passed.
- A spike's change may hold only documentation, so triage filed that gap as #351, "Conformance suite checks the web setting on resumed launches". #351 blocks this issue and #205. Read through the tracker on 2026-12-09, #351 is closed after pull request #353 merged. #353 changes only `agent/conformance/launch_test.go`. It moves the adapter table, with each adapter's resume value, into `webAdapters()`. In `TestWebSetting` it adds a fresh/resumed dimension and passes that value on to `prepareWebLaunch`:

  > `{name: "fresh"},` `{name: "resume", resume: &adapter.resume},` … `argv := prepareWebLaunch(t, adapter.name, adapter.harness, access, setting.web, attempt.resume)`

  The suite now checks both settings on fresh and resumed launches for each adapter and access mode. #351 meets the conformance part of this issue's "Done when", and this report meets the rest. /work holds this pull request's head, which predates #353, so the change was read from #353's diff and not run here.

## Not established

- **Behaviour in other Codex versions.** This holds for 0.172.0. A version bump in `flake.nix` should repeat runs A2 and D1, or a recorded equivalent, because `thread/resume`'s settings restore has changed between releases.
- **The exact tool list Codex sends.** Plaintext request capture was not available (Evidence 2). The conclusion rests on what the model could do plus the source. A proxy that decrypts the websocket, or a build with request-body logging, would show whether the hosted `web_search` tool is in the request for each setting.
- **Whether `hosted_search_policy` can be turned on remotely**, for example by the cloud config bundle the embedded app-server receives, even with `--ignore-user-config`. This investigation did not trace it. It also did not establish whether a CLI `-c` override takes precedence over a value from that bundle. Pinning the flag off (Follow-up 1) guards against a change to the built-in default. It covers a remote value only if CLI overrides win. To settle this, read how 0.172.0 merges the cloud bundle with `cli_overrides`, or run against a bundle that turns the flag on.

## Follow-ups

The conformance check from this issue's "Done when" is not a follow-up. Triage filed it as #351, which blocks this spike and #205, and #353 has merged it (Evidence 4). An earlier version of this report proposed the same work as a task blocking #205. That task is dropped here so it is not filed a second time.

1. **Pin `features.hosted_search_policy=false` in both Codex adapters** (task, blocks nothing). In 0.172.0 the flag is off by default, so `disabled` holds today. When the flag is on, though, `disabled` defers to the host's search mode (Evidence 3), which would quietly give web search to judging roles. Passing `-c features.hosted_search_policy=false` keeps `disabled` authoritative if a later version changes the built-in default, like the other `features.*` flags the adapters pin. Whether it also overrides a remote config value is not established (see Not established). The fix covers both `agent/codex/codex.go` and `kindling/internal/agent/codex.go`, so the kindling part needs the maintainer to merge it. It hardens against a future default rather than fixing current behaviour, so #205 does not wait for it. No earlier follow-up must land first.
