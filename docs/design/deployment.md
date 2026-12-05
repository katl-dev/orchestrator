# Deployment

Status: proposal · Part of [katl-orchestrator](../north-star.md)

The control plane runs in the maintainer's home cluster, which is managed from the `home-ops` repository. This repository publishes a container image; the manifests live in `home-ops` and follow its conventions. The API skeleton described under [Transport and routes](#transport-and-routes) is implemented. The deployment and the rest of the API are proposed.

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

One Deployment with a single replica and the `Recreate` strategy, because the store has a single writer ([control-plane.md](control-plane.md)). The container runs as a non-root user with a read-only root filesystem, and writes only to its volume.

**Store.** The SQLite file sits on a `ceph-block` volume. Its backup is either volsync snapshots or Litestream to a `ceph-bucket` claim; both exist in the cluster. A backup kept in the same Ceph cluster does not survive losing that cluster, so the choice depends on whether the event log and the measures must.

**Secrets.** One ExternalSecret supplies the GitHub App private key and webhook secret, the maintainer token and one token per runner.

**Network policy.** Ingress from the external gateway to the webhook port only, and from the internal gateway to the API port ([Transport and routes](#transport-and-routes)). Egress to the GitHub API and nothing else: the control plane never calls a model, so a policy without a model endpoint enforces that rule of the design at the network.

**Routes.** An HTTPRoute on the external listener for `POST` on the webhook path, to the webhook port. A GRPCRoute on the internal gateway for the API, to the API port.

**Observability.** A metrics endpoint scraped by a ServiceMonitor, structured logs to stdout, and a Grafana dashboard for the measures in [budget.md](budget.md). The handler that serves the gauges and the dashboard of [budget.md](budget.md#exposure), and the dashboard file, exist; no binary opens a listener for it, and the cluster resources ([#33](https://github.com/katl-dev/orchestrator/issues/33)) are proposed. Proposed there: the metrics are served on a third listener, which no gateway routes to and which the network policy opens to the cluster's scraper and its Grafana operator alone. The dashboard's definition lives in this repository, is carried by the image and is served on that listener, so it always matches the gauges of the running build. `home-ops` holds only the scrape and the `GrafanaDashboard` resource that points at it; whether the operator can load it that way under the cluster's policies is an open question there.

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

The internal gateway terminates TLS as it does for the cluster's other internal apps, and a token travels as a bearer token in the call's metadata over it. Each runner has its own token, bound to its name, so one machine can be revoked and no runner can report as another. Mutual TLS is not used: it would add a certificate authority and issuance for callers that are already on a private route.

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

**Off the network.** A runner that cannot reach the gateway stops syncing, its leases run out after their grace period, and on its return a sync tells it which it lost ([runner.md](runner.md#review-findings), finding 1). The client does not work from there. Decisions and Approvals are on GitHub and notifications reach the phone, and whether the maintainer can answer from GitHub is for [#64](https://github.com/katl-dev/orchestrator/issues/64).

## Proposed answers

- **Backup.** If the recovery design in [control-plane.md](control-plane.md#recovery-after-losing-the-store) is adopted, the store holds only the event log, the budget calibration and some measures, and no limit on work depends on it, so volsync snapshots, which the cluster already uses, are enough and no copy needs to leave the cluster. SQLite stays.

## Open questions

- volsync or Litestream for the store's backup, and does a copy need to leave the cluster?
- Which namespace, and does the app-template HelmRelease fit, or does the orchestrator ship its own manifests?
- Is the SQLite decision still right given that the cluster already runs CloudNativePG? The single-writer argument is unchanged; what Postgres would add is managed backup and no volume.
