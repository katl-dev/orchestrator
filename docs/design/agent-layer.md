# Agent layer

Status: proposal · Part of [seter](../north-star.md)

The agent layer runs one attempt on one harness and reports what happened in harness-neutral terms. It is the only code that knows a harness's command line, files, output format or hooks. Without it, harness assumptions spread into the runner, the roles, the limits and the budget.

## Requirement

The runner must be able to start a bounded unit of agent work with an explicitly chosen harness, model and effort, obtain a result that satisfies the role's schema, observe usage while it runs, stop it at a limit and, where the harness allows, continue an earlier session. Controllers and the scheduler choose a role and never name a harness.

Three constraints come from the rest of the system. The runner supervises attempts as systemd units that outlive it and writes their output to files ([runner.md](runner.md)), so the agent layer cannot own the process or hold state in memory. The runner builds the sandbox, so it must learn from the agent layer which paths and network destinations a harness needs. Harness sign-ins are subscriptions held on the runner, so the layer must drive the vendor's own harness and cannot substitute a direct API call for it.

## Alternatives

| Family | Verdict |
| --- | --- |
| Call provider APIs and run our own tool loop | Rejected. It rebuilds a harness, which is a non-goal, and cannot use subscription sign-ins. |
| One launcher script per harness with a shared command-line contract (`codex-role` and a `claude-role` twin) | Rejected as the end state. The contract would live in shell in another repository, each script would parse and classify on its own, and the runner still could not read usage or sessions uniformly. |
| A standard agent protocol (Agent Client Protocol) spoken by every harness through its adapter | Rejected, as the transport and as an adapter beside the native two, for the reasons in [Agent Client Protocol](#agent-client-protocol). |
| A Go interface in the runner with one in-tree adapter per harness | Proposed. |

### Agent Client Protocol

The Agent Client Protocol (ACP) is JSON-RPC over stdio between a client, normally an editor, and an agent. Neither vendor CLI speaks it. The Claude Code adapter `@agentclientprotocol/claude-agent-acp` wraps the Claude Agent SDK, and `@agentclientprotocol/codex-acp` wraps `codex app-server`. Both are Node programs. The table compares what an attempt needs with ACP schema 1.25.0, claude-agent-acp 0.117.1 and codex-acp 2.14.1, read from their source. Both adapters build on `@agentclientprotocol/sdk` 2.14.

| Need | ACP itself | claude-agent-acp | codex-acp |
| --- | --- | --- | --- |
| Explicit model | A session config option of category `model`, whose ID and values the agent defines | Yes, through its `model` option | Yes, through its `model` option |
| Explicit effort | A config option of category `thought_level`, with values the agent defines | Yes, through its effort option | Yes, as a reasoning-level suffix on the model value |
| Token usage | `usage_update` is stable and carries only context size and cumulative cost. Turn tokens are the unstable `usage` field of the `session/prompt` response, with no model ID. The draft Token Usage RFD replaces that field with a `token_usage` update for each model request | Turn totals of input, output, cache read and cache write, with no cache retention. Per-model totals appear only in the adapter's own `_meta.quota` | Turn totals reconstructed from the app-server's thread totals. Per-model totals appear only in `_meta.quota`, which attributes every token to the current model |
| Request usage (Load events) | Only in the draft `token_usage` update | No | No |
| Session resume | `session/load` and `session/resume`, each a declared agent capability | Yes, from the transcript in the configuration directory | Yes, from the thread in the Codex home |
| Structured result | None. A turn ends with a stop reason, and the answer is message text | No. Agent SDK options pass through `_meta.claudeCode.options`, but the result's `structured_output` reaches no ACP message | No. The adapter uses the app-server's `outputSchema` only to generate its own session titles |
| Read-only access | Session modes, with IDs the agent defines | No. Its modes are permission modes. `plan` withholds edits but has the agent propose a plan for approval instead of doing the role's work | Yes, the `read-only` mode |
| Compaction events | `compaction_update`, which a v1 client opts into | Yes | Yes |
| Web tools and subagents off | No standard control | Only through `_meta.claudeCode.options` | Only through the adapter's own session options |
| Headless driving | The client must answer `session/request_permission` while the turn runs, and also the `fs` and `terminal` requests if it advertises them | As ACP | As ACP |

ACP is rejected as the transport. It carries neither of the two things the rest of the system is built on. The first is a result checked against the role's schema. Without it, every attempt falls back to a schema stated in the prompt and a repair turn. The second is tokens attributed to a model. Without them, pricing by model and the policy check on harness-internal subagents cannot run. On Claude Code, it also loses request usage and cache writes by retention, which [budget.md](budget.md) measures. ACP names model, effort and read-only mode only by option IDs and values that each adapter defines, and the web tools and subagents only by `_meta` keys and options of each adapter. Per-harness code therefore remains. It would sit in the ACP adapter's extensions, beside the harness's credential files, network destinations, version probe and plan-usage probe, none of which ACP covers.

ACP is also rejected as one adapter beside the native two. The interface's adapters are pure translations over a stream file that a unit writes after the runner has gone ([runner.md](runner.md)). An ACP agent cannot run that way, because it waits for its client to answer requests during the turn. The unit would need a client process that speaks the protocol, approves every permission request and writes the session updates to the stream. Each harness would then run through three versioned programs instead of one: the vendor's harness, the Node adapter around its SDK or app-server, and that client. Each would also report less than its native adapter does. The other benefit a standard offered, an interface that does not fit one vendor's stream, already comes from the [fake harness](#testing).

A harness that can be driven only through ACP would get its own adapter behind this interface like any other, with the client process in its launch. The capability fallbacks below cover what its agent does not report.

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
	LaunchDir    string          // fixed folder for this harness and role, where Prepare writes
	LaunchPath   string          // where the process sees LaunchDir; empty when it sees LaunchDir itself
	Dirs         []Dir           // worktree and report folders, each read-only or read-write
	Access       Access          // ReadOnly or Write
	RunnerCommands bool          // local commands that connect to the attempt services socket
	ToolServer    *ToolServer    // the only tool server to declare, or nil
	ResultSchema json.RawMessage // JSON Schema the result must satisfy
	Web          bool            // the harness's own web search and fetch are on; off unless the role template asks
	Resume       *Session        // reference from the previous End event, nil starts a fresh session
}

// ToolServer declares a stdio MCP server that the harness starts as a child.
type ToolServer struct {
	Name           string
	Command        []string // argv as seen by the process, including the executable
	Tools          []string
	MaxResultBytes int
}

type Harness interface {
	Capabilities() Capabilities

	// Prepare writes the harness's own files under spec.LaunchDir, names them
	// in the process's arguments by spec.LaunchPath, and returns the process to
	// run. It starts nothing.
	Prepare(Spec) (Launch, error)

	// Decode translates the harness's output stream into events. Replaying the
	// same bytes with the attempt's original Spec.Resume yields the same events.
	Decode(resume *Session, stream io.Reader, emit func(Event) error) error
}

// Launch is what the runner executes inside the sandbox.
type Launch struct {
	Argv      []string
	Env       []string // harness variables added to the runner's clean attempt environment
	Stdin     []byte
	StdinHold time.Duration
	Needs     SandboxNeeds // credential paths and network destinations the harness requires
}
```

The runner declares the tracker server to every attempt role, including judging roles. Standalone attempts leave `ToolServer` nil. The harness starts the client inside the runner sandbox and each tracker call goes through the attempt's Unix socket.

After writing `Stdin`, the runner keeps stdin open for up to `StdinHold` or until the process exits, with zero closing it immediately.

`Prepare` and `Decode` hold no process and no memory between calls. The runner persists the attempt's original `Spec.Resume` with its stream so it can replay both after a restart. `Launch.Needs` makes the harness's sandbox requirements data, so the runner can build one sandbox for every harness and so the set of credentials visible to an agent is declared in one place. The runner reports the destinations each harness needs in its status ([Deployment network policy](runner.md#deployment-network-policy)). An adapter that declares credential paths also gives a pure function from those files' contents to the secret strings in them, which the runner keeps out of every text that leaves the machine ([runner.md](runner.md#the-model-credential)); only the adapter knows the files' format.

### Events

| Event | Carries | Used for |
| --- | --- | --- |
| Session | Opaque session identity | Session affinity |
| Usage | Model ID, input, output, cache-read and cache-write tokens, cumulative within this attempt | Spend caps, budget, dollars per PR |
| Compaction | Count, summary where the harness exposes it | Compaction limit, hand-back |
| Result | JSON document | The attempt's structured result |
| End | Reason: done, failed, limit, timeout or unavailable (execution completed without a usable structured answer), with an optional opaque resume reference | Exit classification and continuation |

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
| Command wait (`CommandWait`) | The longest one shell command call of the harness may block before the harness stops it, which the request command's `wait` stays within ([runner.md](runner.md#the-request-command)) | Two minutes; the agent calls `wait` again until its request ends |

The [harness notes](#harness-notes) record the capabilities verified for each adapter.

### Limits

A compaction counter, such as the count of Claude Code `system/compact_boundary` records, is an effective stop for runaway attempts on a harness that has it. It is available as a capability, but it cannot be the limit the design depends on. The limits every attempt has are those the runner can enforce on any harness: a spend cap from priced usage, a runtime limit on the unit, and a round limit in the delivery loop. Stopping an attempt is always the runner stopping the unit, never the harness agreeing to stop.

The runtime limit and the spend cap apply to each turn as well as to the attempt, because an agent that builds, tests and fixes inside one turn can circle there ([delivery.md](delivery.md#handing-over)). Nothing finer is observed inside a turn: the events carry no tool calls, and counting test runs or repeated errors would need each adapter to recognise them. A turn stopped by a limit ends without a result, so where the harness can resume, the runner resumes the session once, under a short runtime limit, with a fixed brief that asks only for the handover.

### Asks

An ask is the runner's `ask` task kind: a Decision, the Triager, the Requirement judge, the Diagnoser or the Groomer ([runner.md](runner.md)). It must return one answer from a fixed set with its reason, on a profile of the role's list, priced and limited like any other model work, and it must be able to check what it is asked about: the triager checks the claimed obstacle against the repository ([issues.md](issues.md#triage)), and a Decision gets links, not pasted context ([roles.md](roles.md)). katl's Coordinator, which Decisions replace, decides scope, blockers and queue ejections from GitHub state and the queue's own explanation of an ejection, which no brief can carry in full.

| Family | Verdict |
| --- | --- |
| One request to the provider's API, from the control plane or the runner | Rejected. The control plane holds no model credential, and the sign-ins are subscriptions that only the vendor's harness may use. |
| A second adapter per harness that runs it for one model request with every tool disabled | Rejected. Everything the ask needs would be pasted into the brief, which [roles.md](roles.md) rules out and which the triager cannot have, since what to read is not known until it reads the claim. Each harness would get a second launch, a second decoder and a second conformance suite for a job the first already does. |
| An attempt through the role's adapter with the tools removed | Rejected, for the first reason in the row above: it saves the second adapter and keeps the reading problem. |
| An ordinary attempt through the role's adapter, read-only and without the web tools | Chosen. |

An ask is therefore an attempt, and the interface has no separate kind for it. Its `Spec` comes from its role template like any other: `Access` is `ReadOnly`, `Web` is false, and `Dirs` holds the output folder and, read-only, `trusted/main`, the runner's worktree of the target's default branch, so the harness's own read, search and shell tools work on the code and designs as merged. It has the tracker tools ([delivery.md](delivery.md#tracker-context)). The result is checked against the role's schema with the native structured result or its fallback, as for any attempt.

An ask has one turn, and the repair turn when its result needs one. It is never resumed, gets no handover turn when a limit stops it, and has the runtime limit and spend cap of its role. An ask that ends without a usable result is an unusable answer: a Decision takes its default ([control-plane.md](control-plane.md#controllers)), a failed triage counts against the issue's [triage budget](issues.md#triage), and a failed [diagnosis](issues.md#diagnosis) exhausts the one grant. Its usage and loads are reported as for any attempt, so the startup prefix the harness adds to every ask is measured in the startup share ([budget.md](budget.md#startup-and-reload-tokens)), and it is shared across the asks of a role because their instructions come first and identical.

### Usage for the measures

The budget measures need three additions, each harness-neutral.

**Cache writes by retention.** A Usage event carries three cache-write counts in place of one: `short` for the provider's standard retention, `long` for an extended one, and `unstated` for writes whose retention the stream did not give. Each write token is in exactly one. Where a stream reports writes more than once or in more than one form, the adapter reconciles them by the rule in [budget.md](budget.md#cache-writes-by-retention), so that a token given with its retention by one record and without it by another is counted once. The `prices` table gains `cache_write_long`; `cache_write` remains the rate for `short`. A model with a `cache_write` rate that omits `cache_write_long` is a start-up error, and `unstated` writes are priced at the higher of the two.

**Load events.** A Load event marks one model request whose input is context the attempt had to be given: kind `start` for the first request of a fresh session, `resume` for the first request of a continued one, and `compaction` for the first request after a compaction. It carries the model ID and that request's input-side tokens: input, cache read, and cache write by retention. These tokens are part of the attempt's Usage, not an addition to it. `Decode` already receives the attempt's original resume reference, which is how it tells `start` from `resume`.

**Request usage** is a declared capability beside the others:

| Capability | When present | Fallback when absent |
| --- | --- | --- |
| Request usage | The adapter emits a Load event for each load; the `compaction` kind also needs compaction events | No Load events. The runner reports the attempt's loads as not observed, the startup and reload shares leave it out, and their coverage shows it. Nothing is estimated |

| | Claude Code adapter | Codex adapter |
| --- | --- | --- |
| Cache writes by retention | The stream gives both retentions on each assistant record and in the closing per-model totals, as recorded streams show | The stream gives one cache-write count and no retention. The adapter reports it as `short` if the provider charges one rate for a write whatever its retention, and as `unstated` otherwise |
| Request usage | Yes. Input and cache counts arrive once per assistant message ID, which is one request | No. `turn.completed` gives thread totals only |

The runner reports whether loads and compactions were observed as two booleans taken from the capabilities, so nothing past the agent layer learns which harness ran. The conformance suite gains recorded streams that reject an adapter which counts a write under two retentions, and one which marks a second request as a load.

### Plan usage

[budget.md](budget.md#plan-usage) records the source for each harness, the reading's fields, and what the Budget controller does with it.

**Plan usage** is a declared capability. An adapter that has it adds two pure translations in the shape of `Prepare` and `Decode`. The first returns the `Launch` of a probe that runs in the sandbox with the harness's `Needs` and no worktree, role or brief. The second decodes the probe's output into a reading: rows of window (`session`, `weekly` or `other`), scope as the vendor's label, percent used and reset time. A probe makes no model request. An adapter declares the capability only when that has been established for its probe, from the probe's output or the harness's client source, and when the probe has given a reading on the maintainer's account. Checks still open on what the vendor counts for a probe, or on how a single attempt moves a reading, do not withhold it. [budget.md](budget.md#declaring-the-capability) gives the reasons and what withdraws the capability.

| Capability | When present | Fallback when absent |
| --- | --- | --- |
| Plan usage | A runner reads the pool's allowance bars when the Budget controller asks, and pacing is calibrated from each reading | No reading. The pool is paced on priced usage with the weekly manual calibration ([budget.md](budget.md#pacing-from-a-reading)) |

| | Claude Code adapter | Codex adapter |
| --- | --- | --- |
| Plan usage | Proposed. Yes, with no check to settle first. Print mode with streaming JSON and `/usage` as the prompt, on CLI 2.1.277 or later. The adapter decodes `usage_report.rate_limits.limits` from the assistant message, and classifies each row by `kind`, never by its label. It requires the browser sign-in, not a `setup-token` token. The answer's synthetic model and zero API time show that the probe makes no model request. Whether the vendor counts the probe against the allowance is unknown, and that does not withhold the capability | Proposed. Yes, with no check to settle first. `codex app-server` over stdio with `initialize`, `initialized` and `account/rateLimits/read`. The probe keeps stdin open until the answer arrives. The adapter classifies each window by `windowDurationMins`, never by its slot, and reads the limits in `rateLimitsByLimitId` other than the main limit, which it repeats, as scoped rows. In 0.172.0 the client answers the method with one GET to the backend's usage path, not a model request. What the backend does to answer it is not visible, and that does not withhold the capability |

The conformance suite gains recorded probe outputs. They must reject an adapter that reads a missing window as zero, and one that names a Codex window by its slot.

### Configuration

The runner loads and validates the agent configuration at start-up. A profile whose harness is unknown, whose model alias has no ID or price, or whose effort the harness does not list is a start-up error. The control plane loads the committed configuration embedded in its binary at start-up. The repository's checks validate the embedded configuration's harnesses and efforts because the control plane holds no adapters.

The agent layer's loader takes the registered harness capabilities and reports invalid bindings by role and profile. The `models` table maps `harness/alias` to model ID, and the `prices` table maps model ID to rates in dollars per million tokens. Each referenced model needs at least one configured rate. Omitted rates are zero. `cache_write` is the rate for writes at standard retention and `cache_write_long` for an extended one. A model that states `cache_write` and omits `cache_write_long`, referenced by a role or not, is a start-up error. The `prices` table is the only place a rate is stated ([budget.md](budget.md#prices)).

Proposed: the `pools` table declares each harness account the Budget controller paces, with its harness and its limits, and the loader validates it with the profiles: a harness that a profile names and no pool names, or that two pools name, is a start-up error ([budget.md](budget.md#what-a-pool-is)).

```toml
[models]
"claude/opus"   = "opus-model-id"
"claude/sonnet" = "sonnet-model-id"
"codex/sol"     = "sol-model-id"
"codex/astra"   = "astra-model-id"

[prices]
"opus-model-id"   = { input = 4, output = 20, cache_read = 0.2, cache_write = 5, cache_write_long = 8 }
"sonnet-model-id" = { input = 2, output = 10, cache_read = 0.1, cache_write = 2.5, cache_write_long = 4 }
"sol-model-id"    = { input = 2, output = 15, cache_read = 0.2, cache_write = 0, cache_write_long = 0 }
"astra-model-id"  = { input = 2, output = 15, cache_read = 0.2, cache_write = 0, cache_write_long = 0 }

[families]
"opus-model-id"   = "anthropic"
"sonnet-model-id" = "anthropic"
"sol-model-id"    = "openai"
"astra-model-id"  = "openai"

[roles.reviewer]
profiles = ["claude/opus/medium", "codex/astra/medium"]   # prefers another family than the author's

[roles.debugger]
profiles = ["claude/sonnet/high", "claude/opus/medium", "codex/astra/high"]   # escalation order
```

Proposed: the `harnesses` table pins a version per harness, such as `[harnesses.claude] version = "…"`. A harness the runner holds at another version is not advertised, and a profile whose harness has no pin is a start-up error. Each adapter owns a version probe, a command run with no network and no sign-in and a parser for its output, and turns off its harness's update check in `Launch`; how the runner supplies the harness and compares the versions is in [runner.md](runner.md#the-harness).

A role's profile list replaces the tiers in `policy.toml` and the per-role Codex defaults, and its order expresses escalation and pool step-down. [roles.md](roles.md#profiles) gives each role's list and how it is read, and [agent/roles.toml](../../agent/roles.toml) is the committed configuration.

The `families` table maps each model ID to its model family, and a model a role references without one is a start-up error. The family belongs to the model and not to the harness, since one harness can drive models of several families. A judging role can list profiles from one family. [Roles](roles.md#independence) defines which roles prefer another family at dispatch and how they fall back to the author's family.

### Instructions

Role instructions are written once, harness-neutral, in the role's template in this repository; the target repository contributes its own agent guidance file and the commands its target configuration names ([target-repository.md](target-repository.md#the-file)), and does not hold the templates, because an attempt writes it ([roles.md](roles.md#where-a-template-lives)). `Instructions`, `ResultSchema`, `Access`, `Web` and the output folder in `Dirs` are derived from the template ([roles.md](roles.md#what-code-derives-from-it)). The adapter decides how its harness receives them: an instruction file in the launch folder, a prompt prefix or a flag. Commands an agent may call, such as the target repository's focused check ([target-repository.md](target-repository.md#the-focused-check)), are plain executables in the worktree or the commit's environment, which every harness can run and which add nothing to the request prefix. The adapter declares the tracker tools as an MCP server that the harness starts inside the sandbox. The server forwards calls through the attempt's Unix socket to the runner, which serves tracker reads outside the sandbox ([delivery.md](delivery.md#tracker-context)).

### Harness notes

Behaviour specific to one harness is recorded here, with its adapter, and nowhere else.

#### Claude Code

The adapter uses print mode with verbose streaming JSON. The runner supplies the absolute sandbox path to the CLI, launches it from one fixed folder per role and passes the worktree and report folders as extra directories. The role instructions extend the system prompt and the brief arrives on stdin. Disabling Git instructions and excluding dynamic sections from the system prompt helps preserve the shared prefix. [CLI reference](https://code.claude.com/docs/en/cli-reference), [headless mode](https://code.claude.com/docs/en/headless).

The `--tools` list excludes `WebSearch` and `WebFetch` on fresh and resumed attempts, which is established behaviour. These built-in tools return text nobody admitted through the model API. Proposed: when `Spec.Web` is set, which a role template does for a role that writes a change, the list includes them ([delivery.md](delivery.md#equipped-attempts)).

The adapter keeps `--strict-mcp-config` on fresh and resumed launches. It passes the declared stdio server as inline JSON with `--mcp-config`. The built-in tool list omits `ToolSearch`, so the MCP tools load up front. Claude Code saves tool results above 50,000 characters in its configuration directory and gives the agent the path to read.

| Capability | Claude Code adapter |
| --- | --- |
| Resume | Yes. After a successful attempt, the adapter returns the session ID from the stream's init event as the resume reference for `--resume`. The transcript must be available in the persistent configuration directory on the same runner. |
| Compaction events | Yes. Each `system/compact_boundary` record increments the attempt's count. The record provides metadata, so the event's summary is empty and the runner can use reports for the hand-back. |
| Native structured result | Yes. `--json-schema` requests validation in print mode, and the adapter reads `structured_output` from a successful terminal result. It accepts any valid JSON Schema and treats `format` as an annotation ([headless mode](https://code.claude.com/docs/en/headless)), so the derived schema of [roles.md](roles.md#what-code-derives-from-it) is not limited by this harness. |
| Streaming usage | Partial. Input and cache counts stream once per assistant message ID, and output counts arrive with the terminal result. The runner applies the between-rounds spend check and uses the runtime limit within a round. |
| Read-only access | No. The runner enforces read-only access through sandbox mounts. Both access modes include Bash for repository commands such as the focused check, and the tracker tools ([delivery.md](delivery.md#tracker-context)). |
| Subagent control | Yes. The shared tool list excludes delegation tools. |
| Command wait | Two minutes. `BASH_DEFAULT_TIMEOUT_MS` defaults to 120000 milliseconds for a foreground Bash call without an explicit timeout. [Environment variables](https://code.claude.com/docs/en/env-vars) |
| Effort | `--effort` selects `low`, `medium`, `high`, `xhigh` or `max` for the session. Available levels depend on the model. The CLI also accepts `ultracode`, which enables dynamic workflows, so the adapter excludes it from single-attempt profiles. |

The recorded CLI streams contain `model_usage_since_last_result`, which the adapter uses for terminal per-model totals. If the CLI returns only `modelUsage`, decoding reports an error and preserves the usage events already emitted because the session totals can include earlier attempts. [Stream message reference](https://code.claude.com/docs/en/agent-sdk/typescript), [usage tracking](https://code.claude.com/docs/en/agent-sdk/cost-tracking), [effort levels](https://code.claude.com/docs/en/model-config).

On Linux, the runner mounts its dedicated configuration directory at `CLAUDE_CONFIG_DIR` as writable and persistent so Claude Code can save transcripts and reuse them on resume. The runner supplies the existing subscription sign-in at the declared credential path, `$CLAUDE_CONFIG_DIR/.credentials.json`. The attempt needs HTTPS to `api.anthropic.com` for model calls and `platform.claude.com` for OAuth refresh. Initial browser sign-in takes place outside the attempt. The launch disables nonessential traffic and Claude.ai MCP connectors. [Credential storage](https://code.claude.com/docs/en/authentication), [network requirements](https://code.claude.com/docs/en/network-config).

Every attempt of this harness on a runner shares the one configuration directory, so several refresh the same sign-in ([runner.md](runner.md#the-model-credential)). Claude Code's documentation does not say how it serialises a refresh across processes. Its issue tracker reports that concurrent sessions sharing one credential file have lost the sign-in when two refreshed at once, because a refresh token is used once, and that later versions take a lock file in the configuration directory before refreshing. A refresh lost to a race is met by the runner's fallback for a signed-out harness. [Concurrent refresh reports](https://github.com/anthropics/claude-code/issues/54443)

#### Codex

The adapter prepares `codex exec` in the role's launch directory with an explicit model and reasoning effort, no approvals, and the role's sandbox mode. The runner supplies the clean attempt environment, and the adapter adds `CODEX_HOME`. The runner's mounts and network policy enforce the attempt boundary. The adapter accepts `low`, `medium`, `high`, `xhigh`, `max`, and `ultra`. The selected model determines which efforts are available. [Codex CLI reference](https://developers.openai.com/codex/cli/reference) · [Configuration reference](https://developers.openai.com/codex/config-reference)

The adapter passes `-c 'web_search="disabled"'` on fresh and resumed attempts, which disables the provider-side web search tool, including its page retrieval actions, and `-c 'web_search="live"'` instead when `Spec.Web` is set ([delivery.md](delivery.md#equipped-attempts)).
Every launch also passes `-c features.hosted_search_policy=false` to guard against a change to the built-in default, because enabling the feature in Codex 0.172.0 lets `disabled` defer to the search mode the host supplies ([spike #178](../spikes/178-codex-resume-web-search.md#3-the-hosted_search_policy-feature-can-make-disabled-defer-to-the-host)).

The adapter ignores user configuration and disables apps and plugins on every attempt launch. Models that route web search through the apps connector therefore lose web search. When a tool server is declared, the adapter passes its command and arguments in `mcp_servers` overrides before any `resume` subcommand. It approves the server's tools without a prompt and sets their output token limit to `MaxResultBytes / 4` so the default limit does not cut large diffs short. A server failure lets the attempt continue.

| Capability | Codex adapter |
| --- | --- |
| Resume | Yes. The adapter retains the thread ID and final usage totals in the resume reference after a successful attempt. `codex exec resume` uses that thread ID with the current schema and new brief. The runner retains the local session state. |
| Compaction events | No. The CLI has compaction hooks, but `exec --json` does not expose compactions in its event stream. The adapter uses the report-based fallback. |
| Native structured result | Yes. `--output-schema` applies to the final response. The adapter reads the final agent message on `turn.completed`. The schema must meet OpenAI's strict structured outputs: the root is an object, every property is required and `additionalProperties` is false, an optional value is a union with `null`, and arrays take `minItems` and `maxItems` while strings take no `maxLength` ([supported schemas](https://developers.openai.com/api/docs/guides/structured-outputs)). These rules bound the derived schema of [roles.md](roles.md#what-code-derives-from-it) |
| Streaming usage | No. The adapter subtracts the resume reference's baseline from the thread totals in `turn.completed` and emits usage for the attempt. The runtime limit applies during the turn. |
| Read-only access | Yes. The adapter selects `read-only` for read-only roles and `workspace-write` with writable extra directories for write roles. Proposed: a read-only role whose template declares a file has its output folder writable in `Spec.Dirs` ([roles.md](roles.md#results-and-files)), so the adapter selects `workspace-write` with that folder as the writable directory, and the runner's read-only mount keeps the worktree unchanged. |
| Subagent control | Yes. The adapter disables `features.multi_agent` and `features.multi_agent_v2`. |
| Command wait | Ten seconds in Codex CLI 0.172.0. The shell tool uses `DEFAULT_EXEC_COMMAND_TIMEOUT_MS` (10000 milliseconds) when no timeout is supplied. Unified exec's `exec_command` yields after 10000 milliseconds by default and caps the yield at `MAX_YIELD_TIME_MS` (30000 milliseconds). The process can continue after the call yields. [Shell timeout](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/core/src/exec.rs#L64-L65) · [Default yield](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/core/src/tools/handlers/unified_exec.rs#L106-L109) · [Yield cap](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/core/src/unified_exec/mod.rs#L62-L67) |

The CLI documentation describes JSONL mode, schema-constrained output, and resume. The Codex CLI 0.172.0 event processor establishes which notifications reach JSONL and how it reports token totals. [Non-interactive mode](https://developers.openai.com/codex/noninteractive) · [JSONL event processor](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/exec/src/event_processor_with_jsonl_output.rs) · [Feature flags](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/features/src/lib.rs)

The adapter uses a pre-existing ChatGPT sign-in in `$CODEX_HOME/auth.json`. It declares `chatgpt.com` for model requests and `auth.openai.com` for OAuth refresh. The runner supplies a dedicated writable Codex home for the credential, its lock, and runner-local session state. Codex refreshes credentials in place and uses a sibling lock to coordinate commits. Every attempt of this harness on a runner shares the one Codex home, so several refresh the same sign-in ([runner.md](runner.md#the-model-credential)). In 0.172.0 that is safe: a refreshing process takes an exclusive advisory lock on `auth.json.lock`, a file that is never renamed or removed, reloads `auth.json` and skips its own refresh when another process has already written new tokens, and saves only when the stored credential still equals the one it read. The lock is held on the file and not by process ID, so it holds across sandboxes that bind the same directory. [Codex authentication](https://developers.openai.com/codex/auth) · [Model endpoint](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/model-provider-info/src/lib.rs) · [OAuth refresh](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/login/src/auth/manager.rs) · [Credential storage lock](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/login/src/auth/storage_commit.rs)

## Standalone use

The agent layer is usable without the control plane: `seter attempt` ([human-interface.md](human-interface.md#commands)) takes a profile, a role, a brief and a directory, runs one attempt and prints the result and usage as JSON.

## Testing

One conformance suite runs against every adapter using recorded output streams and asserts the event sequence, the usage totals and the end reason. The suite also checks that fresh and resumed launches of each real harness disable its provider-side web tools, and checks both settings of `Spec.Web`. A fake harness, a small program that plays a scripted stream, is a full adapter: the runner's tests use it, and it keeps the interface from taking the shape of whichever real harness was written first.

Asks are tested as the attempts they are, by the same suite with no case of their own in the interface. Each adapter's cases include an ask's `Spec`: read-only access, `Web` false, no session to resume, and only the output folder and `trusted/main` in `Dirs`. The suite asserts that `Prepare` gives a launch with the web tools off and with no directory writable but the output folder, and that a recorded stream of a one-turn answer decodes to a Result and an End with the attempt's usage and, where the harness has request usage, a `start` Load event. It must reject an adapter that fails to launch without a writable worktree, and one that enables web tools for an ask. The fake harness plays scripted ask streams, including one that ends without a result, so the controllers' tests of Decisions and triage show the default taken and the triage budget charged without a real harness.
