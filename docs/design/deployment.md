# Deployment

Status: proposal · Part of [katl-orchestrator](../north-star.md)

The control plane runs in the maintainer's home cluster, which is managed from the `home-ops` repository. This repository publishes a container image; the manifests live in `home-ops` and follow its conventions. Everything below the first section is proposed and has not been applied.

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

**Store.** The SQLite file sits on a `ceph-block` volume. Its backup is either volsync snapshots or Litestream to a `ceph-bucket` claim; both exist in the cluster. A backup kept in the same Ceph cluster does not survive losing that cluster, so the choice depends on whether the usage history must.

**Secrets.** One ExternalSecret supplies the GitHub App private key and webhook secret, the maintainer token and the runner registration tokens.

**Network policy.** Ingress from the external gateway to the webhook path only, and from the internal gateway to the API. Egress to the GitHub API and nothing else: the control plane never calls a model, so a policy without a model endpoint enforces that rule of the design at the network.

**Routes.** An HTTPRoute on the external listener for `POST` on the webhook path. The API for runners and the client is served on the internal gateway.

**Observability.** A metrics endpoint scraped by a ServiceMonitor, structured logs to stdout, and a Grafana dashboard for the measures in [budget.md](budget.md).

## Runners

Runners are not deployed to the cluster. The runner design depends on user systemd units, bubblewrap, KVM and harness sign-ins held on a machine ([runner.md](runner.md)), and the cluster has no sandboxed runtime to run untrusted agent code in.

## Proposed answers

- **Transport.** Every call from a runner or the client is a short request, with leases taken by long poll, over a protocol that works on plain HTTP/1.1 and HTTP/2 alike, such as Connect. Nothing then depends on a stream surviving a gateway or tunnel, so the same runner works on the home network and through the public route. `watch` may stream where the route allows and otherwise polls.
- **Backup.** If the recovery proposal in [control-plane.md](control-plane.md#review-findings) is adopted, the store holds little that cannot be rebuilt, so volsync snapshots, which the cluster already uses, are enough and no copy needs to leave the cluster. SQLite stays.

## Open questions

- How does a runner that is off the home network reach the API: a public route on the external gateway with runner authentication, or a VPN? The answer constrains the transport, because long-lived streams through the tunnel may not be reliable, and a design that only needs short requests avoids the question.
- volsync or Litestream for the store's backup, and does a copy need to leave the cluster?
- Which namespace, and does the app-template HelmRelease fit, or does the orchestrator ship its own manifests?
- Is the SQLite decision still right given that the cluster already runs CloudNativePG? The single-writer argument is unchanged; what Postgres would add is managed backup and no volume.
