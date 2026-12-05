# Agent layer

Status: proposal · Part of [katl-orchestrator](../north-star.md)

The agent layer runs one attempt on one harness and reports what happened in harness-neutral terms. It is the only code that knows a harness's command line, files, output format or hooks. Without it, harness assumptions spread into the runner, the roles, the limits and the budget.

## Requirement

The runner must be able to start a bounded unit of agent work with an explicitly chosen harness, model and effort, obtain a result that satisfies the role's schema, observe usage while it runs, stop it at a limit and, where the harness allows, continue an earlier session. Controllers and the scheduler choose a role and never name a harness.

Three constraints come from the rest of the system. The runner supervises attempts as systemd units that outlive it and writes their output to files ([runner.md](runner.md)), so the agent layer cannot own the process or hold state in memory. The runner builds the sandbox, so it must learn from the agent layer which paths and network destinations a harness needs. Harness sign-ins are subscriptions held on the runner, so the layer must drive the vendor's own harness and cannot substitute a direct API call for it.

## Alternatives

| Family | Verdict |
| --- | --- |
| Call provider APIs and run our own tool loop | Rejected. It rebuilds a harness, which is a non-goal, and cannot use subscription sign-ins. |
| One launcher script per harness with a shared command-line contract (`codex-role` and a `claude-role` twin) | Rejected as the end state. The contract would live in shell in another repository, each script would parse and classify on its own, and the runner still could not read usage or sessions uniformly. |
| A standard agent protocol (Agent Client Protocol) spoken by every harness through its adapter | Not chosen yet. It would delegate the interface to a standard, but whether it carries effort, usage, resume and structured results in headless use is unverified. It can later be one implementation of the interface below. |
| A Go interface in the runner with one in-tree adapter per harness | Proposed. |

## Terms

- **Harness**: an agent runtime that runs a tool loop against a model, such as Claude Code or Codex.
- **Profile**: how an attempt runs, written `harness/model/effort`, for example `claude/opus/medium` or `codex/sol/high`. The model part is an alias that configuration maps to a concrete model ID; the effort part is the harness's own vocabulary.
- **Role**: what an attempt is for (implementer, reviewer, debugger). A role template fixes the instructions, result schema, access mode and limits, and names an ordered list of profiles ([roles.md](roles.md)).
- **Adapter**: the implementation of the interface for one harness.

## Interface

An adapter is a pair of pure translations around a process the runner owns: from a spec to a launch, and from the harness's output stream to events.

```go
package agent

// Profile selects how an attempt runs. Its text form is "harness/model/effort".
type Profile struct {
	Harness string
	Model   string // alias, resolved to a model ID by configuration
	Effort  string // one of the harness's Capabilities.Efforts
}

// Spec is everything an attempt needs. It carries no harness-specific field.
type Spec struct {
	Profile      Profile
	ModelID      string          // concrete model ID resolved from the profile by configuration
	Instructions string          // role instructions, identical across attempts of a role
	Brief        string          // per-job text, placed last
	LaunchDir    string          // fixed folder for this harness and role
	Dirs         []Dir           // worktree and report folders, each read-only or read-write
	Access       Access          // ReadOnly or Write
	ResultSchema json.RawMessage // JSON Schema the result must satisfy
	Web          bool            // the harness's own web search and fetch are on; off unless the role template asks
	Resume       *Session        // reference from the previous End event, nil starts a fresh session
}

type Harness interface {
	Capabilities() Capabilities

	// Prepare writes the harness's own files under spec.LaunchDir and returns
	// the process to run. It starts nothing.
	Prepare(Spec) (Launch, error)

	// Decode translates the harness's output stream into events. Replaying the
	// same bytes with the attempt's original Spec.Resume yields the same events.
	Decode(resume *Session, stream io.Reader, emit func(Event) error) error
}

// Launch is what the runner executes inside the sandbox.
type Launch struct {
	Argv   []string
	Env    []string // harness variables added to the runner's clean attempt environment
	Stdin  []byte
	Needs  SandboxNeeds // credential paths and network destinations the harness requires
}
```

`Prepare` and `Decode` hold no process and no memory between calls. The runner persists the attempt's original `Spec.Resume` with its stream so it can replay both after a restart. `Launch.Needs` makes the harness's sandbox requirements data, so the runner can build one sandbox for every harness and so the set of credentials visible to an agent is declared in one place.

### Events

| Event | Carries | Used for |
| --- | --- | --- |
| Session | Opaque session identity | Session affinity |
| Usage | Model ID, input, output, cache-read and cache-write tokens, cumulative within this attempt | Spend caps, budget, dollars per PR |
| Compaction | Count, summary where the harness exposes it | Compaction limit, hand-back |
| Result | JSON document | The attempt's structured result |
| End | Reason: done, failed, limit, timeout, with an optional opaque resume reference | Exit classification and continuation |

The runner passes the `End` event's resume reference unchanged as `Spec.Resume` when continuing a session. If the preceding attempt yields no resume reference, the runner uses the fresh-attempt fallback. Each adapter accounts for any session-wide counters before emitting attempt usage.

Events carry tokens, not money. The orchestrator prices usage from one table keyed by model ID, so a harness's own cost estimate is never trusted and two harnesses running the same model are priced alike. A Usage event that names a model other than the profile's is recorded as a policy violation, which is how drift from harness-internal subagents becomes visible. When the stream omits the model ID, the adapter leaves it empty and the runner attributes usage to the attempt's configured model.

### Capabilities and fallbacks

A harness declares what it supports, and the runner applies one defined fallback for each missing capability. No controller branches on the harness.

| Capability | When present | Fallback when absent |
| --- | --- | --- |
| Resume | A fix round with a resume reference continues the session on the runner that holds it | A fresh attempt with the hand-back and the last report |
| Compaction events | The compaction limit stops the attempt; the last summary is the hand-back | No compaction limit; spend, round and runtime limits apply, and the hand-back is built from the reports |
| Native structured result | The harness enforces the schema | The adapter states the schema in the prompt; the runner validates and allows one repair turn |
| Streaming usage | The spend cap stops a running attempt | The cap is checked between rounds, with the runtime limit as the bound inside a round |
| Read-only access | The harness refuses writes | The sandbox mounts the worktree read-only, which it does in either case |
| Subagent control | Harness-internal subagents are disabled or pinned to the profile | Usage by another model is flagged from the events |

The [harness notes](#harness-notes) record the capabilities verified for each adapter.

### Usage for the budget measures

Status of this section: proposed, for the measures defined in [budget.md](budget.md#measures-definitions-and-inputs). The events and capabilities above are what the `agent` package has; nothing below is built.

**Long cache writes.** `Usage` gains a second cache-write count, and `Price` a rate for it:

```go
type Usage struct {
	ModelID        string
	Input          int64
	Output         int64
	CacheRead      int64
	CacheWrite     int64 // written at the provider's standard retention
	CacheWriteLong int64 // written at an extended retention the provider prices higher
}
```

The split is by price class, so no provider's durations appear outside an adapter. An adapter whose stream gives one cache-write count reports it as `CacheWrite`, and its harness note says so. The `prices` table gains `cache_write_long`, and the loader rejects a model that sets `cache_write` and omits `cache_write_long`, so a long write is never priced at zero by omission ([budget.md](budget.md#cache-writes-by-duration)).

**Context starts.** A new event reports what an attempt pays to hold a context before it works in it:

```go
const EventContext EventKind = "context"

// ContextStart says why a model request was the first on its context.
type ContextStart string

const (
	ContextFresh      ContextStart = "fresh"      // the launch began a new session
	ContextResume     ContextStart = "resume"     // the launch resumed a session
	ContextCompaction ContextStart = "compaction" // the harness compacted the session
)

// Context reports the first model request after a context start. Usage holds
// that request's input-side tokens by kind for one model; Output is zero. It is
// not cumulative, and its tokens are also inside the attempt's Usage events.
type Context struct {
	Start ContextStart
	Usage Usage
}
```

| Event | Carries | Used for |
| --- | --- | --- |
| Context | The kind of context start, and the model ID, input, cache-read, cache-write and long-cache-write tokens of the first request after it | Startup and carried-context shares |

`Capabilities` gains `ContextUsage []ContextStart`, the kinds of start whose first request the adapter reports. An adapter lists a kind only when a recorded stream in the conformance suite shows that request's usage on its own; a first request whose usage cannot be told from the next one's is not reported.

| Capability | When present | Fallback when absent |
| --- | --- | --- |
| Context usage, per kind of start | The runner reports each start of that kind with the tokens of its first request | The runner reports that the start happened, which it knows from `Spec.Resume` and from Compaction events, with no tokens. The attempt is unmeasured for that kind, and the budget's shares leave it out and show their coverage. Nothing is estimated. |

`Decode` emits a Context event from the same bytes on every replay, as it does every other event, so a replayed stream reports the same starts.

### Limits

A compaction counter, such as the count of Claude Code `system/compact_boundary` records, is an effective stop for runaway attempts on a harness that has it. It is available as a capability, but it cannot be the limit the design depends on. The limits every attempt has are those the runner can enforce on any harness: a spend cap from priced usage, a runtime limit on the unit, and a round limit in the delivery loop. Stopping an attempt is always the runner stopping the unit, never the harness agreeing to stop.

The runtime limit and the spend cap apply to each turn as well as to the attempt, because an agent that builds, tests and fixes inside one turn can circle there ([delivery.md](delivery.md#handing-over)). Nothing finer is observed inside a turn: the events carry no tool calls, and counting test runs or repeated errors would need each adapter to recognise them. A turn stopped by a limit ends without a result, so where the harness can resume, the runner resumes the session once, under a short runtime limit, with a fixed brief that asks only for the handover.

### Configuration

Profiles and model aliases are configuration, loaded and validated when the runner and control plane start. A profile whose harness is unknown, whose model alias has no ID or price, or whose effort the harness does not list is a start-up error, so a role cannot run on settings its harness would silently ignore.

The agent layer's loader takes the registered harness capabilities and reports invalid bindings by role and profile. The `models` table maps `harness/alias` to model ID, and the `prices` table maps model ID to rates in dollars per million tokens. Each referenced model needs at least one configured rate. Omitted rates are zero.

```toml
[models]
"claude/opus"   = "opus-model-id"
"claude/sonnet" = "sonnet-model-id"
"codex/sol"     = "sol-model-id"

[prices]
"opus-model-id"   = { input = 4, output = 20, cache_read = 0.2, cache_write = 5 }
"sonnet-model-id" = { input = 2, output = 10, cache_read = 0.1, cache_write = 2.5 }
"sol-model-id"    = { input = 2, output = 15, cache_read = 0.2, cache_write = 0 }

[roles.reviewer-risky]
profiles = ["codex/sol/high"]

[roles.debugger]
profiles = ["claude/sonnet/high", "claude/opus/medium"]   # escalation order
```

A role's profile list replaces the tiers in `policy.toml` and the per-role Codex defaults, and its order expresses escalation. A rule that two roles must not share a model family, such as an implementer and its reviewer, is a check on this file.

### Instructions

Role instructions are written once, harness-neutral, in the target repository, as `dev/agents/roles/*.md` are today. The adapter decides how its harness receives them: an instruction file in the launch folder, a prompt prefix or a flag. Commands an agent may call (`katl-check`, `katl-context`) are plain executables on `PATH`, which every harness can run and which add nothing to the request prefix.

### Harness notes

Behaviour specific to one harness is recorded here, with its adapter, and nowhere else.

#### Claude Code

The adapter uses print mode with verbose streaming JSON. The runner supplies the absolute sandbox path to the CLI, launches it from one fixed folder per role and passes the worktree and report folders as extra directories. The role instructions extend the system prompt and the brief arrives on stdin. Disabling Git instructions and excluding dynamic sections from the system prompt helps preserve the shared prefix. [CLI reference](https://code.claude.com/docs/en/cli-reference), [headless mode](https://code.claude.com/docs/en/headless).

The `--tools` list excludes `WebSearch` and `WebFetch` on fresh and resumed attempts, which is established behaviour. These built-in tools return text nobody admitted through the model API. Proposed: when `Spec.Web` is set, which a role template does for a role that writes a change, the list includes them ([delivery.md](delivery.md#equipped-attempts)).

| Capability | Claude Code adapter |
| --- | --- |
| Resume | Yes. After a successful attempt, the adapter returns the session ID from the stream's init event as the resume reference for `--resume`. The transcript must be available in the persistent configuration directory on the same runner. |
| Compaction events | Yes. Each `system/compact_boundary` record increments the attempt's count. The record provides metadata, so the event's summary is empty and the runner can use reports for the hand-back. |
| Native structured result | Yes. `--json-schema` requests validation in print mode, and the adapter reads `structured_output` from a successful terminal result. |
| Streaming usage | Partial. Input and cache counts stream once per assistant message ID, and output counts arrive with the terminal result. The runner applies the between-rounds spend check and uses the runtime limit within a round. |
| Read-only access | No. The runner enforces read-only access through sandbox mounts. Both access modes include Bash for repository commands such as `katl-check` and `katl-context`. |
| Subagent control | Yes. The shared tool list excludes delegation tools. |
| Effort | `--effort` selects `low`, `medium`, `high`, `xhigh` or `max` for the session. Available levels depend on the model. The CLI also accepts `ultracode`, which enables dynamic workflows, so the adapter excludes it from single-attempt profiles. |

Cache writes by retention are in the stream and the adapter does not read them yet. The stream kindling recorded (`kindling/internal/agent/testdata/claude-run.jsonl`) carries, on each assistant message, `usage.cache_creation` with `ephemeral_5m_input_tokens` and `ephemeral_1h_input_tokens`, and in the terminal per-model totals `cacheCreationEphemeral5mInputTokens` and `cacheCreationEphemeral1hInputTokens`; every write in that run is a one-hour write. The adapter's own recorded streams were trimmed of these fields. Proposed ([Usage for the budget measures](#usage-for-the-budget-measures)): the adapter reports five-minute writes as `CacheWrite` and one-hour writes as `CacheWriteLong`, and a record that carries only the combined count as `CacheWrite`. Proposed also: it declares context usage for `fresh` and `resume`, reading the input and cache counts of the launch's first assistant message ID, which the streaming-usage row already relies on. It does not declare `compaction` until a recorded stream that contains a `compact_boundary` shows which message is the first request on the compacted context ([budget.md](budget.md#open-questions)).

The recorded CLI streams contain `model_usage_since_last_result`, which the adapter uses for terminal per-model totals. If the CLI returns only `modelUsage`, decoding reports an error and preserves the usage events already emitted because the session totals can include earlier attempts. [Stream message reference](https://code.claude.com/docs/en/agent-sdk/typescript), [usage tracking](https://code.claude.com/docs/en/agent-sdk/cost-tracking), [effort levels](https://code.claude.com/docs/en/model-config).

On Linux, the runner mounts its dedicated configuration directory at `CLAUDE_CONFIG_DIR` as writable and persistent so Claude Code can save transcripts and reuse them on resume. The runner supplies the existing subscription sign-in at the declared credential path, `$CLAUDE_CONFIG_DIR/.credentials.json`. The attempt needs HTTPS to `api.anthropic.com` for model calls and `platform.claude.com` for OAuth refresh. Initial browser sign-in takes place outside the attempt. The launch disables nonessential traffic and Claude.ai MCP connectors. Coordination of credential refresh across sandboxes sharing one sign-in remains unverified. [Credential storage](https://code.claude.com/docs/en/authentication), [network requirements](https://code.claude.com/docs/en/network-config).

#### Codex

The adapter prepares `codex exec` in the role's launch directory with an explicit model and reasoning effort, no approvals, and the role's sandbox mode. The runner supplies the clean attempt environment, and the adapter adds `CODEX_HOME`. The runner's mounts and network policy enforce the attempt boundary. The adapter accepts `low`, `medium`, `high`, `xhigh`, `max`, and `ultra`. The selected model determines which efforts are available. [Codex CLI reference](https://developers.openai.com/codex/cli/reference) · [Configuration reference](https://developers.openai.com/codex/config-reference)

The adapter passes `-c 'web_search="disabled"'` on fresh and resumed attempts. This disables the provider-side web search tool, including its page retrieval actions, and is established behaviour. Proposed: when `Spec.Web` is set the adapter enables it instead; the setting that does so is to be confirmed against the configuration reference when the adapter is changed ([delivery.md](delivery.md#equipped-attempts)).

| Capability | Codex adapter |
| --- | --- |
| Resume | Yes. The adapter retains the thread ID and final usage totals in the resume reference after a successful attempt. `codex exec resume` uses that thread ID with the current schema and new brief. The runner retains the local session state. |
| Compaction events | No. The CLI has compaction hooks, but `exec --json` does not expose compactions in its event stream. The adapter uses the report-based fallback. |
| Native structured result | Yes. `--output-schema` applies to the final response. The adapter reads the final agent message on `turn.completed`. |
| Streaming usage | No. The adapter subtracts the resume reference's baseline from the thread totals in `turn.completed` and emits usage for the attempt. The runtime limit applies during the turn. |
| Read-only access | Yes. The adapter selects `read-only` for read-only roles and `workspace-write` with writable extra directories for write roles. |
| Subagent control | Yes. The adapter disables `features.multi_agent` and `features.multi_agent_v2`. |

Proposed ([Usage for the budget measures](#usage-for-the-budget-measures)): the adapter declares no context usage, because `turn.completed` gives totals for the turn and no usage per request, and it reports no long cache writes. Its attempts are unmeasured for the startup and carried-context shares.

The CLI documentation describes JSONL mode, schema-constrained output, and resume. The Codex CLI 0.172.0 event processor establishes which notifications reach JSONL and how it reports token totals. [Non-interactive mode](https://developers.openai.com/codex/noninteractive) · [JSONL event processor](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/exec/src/event_processor_with_jsonl_output.rs) · [Feature flags](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/features/src/lib.rs)

The adapter uses a pre-existing ChatGPT sign-in in `$CODEX_HOME/auth.json`. It declares `chatgpt.com` for model requests and `auth.openai.com` for OAuth refresh. The runner supplies a dedicated writable Codex home for the credential, its lock, and runner-local session state. Codex refreshes credentials in place and uses a sibling lock to coordinate commits. Sharing rotated credentials across separately staged copies is a runner design question. [Codex authentication](https://developers.openai.com/codex/auth) · [Model endpoint](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/model-provider-info/src/lib.rs) · [OAuth refresh](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/login/src/auth/manager.rs) · [Credential storage lock](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/login/src/auth/storage_commit.rs)

## Standalone use

The agent layer is usable without the control plane: a command takes a profile, a role, a brief and a directory, runs one attempt and prints the result and usage as JSON. This is the first deliverable, because today's agents can call it in place of `scripts/codex-role`, which gives usage per attempt before any controller exists ([migration.md](migration.md)).

## Testing

One conformance suite runs against every adapter using recorded output streams and asserts the event sequence, the usage totals and the end reason. The suite also checks that fresh and resumed launches of each real harness disable its provider-side web tools; once `Spec.Web` exists it checks both settings. A fake harness, a small program that plays a scripted stream, is a full adapter: the runner's tests use it, and it keeps the interface from taking the shape of whichever real harness was written first.

## Open questions

- Does the Agent Client Protocol carry effort, usage, resume and structured results well enough to replace the per-harness adapters?
- Is the `ask` task kind (Decisions, triage) an attempt on a harness with tools disabled, or a separate adapter that makes a single model call? The interface allows either.
- Can runners read plan usage reliably from each harness, or does the Budget controller rely on the list-price proxy plus a weekly manual calibration?
- Does a harness need its sign-in credential readable inside the sandbox? If so, an agent can read the model credential, and principle 3 holds for GitHub but not for the model account. The north star now states this, and with the network in the attempt it is an accepted risk.
- Which Claude Code record is the first request on a compacted context, and does the request that writes the summary report its own usage? Until a recorded stream answers it, the adapter reports no `compaction` context start.
- Which Codex setting turns provider-side web search on for one launch, and does a resumed launch honour it?
