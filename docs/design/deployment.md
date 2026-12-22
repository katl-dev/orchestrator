# Deployment

Status: proposal · Part of [seter](../north-star.md)

seter runs in one of two modes, for the same one maintainer:

- **Distributed**, the intended way to run it: one control plane in the maintainer's home cluster and several runners, each on its own machine, that connect to it. Distributed means only that one control plane orchestrates work across several runners.
- **Single binary**, for testing and developing seter until it stabilises: one command, `seter local`, runs the control plane and a runner together on one machine and works the target repository for real ([The single binary](#the-single-binary)).

Both run the same controllers, store, leases, runner and agent layer. The sections before [The single binary](#the-single-binary) describe the distributed mode, and that section says where the other differs.

The home cluster is managed from the `home-ops` repository. This repository publishes the container image and the Helm chart from `charts/seter-control-plane/` at `oci://ghcr.io/katl-dev/charts/seter-control-plane`. On pushes to main, CI publishes the chart as `0.0.0-<full commit SHA>` after publishing the image for the same commit. The chart defaults to that image tag through its `appVersion`.

`home-ops` holds the HelmRelease that pins and installs the chart, the ExternalSecret, the network policies, the persistent volume claim, and the GrafanaDashboard. Those resources use the cluster's secret store, Cilium baselines, storage and Grafana instance.

## What the cluster provides

Observed in `home-ops` on 2026-12-02.

| Concern | Cluster facility |
| --- | --- |
| GitOps | Flux. An app is `k8s/apps/<namespace>/<app>/ks.yaml` plus an `app/` folder holding a HelmRelease on the bjw-s app-template, an ExternalSecret and a network policy |
| Secrets | External Secrets Operator with the `onepassword` ClusterSecretStore |
| Network | Cilium, with CiliumNetworkPolicy on nearly every app and shared egress baselines selected by pod label |
| Ingress | Envoy Gateway with internal and external gateways; cloudflared forwards public hostnames to the external gateway |
| Storage | Rook-Ceph: `ceph-block` is the default class, `ceph-bucket` provides object buckets; volsync is installed |
| Database | CloudNativePG is installed |
| Metrics and logs | VictoriaMetrics with ServiceMonitor, PodMonitor and VMPodScrape; Vector to VictoriaLogs; Grafana through its operator |
| Sandboxed runtime | None. No RuntimeClass, gVisor or Kata |

The cluster already hosts one GitHub App that receives webhooks through the external gateway (the PR reviewer in `k8s/apps/kritika`), which is the pattern to copy for the webhook route and its network policy.

## Workload

One Deployment with a single replica and the `Recreate` strategy, because the store has a single writer ([control-plane.md](control-plane.md)). It runs the image `ghcr.io/katl-dev/seter-control-plane`, whose only command is `seter-control-plane` ([human-interface.md](human-interface.md#commands)). The container runs as a non-root user with a read-only root filesystem, and writes only to its volume.

**Store.** The chart mounts the persistent claim named by `persistence.existingClaim` at `/data` for the SQLite database and its sidecar files. The operator owns backup and restore. When the control plane starts, it validates the store before resuming work ([Store initialisation](#store-initialisation)).

**Secrets.** The chart loads an existing Secret by name. Each key in the Secret is an environment variable the control plane reads. An ExternalSecret in `home-ops` produces that Secret with the orchestrator App's private key and webhook secret, the runner App's private key used to mint runners' push tokens, the maintainer token and one token per runner. [Runner pushes and fencing](runner.md#pushes-and-fencing).

**Network policy.** The policy in `home-ops` selects pods by `app.kubernetes.io/name: seter-control-plane` and `app.kubernetes.io/instance`, whose value is the release name. It allows ingress from the external gateway to the webhook port only and from the internal gateway to the API port. Egress is limited to the GitHub API, which enforces the rule that the control plane never calls a model. [Transport and routes](#transport-and-routes).

**Routes.** The chart can render an HTTPRoute on the external listener for `POST` on the exact webhook path and a GRPCRoute on the internal gateway for the API. Each route targets its own port on the chart's Service.

**Observability.** The chart renders the ServiceMonitor for the metrics listener. No gateway routes to that listener, and the network policy opens it only to the cluster's scraper and Grafana operator. The control plane writes structured logs to stdout. It serves the dashboard definition on the metrics listener from the image, so the dashboard matches the gauges of the running build. `home-ops` holds the `GrafanaDashboard` resource that points at that definition. [Budget metrics and dashboard](budget.md#exposure).

## Runners

Runners are not deployed to the cluster. The runner design depends on user systemd units, bubblewrap, KVM and harness sign-ins held on a machine ([runner.md](runner.md)), and the cluster has no sandboxed runtime to run untrusted agent code in.

## Transport and routes

**Route.** A runner or a client must be able to reach the cluster's internal gateway over the network it is on. The maintainer decided this in [#21](https://github.com/katl-dev/orchestrator/issues/21): the orchestrator offers no public route to its API and no tunnel, and it neither knows nor cares whether a machine's reachability comes from the home network or from a VPN the machine runs itself.

| Caller | Route | Listener | Authenticated by |
| --- | --- | --- | --- |
| GitHub, delivering webhooks | cloudflared to the external gateway, `POST` on the webhook path | Webhook | The delivery's signature, checked against the webhook secret |
| Runner | Internal gateway | API | That runner's token |
| CLI, and the MCP server it runs | Internal gateway | API | The maintainer token |
| Control plane, calling GitHub | Egress | None | The App's installation token |

The control plane serves the webhook and the API on two ports. The network policy then separates them by port, so a mistake in a route's path match cannot put the API on the public listener.

The control plane's API listener speaks plaintext, and what stands in front of it provides TLS. A client uses TLS for every network address and plaintext for a Unix socket alone, so no setting can send a token over a network in the clear.

The internal gateway terminates TLS as it does for the cluster's other internal apps, and a token travels as a bearer token in the call's metadata over it. Each runner has its own token, bound to its name, so one machine can be revoked and no runner can report as another. Mutual TLS is not used: it would add a certificate authority and issuance for callers that are already on a private route.

**Webhooks and the resync.** A webhook only wakes a controller sooner. Every fact a controller decides from is read from GitHub, by the controller's own pass or by the resync, so a lost delivery costs delay and nothing else. In both modes the resync reads what changed every minute and everything open every hour, and once at start. The pass each minute is three GraphQL queries of about 6 points together when no more than 50 issues and 50 pull requests changed: 4 for a page of 50 issues with their seven nested connections, 1 for a page of 50 pull requests and 1 for the target configuration with the repository's issue fields, by [GitHub's formula](https://docs.github.com/en/graphql/overview/rate-limits-and-query-limits-for-the-graphql-api). That is about 360 points an hour of the 5,000 an App installation has at least. The hourly pass adds about 4 points for each 50 open issues and 1 for each 50 open pull requests. Without webhooks a change on GitHub is therefore seen within about a minute, and one that GitHub does not record in the item's update time within the hour or at the next start.

The webhook listener is optional. An empty webhook address serves none, and the App's credentials are then accepted without a webhook secret. With an address set, App credentials without a secret are refused, so a Secret that lost a key cannot silently turn the deliveries off.

**Transport.** The API is gRPC, and every call is unary: a short request and its response, with nothing streamed or held open. The schema is a set of Protocol Buffers files in this repository and is the contract between the control plane, the runner and the CLI, whose clients and server are generated from it with `protoc` and its Go and gRPC plugins from the development shell. `protoc` is used directly because it is one command with no configuration of its own. The generated code is committed, and the check regenerates it and fails on a difference, so a build, a lint run or an attempt's sandbox never needs a generator or the network. The maintainer chose gRPC for that schema.

The `orchestrator.v1` schema includes a unary `Ping` call that returns the authenticated runner's name, or an empty name for the maintainer. The gRPC server accepts service registrations before serving on the dedicated API listener. It authenticates unary calls from their bearer metadata and caps received and sent messages at 1 MiB.

| Considered | Outcome |
| --- | --- |
| gRPC, unary calls | Chosen. The internal gateway carries it natively through a GRPCRoute, and the schema is one source for every caller. |
| gRPC with streams for leases, events and `watch` | Rejected. A stream saves seconds of latency on attempts that run for minutes, and costs held connections and the gateway's idle timeout to tune. It also invites treating the connection as liveness, which is wrong for a laptop that sleeps and wakes inside its grace period. A stream can be added to one call later without changing the others. |
| Connect | Not needed. It serves the same schema over HTTP/1.1 as well, which matters through a proxy that does not carry HTTP/2, and no route here has one. |
| JSON over HTTP with shared Go types | Not chosen. It needs no generators, but its contract would be Go types and not a schema. |
| A second generated layer that serves the API as HTTP and JSON | Not needed. Every caller is built from this repository and uses the generated client. |

**The runner's exchange is one sync.** Every few seconds, starting at 5, the runner sends what it observes: its build, labels and free slots, each attempt it runs with its state and lease generation, the results the control plane has not yet acknowledged, and the work items it holds a directory for. The answer is what the control plane wants: the leases it grants and renews, each with the time left to renew it, the attempts to stop, its acknowledgements, and which of those work items are released ([control-plane.md](control-plane.md#work-items-a-runner-holds)). Registration, heartbeat, lease request, renewal and stop signal are then the same call, the first sync registers the runner, and a sync after either side restarts restores the picture with no special case. Its fields belong to the runner's implementation ([runner.md](runner.md)).

What does not fit in a sync goes as an upload keyed by attempt and sequence, so that a repeat is a no-op: batches of events and usage, chunks of logs, a round's files and the result.

These rules hold for every request:

- It carries a deadline of 10 seconds, and the caller retries transient failures with capped exponential backoff and jitter.
- A write is safe to repeat: a sync by construction, an upload by its key, and a maintainer's write because it names the state it wants.
- A message is at most 1 MiB.
- The schema's package carries the API's version, and a sync carries the runner's build. The control plane answers a version it does not serve with an error that names both, which the runner reports on its machine.
- A lease's deadline travels as a duration, and the control plane's clock alone decides expiry, so a runner's clock does not matter.

**The client.** `watch` and `logs` read by cursor and poll. The MCP server is the CLI speaking MCP on its standard input and output as one more client of the API, so the control plane serves one gRPC API and no MCP endpoint ([human-interface.md](human-interface.md)).

**Off the network.** A runner that cannot reach the gateway stops syncing, its leases run out after their grace period, and on its return a sync tells it which it lost, and what it pushed meanwhile stays on its attempt refs ([runner.md](runner.md#pushes-and-fencing)). The client does not work from there. The maintainer needs it for nothing: every escalation and every steering input has a GitHub form, Decisions never wait for the maintainer, and notifications reach the phone ([releases.md](releases.md#answering-off-the-network)).

## Evidence of an installed fix

For a [diagnosed seter fault](issues.md#waiting-for-a-fix-to-seter), the control plane can take a list of known corrections from the operator in either mode. `SETER_FIXES` is an optional JSON array. Each entry has a unique HTTPS `link` to the fix, a short `description` safe to show in a brief, and lists of corrected executable digests in `control_plane` and `runner`. Omit a component the fix does not touch. An optional `diagnoses` list names the diagnosis attempts that reported this fault before the fix was known. A given ID may name only one fix. An optional `expected_by` is an RFC 3339 deadline for installation. An affected component may have an empty list during an expected rollout. That list matches nothing.

A digest is `sha256:` followed by the 64 lowercase hexadecimal digits of the running binary's SHA-256. Each process reads its own executable at startup. The runner sends its identity in the sync's build field. If identification fails, report unknown and keep serving other work. The operator supplies the association of builds with corrections when starting the control plane. The settings and sync are the whole interface. No controller fetches a link or requires access to the operator's deployment tools.

## Store initialisation

Status: proposal

On startup the control plane checks the database and its target repository. When it accepts a store, it logs the time of its latest transaction. If the store is missing, unreadable or belongs to another repository, it reports itself not ready and rechecks it as described in [Starting on a store](control-plane.md#starting-on-a-store).

The operator can explicitly initialise a new store with `seter-control-plane store init`. The command writes the initialisation record to a missing or empty file. Replacing an unusable store requires `--replace`, which renames the file aside with a fixed suffix, replacing any previous copy there. The command refuses to replace a valid store for the configured repository. The waiting control plane finds the initialised store at its next check.

## The single binary

Status: proposal

**Requirement.** One build and one command on a runner machine, with no cluster, image or gateway, run a control plane and a runner that work the target repository for real. What is learned there holds in the distributed mode. A change to seter is tried by stopping, rebuilding and starting, and neither the store nor a running agent turn is lost by it.

`seter local` is a subcommand of `seter` ([human-interface.md](human-interface.md#commands)), so the one build also holds the CLI and the MCP server that match it. It runs in the foreground on a machine that meets the runner's needs ([runner.md](runner.md#where-runners-run)) and is built only on Linux. The flake's `local` development shell holds tools only: the pinned sandbox tools and harnesses that the runner needs, with the variables that name them. The loop is stop, `go build`, start, inside that shell.

### What is the same and what differs

The command starts the two parts that `seter-control-plane` and `seter-runner` start, through the same packages, and gives each its configuration. No controller, and nothing in the runner, knows which mode it is in.

| | Distributed | Single binary |
| --- | --- | --- |
| Control plane | `seter-control-plane` in the cluster | In the `seter local` process |
| First runner | `seter-runner` on another machine | In the same process |
| API listener | TCP, behind the internal gateway's TLS | A Unix socket, `$XDG_RUNTIME_DIR/seter/api.sock` |
| Runner token | One per runner, from the Secret | Made at each start and held in memory |
| Maintainer token | From the Secret | Made at the first start and kept in a file |
| Webhooks | Delivered over the public route | None by default; the resync alone |
| Store | `/data/seter.db` on the claim | `~/.local/share/seter/seter.db` |
| Metrics and readiness | Scraped in the cluster | The same listener, on loopback |
| What keeps the control plane from calling a model | Its imports and the network policy | Its imports |

The single binary does not exercise TLS, the gateway, the network policy, the webhook route or the chart. Those are tried in the cluster.

### The boundary between the parts

**The runner calls the API through the socket.** The runner inside the process uses the generated client, its token, the deadlines, the retries and the message limit exactly as a remote one does. Calling the server in process would save a listener that the CLI needs anyway, and would hide every fault in encoding, authentication and retry until the distributed mode met it.

The socket is in a directory of mode 0700, so only the machine's user reaches it. It needs no port and no certificate. The listener removes a socket left at its path by a process that died, after finding that nothing answers on it.

**Tokens.** Each start makes a random token for the runner, which never leaves the process. The runner's name is `SETER_RUNNER_NAME`, or else the machine's host name, and it stays the same across starts, because a lease belongs to the runner's name. The maintainer token is made once, at `~/.local/share/seter/token` with mode 0600, so an MCP session that is already running keeps working across a restart. The server checks both as it does in the cluster. No caller is trusted for reaching the socket.

**The CLI and the MCP server** use `SETER_ADDRESS` and `SETER_TOKEN` as before. With neither set they use the local socket and token file, so on this machine they need no configuration. With only one set they refuse to run.

**Another machine's runner may join.** The control plane accepts any runner that `SETER_RUNNER_TOKENS` names, beside its own. `seter local` opens no network port for it: the operator puts a TLS terminator in front of the socket, which is what the gateway is in the cluster. The two modes then differ only in where the control plane and the first runner live.

| Considered | Outcome |
| --- | --- |
| The runner calls the server in process | Rejected, as above. |
| A listener on loopback TCP | Rejected. It needs a port, and a client setting that allows plaintext to a network address. |
| A TLS listener in `seter` for other machines | Rejected. Certificates would be seter's to issue and renew, for a case that any reverse proxy covers. |
| No token on the local socket | Rejected. The server would need a second way to know its caller, which the distributed mode never runs. |
| A Unix socket, with the same client, tokens and server | Chosen. |

### Stopping and starting

**Order.** At start the command takes the runner's lock ([runner.md](runner.md#where-runners-run)), opens the API and then starts the runner, which retries until the control plane has accepted its store. At a stop signal the runner ends first and the control plane after it. When either part fails, the command stops the other and exits with the error.

**Agent turns keep running.** An attempt's turn is a unit of the user's systemd manager and a child of neither part, so it runs on while both are stopped, writes its output to files and keeps its own runtime limit. The runner that starts next adopts it, reads what it wrote meanwhile and goes on, as after any runner restart ([runner.md](runner.md#runner)). A call the turn makes to one of the runner's services meanwhile fails, and the agent may repeat it.

**Commands run again.** A check, a fetch or a host unit that was running is stopped and run again from its beginning. For the target's long commands that is the price of a restart: a VM test that had run for half an hour starts over, so the maintainer picks the moment.

**Leases do not run out meanwhile.** Only a running control plane expires a lease, and it counts each lease's grace period from its own start at the earliest. However long both parts were stopped, the runner has the full grace period to report its attempts, and its first sync renews them. With the same store and the same runner name, a restart therefore costs no attempt.

**State is read by the next build.** Both databases stay where they are. A build must open the files of the build before it, which a rollout of the distributed mode needs too.

### GitHub without webhooks

The single binary needs no webhook. The [resync](#transport-and-routes) finds what a delivery would have announced, and starting the command resyncs at once. The App's deliveries, if it has a webhook URL, go on reaching whatever serves that URL and concern this mode not at all.

A maintainer who wants deliveries here sets the webhook address and secret, and provides the route to that port. seter provides no relay and no tunnel.

| Considered | Outcome |
| --- | --- |
| A relay such as smee.io, or `gh webhook forward` | Rejected as a part of seter. Either is a second service to keep running, to save less than a minute. |
| A public route to the machine | Left to the operator, who may set one up. |
| A shorter resync interval in this mode alone | Rejected. A minute is cheap in both modes, and in the distributed one it shortens what a lost delivery costs. |

### Credentials on one machine

The command reads the same variables as the two commands it combines. It copies its environment at start and removes every `SETER_` variable from the process before the runner starts, so no command the runner starts inherits a key. The private keys need not be on disk: the operator may supply the environment from a secret manager.

**What keeps agents without authority** is what does so in the distributed mode. Agent turns and fast checks run in the sandbox, which starts from an empty environment and mounts neither the store, the token file, the socket nor the operator's files, and whose network does not reach the host's loopback ([runner.md](runner.md#sandboxes)). An attempt returns a typed result, and the control plane's rules decide what it causes.

**What is accepted.** A gate marked `host` runs the change's code as the runner's user ([runner.md](runner.md#host-units)). Nothing is handed to it, but code that sets out to can read what that user can, which here includes the two Apps' private keys, the maintainer token and the store. In the distributed mode it finds the runner's token and the harness sign-ins. With the orchestrator App's key it could write issues, move a WorkItem's branch and merge a pull request that passed the required checks. It could not push to the default or a release branch, whose rulesets bind the App too ([runner.md](runner.md#pushes-and-fencing)). This is accepted for a development mode, on the maintainer's own machine, for code that seter's agents wrote: it is the same trust that host units already place in that code, with more within its reach. An operator who wants less runs `seter local` as a user of its own or in a virtual machine, and one who suspects a leak replaces the Apps' keys on GitHub.

### The store and moving between the modes

**Where it lives.** The store is at `$XDG_DATA_HOME/seter/seter.db`, by default under `~/.local/share`, unless `SETER_STORE_PATH` names another path. It is apart from the runner's root, so removing the runner's files never takes it. `seter local store init` initialises it, with the rules of [Store initialisation](#store-initialisation): `seter local` on a missing store works nothing and says so, and takes the store up once it is initialised.

**A store moves.** The file is the same in both modes and names the repository it serves, not the machine. To move, the operator:

1. Stops the control plane that has been working: ends `seter local`, or takes the release out of the cluster, whose claim `home-ops` keeps.
2. Copies the database, with its `-wal` file if there is one, to the other mode's path, and renames the old one so that it cannot be started by mistake.
3. Starts the other mode, with the machine's runner under the same name.

Attempts, limits, spend and checkpoints move with the file. The machine's runner keeps its root, with its worktrees, caches and sign-ins, in either mode, so a turn that was running is adopted there as after a restart.

Either mode may instead start on a new store, as [Starting on a store](control-plane.md#starting-on-a-store) describes. Running attempts are then stopped, and history, spend and limits begin again.

**One mode at a time.** On one machine the runner's lock enforces it: `seter local` refuses to start while `seter-runner` runs under the same user, and the reverse. Between the machine and the cluster it is the operator's step 1, and nothing detects an omission. Two control planes with two stores would each plan and review the same issues, so the cost is model spend, repeated comments and stopped attempts until the operator stops one. What is merged stays protected: a branch moves only from the head its control plane expects, so the second writer's move fails and its attempt stops, and a merge still needs the required checks.

| Considered | Outcome |
| --- | --- |
| A lock on GitHub, such as a ref that names the control plane in charge | Rejected. It would make something on GitHub that can be lost by accident decide whether seter works, and it needs a heartbeat and a rule for a holder that died, to prevent a mistake that the operator can see and undo. |
| The single binary always starts a store of its own | Rejected as the only way. The move to the cluster would lose the history and spend that the first period of building the target records. |
| One store, moved by the operator, and the runner's lock on the machine | Chosen. |
