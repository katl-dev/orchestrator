# Deployment

Status: proposal · Part of [seter](../north-star.md)

The control plane runs in the maintainer's home cluster, which is managed from the `home-ops` repository. This repository publishes the container image and the Helm chart from `charts/seter-control-plane/` at `oci://ghcr.io/katl-dev/charts/seter-control-plane`. On pushes to main, CI publishes the chart as `0.0.0-<full commit SHA>` after publishing the image for the same commit. The chart defaults to that image tag through its `appVersion`.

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

## Store initialisation

Status: proposal

On startup the control plane checks the database and its target repository. When it accepts a store, it logs the time of its latest transaction. If the store is missing, unreadable or belongs to another repository, it reports itself not ready and rechecks it as described in [Starting on a store](control-plane.md#starting-on-a-store).

The operator can explicitly initialise a new store with `seter-control-plane store init`. The command writes the initialisation record to a missing or empty file. Replacing an unusable store requires `--replace`, which renames the file aside with a fixed suffix, replacing any previous copy there. The command refuses to replace a valid store for the configured repository. The waiting control plane finds the initialised store at its next check.
