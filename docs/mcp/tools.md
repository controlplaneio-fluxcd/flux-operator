---
title: Flux MCP Server Tools
description: MCP tools for interacting with Kubernetes clusters managed by FluxCD
---

# Flux MCP Server Tools

The Flux Model Context Protocol (MCP) Server provides a comprehensive set of tools
that enable AI assistants to interact with Kubernetes clusters managed by
[Flux Operator](https://github.com/controlplaneio-fluxcd/flux-operator).

## Reporting Tools

These tools gather information from the cluster without making any changes to the system state.

### get_flux_instance

Retrieves detailed information about the Flux installation.

**Parameters:** None

**Output:**

The tool returns comprehensive details about the Flux instance configuration, including
the distribution version information, component status and health, cluster sync statistics.
The tool skips kinds the cluster does not serve. If listing one kind is forbidden, it returns the
other kind's YAML followed by a `# <Kind>: list forbidden` line, or the forbidden error if there is
no YAML to return. Other list failures return an error with the cause. If neither a FluxInstance nor
a FluxReport is listed and neither list is forbidden, the tool returns `No Flux instance found` as a
normal result.

### get_kubernetes_resources

Retrieves Kubernetes resources from the cluster, including Flux custom resources, their status, and associated events.

**Parameters:**

- `apiVersion` (required): The API version of the resource(s)
- `kind` (required): The kind of the resource(s)
- `name` (optional): The name of a specific resource
- `namespace` (optional): The namespace to query
- `selector` (optional): Label selector in the format `key1=value1,key2=value2`
- `limit` (optional): Maximum number of resources to return
- `fields` (optional): List of kubectl JSONPath expressions to include in the result, e.g. `spec.chart.spec.version`, `status.conditions[?(@.type=="Ready")].message` or `status.inventory`

**Output:**

Returns the requested resources in YAML format, including:
- Resource specifications
- Status conditions
- Related events (`status.events`)
- HelmRelease inventory (`status.inventory`)
- Metadata including Flux source references

When nothing matches, the tool returns `No resources found` as a normal result. If the list fails because
access is forbidden, the kind is not served, or the request times out, the tool returns an error with the cause.

When `fields` is set, each resource is reduced to its `apiVersion`, `kind`, `metadata.name`
and `metadata.namespace`, along with the values selected by the expressions. For example, the fields
`["spec.chart.spec.version", "status.conditions[?(@.type==\"Ready\")].message"]` return:

```yaml
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: podinfo
  namespace: apps
spec.chart.spec.version: 6.x
status.conditions[?(@.type=="Ready")].message: Helm upgrade succeeded for release apps/podinfo.v3 with chart podinfo@6.9.0
```

Use `fields` to reduce the size of the result when
listing many resources or when only a few fields are relevant.

The managed fields are omitted unless selected, e.g. `metadata.managedFields[*].manager`.

### trace_kubernetes_resource

Traces a Kubernetes resource up the GitOps delivery pipeline to the Flux objects managing it
and their source. Starting from any object (a Pod, a workload, or a Flux resource), the tool
walks the owner references and the Flux ownership labels through the managing Kustomization,
HelmRelease, ResourceSet or FluxInstance chain.

**Parameters:**

- `apiVersion` (required): The API version of the resource
- `kind` (required): The kind of the resource
- `name` (required): The name of the resource
- `namespace` (optional): The namespace of the resource, omitted for cluster-scoped resources

**Output:**

Returns YAML with the traced object, the recursive `managedBy` chain of the Flux objects
managing it, and the `source` feeding the delivery pipeline. Each object reports:

- `object`: the identity rendered as `Kind/namespace/name`
- `status`: the Ready condition reason for Flux objects, or the computed status for other kinds
- `message`: the status description, set only when the object is not ready
- `suspended`: set when the reconciliation of a Flux object is paused
- `lastAppliedRevision`: the revision applied by a Flux applier
- `url` and `revision`: the address and artifact revision of a Flux source

For example, tracing an app pod delivered from a generated artifact returns:

```yaml
object: Pod/apps-staging/backend-fd698b8c7-ghzxl
managedBy:
  object: Deployment/apps-staging/backend
  status: Current
  managedBy:
    object: Kustomization/apps-staging/backend
    status: ReconciliationSucceeded
    lastAppliedRevision: latest@sha256:4d91c1ed
    managedBy:
      object: ResourceSet/apps-staging/backend
      status: ReconciliationSucceeded
      lastAppliedRevision: sha256:349e3479
      managedBy:
        object: Kustomization/flux-system/apps-staging-reconcilers
        status: ReconciliationSucceeded
        lastAppliedRevision: dev@sha256:61df7bcc
        managedBy:
          object: Kustomization/flux-system/flux-system
          status: ReconciliationSucceeded
          lastAppliedRevision: dev@sha256:61df7bcc
          managedBy:
            object: FluxInstance/flux-system/flux
            status: ReconciliationSucceeded
            lastAppliedRevision: v2.9.4@sha256:9b886517
source:
  resolvedFor: Kustomization/apps-staging/backend
  object: ExternalArtifact/flux-system/backend-staging
  status: Succeeded
  url: http://source-watcher.flux-system/backend-staging.tar.gz
  revision: latest@sha256:4d91c1ed
  producedBy:
    object: ArtifactGenerator/flux-system/apps
    status: Succeeded
    builtFrom:
      - object: OCIRepository/flux-system/flux-system
        status: Succeeded
        url: oci://flux-registry:5000/flux-cluster
        revision: dev@sha256:61df7bcc
```

When no Flux ownership labels are found, the result reports `unmanaged: true`.

### list_flux_artifact_files

Lists the files and directories in the artifact of a Flux source, or of the source a
Kustomization or HelmRelease consumes. The three artifact tools are available **only when
the MCP server runs in-cluster**. Each call reads the source with the MCP Kubernetes
identity and downloads its current `status.artifact.url` over plain HTTP. HTTPS and
mTLS-only artifact servers are not supported. The archive is unpacked in memory;
downloads are limited to 50 MiB and uncompressed archives to 100 MiB. At most two
artifact tool calls run at once; others wait for a free slot within the server timeout.

- `kind`, `namespace`, `name` (required for the three tools): identify a GitRepository,
  OCIRepository, Bucket, HelmChart, ExternalArtifact, Kustomization or HelmRelease.
  Kinds are case-insensitive. For a HelmRepository, request the HelmChart or HelmRelease.
- `path`: directory relative to the archive root. Defaults to the Kustomization's
  `spec.path`, otherwise the root. Set `path: .` to list the root explicitly.
- `recursive`: list every file below `path`. Defaults to false, listing immediate
  children with directories first and a descendant file count for each directory.
- `pattern`: doublestar glob relative to `path`, e.g. `*.yaml`. Use `recursive: true`
  for patterns containing `/` or `**`, such as `**/values*.yaml`.
- `limit`: 1–500 entries, default 100. `entriesTotal` counts all matches before the limit.

The YAML result identifies the consumer (if any), the resolved source and the artifact
revision, followed by the listing. Kustomizations resolve through `spec.sourceRef`;
HelmReleases resolve through `spec.chartRef` or their generated chart in `status.helmChart`.
OCI sources report their origin metadata. HelmChart and ExternalArtifact sources report
their upstreams when available.

The three tools require the MCP Kubernetes identity to hold the `download` custom verb on the
resolved source object, in addition to `get`. The check is a `SelfSubjectAccessReview`,
the same action verb used by the Web UI artifact download. The `flux-operator-mcp` Helm
chart deploys a dedicated service account and binds it to `cluster-admin` by default
(`rbac.create: true`); deployments that use a restricted service account or impersonation
must grant `download` on the Flux source kinds.

### read_flux_artifact_files

Reads or searches files in the same in-cluster, plain-HTTP artifacts.
Provide `kind`, `namespace` and `name` as above, plus:

- `paths`: file paths or doublestar globs relative to the artifact root, even for a
  Kustomization. Required unless `grep` is set; at most 100. A path that is the exact
  name of a file selects that file, even when it has glob characters.
- `start_line`, `end_line`: inclusive, 1-based range to return, or to search with `grep`.
  Requires a single file path, not a glob. An omitted bound defaults to the first or
  last line.
- `grep`: case-insensitive RE2 expression matched line by line. Without `paths`, searches
  every text file. `context` sets surrounding lines (0–20, default 2).
- `count`: with `grep`, return the number of matching lines per file instead of the
  lines. Cannot be combined with `context`; `max_bytes` is ignored.
- `max_bytes`: content bytes per file (1–32768, default 32768). The response is limited
  to about 32768 bytes of content and file entries; the first file is cut to fit, and the
  files after it that do not fit are left out. `omitted` lists the first 100 files left
  out, and `omittedTotal` counts them all when there are more.

Whole files return `content` with CRLF normalized to LF. Line ranges (`excerpt`) and
search results (`matches`) prefix each line with its number and `:` or `-` (context),
then a tab. `--` separates match groups. Binary files and symlinks return metadata only.

A truncated file reports `lastLine`, and `nextStartLine` when more is left: repeat the
call on that path alone with `start_line: nextStartLine`, also for a search. Continued
calls belong together only while `source.object`, `artifact.revision` and
`artifact.digest` are unchanged. A line too long for one response is returned cut.

A search reports `matchLines` for each file and for the whole result, omitted files
included, counted over the searched range whether or not the text was cut. A continued
call counts from its `start_line`, so its `matchLines` is not added to the first. A
truncated file also reports `matchLinesReturned`, the matching lines returned in full.

Search the `omitted` files by passing their paths. When `omittedTotal` exceeds the paths
listed, narrow `paths`.

`unmatched` reports missing selectors, with suggested paths for the first five.

### query_flux_artifact_csv

Filters, groups, counts and sorts the rows of CSV files in the same in-cluster, plain-HTTP
artifacts. Provide `kind`, `namespace` and `name` as above, plus:

- `paths` (required): CSV file paths or doublestar globs relative to the artifact root, at
  most 100. All selected files must have the same header line: the same names in the same order.
- `where`: up to 20 conditions that a row must all meet. Each has a `column`, an `op` and a
  `value`, or `values` (at most 1000) for any of them with `=` and none of them with `!=`.
- `columns`: columns to return, in this order. Defaults to all the columns of the header.
  Cannot be combined with `group_by` or `aggregates`.
- `group_by`: up to 10 columns that define a group. Returns one row per group, with a `count` column.
- `aggregates`: up to 10 more columns per group, each with an `op` (`count_distinct`, `sum`,
  `min` or `max`) and a `column`, named `<op>_<column>`. Without `group_by`, all the rows
  that meet `where` are one group.
- `order_by`: up to 5 columns of the answer, each with a `column` and an optional `desc`.
  Defaults to file and line order, or to the `group_by` values compared as text.
- `limit`: 1–500 rows, default 50.
- `offset`: rows to skip, 0–10000, default 0.

Every row has an extra column `_file`, the path of its file. It can be used in `where` and
`aggregates`, and is returned only when `columns` or `group_by` name it.

The operators of `where`:

- `=`, `!=`: compare as text. The `value` can be empty.
- `<`, `<=`, `>`, `>=`: compare as numbers when `value` is a number, and then match only
  numeric cells; otherwise as text. They never match an empty cell.
- `matches`, `not matches`: case-insensitive RE2 expression, matched anywhere in the cell.

A number is an optional `-`, digits, and an optional `.` followed by digits. `order_by`, `min`
and `max` compare a column as numbers when all its cells that are not empty are numbers, and
as text otherwise; only the rows that meet `where` count. Empty cells sort last in both
directions. `sum` adds the cells that are numbers, with the decimals of the most precise one,
`min` and `max` skip empty cells, and `count_distinct` counts empty as a value.

For example, the packages with the most critical and high findings that have a fix:

```yaml
kind: ExternalArtifact
name: scan-report
namespace: apps
paths: ["images/**/*.csv"]
where:
  - {column: severity, op: "=", values: [critical, high]}
  - {column: state, op: "=", value: fixed}
group_by: [package, fix]
aggregates:
  - {op: count_distinct, column: id}
order_by:
  - {column: count, desc: true}
limit: 2
```

The answer, after the `source` and `artifact` metadata:

```yaml
filesQueried: 12
rowsScanned: 4210
rowsMatched: 936
rowsTotal: 318
truncated: true
nextOffset: 2
rows: |
  package,fix,count,count_distinct_id
  libexample,2.4.1,72,36
  example-tls,3.0.9,45,15
```

`rowsMatched` counts the rows that meet `where`, and `rowsTotal` the rows or groups before
`limit` and `offset`. The `rows` block is limited to 32768 bytes and ends at a whole row.
When `truncated`, repeat the call with `offset: nextOffset`. Pages belong together only while
`source.object`, `artifact.revision` and `artifact.digest` are unchanged. `nextOffset` is left
out past 10000: add conditions to reach the remaining rows.

A call fails when a selected file is empty, binary, a symlink or not valid CSV, when a record
has more than 100000 cells, or more or fewer than the header, and past 100000 groups, 1000000
distinct values or 64 MiB of rows kept for `order_by` without groups. `unmatched` reports
missing selectors as in `read_flux_artifact_files`.

### get_kubernetes_logs

Retrieves timestamped logs for workloads, allowing AI Agents to analyze
application behavior and troubleshoot issues.

**Parameters:**

- `kind` (optional): Resource kind. Supported values are `Pod` (the default), `Deployment`,
  `StatefulSet`, `DaemonSet`, `CronJob`, and `Job` (case-insensitive).
- `name` (required): The name of the pod or workload.
- `namespace` (required): The namespace of the pod or workload.
- `container` (optional): A regular container name. When omitted, logs are read from all
  `spec.containers`; init and ephemeral containers are excluded.
- `since` (optional): Only return log entries newer than this Go duration, such as `10m` or `1h`.
- `grep` (optional): Case-insensitive RE2 expression that keeps the log entries whose line matches.
- `limit` (optional): Maximum number of merged log entries to return (default: 100).
- `previous` (optional): Read logs from previously terminated container instances (default: false).

For workloads, the tool resolves owned pods and orders them newest-first.
When multiple pods and containers are selected, log lines use
the `<pod> <container> <timestamp> <message>` format.

**Output:**

Returns YAML with `kind`, `name`, `namespace`, selected `pods`, de-duplicated `containers`,
`podsTotal` (matches before the pod cap), `podsStreamed` (pods with a successful stream), `tagged`,
`truncated`, and the merged `logs` payload. `truncated` is set when the pod or stream cap dropped
targets and, with `grep`, when more entries matched than `limit` or when the byte cap dropped
older lines before the filter ran, so earlier matches may exist.

For example, `kind: Deployment`, `name: backend`, `namespace: apps-staging` and `limit: 4` return:

```yaml
kind: Deployment
name: backend
namespace: apps-staging
pods:
- backend-567b7494c-ddddm
- backend-567b7494c-2vxhm
containers:
- podinfod
podsTotal: 2
podsStreamed: 2
tagged: true
truncated: false
logs: |
  backend-567b7494c-2vxhm 2026-08-28T15:35:51Z {"level":"info","ts":"2026-08-28T15:35:51.199Z","caller":"podinfo/main.go:170","msg":"Starting podinfo","version":"6.14.0","revision":"a30fa3224289a3f3e413157104dee8844e329926","port":"9898"}
  backend-567b7494c-2vxhm 2026-08-28T15:35:51Z {"level":"info","ts":"2026-08-28T15:35:51.199Z","caller":"http/server.go:273","msg":"Starting HTTP Server.","addr":":9898"}
  backend-567b7494c-ddddm 2026-08-28T15:36:05Z {"level":"info","ts":"2026-08-28T15:36:05.911Z","caller":"podinfo/main.go:170","msg":"Starting podinfo","version":"6.14.0","revision":"a30fa3224289a3f3e413157104dee8844e329926","port":"9898"}
  backend-567b7494c-ddddm 2026-08-28T15:36:05Z {"level":"info","ts":"2026-08-28T15:36:05.911Z","caller":"http/server.go:273","msg":"Starting HTTP Server.","addr":":9898"}
```

When a single container has no output, `logs` contains `no logs found for container <name>`.

When a workload has no pods, `logs` contains `no pods found for <kind> <namespace>/<name>` and
`podsTotal` is `0`.

When `since` or `grep` leave no entries, `logs` describes the filters, for example
`no log entries newer than 10m0s matching the grep expression`.

### get_kubernetes_events

Retrieves Kubernetes events for workloads and other Kubernetes objects, including Pods,
Deployments, PersistentVolumeClaims, Nodes, and Flux resources. For a `Deployment`, `StatefulSet`,
`DaemonSet`, `CronJob` or `Job`, the events of the workload, of the ReplicaSets or Jobs it owns,
and of its newest 10 pods are returned together.

**Parameters:**

- `apiVersion` (optional): Exact API version of the involved object, such as `v1`, `apps/v1`,
  or `helm.toolkit.fluxcd.io/v2`.
- `kind` (optional): Exact, case-sensitive kind of the involved object. Workload kinds are
  resolved to their owned objects when `name` and `namespace` are set.
- `name` (optional): Exact name of the involved object.
- `namespace` (optional): Namespace of the involved objects. When omitted, events are listed
  across all namespaces.
- `type` (optional): Event type, either `Normal` or `Warning`.
- `since` (optional): Only return events newer than this Go duration, such as `10m` or `1h`.
- `grep` (optional): Case-insensitive RE2 expression matched against the event reason, message,
  and involved object rendered as `Kind/namespace/name` (`Kind/name` when cluster-scoped).
- `limit` (optional): Maximum number of events to return after filtering and sorting
  (default: 100).

**Output:**

Returns events newest-first in YAML, with the matched total before the requested limit and a
`truncated` indicator when the limit drops entries, when the pod cap drops workload pods, or when
more than 5,000 events matched the selectors; the cap inspects the first 5,000 in API order, so
narrow the request with `namespace`, `kind` or `type` when `truncated` is set. The `events`
value contains one event per line with space-separated `<time> <type> <reason> <object> [x<count>]
<message>` columns. The object is rendered as `Kind/namespace/name`, or `Kind/name` for a
cluster-scoped object, and the count is omitted when it is one.

For example, `namespace: kube-system`, `kind: Pod`, `type: Warning`, `since: 1h` and `limit: 3` return:

```yaml
namespace: kube-system
total: 6
truncated: true
events: |
  2026-08-28T15:32:21Z Warning Unhealthy Pod/kube-system/coredns-589f44dc88-244lp Readiness probe failed: Get "http://10.244.0.4:8181/ready": dial tcp 10.244.0.4:8181: connect: connection refused
  2026-08-28T15:32:21Z Warning Unhealthy Pod/kube-system/coredns-589f44dc88-km8w5 Readiness probe failed: Get "http://10.244.0.2:8181/ready": dial tcp 10.244.0.2:8181: connect: connection refused
  2026-08-28T15:32:09Z Warning FailedScheduling Pod/kube-system/coredns-589f44dc88-244lp 0/1 nodes are available: 1 node(s) had untolerated taint(s). no new claims to deallocate, preemption: 0/1 nodes are available: 1 Preemption is not helpful for scheduling.
```

When no events match, the tool returns `No events found` as a normal text result, unless the
cap was reached, in which case the YAML result is returned with `truncated: true`.

### get_kubernetes_metrics

Retrieves CPU and Memory usage for Kubernetes pods, allowing AI assistants to monitor resource consumption and performance.
This tool depends on the Kubernetes metrics-server being installed in the cluster.

**Parameters:**

- `pod_name` (optional): The name of the pod, when not specified all pods are selected.
- `pod_namespace` (required): The namespace of the pods.
- `pod_selector` (optional): Label selector in the format `key1=value1,key2=value2`. Only filters pods when `pod_name` is omitted.
- `limit` (optional): Maximum number of pods to read (default: 100). Ignored when `pod_name` is set.

**Output:**

Returns the metrics for the specified pods, including CPU and Memory for each container, in YAML format.

### get_kubernetes_api_versions

Returns the last stored API version for each CRD kind on the cluster.

**Parameters:** None

**Output:**

Returns one YAML document per CRD with its group, kind and the last entry in `status.storedVersions`.

## Multi-Cluster Tools

These tools facilitate interaction with multiple Kubernetes clusters, enabling cross-cluster comparisons and operations.

### get_kubeconfig_contexts

Retrieves the available Kubernetes cluster contexts from the kubeconfig.

**Parameters:** None

**Output:**

List of available Kubernetes contexts with their associated cluster name.

### set_kubeconfig_context

Switches the current session to use a specific Kubernetes cluster context, without modifying the kubeconfig file.

**Parameters:**

- `name` (required): The name of the context to set

**Output:**

Confirmation message indicating the context has been switched.

## Reconciliation Tool

This tool triggers the reconciliation of Flux resources, causing Flux to synchronize the desired state with the current state.

### reconcile_flux_resource

Triggers an on-demand reconciliation of a Flux resource and can optionally reconcile its source first.

**Parameters:**

- `apiVersion` (optional): The API version of the Flux resource, resolved from the kind when omitted
- `kind` (required): The kind of the Flux resource
- `name` (required): The name of the Flux resource
- `namespace` (required): The namespace of the Flux resource
- `with_source` (optional): Reconcile the source in `spec.chartRef`, `spec.sourceRef` or `spec.chart.spec.sourceRef` first, if present (default: false). ExternalArtifact sources are skipped. For a HelmRelease with `spec.chart.kind: OCIRepository`, reconcile the generated OCIRepository named `<namespace>-<name>` if it exists.

Note that HelmRelease and ResourceSetInputProvider receive a forced reconciliation.

**Output:**

Confirmation that reconciliation was triggered, whether a referenced source was reconciled or skipped,
and instructions for verifying the reconciliation status.

## Suspend/Resume Tools

These tools allow for pausing and resuming the reconciliation of Flux resources.

### suspend_flux_reconciliation

Suspends the reconciliation of a Flux resource.

**Parameters:**

- `apiVersion` (optional): The API version of the Flux resource, resolved from the kind when omitted
- `kind` (required): The kind of the resource
- `name` (required): The name of the resource
- `namespace` (required): The namespace of the resource

**Output:**

Confirmation message indicating the resource has been suspended.

### resume_flux_reconciliation

Resumes the reconciliation of a previously suspended Flux resource.

**Parameters:**

- `apiVersion` (optional): The API version of the Flux resource, resolved from the kind when omitted
- `kind` (required): The kind of the resource
- `name` (required): The name of the resource
- `namespace` (required): The namespace of the resource

**Output:**

Confirmation message indicating the resource has been resumed.

## Diff Tool

This tool previews Kubernetes changes without mutating the cluster.

### diff_kubernetes_manifest

Diffs a multi-document YAML manifest against the cluster using server-side apply dry-run with
the Flux controller's field manager. Use it to preview a direct apply or the effect of a GitOps
commit before pushing it to the repo. The owner transforms are applied before the dry-run:
Kustomization build options and `postBuild` substitutions, ResourceSet `copyFrom`, HelmRelease
`postRenderers` and release metadata, and the `commonMetadata` and owner labels of all kinds.

**Parameters:**

When `yaml_path` is advertised, exactly one of `yaml_content` or `yaml_path` must be specified;
otherwise, `yaml_content` must be specified.

- `yaml_content` (required unless `yaml_path` is used): The complete multi-document YAML build output to diff
- `yaml_path` (optional): The absolute path to a local multi-document YAML build output file;
  mutually exclusive with `yaml_content`, advertised only when the server runs locally over the
  `stdio` transport, with a 64 MiB file size limit
- `flux_object` (optional): The YAML definition of the Kustomization, ResourceSet, or HelmRelease
  that applies the manifest, as it will exist after the change
- `owner_kind`, `owner_name`, `owner_namespace` (optional): A reference to an existing owner;
  all three parameters must be specified together

**Output:**

Each manifest object is reported as `create`, `recreate`, `update`, `unchanged`, `skipped`, or
`error`; inventory objects absent from the manifest are reported as `delete`. Updates include an
RFC 6902 JSON patch in YAML form, with Secret values masked. The final summary line counts every
state. For example:

```text
Diff for Kustomization/apps-staging/backend (field manager: kustomize-controller, prune: enabled)

ConfigMap/apps-staging/backend-7f2k9c4mbt create
Deployment/apps-staging/backend update
- op: replace
  path: /spec/template/spec/containers/0/envFrom/0/configMapRef/name
  value: backend-7f2k9c4mbt
Service/apps-staging/backend unchanged

Not in the manifest (pruned if the manifest is complete):
ConfigMap/apps-staging/backend-m759gh88kd delete

Summary: 1 create, 1 update, 1 unchanged, 1 delete
```

**Limitations:**

- Owners targeting remote clusters are not supported.
- Kustomization `spec.components` is not applied.
- ResourceSet `checksumFrom` and `convertKubeConfigFrom` are not resolved.
- SOPS-encrypted objects are compared by key set only.
- Kustomization `namePrefix` and `nameSuffix` are added to the names in the build output, while
  kustomize-controller replaces the ones set in the source `kustomization.yaml`; when both are set,
  the diff reports different names than the cluster.
- Kustomization `buildMetadata` is not applied; the labels and annotations it adds are ignored.
- Managed-fields cleanup is not simulated.

## Apply Tool

This tool allows creating or updating Kubernetes resources in the cluster.
If the resources already exist and are managed by Flux, the tool will error out unless
explicitly told to overwrite them.

### apply_kubernetes_manifest

Applies a YAML manifest on the cluster using Kubernetes server-side apply.

**Parameters:**

- `yaml_content` (required): The multi-doc YAML content
- `overwrite` (optional): Whether to overwrite resources managed by Flux (default: false)

**Output:**

The list of applied resources in the format `kind/namespace/name [created|updated|unchanged]`.

## Patch Tool

This tool changes fields of an existing Kubernetes resource in place.

### patch_kubernetes_resource

Patches a resource with a merge, JSON, or strategic merge patch.

**Parameters:**

- `apiVersion` (required): The API version of the resource
- `kind` (required): The kind of the resource
- `name` (required): The name of the resource
- `namespace` (optional): The namespace; omit for cluster-scoped resources
- `patch` (required): The patch body as a YAML or JSON string
- `type` (optional): `merge` (RFC 7386, default), `json` (RFC 6902 operation list), or `strategic` (built-in kinds only)
- `subresource` (optional): `status`
- `dry_run` (optional): Preview without persisting the patch
- `overwrite` (optional): Allow patching a Flux-managed resource

**Output:**

An RFC 6902 diff in YAML form, or `unchanged` when there is no difference:

```text
Deployment/apps-staging/backend patched
- op: replace
  path: /spec/replicas
  value: 3
- op: add
  path: /metadata/annotations/example.com~1changed
  value: "true"
```

**Limitations:**

- The API server rejects strategic merge patches for custom resources.
- Only the `status` subresource is supported.
- Fields present in the Flux manifest are reverted on the next reconciliation; fields absent from it, such as a restart annotation, persist.

## Deletion Tool

This tool enables the removal of resources from your cluster.

### delete_kubernetes_resource

Deletes a Kubernetes resource from the cluster.

**Parameters:**

- `apiVersion` (required): The API version of the resource
- `kind` (required): The kind of the resource
- `name` (required): The name of the resource
- `namespace` (required for namespaced resources): The namespace of the resource

**Output:**

Confirmation message indicating the resource has been deleted.

## Install Tool

This tool enables automated installation of Flux Operator and Flux instances on Kubernetes clusters.

### install_flux_instance

Installs Flux Operator and a Flux instance on the cluster from a manifest URL.

**Parameters:**

- `instance_url` (required): The URL pointing to the Flux Instance manifest file (supports HTTPS and OCI URLs)
- `timeout` (optional): Installation timeout as a Go duration, e.g. `10m`. Defaults to `5m`; shorter durations are raised to `5m`.

**Output:**

Returns a detailed installation log including deployed resources with their change status.

**Installation Steps:**

The tool performs the following operations:

1. Downloads the Flux instance manifest from the provided URL
2. Downloads the Flux Operator manifests from the distribution artifact
3. Installs or upgrades the Flux Operator in the `flux-system` namespace
4. Installs or upgrades the Flux instance according to the manifest configuration
5. Waits for the Flux instance to become ready
6. Configures automatic updates for the Flux Operator

**Example URLs:**

- OCI Artifact: `oci://ghcr.io/org/manifests:latest#clusters/dev/flux-system/flux-instance.yaml`
- GitHub Gist: `https://gist.github.com/user/id#file-flux-instance-yaml`
- GitHub Repo: `https://github.com/org/repo/blob/main/clusters/dev/flux-system/flux-instance.yaml`
- GitLab Repo: `https://gitlab.com/org/proj/-/blob/main/clusters/dev/flux-system/flux-instance.yaml`

## Documentation Tools

These tools search and read the Flux Operator and Flux CRD documentation.

### search_flux_docs

Searches the Flux Operator and Flux CRD documentation for the most relevant sections.
Query with a few keywords naming the kind and field (e.g. `HelmRelease valuesFrom`,
`CEL expression`) rather than a full question: lexical ranking rewards rare terms, and
common words in a question dilute the results.

**Parameters:**

- `query` (required): Keywords of 2–200 characters naming the kind and field
- `path` (optional): Restrict results to a documentation page or section prefix, such as
  `/docs/crd/helmrelease` or `/docs/crd`
- `limit` (optional): Maximum number of matching sections to return, from 1–20 (default: 8)

**Output:**

The tool returns one text item per matching section in this shape:

```text
Title: HelmRelease — Writing a HelmRelease spec > Values
Path: /docs/crd/helmrelease
Anchor: #values
Lines: 458-546 of 2339
Content: <chunk markdown, ≤2,000 chars>
```

`Anchor` is omitted for sections without a heading anchor.
Long content is truncated at a line boundary and includes a `read_flux_doc` hint. If `path`
does not identify a page or section, the result lists the five closest documentation paths.
If no sections match, the result suggests changing the keywords or restricting the path.

### read_flux_doc

Reads a Flux Operator documentation page as Markdown using a path returned by `search_flux_docs`.

**Parameters:**

- `path` (required): Documentation path, such as `/docs/crd/helmrelease`; full
  `https://fluxoperator.dev` URLs, `.md` suffixes, trailing slashes and any letter case are accepted
- `heading` (optional): Heading anchor or text to read only that section; matching is case-insensitive
- `offset` (optional): 1-based starting line, ignored when `heading` is set
- `limit` (optional): Maximum lines to return, from 1–1000 (default: 400)

**Output:**

```text
Path: /docs/crd/helmrelease   Title: HelmRelease
Lines 458-546 of 2339. Next: omit heading and use offset=547.
---
<section markdown>
```

A heading slice ends before the next heading at the same or a higher level. To continue,
omit `heading` and use the next `offset`. Every response is capped at 30 KB and
reports the next offset; the final slice reports `End of document.` instead. An ambiguous heading
text match uses the first matching heading and reports the other anchors. An unknown path returns
the closest paths, while an unknown heading returns the page outline with heading text and anchors.
