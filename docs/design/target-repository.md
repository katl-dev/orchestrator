# Target repository

Status: draft · Part of [katl-orchestrator](../north-star.md)

The orchestrator develops one target repository and calls that repository's tools: its environment, its checks, its gates and its journey tooling ([north star](../north-star.md), non-goals). This design is the contract between the two. It says what the target repository provides, in one configuration file and the commands that file names, what each command receives and returns, how the orchestrator runs it, and what it requires of the repository's own automation and settings. Everything below is proposed.

## Requirement

- **The orchestrator knows no language and no tool of the target.** No controller, runner or delivery design names a target's script, build tool or test runner, except as an example of what a target might configure. Each operation that needs one is a configured command with an input and an output the orchestrator defines, so a target in another language or with other tools fulfils the same contract with different commands.
- **What the orchestrator parses, it owns.** A command's output that code acts on is a JSON document against a schema in this repository. What a model reads is rendered from that document by the orchestrator, so every report an agent sees has one form.
- **A pull request cannot change which program fills which operation, or whether an operation runs in a sandbox or on the runner's host**, until it merges.
- **The repository's own automation gives no authority to text the App posts** ([Workflows and the App's text](#workflows-and-the-apps-text)).
- **The repository's settings confine what a runner's push token can do** ([Repository settings](#repository-settings)).
- **One target repository, and never seter's own.** The file describes one repository; nothing here is keyed by repository. seter does not develop its own repository, which kindling develops, so a change it merges never alters the code or the role templates it runs from.

What stays the orchestrator's own and is therefore not in the contract: the issue graph, intake's scoring and decisions, the merge queue ([issues.md](issues.md#moving-katl-queue)), and the course of a release around the target's release workflows ([releases.md](releases.md#the-release-loop)). The contract carries only their repository-specific data.

| Considered | Outcome |
| --- | --- |
| Built-in support per language: a Go adapter that runs `go list` and parses `go test -json` | Rejected. The orchestrator would grow code for each language a target uses, and katl's checks are more than its Go tests (mkosi images, VM tests, linters). |
| Commands whose free-text output the runner parses, or the log reader role summarises | Rejected. Parsing would be target-specific code here, and a model call per report is spend the target's own tools can avoid by emitting a document. |
| Commands in the maintainer's deployment configuration | Rejected. The commands change with the repository's code, so they belong in it, versioned and reviewed with it. |
| A file in the target repository read at the work item's commit | Rejected. A pull request could then choose which program runs where, including where it has device access. |
| A file read from the default branch that maps each operation to a command, which runs in a sandbox the orchestrator assigns to the operation, or on the runner's host where the operation must and the file marks it, and returns a document against the orchestrator's schema | Chosen. |

## The file

The target repository keeps one TOML file, the **target configuration**, at `.seter/target.toml`. `.seter/` at the repository root is the folder for what a target repository configures for seter, and it carries the project's name as the identities in [human-interface.md](human-interface.md#names) do.

The path is fixed, not a setting. There is one target repository, so a setting would serve no second one, and it would give the file's location two owners, the deployment and the repository, which can disagree without either showing it. A folder of seter's own, rather than `.github/` or a file at the repository root, keeps what seter reads apart from what GitHub reads and lets one pattern, such as a CODEOWNERS line or a risk path, name all of it.

**Read from the default branch.** The control plane reads the file at the default branch's head during resync, validates it, and records the commit it was read at. A lease carries the resolved operations and that commit, so the runner never reads the file itself and never reads it from the work item's commit. A change to the file takes effect when it merges, as a role's instructions do. The file is read again from GitHub after a restore, like every input on GitHub ([control-plane.md](control-plane.md#resources-and-data-model)).

**Validated whole.** An unknown key, a command that is not a non-empty list of strings, an empty `scope.milestone`, release configuration without `scope.milestone` ([releases.md](releases.md#the-milestones)), a glob that does not parse, a negative count, an unparsable duration or a reference to an undefined gate is an error. So is a gate that has both or neither of `command` and `checks`, or that mixes the keys of the two forms ([Gates](#gates)), and `request` is a key of a runner gate only, whose `select` must be a regular expression that compiles and whose `max` must be positive ([Requests](#requests)). A runner gate named `<prefix>/review`, the name of the review check ([control-plane.md](control-plane.md#reviews-and-plans)), is an error. A path class that a role template names and `[paths]` does not define is an error too, since the templates are built into the control plane's image and the file must cover them ([roles.md](roles.md#the-format)). A file that does not validate leaves the last valid configuration in force, and the control plane reports the error in its status; it does not stop. With no valid configuration ever read, it leases no work. An operation that is optional and absent has the fallback its row states.

**Schema.** Every key, with katl's likely values as the example:

```toml
# The environment every command and attempt runs in, declared by the commit
# (runner.md, Hermetic environment).
[environment]
shell = "default"                  # devShells.<system>.<shell> of the flake at the repository root
systems = ["x86_64-linux"]         # Nix systems the shell is declared for; absent means every system
cache_variable = "KATL_DEV_CACHE"  # the one variable that points the repository's tools at a cache root; set to /cache
paths = ["/dev/kvm"]               # nothing by default; see Gates

# Run with network, at the work item's commit.
[commands]
prepare = ["go", "mod", "download"]
refresh = ["go", "mod", "tidy"]
fix = [["gofumpt", "-w", "."]]
context = ["scripts/orchestrator/context"]
focused = ["scripts/orchestrator/focused"]   # the agent calls this one
check = ["scripts/orchestrator/check"]
timeout = "30m"                              # per run, for each command above

[check]
flakes = "dev/flakes.txt"           # failure names known to flake, one per line, read from the default branch

# A runner gate: a command the runner runs on the head.
[gates.vm-targeted]
command = ["scripts/orchestrator/gate", "vm-targeted"]
paths = ["boot/**", "install/**", "update/**", "internal/vmtest/**"]  # runs when the change touches these; absent means always
requires = ["kvm", "mkosi"]         # runner labels, which also bound where it is leased
host = true                         # runs as a host unit, not in the Check sandbox; absent means false
timeout = "90m"
request = { select = "^Test[A-Za-z0-9_]+$", max = 20 }  # optional: an attempt may request it, with up to max selectors matching select

[gates.vmtest-lts]                  # the same suite on the other kernel flavour
command = ["scripts/orchestrator/gate", "vmtest", "--flavour", "lts"]
paths = ["nodes/**", "image/**", "kernels/**"]
requires = ["kvm", "mkosi"]
host = true
timeout = "90m"

# A CI gate: a check the target's CI reports on the head, which the control
# plane waits for and never runs.
[gates.ci]
checks = [                          # the first entry whose base matches the pull request's base names the check
  { base = "release/*", name = "CI (release)" },
  { base = "*", name = "CI" },
]
app = "github-actions"              # the App whose check runs count; this is the default
label = { name = "vmtest", paths = ["nodes/**", "image/**", "internal/vmtest/**"] }  # optional
timeout = "6h"                      # from the head's push to a concluded check

[journeys]
build = ["scripts/orchestrator/journey-build"]   # at the work item's commit
build_host = true                                # build runs as a host unit; absent means false
up = ["scripts/orchestrator/journey-up"]         # from the trusted checkout
clean = ["scripts/orchestrator/journey-clean"]   # from the trusted checkout
requires = ["kvm", "mkosi"]
timeout = "20m"
passed_label = "journey: passed"                 # optional: added to a pull request whose journey passed; never read

# What role templates refer to by name (roles.md).
[agents]
guidance = "AGENTS.md"              # the agent guidance file every template tells the agent to read

# What makes a head risky by its paths, and the label that marks an issue or
# pull request risky (control-plane.md, Risk class). Absent paths mark nothing.
[risk]
paths = ["mkosi.conf", "mkosi.profiles/**", "kernels/**", "containers-policy.json"]
label = "risk"

[paths]
documentation = ["docs/**", "AGENTS.md", "**/*.md"]   # a path class a template's `paths` may name
code = ["**/*.go", "scripts/**", "mkosi.profiles/**", ".github/workflows/**"]
tests = ["**/*_test.go", "internal/vmtest/**"]

# Change spread (delivery.md). The numbers are starting values.
[spread]
repeat_files = 4
decision_files = 3
gain_count = 2
window = 300
stride = 50
total_p90 = 21
code_p90 = 12
tests_p90 = 8
docs_p90 = 6
hot_percent = 10
together_percent = 75
together_count = 8
pair_files = 50
test_count = 8
unit_percent = 25
unit_growth = 8
group_count = 2
group_overlap_percent = 10
revisit_percent = 150

# What the target's labels mean (issues.md, Labels). This example shows this
# repository's labels. A target lists its own. A filed issue gets the first
# label of its kind or the first bug label for a defect.
[labels]
task = ["kind/task"]                # absent means empty; an issue with no kind label is a task
design = ["kind/design"]            # at least one
spike = ["kind/spike"]              # at least one
epic = ["kind/epic"]                # absent means empty; the issue type Epic decides either way
bug = ["bug"]                       # a defect in merged code; at least one; not a kind
user_facing = []                    # write the first for an operator workflow. Any on issue or PR requires a journey. Absent means none
area_prefix = "area/"               # every label with this prefix is an area
exclude = []                        # labels that leave an issue unselected; absent means none

# Where an issue's priority is (issues.md, Priority).
[priority]
field = "Priority"                  # a single-select issue field, by name
options = ["p0", "p1", "p2", "p3"]  # highest first; at least one; the first is the top priority; an issue with none ranks after all
found_work = "p2"                   # what found work gets when its result names none; never the first; absent means the last option
pull_request_labels = ["priority/p0", "priority/p1", "priority/p2", "priority/p3"]   # optional: one per option, shown on pull requests and never read

[intake]
required_section = "Acceptance criteria"
match_floor = 0.20                  # the lowest score intake reports
strong_floor = 0.40                 # a score at or above it is a strong match

# The milestone seter works, by title (releases.md, Working a named milestone);
# with release configuration, required: the cycle's next-release (releases.md, The milestones).
# Absent: every selected issue is admitted by rank.
[scope]
milestone = "next-release"

# How much work is in flight and what bounds one item (control-plane.md,
# The work order). The top priority and a cut release's path are admitted
# beyond `concurrent` and count toward it.
[work]
concurrent = 5                      # WorkItems in flight
review_rounds = 3                   # before triage, count the first rejection in the plan cycle, then only rejections after an author delivery or answer
triages = 2                         # triage attempts per item since its last release from a hold
ready_label = "ready"               # applied by an account on the maintainer's list, it vouches for an outside issue
rescope_at = { ordinary = 5.0, risky = 10.0 }       # dollars before the same scope stops, bound at first grant and raised at most once on a risk mark
spend_cap = { ordinary = 20.0, risky = 40.0 }       # dollars including recovery, by current risk class
grace = { top = "5m", other = "45m" }               # before a lease that stopped renewing is reassigned, by priority
session_wait = { top = "0s", other = "15m" }        # before a fix attempt may start fresh away from its session

# Data the Merge controller needs from the repository and GitHub does not
# hold. The first Merge controller needs none. There is no queue command.
[queue]
```

A command is an argument list, never a shell string, and a relative program path is resolved in the checkout it runs from. Every command runs inside the development shell named by `environment.shell`, evaluated at the commit it runs from. The shell's exported variables are its environment and its `shellHook` is never run, so a variable the repository's tools need is set as an attribute of the shell; the flake's `flake.lock` must lock every input, because an unlocked one is an error and never resolved from the runner's machine ([runner.md](runner.md#naming-the-environment)).

[Change spread](delivery.md#how-far-a-change-spreads) uses the code, tests and documentation globs in `[paths]`. An absent class matches nothing. With none of the three present, spread measurement is off. Each omitted setting in `[spread]` takes the value above. Values are positive integers. The window, repeat and pair sizes and the two support counts must be at least two. The stride and support counts cannot exceed the window. The two share floors cannot exceed 100 and the revisit percentage must exceed 100.

**Item limits.** Each omitted class takes the default above. Both tables take finite list-price dollars. A ceiling must be positive and a cap nonnegative. A cap of zero stops the first grant. A cap at or below the ceiling leaves no room for rescoping and wins. Compare both with [all recorded attempt shares since the last maintainer release or reset](budget.md#the-issue-ceiling). When the ceiling is reached first, check the [allowances for first review, a verified narrowed replan and finishing an approved delivery](issues.md#rescoping-at-the-ceiling) within the same cap. Apply one resolution if no allowance covers the next step. Only the cap makes the total alone a reason for Action needed. Choose both tables from the target's merge costs. The numbers shown for these two tables are defaults based on Kindling's costs. Katl needs its own values.

## How a command runs

These rules hold for every operation, so the runner has one way to run a configured command and each operation adds only its input and output.

- **Sandbox by operation, or the host where the file marks it.** The orchestrator assigns each operation a sandbox profile, and the file cannot move an operation between them. *Fetch*: the worktree and the work item's cache writable, the network, nothing else of the machine; it is what the attempt itself had. *Check*: the worktree and the work item's cache writable, no network ([runner.md](runner.md#checks-run-in-their-own-sandbox)); the fast checks run here. No profile holds the runner's state, a GitHub credential or a harness sign-in. What each profile mounts, where its network comes from, and which devices it exposes are in [runner.md](runner.md#sandboxes), and `environment.paths` names character devices only.
- **A host unit for tooling a sandbox cannot hold.** A gate whose `host` is true, `journeys.build` when `journeys.build_host` is true, and always `journeys.up`, `journeys.clean` and the calls through a world's positions, run as a host unit instead: a unit of the runner user's systemd manager with the commit's environment, the operation's timeout, the runner's resource limits, the host's network and the host services the user can reach, such as a system libvirt or the setuid `newuidmap` an image build's user namespace needs ([runner.md](runner.md#host-units)). Nothing of the runner's is handed to it, and its home, runtime directory and cache are its own, but it is not a sandbox: what it runs has the runner user's access. Mark an operation `host` when it cannot run in the Check profile, because it needs the network, a host service or privileges that `bwrap`'s `NoNewPrivs` takes away, and only then; the fast checks, `prepare`, `refresh`, `fix`, `context` and `check` cannot be marked. A `host` operation still names the runner labels it needs in `requires`, so it is leased only to a runner whose operator set up those services.
- **Input on standard input.** An operation that takes input gets one JSON document on standard input and nothing appended to its arguments. A command that takes none gets an empty input.
- **Output on standard output.** An operation that returns a document writes exactly that JSON document to standard output. Standard error is the log: the runner keeps it whole in the work item's `reports/` and passes its path, never its text, to whatever reads the report.
- **Exit status.** 0 means the command ran and, for a check or gate, passed; 1 means it ran and found failures; any other status, a timeout or a document that does not validate is an *error*: the command could not say. An error is not evidence about the change. The runner turns it into a mechanical report that says the command could not run and quotes at most the last 40 lines of its log, and treats it as a failure of the round, because the change may have caused it (a broken build script is a change too). The same error twice is no progress, as for any failing set ([delivery.md](delivery.md#delivery-loop)).
- **Safe to repeat.** Every command must give the same outcome when run twice on the same input, and the runner relies on it: a runner that restarts mid-command runs it again. `journeys.up` with an identifier that is already up returns what is up, and `journeys.clean` releases only what is not live.
- **Recorded.** Each run is recorded with the commit, the environment's identity, the configuration's commit, the operation, the exit status and the report, so two results compare only when all match ([runner.md](runner.md#hermetic-environment)).

## Operations

| Operation | When | Runs from | Profile | Input | Output | If absent |
| --- | --- | --- | --- | --- | --- | --- |
| `prepare` | Before an attempt's first turn, and after a rebase, and again in the candidate checkout before each check and each flake rerun and before a runner gate on a head | Work item's commit | Fetch | None | Exit status | Nothing is fetched |
| `refresh` | After each turn of a role that writes a change, and again in the candidate checkout before each check and each flake rerun and before a runner gate on a head | Worktree | Fetch | None | Exit status | Nothing is fetched |
| `fix` | Before each check, each in order | Worktree | Check | None | Exit status; a failure is left for the check to report | Nothing is rewritten |
| `context` | Prepare, once per attempt | Work item's commit | Check | [Planned paths](roles.md#planned-paths) from the delivery lease | Context files | The context pack holds the named files present at the starting commit |
| `focused` | By the agent, inside its turn | Worktree | The agent's own sandbox | Arguments the agent chooses | Text for a model | The role instructions point to the repository's own documentation |
| `check` | After `fix`, each round | A fresh checkout of the candidate commit (the worktree's tree, committed after `fix`); a flake rerun runs in another fresh checkout of the same commit | Check | Optionally the failures to run again | Check report | Required |
| Runner gate | On a head whose checks passed, when its `paths` match the change and no earlier pass carries forward ([Gates](#gates)); and, for a gate with `request`, when an attempt requests it ([Requests](#requests)) | Head commit, or for a request the worktree as it stands | Check, with `environment.paths`; a host unit when `host` is true | The changed paths, the evidence folder, and a request's selectors | Check report, and the command's own record in the evidence folder | Required whenever its `paths` match |
| CI gate | Not run: the control plane waits for the named check on every head whose change its `paths` match | The target's CI, on the head | None in the orchestrator | None | Check report built from the check ([Gates](#gates)) | Required whenever its `paths` match |
| `journeys.build` | A journey step, a development world's `world open`, or an attempt's `request build` | Head commit, or for a development world and a request the worktree as it stands | Check, with `environment.paths`; a host unit when `build_host` is true | The build's identifier and absolute output folder | Artifacts | No journeys and no development worlds |
| `journeys.up` | After `build` | Trusted checkout | Host unit | Identifier, state directory, purpose, artifacts, setup, and a development world's source | Positions and docs | No journeys and no development worlds |
| `journeys.clean` | After a journey, and in the runner's disk reconcile | Trusted checkout | Host unit | The live identifiers | Exit status | No journeys |

Before each check and flake rerun and before a runner gate on a head, the runner makes a fresh checkout of the commit being checked and runs `prepare` and then `refresh` there. It restores tracked files to the candidate so only ignored outputs from setup carry over. If the checkout's source still differs from the candidate tree, the check could not report and the report names the differing paths. This gives the check only the committed source and the dependencies fetched by the commit's own commands ([delivery.md](delivery.md#delivery-loop)).

### Context files

Prepare sends `{"paths":["issues/score.go","issues/new_test.go"]}` for a [delivery lease](control-plane.md#the-work-order) whose `plan_paths` holds those two names, in that order. An empty or absent list gives `{"paths":[]}`. A planned file may be new or gone by delivery. The command accepts names that have no regular file and can use the package of a new file to suggest nearby tests. It treats each name literally and never expands a directory or pattern.

The command returns `{"files":[{"path":"issues/score_test.go","reason":"test"}]}`, with reason `dependency` or `test`, in relevance order. The target decides what a direct dependency and a nearby test are. A Go target might use `go list` and the `_test.go` files beside each package.

The runner checks both lists against the tree of the lease's starting commit. Only clean repository-relative paths to regular files enter the pack. A missing name, directory or symlink contributes no file. List the surviving planned files first in plan order with reason `plan`, even without a configured command. Append the first 50 valid command entries in their returned order ([The caps](#the-caps)). Show each path once, keeping the first reason. The pack copies no file into the brief. The agent opens the files it needs from the worktree.

### The check report

The one document a check, a gate and a rerun return, and the source of every failure report a model reads:

```json
{
  "status": "pass" | "fail",
  "summary": "unit: 812 passed, 2 failed",
  "failures": [
    {
      "name": "go:katl/nodes.TestJoin/timeout",
      "path": "nodes/join_test.go",
      "line": 88,
      "message": "first error, at most 10 lines"
    }
  ],
  "omitted": 0
}
```

- `summary` is a Line, and `message` Prose of at most 10 lines, both under the types of [What a result may cause](delivery.md#what-a-result-may-cause); a report is admitted text when a runner produced it from a head pushed under a lease ([What a model may read](delivery.md#what-a-model-may-read)).
- `failures` lists the failures the command found, and `omitted` counts those it found and did not list. When it lists more than 50, the runner sorts them by `name` in byte order, keeps the first 50 and adds the rest to `omitted` ([The caps](#the-caps)); a command that shortens the list itself keeps the first by name in the same order. `status` is `fail` exactly when the exit status is 1 and is checked against it.
- `name` identifies the failure across runs: a test's full name, or a linter's rule with its path. The no-progress rule compares the sets of names of two rounds, and the flake list and a rerun name failures the same way, so a name that changes between runs of the same failure makes every round look like progress. The failing set of a report is its kept names together with `omitted`, so two rounds whose first 50 names match are the same set only when their counts match too. `path` and `line` are optional, validated as a Location is, and dropped when invalid.
- *Reruns.* The runner reruns a failing check once with input `{"only": ["<name>", "..."]}` and consults the flake list before reporting ([delivery.md](delivery.md#delivery-loop)). A command that ignores `only` runs everything, which is correct and slower.

**Rendered for a model** by one renderer in the orchestrator: the summary, then for each failure its name, its `path:line` and its message, capped at about 40 lines, then the path of the full log. A fix round gets this, never the log.

### The caps

The context output and the check report each keep at most 50 entries. The caps are part of the schema, fixed in this repository and not settings: a target's commands are written against them, and a cap that moved with configuration would change what the runner keeps without the command changing. Past a cap the runner shortens the list as above rather than refusing the document, because a long list is evidence about the change, not a sign that the command could not say.

The caps bound documents, not what a model reads. A model reads a check report only in the rendered form, which stops at about 40 lines whatever the number of failures, and reads the context pack as a list of paths. The share of tokens from tool results ([delivery.md](delivery.md#delivery-loop)) measures whether what a model reads is compact, so what that measure can move is the rendered form's line cap, which the contract sets for both of its producers, and never the document caps. Fifty is above what one rendered report shows, so the cap never hides a failure a model would have read. The 50 suggestions from `context` have their own allowance so a long plan cannot crowd out its dependencies and tests.

### The focused check

The one command an agent runs on its own, inside its turn and its own sandbox ([The inner loop](delivery.md#the-inner-loop)). The brief names it from `commands.focused`, and the role instructions refer to it as the focused check and never by a target's name. Its arguments are the repository's own selectors, such as package paths. It prints text in the rendered form above: one line on a pass; on a failure the failing tests and each one's first error with `file:line`, capped at about 40 lines, ending with the path of its full log. Its exit status follows the rules above. Its output is never evidence: only the runner's check counts.

The target repository renders this text itself, so two producers of one form exist: the target's command and the orchestrator's renderer. The contract fixes the form so that an agent reads one kind of report whichever produced it. An orchestrator-owned command on the attempt's `PATH` that rendered the target's report would remove the second producer, and was rejected because a tool in the attempt then comes from the runner's machine and not from the commit (principle 9).

### Gates

A gate is a named check that is slower or narrower than `check`: VM tests, image builds, an integration suite. Every gate is required of a change whose `paths` match, whatever the issue, since which issue a change serves says nothing about what it can break ([control-plane.md](control-plane.md#the-work-order)). A gate takes one of two forms. A **runner gate** has a `command`, which the runner runs. A **CI gate** has `checks`, which name a check that the target's own CI reports on the head. The control plane waits for that check and never runs anything. Either form is required on a head when its `paths` match the head's diff against its merge base, and absent `paths` means every head. A failure of either form is a failed required check on the head. [Phase](control-plane.md#phase) routes it to a fix round or, for an [approved review's nit edit](delivery.md#nits), restores the starting head without a fix round or Journey judge.

**Requirement.** Each gate result is evidence that the head passed something the target runs. No machine runs a suite a second time when its first run already provides that evidence. katl runs its full VM regression plan in its merge queue and runs the affected VM suites on a pull request that carries the `vmtest` label. Its authors run locally only the targeted VM tests of a change that touches boot, installation, updates or disk layout, where the local loop is faster than CI. Running on a runner what CI already runs spends hours of `build` and `vm` slot time and adds no new evidence.

**Runner gates.** The runner runs each required runner gate on the head after the head's checks pass and before review. It reports the check report to the control plane, which posts it as the gate's check run and as evidence. `requires` names the runner labels a gate needs, so the scheduler leases the gate only to a runner that has them. The devices of `environment.paths` are exposed to the Check profile only for a gate or journey build that requires them. A gate gets `{"changed": ["path", "..."], "evidence": "/absolute/folder"}` as input so it can narrow itself further, as katl's targeted VM gate would run only the VM tests the change adds or modifies, on both kernel flavours. `evidence` is an empty folder of the run's own, in the work item's `reports/` and writable by the command in its profile or host unit, where the command leaves the compact record of what it ran, such as katl's `test-summary.txt`, `run.json`, `go-test.log` and scenario results for each run ID, and not its disks or images. The runner keeps it with the report. A requested run adds `"select": ["..."]` ([Requests](#requests)).

**A runner gate pass carries forward.** A later head of the same pull request does not rerun a runner gate that passed on an earlier head when all of these hold:

- the tree diff from the passed head to the later head touches none of the gate's `paths`
- the gate's definition at the configuration commit in force is the one the pass was recorded under
- the later head's environment identity, recorded with its checks ([runner.md](runner.md#hermetic-environment)), equals that of the passed head

The control plane records the carried pass on the later head with the head that ran it. A gate without `paths` therefore runs on every head. So does a gate whose last run failed, because a fix must show that the gate now passes. The diff is between trees, not an interdiff, so a rebase that brings in another change that touches the gate's paths reruns the gate. A fix round that answers a review finding outside the paths keeps the 90-minute VM gate's pass. The risk this accepts is the one `paths` already accepts on the first head: a change outside the paths that breaks what the gate tests. A target's merge queue that runs its full suite catches that before the change lands, as katl's does.

**CI gates.** `checks` is an ordered list, and the first entry whose `base` glob matches the pull request's base branch names the check. katl's CI names its result `CI` on a pull request into the default branch and `CI (release)` on one into a release branch. A base that no entry matches does not require the gate. The check is the latest check run with that name on the head, written by the App `app` names (`github-actions` by default), as a ruleset's required check names its expected source. Check runs of any other account do not count. The WorkItem controller records that it waits for the check and requeues ([control-plane.md](control-plane.md#controllers)). It wakes on the check's webhook events and on resync, and it reads the check's conclusion:

| Conclusion of the latest matching check run | Gate result |
| --- | --- |
| `success`, `neutral`, `skipped` | Pass, as GitHub counts a required check |
| `failure`, `timed_out` | Fail |
| `cancelled`, `stale`, or not yet concluded | Wait. katl cancels a head's run when a label restarts it, and the rerun is a later check run with the same name |
| `action_required`, or no concluded run when `timeout` has passed since the head was pushed | Error: the gate could not say, as for a command ([How a command runs](#how-a-command-runs)) |

The check run is the gate's evidence. The control plane writes no check run of its own for a CI gate, and the head's evidence links the target's check run. A CI gate does not hold review. The Review controller reviews the head while CI runs, because the target's CI takes hours where a review takes minutes. A head is ready to merge only when both have passed. An ordinary fix after approval costs one more review of the fixed head.

**The report of a CI gate.** For a failed gate, the control plane builds a check report from GitHub's records so that a fix round reads the same form as a runner gate's report. `status` comes from the conclusion. `summary` is the gate's name, the check's name, the conclusion and the check run's title. Each check run in the same check suite whose conclusion is `failure` or `timed_out` is one failure. With GitHub Actions, these are the failed jobs of the workflow run. Its `name` is the check run's name, which stays the same across reruns of the same job, as the no-progress rule needs. Its `message` is the first annotation of level `failure`, with that annotation's `path` and `line`, or else the last 10 lines of the job's log. The control plane reads each failed job's log with the App's Actions read permission, and the fix round's lease carries the log into the work item's `reports/` as the full log that the rendered report names. The report, the annotations and the log are admitted under the rule for a head's CI log ([delivery.md](delivery.md#what-a-model-may-read)). Outside the nit rule, a failure the CI's log does not explain goes to the Journey judge ([roles.md](roles.md)).

**The label.** `label` is optional. Its `name` is a label that the App applies to the pull request when the head's diff against its merge base matches the label's `paths`, so that the target's CI selects more of its suites, as katl's `vmtest` selects its affected VM suites. The App decides from the head that it is about to publish, and applies the label in the step that publishes that head:

- **A new pull request.** The App applies the label right after it opens the pull request, before any other write in the step. GitHub opens a pull request without labels, so the target's CI can start in the seconds between the two writes. katl's CI reads the labels when its plan job starts, which is usually after they are applied. When it starts first, katl's `vmtest` workflow cancels the run and starts it again. That loses the minutes the run had spent, which is the cost the agent team met when it labelled pull requests after opening them.
- **A later head.** The App applies the label before it moves the pull request's branch to the head. CI on the head then reads the label when it starts, and no run is cancelled.

The App never removes the label. katl keeps running the VM suites on later pushes while the label is present, and a label that the maintainer set is theirs to remove. A label that someone else removes is applied again with the next head whose diff matches. The label is a label the App applies by rule ([Workflows and the App's text](#workflows-and-the-apps-text)): a workflow may act on it because it carries no text a model wrote.

**What a CI gate runs comes from the head.** The target's CI runs the workflows of the commit it tests, so a pull request can change what its CI gate runs, as it can change a runner gate's program. Which check is the gate, which App writes it and when it is required come from the default branch, as for a runner gate. A change to a workflow is in the diff that review reads. A target that runs its full suite in its merge queue retests the change with the workflow as it merges.

**katl's configuration**, as in the schema above, is one CI gate, `ci`, and one runner gate, `vm-targeted`. The broad VM suites run in CI: the affected suites through the `vmtest` label when the change touches the VM paths, and the full plan in the merge queue. The runner runs only the targeted VM tests of a change that touches boot, installation, updates or disk layout, on both kernel flavours, where the local loop is faster than CI.

| Considered | Outcome |
| --- | --- |
| Every gate a runner command, as before | Rejected. A runner would repeat katl's CI VM suites, which take hours, and add no evidence that CI's run lacks. |
| No gate form. Wait for the checks that the default branch's ruleset requires | Rejected. A ruleset names no label and no paths, so the VM suites would never be selected on a pull request. A ruleset can also require checks that only a merge group reports. |
| A runner gate whose command polls GitHub for the check | Rejected. It would hold a lease and a slot for hours, and it would need a GitHub credential in the Check profile. |
| Apply the label whenever the paths first match, on a head already pushed | Rejected. katl cancels and restarts the head's running CI. Applying the label before the branch moves costs nothing. |
| Rerun a runner gate on every head | Rejected. A fix round outside the gate's paths would spend the gate's full timeout again to show what the earlier pass showed. |
| A CI gate that the control plane waits for, an optional label applied as a head is published, and runner gates whose pass carries forward | Chosen. |

### Requests

An attempt that writes a change may ask the runner, inside its turn, to run `journeys.build` or a runner gate on its worktree as it stands, and read the report and the gate's own evidence ([runner.md](runner.md#the-request-command)). The file says which gates an attempt may request and how it may narrow them; `journeys.build` may be requested wherever journeys are configured, since a development world already builds it.

- **`request`** on a runner gate makes it requestable. Absent, no attempt may request it. A CI gate cannot have it, because the orchestrator does not run a CI gate.
- **`request.select`** is the pattern every selector must match, in Go's regular-expression syntax. The runner matches it as written, so a pattern that must cover the whole selector anchors itself with `^` and `$`. Absent, the gate takes no selectors and runs as at the gate, narrowed by `changed` alone.
- **`request.max`** bounds the selectors of one request; absent means 20.

The requested run is the gate's own command, with its `host`, `requires`, `timeout` and environment, so a gate has one definition whoever starts it. Its input is the gate's, with `changed` taken from the worktree against the merge base, and `select` with the selectors when the agent gave any. The command decides what a selector means. katl's `vm-targeted` takes test names, and its wrapper runs `scripts/vmtest-run --flavour standard,lts` on the package that holds them with `-run` anchored to those names and `-count=1`, keeps the runs, and copies each run's record into the evidence folder before it cleans the run up. That is what katl asks an author of such a change to run and read. A command that ignores `select` runs as at the gate, which is correct and slower, as for `only` in a rerun ([The check report](#the-check-report)).

The report is a check report like any gate's and is rendered the same way. It is never evidence: the runner posts no check run from it and the gate still runs on the head.

### Journeys

A journey is a task kind built into the orchestrator: the sequence of [journeys.md](journeys.md) (build, bring up, use, record, judge, tear down) is code here, and only the steps that touch the target's tooling are configured. A journey is therefore not a gate with a model step, which would put the model and the judging inside a target's command. The same three commands open the development worlds of [journeys.md](journeys.md#development-worlds).

- `journeys.build` builds what the world boots and the user's tools from the change, and writes them under the output folder. Input `{"id": "wi-123-j1", "output": "/absolute/path/to/output"}`; output `{"artifacts": ["relative path", "..."]}`, each validated to lie under that folder. A journey builds from the head; a development world builds from the worktree as it stands.
- `journeys.up` brings the world up and waits until it is ready. Input `{"id": "...", "purpose": "journey" | "develop", "state_dir": "/absolute/path/to/vm/<id>", "artifacts": [...], "setup": {"nodes": 3, "config": "Prose from the journey spec"}, "source": "the worktree's absolute path, for develop only"}`. The runner reserves `home`, `cache` and `units` under `state_dir` for its own use. Output, with katl's likely values:

  ```json
  {
    "positions": [
      {"name": "operator", "kind": "user",  "exec": ["scripts/orchestrator/journey-exec", "wi-123-j1", "operator"], "tools": ["katlctl", "katlc"]},
      {"name": "world",    "kind": "world", "exec": ["scripts/orchestrator/journey-exec", "wi-123-j1", "world"],    "tools": ["add-node", "start", "stop", "console", "bootstrap", "status"]},
      {"name": "root",     "kind": "setup", "exec": ["scripts/orchestrator/journey-exec", "wi-123-j1", "root"],     "tools": ["ssh"]}
    ],
    "docs": ["docs/operations/..."]
  }
  ```

  A position's `kind` is `user`, `world` or `setup` ([journeys.md](journeys.md#positions)); at least one position is of kind `user`; names are unique, contain no `/` and are neither `open` nor `close`. The positions and `docs` are the whole allowlist, which no journey spec narrows or widens ([journeys.md](journeys.md#the-allowlist)); `up` decides them from its input, so it may return another set for another setup or for `develop`. The runner's world command ([runner.md](runner.md#the-world-command)) runs an agent's call through a position's `exec` only when the call's first word is in that position's `tools`, and records it with the position and its kind. `exec` runs on the runner's host in a host unit of the world, and runs the arguments appended to it verbatim, without a shell parsing them. A `user` position of a target whose user works from a workstation runs there, on the workstation side of the world's network, and runs the user's tools from `artifacts`, so a journey uses the change's front end. The way into a node needs a key or socket kept in the world's state directory, so a node accepts no session from the host's network without it. `docs` are paths in the trusted checkout given to a journey's agent read-only.
- `journeys.clean` gets `{"live": ["id", "..."]}` and releases every VM, network, volume and image the tooling holds for an identifier not in the list. One command therefore serves both tear-down after a journey or a development world and the disk reconcile's sweep for orphans ([runner.md](runner.md#disk-lifecycle)), and repeating it is a no-op.
- `journeys.passed_label`, when set, is the label the App adds to a pull request whose journey passed ([journeys.md](journeys.md#the-record)). No code of seter's reads it.

`up` and `clean` run from the trusted checkout as host units, so the world a journey's agent judges was set up by tooling that merged through checks and review, not by the change, and so are the commands behind each position. `build` runs from the head, because what it builds is the change, in the Check profile, or as a host unit when the target marks it, as an image build that needs subordinate IDs and the network must be.

### Intake and queue data

`[labels]` names the target's labels for each kind, for a defect, for user-facing work, for areas by prefix, and for exclusion. [Labels](issues.md#labels) defines each meaning and what the control loop writes. The task, epic, user-facing and excluded lists default to empty because a default name would be one target's name made every target's.

`user_facing` lists alternative names for the same mark. Each must be non-empty and distinct under case folding from the others, from every other listed label including the pull request priority labels, and from `journeys.passed_label`, a CI gate's label, `risk.label` and `work.ready_label`. None may start with the area prefix or the [tool prefix](issues.md#labels). In particular, a label written to report a pass or start CI cannot itself request a journey.

`[priority]` names the single-select issue field that holds an issue's priority and its options, highest first ([issues.md](issues.md#priority)). `field` and `options` are required, for the reason `[labels]` has no default names. No option may be empty or listed twice. `found_work` names the option for found work whose result gives no priority ([releases.md](releases.md#found-work)). It may not be the first option, since only the maintainer gives found work the top priority; absent, it is the last option, and a target with a single option files found work with none. `pull_request_labels` is either absent or holds exactly one label for each option, and each follows the rules for a label in `[labels]`: it is in no other list and does not begin with the area prefix. It also has no reserved meaning as a hold, gate, journey, risk or ready label. There is no key that lists priority labels for issues, so a configuration that has one is refused like any with an unknown key.

`[intake]` carries the rest of what `katl-queue` fixed in code ([issues.md](issues.md#filing-an-issue)): the section a draft must contain and the scorer's two floors. The floors default to the values `katl-queue` was tuned with, and a target sets its own from a replay of its issues ([issues.md](issues.md#filing-an-issue)).

`[queue]` holds what the Merge controller needs from the repository and GitHub does not already hold. The first Merge controller ([control-plane.md](control-plane.md#the-merge-controller)) needs no key: whether the branch has a merge queue, its merge method, the required checks and the squash settings are all read from GitHub, so they have one owner, and a key is added with the deferred behaviour that needs it. The queue is the orchestrator's own, so there is no command to enqueue or report queue state.

When the target branch uses GitHub's native merge queue, set its merge method to squash and the repository's `squash_merge_commit_title` and `squash_merge_commit_message` to `PR_TITLE` and `PR_BODY`. These are the inputs the Merge controller validates before enqueueing. A direct squash supplies the validated message itself. [What a result may cause](delivery.md#what-a-result-may-cause).

### Release

There is no release command. Running a release is the Release controller's own loop, which dispatches the target's workflows through the App and reads their runs and releases over GitHub's API ([releases.md](releases.md#the-release-loop)); a command could not do it, because no profile and no host unit holds a GitHub credential ([How a command runs](#how-a-command-runs)). What the target keeps is the workflows that build, qualify, sign and publish, the decision each run of its release workflow makes, and the credentials its environments hold. The `[release]` table names them, as data, and its presence is what turns the release cycle on. With katl's values:

```toml
[release]
scheme = "calendar"                    # <year>.<month>.<patch> (releases.md, Versions); the only scheme
branch = "release/{version}"           # the release branch of a version
environment = "release"                # the environment the App's protection rule guards
notes_asset = "RELEASE_NOTES.md"       # the asset that holds a release's notes; absent: the release's body
checksums_asset = "SHA256SUMS"         # the asset that lists every other asset's SHA-256; absent: not checked
cadence = "7d"                         # the release.* limits of releases.md, Bounds
size = 20
soak = "24h"
approval_window = "24h"

[release.cut]                          # dispatched on `ref` with the version and the cut revision
workflow = ".github/workflows/cut-release.yml"
ref = "main"
inputs = { version = "{version}", revision = "{revision}" }

[release.publish]                      # dispatched on the release branch; takes the next step itself
workflow = ".github/workflows/release.yml"
retry_input = "retry"                  # the input that carries a retry reason
decide_job = "Decide"                  # a run that fails in this job refused

[[release.credential]]                 # dispatched on the release branch after each cut
workflow = ".github/workflows/release-credential.yml"

[[release.after_final]]                # the change after a final (releases.md, After the final)
write = "scripts/production-upgrade-baseline.txt"
content = "v{version}\n"

[[release.after_final]]
move = "docs/releases/next.md"         # moved only when it exists
to = "docs/releases/{version}.md"

[[release.admission]]                  # the admission Decision's categories
name = "data-loss"
text = "Shipped code causes data loss."
```

- **Templates.** `{version}` and `{revision}` are the only placeholders, filled by the Release controller. A workflow input or a file's content holds nothing else, so neither a model nor a pull request supplies a value the workflows receive.
- **Validated whole**, as the rest of the file is. A scheme other than `calendar`, a workflow path outside `.github/workflows/`, a branch pattern without `{version}`, an `after_final` entry that is neither a `write` with `content` nor a `move` with `to`, or a path in one that leaves the repository is an error.
- **Read from the default branch** like every key, so a pull request cannot change which workflow is dispatched, which job counts as a refusal or which files the change after a final writes until it merges.
- **The workflows are the contract.** Each must behave as [releases.md](releases.md#what-the-target-provides) says. The orchestrator does not inspect them, for the reason it does not inspect what a workflow does with the App's text ([Workflows and the App's text](#workflows-and-the-apps-text)); a workflow that does not behave so shows as failed runs and refusals.

## Trust

- **What a pull request can change.** Every program `prepare`, `refresh`, `fix`, `context`, `check`, a runner gate or `journeys.build` runs comes from the work item's commit, so a change to a check script is tested on the change that makes it. In the Fetch and Check profiles they reach no more than the attempt that wrote the change already did. A runner gate or build marked `host` runs the change's code as a host unit with the runner user's access; so does a user's tool the change built when a journey or a development world runs it through a `user` position; that is what running the target's image builds, VM tests and journeys costs, and the sandbox is not a defence against the code an agent writes ([runner.md](runner.md#host-units)). The mapping from operation to program, the timeouts, the gate selection, the check and App a CI gate reads, and which operations run on the host come from the default branch, so a pull request cannot skip a gate, swap the check for one that passes, or move an operation onto the host. A CI gate's check runs the head's workflows on the target's CI, outside every profile and with what that CI grants a pull request, and review reads a change to them ([Gates](#gates)).
- **What runs from the trusted checkout.** `journeys.up`, `journeys.clean` and the `exec` prefixes `up` returns run from the trusted checkout and its environment, never from a work item's commit, so the world a journey judges is set up, driven and entered by merged tooling and not by the change under test. The user's tools that a `user` position runs are the change's, built by `journeys.build`, because they are what the journey judges. They run as host units because the VM tooling drives host services, such as the system libvirt, that no sandbox reaches.
- **Not chosen: the maintainer approves the host scripts.** Requiring the maintainer's approval of a change to the file or to the scripts that run on the host was considered and rejected. Those operations also run in the development shell of the commit they run from, so the flake and everything it builds would have to join the set, which puts the maintainer into routine dependency updates against principle 7, and a gate marked `host` runs the change's own code before any merge, which no merge rule reaches.
- **No credential is handed to a command.** No profile holds a GitHub credential, the runner's state or a harness sign-in, a host unit is given none of them in its environment, home or runtime directory, and a command's report is data that code validates, never an instruction.

## Workflows and the App's text

**Requirement on the target repository.** No workflow, App or bot on the target repository grants authority on the strength of text the orchestrator's App posts. Authority here is any write, merge, release, deployment, label, comment, run with secrets, or rerun with elevated permissions.

The App posts text a model wrote: commit messages, pull request titles and bodies, review bodies and comments, issue titles and bodies, and comments. [What a result may cause](delivery.md#what-a-result-may-cause) neutralises only what GitHub itself interprets in that text: mentions, closing keywords, markers and cross-repository references. Anything else that reads the text and acts would act on a model's words, and through them on whatever steered the model, so the orchestrator cannot make that safe from its side. The forms this rules out are, at least:

- a command parsed from a comment or review, such as `/merge`, `/deploy`, `/retest` or `/approve`, accepted from the App or from any account the App's text could imitate;
- an expression such as `${{ github.event.comment.body }}`, `github.event.pull_request.title`, `github.event.issue.body` or `github.event.head_commit.message` expanded into a `run:` step or a script, which turns the text into code (template injection);
- a workflow on `issue_comment`, `pull_request_review`, `pull_request_review_comment` or `pull_request_target` that runs with write permissions or secrets and takes any decision from the event's text;
- a directive in a commit message or pull request body that changes which checks run, beyond what the commit message constructor already refuses.

What stays allowed: workflows that act on events and not on text (a push runs CI; a label the target configuration names, which the App applies by rule, triggers a step), and commands that only the maintainer's account may issue, provided the App is not on that list.

**Who keeps it.** The maintainer, when connecting a repository and when adding automation to it. The orchestrator does not verify it: installed Apps are invisible to a workflow scan, and judging what a workflow does with text is the kind of edge case it does not encode. The target can check the injection form in its own CI with a workflow linter such as zizmor, whose template-injection audit flags those expansions.

## Repository settings

**Requirement on the target repository.** Three settings hold while the orchestrator works on it. Each confines what the runner App's push token can do: contents write, which cannot be narrowed further ([runner.md](runner.md#pushes-and-fencing)).

- **The confinement ruleset.** Two active rulesets, one over every branch and one over every tag with nothing excluded, restrict their creation, update and deletion. Their bypass list holds the orchestrator App, the repository administrator role, the target's own automation that writes branches or tags, such as the App a release tool cuts release branches and tags with, and, where a branch requires a merge queue, GitHub's merge queue App, which creates the queue's `gh-readonly-queue/…` branches ([runner.md](runner.md#pushes-and-fencing)). It never holds the runner App. A runner token can then write only refs outside `refs/heads` and `refs/tags`, which are the attempt refs. The default and release branches carry a ruleset of their own that requires a pull request with the required checks and lets neither App bypass it ([runner.md](runner.md#pushes-and-fencing)).
- **Immutable releases.** GitHub's immutable releases are enabled, so no token, the runner's included, can change a published release's assets or move its tag. A draft release stays editable with contents write, so a release tool that uploads to a draft checks the draft's asset digests against what it built before it publishes, as katl's release tooling does.
- **Nothing with authority on `repository_dispatch`.** A runner token can send a repository dispatch event, so no workflow this event starts publishes anything or has authority in the sense of [Workflows and the App's text](#workflows-and-the-apps-text): a write, a release, a deployment, a label, a comment, secrets or elevated permissions. A workflow on the event that only reads and holds no secret is allowed. katl's workflows start on pushes, pull requests, schedules and `workflow_dispatch`, which a contents token cannot send.

The runner token never enters a sandbox, so what these settings guard against is a compromised runner host, not an agent. A repository that lacks one still works: the settings narrow what such a host could reach, and the work does not wait for them.

**Who checks them.** The control plane reads the repository's rulesets, and whether immutable releases are enabled, at start and on every resync, with the orchestrator App's administration read permission. A confinement ruleset that is missing, not active, excludes a ref, leaves creation, update or deletion unrestricted, or whose bypass list names the runner App or cannot be read, and immutable releases that are off, are gaps. A priority field that is missing, lacks a configured option or has one the configuration does not list is shown as a gap too, and the first two also hold new work ([issues.md](issues.md#priority)). Each gap is a warning in the control plane's status and in `seter status`, and the maintainer is notified when the set of gaps changes ([human-interface.md](human-interface.md)). No gap withholds a runner token: runners keep pushing and rounds go on, and the fence and the admission rule still keep a branch write that the store does not record from being merged ([runner.md](runner.md#pushes-and-fencing)). It does not check the dispatch rule, for the reason it does not check the App's text rule: whether a workflow acts with authority is a reading of what the workflow does, which the orchestrator does not encode. The maintainer keeps it, when connecting the repository and when adding a workflow.

| Considered | Outcome |
| --- | --- |
| Rely on the release tool's digest check and leave immutable releases off | Rejected. The check covers a draft until it is published; a published release would stay open to any contents token, the runner's included. |
| Refuse every workflow file on the default branch that names `repository_dispatch` | Rejected. A read-only workflow on the event is harmless, and telling it from one with authority is the judgment above, so the trigger alone would refuse what the rule allows. |
| The control plane mints no runner token while a setting it checks has a gap | Rejected. Every round waits on a setting that only narrows what a compromised runner host could reach ([runner.md](runner.md#pushes-and-fencing)). |
| The control plane checks the settings GitHub reports and warns of a gap, and the maintainer keeps the dispatch rule | Chosen. |
