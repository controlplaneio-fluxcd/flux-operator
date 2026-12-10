# Flux MCP Server Reference

The Flux MCP Server (`flux-operator-mcp`) connects AI agents to Kubernetes clusters running
Flux Operator over the Model Context Protocol. It inspects and troubleshoots workloads and
GitOps pipelines, previews changes, and (unless read-only) reconciles, suspends, patches and
applies resources. Use this reference to set up, configure and deploy the server, and to know
which tools exist. For step-by-step live troubleshooting, use the `gitops-cluster-debug` skill.
This reference tracks Flux Operator v0.64.1 and later.

**Contents:** [Installation](#installation) | [Agent Configuration](#agent-configuration) | [Server Flags](#server-flags) | [Transports](#transports) | [Security](#security) | [Deploy on Kubernetes](#deploy-on-kubernetes) | [Tools](#tools) | [Server Instructions and Skills](#server-instructions-and-skills) | [Using the Tools](#using-the-tools)

## Installation

```shell
brew install controlplaneio-fluxcd/tap/flux-operator-mcp
```

Linux, macOS and Windows binaries (AMD64/ARM64) are on the
[flux-operator releases page](https://github.com/controlplaneio-fluxcd/flux-operator/releases).
To build from source: `make mcp-build` in the flux-operator repo (binary in `bin/`).

## Agent Configuration

The server runs locally over `stdio` by default. Outside a cluster the `KUBECONFIG`
environment variable is required: the server refuses to start without it, even when
`--kubeconfig` is passed.

```shell
# Claude Code (codex and opencode take the same arguments: codex mcp add / opencode mcp add)
claude mcp add flux-operator-mcp \
  --env KUBECONFIG=$HOME/.kube/config \
  -- flux-operator-mcp serve
```

For Cursor, GitHub Copilot and other agents that read `.mcp.json`:

```json
{
  "mcpServers": {
    "flux-operator-mcp": {
      "command": "flux-operator-mcp",
      "args": ["serve", "--read-only"],
      "env": {
        "KUBECONFIG": "/Users/username/.kube/config"
      }
    }
  }
}
```

`$HOME` and `~` are not expanded in JSON config: use absolute paths
(`echo $HOME/.kube/config`). Restart the agent after changing the config, then test with
"Which cluster contexts are available in my kubeconfig?" and "What version of Flux is
running in my current cluster?".

## Server Flags

`flux-operator-mcp serve` accepts:

| Flag | Default | Purpose |
|---|---|---|
| `--transport` | `stdio` | `stdio` or `http` (Streamable HTTP) |
| `--port` | `8080` | HTTP listen port |
| `--addr` | `127.0.0.1` locally, all interfaces in-cluster | HTTP bind address, without a port |
| `--read-only` | `false` | Do not register the tools that modify the cluster |
| `--mask-secrets` | `true` | Return Secret `data` keys with empty values |
| `--timeout` | `1m` | Timeout for each cluster operation |
| `--tool-call-log-file` | none | Append every tool call's input and output to a JSONL file |
| `--kube-as`, `--kube-as-group`, `--kube-as-uid` | none | Impersonate a user, group or service account |
| `--kubeconfig`, `--kube-context`, `-n/--namespace` | from kubeconfig | Standard kubectl connection flags (`--kube-token`, `--kube-server`, TLS flags also supported); `KUBECONFIG` must still be set locally |

## Transports

- **`stdio`** (default): the agent starts the server as a subprocess. Only in this mode
  (local, not in-cluster) does `diff_kubernetes_manifest` advertise the `yaml_path` input
  for diffing large local build files.
- **`http`** (Streamable HTTP): served at the `/mcp` path, e.g.
  `flux-operator-mcp serve --transport http --port 8080` and the client config
  `{"type": "http", "url": "http://localhost:8080/mcp"}`. The server is stateless (no
  session state between requests), so it scales horizontally without sticky sessions.
  Outside a cluster it binds to `127.0.0.1`; `--addr 0.0.0.0` exposes it.

The HTTP endpoint has no authentication: anyone who can reach it gets every registered tool
with the server's Kubernetes identity. Keep it on loopback, behind `kubectl port-forward`, a
NetworkPolicy, or an authenticating proxy.

The legacy `sse` transport has been removed; clients must use Streamable HTTP.

## Security

- **Read-only mode** (`--read-only`): the write tools are not registered at all, so the
  agent never sees them: `reconcile_flux_resource`, `suspend_flux_reconciliation`,
  `resume_flux_reconciliation`, `apply_kubernetes_manifest`, `patch_kubernetes_resource`,
  `delete_kubernetes_resource` and `install_flux_instance`. Recommended for production.
- **Tool annotations**: every tool advertises MCP `readOnlyHint`, `destructiveHint` and
  `idempotentHint`, matching the read-only classification. Kubernetes RBAC stays authoritative.
- **Diff permissions**: `diff_kubernetes_manifest` works in read-only mode because it uses a
  server-side apply dry-run, but Kubernetes authorizes the dry-run like a real apply. The
  identity needs `get` and `patch` on the manifest kinds, plus `get` on the owner kind and on
  ConfigMaps/Secrets referenced by `substituteFrom` or `copyFrom`. A view-only identity gets
  per-object forbidden errors.
- **Secret masking**: on by default. Disable (`--mask-secrets=false`) only with self-hosted
  models in controlled environments — values would otherwise reach the model provider.
- **Impersonation**: `--kube-as=system:serviceaccount:<namespace>:<name>` limits the server to
  that service account's RBAC; the kubeconfig user needs permission to impersonate it.

## Deploy on Kubernetes

The `flux-operator-mcp` Helm chart (`oci://ghcr.io/controlplaneio-fluxcd/charts/flux-operator-mcp`)
runs the server with the `http` transport. Deploy it with a ResourceSet:

```yaml
apiVersion: fluxcd.controlplane.io/v1
kind: ResourceSet
metadata:
  name: flux-operator-mcp
  namespace: flux-system
spec:
  inputs:
    - readonly: true
      accessFrom: flux-system
  resources:
    - apiVersion: source.toolkit.fluxcd.io/v1
      kind: OCIRepository
      metadata:
        name: << inputs.provider.name >>
        namespace: << inputs.provider.namespace >>
      spec:
        interval: 60m
        url: oci://ghcr.io/controlplaneio-fluxcd/charts/flux-operator-mcp
        layerSelector:
          mediaType: "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
          operation: copy
        ref:
          semver: "*"
    - apiVersion: helm.toolkit.fluxcd.io/v2
      kind: HelmRelease
      metadata:
        name: << inputs.provider.name >>
        namespace: << inputs.provider.namespace >>
      spec:
        serviceAccountName: flux-operator
        chartRef:
          kind: OCIRepository
          name: << inputs.provider.name >>
        interval: 30m
        values:
          readonly: << inputs.readonly >>
          networkPolicy:
            ingress:
              namespaces: [<< inputs.accessFrom >>]
```

- The chart grants the server `cluster-admin` by default; keep `readonly: true` in production.
- The Service `flux-operator-mcp` in `flux-system` listens on port `9090`. The chart's
  NetworkPolicy admits the release namespace plus the namespaces listed in
  `networkPolicy.ingress.namespaces`; set `accessFrom` to the namespace of an in-cluster MCP client.
- The chart can also create an `ingress` or `httpRoute`; since the endpoint is unauthenticated,
  only expose it through an authenticating gateway.
- From a workstation: `kubectl -n flux-system port-forward svc/flux-operator-mcp 9090:9090`,
  then configure `{"type": "http", "url": "http://localhost:9090/mcp"}`.
- In-cluster, `get_kubeconfig_contexts` and `set_kubeconfig_context` are not registered: the
  server only sees its own cluster. To compare clusters, deploy one server per cluster and
  add each to the agent.

## Tools

Tools marked *write* are absent when the server runs with `--read-only`. Check which tools
are actually available before planning an action.

| Tool | Mode | What it does | Key inputs |
|---|---|---|---|
| `get_flux_instance` | read | Flux installation report: Flux Operator and distribution version, controllers, CRDs with their apiVersions, sync status | none |
| `get_kubernetes_resources` | read | Get or list any resource, including Flux `status.events` and `status.inventory` | `apiVersion`, `kind` (required), `name`, `namespace`, `selector` (`key1=value1,key2=value2`), `limit`, `fields` (kubectl JSONPath list) |
| `get_kubernetes_api_versions` | read | Preferred apiVersion of each kind (CRDs) on the cluster | none |
| `trace_kubernetes_resource` | read | Walk an object (pod, workload, Flux object) up the `managedBy` chain to the Flux objects and the `source` delivering it | `apiVersion`, `kind`, `name`, `namespace` |
| `get_kubernetes_events` | read | Events, newest first; for a workload kind, includes its ReplicaSets/Jobs and pods | `kind`, `name`, `namespace`, `type` (`Normal`/`Warning`), `since`, `grep`, `limit` |
| `get_kubernetes_logs` | read | Logs of a pod or of a workload's pods (`Deployment`, `StatefulSet`, `DaemonSet`, `CronJob`, `Job`) | `name`, `namespace` (required), `kind`, `container`, `since`, `grep`, `limit`, `previous` |
| `get_kubernetes_metrics` | read | Pod CPU and memory (needs metrics-server) | `pod_namespace` (required), `pod_name`, `pod_selector`, `limit` |
| `diff_kubernetes_manifest` | read | Server-side apply dry-run diff of a manifest against the cluster, applying the owner's transforms; reports create/update/delete per object | `yaml_content` or `yaml_path`, `flux_object`, or `owner_kind` + `owner_name` + `owner_namespace` |
| `search_flux_docs` | read | Search the Flux Operator and Flux CRD docs (fluxoperator.dev) | `query` (2-5 keywords, e.g. `HelmRelease valuesFrom`), `path`, `limit` |
| `read_flux_doc` | read | Read a docs page or section as markdown | `path` (from search), `heading`, `offset`, `limit` |
| `get_kubeconfig_contexts` | read, local only | List kubeconfig contexts and their clusters | none |
| `set_kubeconfig_context` | read, local only | Switch the session's context (kubeconfig file is not modified) | `name` |
| `reconcile_flux_resource` | write | Trigger reconciliation of any Flux kind, optionally its source first | `kind`, `name`, `namespace` (required), `apiVersion`, `with_source` |
| `suspend_flux_reconciliation` | write | Pause a Flux resource (`spec.suspend: true`; Flux Operator kinds get the `fluxcd.controlplane.io/reconcile: disabled` annotation) | `kind`, `name`, `namespace`, `apiVersion` |
| `resume_flux_reconciliation` | write | Resume a suspended Flux resource | `kind`, `name`, `namespace`, `apiVersion` |
| `apply_kubernetes_manifest` | write | Server-side apply of multi-doc YAML | `yaml_content`, `overwrite` (needed for Flux-managed objects) |
| `patch_kubernetes_resource` | write | Merge, JSON or strategic merge patch in place | `apiVersion`, `kind`, `name`, `namespace`, `patch`, `type`, `subresource` (`status`), `dry_run`, `overwrite` |
| `delete_kubernetes_resource` | write | Delete a resource | `apiVersion`, `kind`, `name`, `namespace` |
| `install_flux_instance` | write | Install or upgrade Flux Operator and a FluxInstance from a manifest URL (HTTPS or `oci://...#path`), wait for ready | `instance_url`, `timeout` (default `5m`) |

Reconciliation goes through the single `reconcile_flux_resource` tool. There are no per-kind
reconcile tools: names such as `reconcile_flux_kustomization`, `reconcile_flux_helmrelease`
or `reconcile_flux_source` do not exist.

- Reconcilable kinds: Kustomization, HelmRelease, GitRepository, OCIRepository, Bucket,
  HelmRepository, HelmChart, ArtifactGenerator, Receiver, ImageRepository, ImagePolicy,
  ImageUpdateAutomation, FluxInstance, FluxReport, ResourceSet and ResourceSetInputProvider.
  Alert, Provider and ExternalArtifact do not support on-demand reconciliation.
- `with_source: true` applies to Kustomization and HelmRelease: the source in `sourceRef`,
  `chartRef` or `chart.spec.sourceRef` is reconciled first. For a HelmRelease with
  `spec.chart` pointing at an OCIRepository, the generated OCIRepository `<namespace>-<name>`
  is reconciled. An ExternalArtifact source is skipped, because it is generated by its producer.
- HelmRelease and ResourceSetInputProvider get a forced reconciliation.

## Server Instructions and Skills

- On initialize, the server advertises instructions tailored to the tools it registered
  (read-only or not, local or in-cluster) that tell the agent how to sequence the tools.
  For agents that don't support skills, the troubleshooting rules in
  [instructions.md](https://raw.githubusercontent.com/controlplaneio-fluxcd/flux-operator/refs/heads/main/docs/mcp/instructions.md)
  can be copied into the agent's rules file.
- The server embeds the Flux agent skills (`gitops-knowledge`, `gitops-cluster-debug`,
  `gitops-repo-audit`) from the `fluxcd/agent-skills` release vendored at Flux Operator release
  time, and serves
  every file as an MCP resource at `skill://<skill-name>/<file-path>` (e.g.
  `skill://gitops-cluster-debug/SKILL.md`). It implements the MCP Skills extension
  (`io.modelcontextprotocol/skills`: `skills/list`, `skills/get`, `resources/directory/read`).
  The served skills only change when the server is upgraded; install newer skills locally with
  `flux-operator skills install ghcr.io/fluxcd/agent-skills --agent claude-code`.

## Using the Tools

Don't guess apiVersions: `get_flux_instance` reports the Flux CRD apiVersions, and
`get_kubernetes_api_versions` covers any other kind. Don't change the cluster unless the user
asks: Flux reverts manual changes to fields it manages, so the durable fix belongs in Git.

Common operations:

- **Sync now after a Git push**: `reconcile_flux_resource` with the Kustomization or
  HelmRelease and `with_source: true`, then check `Ready` and `lastAppliedRevision` with
  `get_kubernetes_resources`. To reconcile a chain in order, read `dependsOn` and reconcile
  from the dependencies up, verifying `Ready` after each.
- **Pause and resume**: `suspend_flux_reconciliation` before a manual intervention,
  `resume_flux_reconciliation` afterwards (the resource is reconciled on resume).
- **Preview a GitOps change before committing**: build the manifests locally
  (`kustomize build <path> --load-restrictor=LoadRestrictionsNone`,
  `flux-operator build resourceset`, `helm template`) and pass the complete
  output to `diff_kubernetes_manifest` with the owner reference or the new `flux_object`.
  Objects in the owner's inventory missing from the manifest are reported as `delete`.
- **Ad-hoc change**: validate field names against the field indexes in `assets/schemas/`,
  preview with `diff_kubernetes_manifest`, then `apply_kubernetes_manifest`
  (`overwrite: true` for Flux-managed objects). Use `patch_kubernetes_resource` with
  `dry_run: true` first for in-place edits such as a rollout restart annotation or scaling.
- **Bootstrap a cluster**: `install_flux_instance` with the URL of a FluxInstance manifest.
- **Compare clusters**: for each context, `set_kubeconfig_context`, `get_flux_instance`, then
  get the same resources (and the ConfigMaps/Secrets in `valuesFrom`/`substituteFrom`);
  compare `spec` (desired state) first, then `status`.

The `gitops-cluster-debug` skill has the full troubleshooting workflows (HelmRelease,
Kustomization, ResourceSet, sources, image automation, notifications, workloads).

Docs: [install](https://fluxoperator.dev/docs/mcp/install/) |
[config](https://fluxoperator.dev/docs/mcp/config/) |
[tools](https://fluxoperator.dev/docs/mcp/tools/) |
[skills](https://fluxoperator.dev/docs/mcp/skills/)
