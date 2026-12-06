# Deployment

Status: proposal · Part of [seter](../north-star.md)

The control plane is intended to run in the maintainer's home cluster, which is managed from the `home-ops` repository. This repository builds and publishes the image, which serves the API skeleton and metrics. The deployment manifests, routes, webhook listener and remaining API are proposed. The manifests belong in `home-ops` and follow its conventions.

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

The flake builds the image with `seter-control-plane` as its entrypoint. After checks pass on a push to `main`, CI publishes the Linux amd64 image to `ghcr.io/katl-dev/seter-control-plane`, tags it with the full commit SHA, and records the pushed digest in the job summary.

The image runs as UID and GID `65532` and declares `/data` as its only volume. The runtime must mount the root filesystem read-only and provide a volume at `/data` writable by that identity. SQLite keeps its database and sidecar files there, and the image sets `TMPDIR=/data` for temporary files.

An explicit flag overrides the corresponding environment setting. If both are absent, the command uses the default. The effective values must be nonempty.

| Flag | Environment | Default |
| --- | --- | --- |
| `--api-listen` | `SETER_API_LISTEN` | `:8080` |
| `--metrics-listen` | `SETER_METRICS_LISTEN` | `:9090` |
| `--store-path` | `SETER_STORE_PATH` | `/data/seter.db` |

Set the required `SETER_MAINTAINER_TOKEN` in the environment. The optional `SETER_RUNNER_TOKENS` is a JSON object mapping runner names to token strings. Leave it unset or set it to `{}` to start with zero runners.

**Store and deployment.** The command opens the SQLite store before serving. The proposed Deployment uses one replica and the `Recreate` strategy because the store has a single writer. Its `ceph-block` volume supplies `/data`, and volsync backs it up hourly and restores it when the volume is recreated. [Control plane design](control-plane.md) · [Store and backup](#store-and-backup)

**Secrets.** The proposed ExternalSecret supplies the maintainer and runner tokens, the orchestrator App's private key and webhook secret, and the runner App's private key used to mint push tokens. [Pushes and fencing](runner.md#pushes-and-fencing)

**Network policy and routes.** The proposed policy allows ingress from the external gateway to the webhook port and from the internal gateway to the API port. An HTTPRoute forwards `POST` on the webhook path, and a GRPCRoute forwards API calls. The policy restricts egress to the GitHub API because the control plane never calls a model. [Transport and routes](#transport-and-routes)

**Observability.** The command logs the bound addresses to stdout as structured JSON. The metrics listener serves `/metrics` and the embedded Grafana dashboard at `/grafana/measures.json`, so the dashboard matches the gauges of the running build. The proposed cluster resources include a ServiceMonitor and a `GrafanaDashboard` resource that points to this listener. The proposed network policy allows only the scraper and Grafana operator to reach it, with no gateway route. Whether the operator can load the dashboard under that policy is open. [Measures exposure](budget.md#exposure) · [Cluster deployment issue #33](https://github.com/katl-dev/orchestrator/issues/33)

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

The command serves gRPC directly on the API port and HTTP on the separate metrics port. On SIGINT or SIGTERM both listeners have one shared five-second shutdown window before the command forces them to stop and closes the store.

The proposed webhook receiver adds a third port. The proposed network policy separates the API from the webhook by port, so a mistake in a route's path match cannot put the API on the public listener.

In the proposed deployment, the internal gateway terminates TLS as it does for the cluster's other internal apps, and a token travels as a bearer token in the call's metadata over it. Each runner has its own token, bound to its name, so one machine can be revoked and no runner can report as another. Mutual TLS would add a certificate authority and issuance for callers that are already on a private route.

**Transport.** The API is gRPC, and every call is unary: a short request and its response, with nothing streamed or held open. The schema is a set of Protocol Buffers files in this repository and is the contract between the control plane, the runner and the CLI, whose clients and server are generated from it with `protoc` and its Go and gRPC plugins from the development shell. `protoc` is used directly because it is one command with no configuration of its own. The generated code is committed, and the check regenerates it and fails on a difference, so a build, a lint run or an attempt's sandbox never needs a generator or the network. The maintainer chose gRPC for that schema.

The `orchestrator.v1` schema includes a unary `Ping` call that returns the authenticated runner's name, or an empty name for the maintainer. The gRPC server accepts service registrations before serving on the dedicated API listener. It authenticates unary calls from their bearer metadata and caps received and sent messages at 1 MiB.

| Considered | Outcome |
| --- | --- |
| gRPC, unary calls | Chosen. The internal gateway carries it natively through a GRPCRoute, and the schema is one source for every caller. |
| gRPC with streams for leases, events and `watch` | Rejected. A stream saves seconds of latency on attempts that run for minutes, and costs held connections and the gateway's idle timeout to tune. It also invites treating the connection as liveness, which is wrong for a laptop that sleeps and wakes inside its grace period. A stream can be added to one call later without changing the others. |
| Connect | Not needed. It serves the same schema over HTTP/1.1 as well, which matters through a proxy that does not carry HTTP/2, and no route here has one. |
| JSON over HTTP with shared Go types | Not chosen. It needs no generators, but its contract would be Go types and not a schema. |
| A second generated layer that serves the API as HTTP and JSON | Not needed. Every caller is built from this repository and uses the generated client. |

**The runner's exchange is one sync.** Every few seconds, starting at 5, the runner sends what it observes: its build, labels and free slots, each attempt it runs with its state and lease generation, and the results the control plane has not yet acknowledged. The answer is what the control plane wants: the leases it grants and renews, each with the time left to renew it, the attempts to stop, and its acknowledgements. Registration, heartbeat, lease request, renewal and stop signal are then the same call, the first sync registers the runner, and a sync after either side restarts restores the picture with no special case. Its fields belong to the runner's implementation ([runner.md](runner.md)).

What does not fit in a sync goes as an upload keyed by attempt and sequence, so that a repeat is a no-op: batches of events and usage, chunks of logs, a round's files and the result.

These rules hold for every request:

- It carries a deadline of 10 seconds, and the caller retries with backoff and jitter.
- A write is safe to repeat: a sync by construction, an upload by its key, and a maintainer's write because it names the state it wants.
- A message is at most 1 MiB.
- The schema's package carries the API's version, and a sync carries the runner's build. The control plane answers a version it does not serve with an error that names both, which the runner reports on its machine.
- A lease's deadline travels as a duration, and the control plane's clock alone decides expiry, so a runner's clock does not matter.

**The client.** `watch` and `logs` read by cursor and poll. The MCP server is the CLI speaking MCP on its standard input and output as one more client of the API, so the control plane serves one gRPC API and no MCP endpoint ([human-interface.md](human-interface.md)).

**Off the network.** A runner that cannot reach the gateway stops syncing, its leases run out after their grace period, and on its return a sync tells it which it lost, and what it pushed meanwhile stays on its attempt refs ([runner.md](runner.md#pushes-and-fencing)). The client does not work from there. The maintainer needs it for nothing: every escalation and every steering input has a GitHub form, Decisions never wait for the maintainer, and notifications reach the phone ([releases.md](releases.md#answering-off-the-network)).

## Store and backup

Status of this section: proposed. It rests on [Recovery after losing the store](control-plane.md#recovery-after-losing-the-store), which is itself proposed. [What reopens it](#what-reopens-it) says what changes if that design is not adopted. The store itself is built: `controlplane.Open` opens one SQLite file in WAL mode through `modernc.org/sqlite` and creates missing tables. It does not check the file on open, which step 2 of the restore procedure proposes.

**Requirement.** Under the recovery design, no limit on work, lease, result or maintainer's decision depends on the store. A control plane that comes back from a backup of any age, or from an empty database, holds every limit where it stood. The store alone holds the event log, the step checkpoints, the calibration of the list-price proxy and the attempt rows that feed compactions per attempt and the startup and reload shares ([budget.md](budget.md#after-losing-the-store)). So the backup protects measures and history and nothing else. It has to settle how much of them a loss may cost, what it costs to keep them, and how the control plane comes back.

**Decision.** The store stays one SQLite file on a `ceph-block` volume. volsync backs it up every hour, using the cluster's existing convention with `copyMethod: Snapshot`, so each backup is taken from a Ceph snapshot of the whole volume. The same convention restores it: the volume claim names volsync's ReplicationDestination as its data source, so when a volume is created where none exists, volsync fills it from the latest backup before the pod starts. No copy is required to leave the Ceph cluster. The backup goes wherever the cluster's volsync convention sends every other app's backup. If that destination is outside the cluster, the store gets an off-cluster copy for free, but this design does not ask for one.

**Consistency.** A Ceph snapshot captures the database and its `-wal` file at the same instant, because both are on the same volume. A restored volume is therefore what a power cut would have left. SQLite in WAL mode recovers from that state on its own when it next opens the file. At most it loses transactions that were not yet durable, and those fall within the loss window anyway. No pause, `VACUUM INTO` or backup API call is needed before the snapshot.

| Considered | Outcome |
| --- | --- |
| volsync on the cluster's convention, hourly, from a Ceph snapshot | Chosen. The cluster already runs it for its other apps, so it adds no workload, bucket or credential, and it restores through the volume claim with no step in this repository. |
| Litestream to a `ceph-bucket` claim, or to a bucket outside the cluster | Rejected. It narrows the loss window from an hour to seconds, and all that buys is an hour of measures. It costs a sidecar, an init container to restore, a bucket and its credential. It also controls the database's checkpoints, so the store package would have to defer to it. A copy in a `ceph-bucket` also does not survive losing Ceph, so once the window stops mattering it has no advantage over volsync. |
| A copy that must leave the Ceph cluster | Not required. Losing Ceph loses the cluster's other state too. For this store it costs the history of measures and the calibration. Dollars per merged PR, the failed-attempt share and every limit come back whole from the ledgers on GitHub, and the metrics store keeps the history of the gauges for as long as it survives. |
| CloudNativePG, already running in the cluster | Rejected. Its managed backup and point-in-time recovery protect data that, under this design, no longer needs that much protection. It would add a database cluster with its own backup to object storage, a network dependency at start, a second SQL dialect, and a new driver in place of the store package's SQLite. It is worth reopening only if the store needs several writers, which one replica with the `Recreate` strategy rules out, or needs analytics that SQLite cannot serve. |

**Loss window.** A loss may cost the store-only state written since the last completed backup: up to one hour, plus the time a backup takes, of event log, step checkpoints and attempt rows, and the calibration if one ran in that hour. Losing the Ceph cluster, or losing the backup along with the volume, costs all of the store-only state, and that loss is accepted too. Neither loss costs work, a limit or a maintainer's decision. A lost calibration leaves the proxy uncalibrated until the next plan usage reading. A lost step checkpoint makes a step run again, which every step is safe to do.

**Restore procedure.** Proposed, both for the control plane and for the manifests in `home-ops`.

1. When a volume is lost or deleted, Flux recreates it from the manifests and volsync fills it from the latest backup before the pod is scheduled. If the repository holds no backup yet, as on the first deployment, the volume starts empty. To restore an older backup, the maintainer does the same with the destination pointed at an earlier snapshot. Nothing in the control plane tells the two cases apart.
2. On start, the control plane opens the file and runs SQLite's quick check. If the file is missing, it creates an empty one. If the file fails the check, or SQLite cannot open it as a database, the control plane renames it aside with a fixed suffix, replacing any earlier one, and starts from an empty database. It logs that it did so and notifies the maintainer. Because the suffix is fixed, a repeat neither fills the volume nor loses the latest bad copy. The control plane does not wait for the maintainer: under the recovery design an empty store is as safe as a restored one, and the copy kept aside is there for them to inspect when they choose.
3. From there, the start is the one in [control-plane.md](control-plane.md#recovery-after-losing-the-store), whether the database was restored, empty or survived. The control plane resyncs from GitHub and takes the runners' syncs. It holds items with an `open` or unsettled line until a runner reports them or the lease grace period passes. No controller acts on a cached value that its source would not give, so the age of the backup changes only which measures are missing.
4. When the app is first deployed, the maintainer restores the latest backup once into a scratch claim through a second ReplicationDestination and opens it. That way the first real restore is not the first test of the convention for this app.

### What reopens it

- **The recovery design is not adopted.** The store would then be the source of attempt counts, spend and the lease fence. A restore from a backup only minutes old would let an item spend past its cap or apply a superseded result, and no backup window would be small enough to prevent that. The choice then reopens together with that design; switching to Litestream would not fix it.
- **The store becomes the source of anything a controller decides from.** The recovery design forbids this. A change that breaks the rule changes this section in the same change.
- **The store needs several writers or heavy analytics.** CloudNativePG becomes the candidate, as above.

## Open questions

- Which namespace, and does the app-template HelmRelease fit, or does the orchestrator ship its own manifests?
