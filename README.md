# Rollout Controller

A Kubernetes controller for managing application rollouts with support for health checks, gates, and bake time.

## Features

- **Health Check Integration**: Monitor application health during rollouts
- **Rollout Gates**: Control deployment progression with custom gates
- **Bake Time**: Wait for a specified duration before considering a deployment successful
- **Multiple Rollout Support**: Kustomizations can be managed by multiple rollouts using rollout-specific annotations
- **Time-Based Scheduling**: Control when deployments can occur using RolloutSchedule resources

## Multiple Rollout Support

### Kustomizations

Kustomizations can be managed by multiple rollouts simultaneously using rollout-specific annotations. Each rollout has its own annotation, preventing conflicts between different rollouts.

#### Example

```yaml
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: my-app
  annotations:
    rollout.kuberik.com/substitute.frontend_version.from: "frontend-rollout"
    rollout.kuberik.com/substitute.backend_version.from: "backend-rollout"
    rollout.kuberik.com/substitute.api_version.from: "api-rollout"
spec:
  # ... other spec fields
  postBuild:
    substitute:
      environment: production  # keeps substitution on; the rollouts add their own keys
```

In this example:
- `frontend-rollout` manages the `frontend_version` substitute
- `backend-rollout` manages the `backend_version` substitute
- `api-rollout` manages the `api_version` substitute

Each rollout writes only its own variable, with server-side apply under its own field manager
(`rollout-controller/<namespace>/<rollout>`) and without forcing ownership. Do not set these variables in the
Kustomization you commit; give the manifests a default instead (`${frontend_version:=1.0.0}`). If another field
manager (for example kustomize-controller applying the Kustomization from Git) owns a variable the rollout writes,
the deploy writes nothing and the Rollout reports `Ready=False` with reason `KustomizationFieldConflict`.
The message names the variable and the other manager, for example:

```
Kustomization default/my-app: spec.postBuild.substitute.frontend_version is also set by "kustomize-controller". kuberik does not take over fields another tool sets; stop "kustomize-controller" from setting spec.postBuild.substitute.frontend_version and the deploy continues (kuberik retries every minute).
```

Variables written by the shared `rollout-controller` field manager of earlier versions are taken over on the next deploy.

### OCIRepositories

An OCIRepository names the one rollout that sets its tag with the `rollout.kuberik.com/rollout` annotation.

The rollout writes only `spec.ref.tag`, with server-side apply under its own field manager
(`rollout-controller/<namespace>/<rollout>`) and without forcing ownership. Every other `spec.ref` field (such as `semver`
or `digest`) stays yours. Do not set `spec.ref.tag` in the OCIRepository you commit. If another field manager (for example
Flux applying the OCIRepository from Git) owns it, the deploy writes nothing and the Rollout reports `Ready=False` with
reason `OCIRepositoryFieldConflict` and the same kind of message, naming `spec.ref.tag` and the other manager. A tag written by the shared `rollout-controller` field manager of earlier versions is
taken over on the next deploy.

#### Example

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata:
  name: my-image-repo
  annotations:
    rollout.kuberik.com/rollout: "my-app-rollout"
spec:
  # ... other spec fields
  # no spec.ref.tag here: the rollout writes it
```

### Annotation Format

- **Kustomizations**: `rollout.kuberik.com/substitute.<variable>.from: <rollout-name>`
- **OCIRepositories**: `rollout.kuberik.com/rollout`

Several rollouts can each write their own substitute in one Kustomization, while an OCIRepository's tag is written by the one rollout its annotation names.

## Approval gates

Approvals are RolloutApproval objects, and an ApprovalPolicy owns the gate. To move from the old ownerless manual-approval gates, follow [docs/migrate-approval-gates.md](docs/migrate-approval-gates.md).

## Cooldown

A `CooldownPolicy` (namespaced) or `ClusterCooldownPolicy` (cluster scope, plus `namespaceSelector`) holds a new release until it has existed for `minAge`, so problems other people find in it surface before you take it. It is the release's age in the world before you deploy it; bake time is how long it runs healthy in your environment after.

```yaml
apiVersion: kuberik.com/v1alpha1
kind: CooldownPolicy
metadata:
  name: upstream-week
  namespace: kuberik-system
spec:
  rolloutSelector:
    matchLabels:
      kuberik.com/group: kuberik
  minAge: 168h
```

The policy writes one plain RolloutGate per selected Rollout, named `cooldown-<policy>-<rollout>-<hash>` (`cluster-cooldown-...` for the cluster kind). Its `allowedVersions` lists every release newer than the deployed one that is old enough, so the Rollout deploys the newest of them and a young release never blocks an older one that is ready. The controller writes the hold reason into the gate's `gate.kuberik.com/description` annotation: while releases are held it names the newest one and when it opens ("0.10.2 is 1 day old; cooldown needs 7 days (opens Dec 29 08:01 UTC)"); when nothing is held it is the policy's own `gate.kuberik.com/description` annotation if set, else "Holds new releases until they are 7 days old.". `gate.kuberik.com/pretty-name` on the policy sets the gate's name and defaults to "Cooldown". The policy re-reconciles when the earliest held release opens. A rollback is never held, and the first deploy of a Rollout with no history is never held.

A release's age starts at its `created` if it was in the ReleaseSource's first listing (`preexisting` in the ReleaseSlice), else at the later of `created` and when the catalogue first saw it, so a publisher cannot backdate a new release. When several policies select a Rollout the strictest decides.

To skip cooldown for one release, bypass only its gate: `rollout.kuberik.com/bypass-gates: <tag>` with `rollout.kuberik.com/bypass-gates-only: <gate name>`. While a policy selects a Rollout that has history but has not written its gate yet, automatic deploys wait with `GatesPassing=False`, reason `GatePending`. If the ReleaseSource cannot be read, the gate keeps its last list and the policy reports `Ready=False`, reason `CatalogueUnavailable`.

## HealthCheck observations (for provider authors)

A provider that writes a `HealthCheck` may also publish typed facts in `status.observations`, most important first. Consumers such as the dashboard choose how to draw a failure from the first observation's `kind`, so they do not need to know the provider. The field is optional; `status.message` stays the human sentence. The controller does not act on observations, but when a rollout records a failed health check in its history it copies the check's observations as they were at that moment (`FailedHealthCheck.observations`), so the figure survives the check recovering.

| kind | uses | drawn as |
|---|---|---|
| `Threshold` | `value`, `limit`, `direction` (`Above` is bad when value > limit, `Below` when value < limit) | figure against a budget |
| `Ratio` | `value`, `total` | "5 of 6" |
| `Count` | `value` | "3" |
| `State` | none (name and `healthy` only) | label |

`value`, `limit` and `total` are decimal strings (`"0.082"`), validated by the CRD. Optional on every kind: `unit` (`Percent` for a 0..1 ratio, `Milliseconds`, `Seconds`, `Count`, or free text), `window` (`"5m"`), `healthy` (whether this observation alone is within bounds), `observedTime`. At most 16 observations.

```yaml
status:
  status: Unhealthy
  message: error rate above budget
  observations:
    # Threshold: error rate 8.2% against a 1% budget
    - {name: error rate, kind: Threshold, value: "0.082", limit: "0.01", direction: Above, unit: Percent, window: 5m, healthy: false}
    # Ratio: 5 of 6 prod regions healthy
    - {name: prod regions, kind: Ratio, value: "5", total: "6", healthy: false}
    # Count: open incidents
    - {name: open incidents, kind: Count, value: "3", unit: Count, healthy: false}
    # State: no number
    - {name: monitor, kind: State, healthy: false}
```

## Time-Based Scheduling

RolloutSchedule and ClusterRolloutSchedule resources enable time-based control over when rollouts can be deployed. Schedules automatically manage RolloutGate resources based on time windows, days of the week, and date ranges.

### Key Concepts

**Schedule Types:**
- **RolloutSchedule**: Namespaced resource that applies to rollouts in the same namespace
- **ClusterRolloutSchedule**: Cluster-scoped resource that can apply across multiple namespaces

**Actions:**
- **Allow**: Deployments are permitted during the schedule window, blocked outside it
- **Deny**: Deployments are blocked during the schedule window, permitted outside it

**Rules:**
Multiple rules can be defined in a schedule. The schedule is active if **ANY rule matches** (OR logic).

Each rule can specify:
- **timeRange**: Specific hours in HH:MM format (24-hour)
- **daysOfWeek**: List of days (Monday, Tuesday, Wednesday, Thursday, Friday, Saturday, Sunday)
- **dateRange**: Specific date range in YYYY-MM-DD format
- **timezone**: IANA timezone format (e.g., "America/New_York", "Europe/London")

### How It Works

1. The schedule controller evaluates time-based rules using the specified timezone
2. For each rollout matching the `rolloutSelector`, a RolloutGate is created/updated
3. The gate's `passing` status is set based on schedule evaluation:
   - **Action: "Allow"** → `passing = active` (allows rollouts when active)
   - **Action: "Deny"** → `passing = !active` (blocks rollouts when active)
4. The rollout controller respects gates when deciding whether to deploy new versions

### RolloutSchedule Example: Business Hours Only

Allow deployments only during weekday business hours:

```yaml
apiVersion: kuberik.com/v1alpha1
kind: RolloutSchedule
metadata:
  name: business-hours-allow
  namespace: default
spec:
  rolloutSelector:
    matchLabels:
      schedule: business-hours
  rules:
    - name: "weekday-business-hours"
      timeRange:
        start: "09:00"
        end: "17:00"
      daysOfWeek:
        - Monday
        - Tuesday
        - Wednesday
        - Thursday
        - Friday
  timezone: "America/New_York"
  action: Allow  # Only allow rollouts during business hours
```

Label your rollout to apply this schedule:

```yaml
apiVersion: kuberik.com/v1alpha1
kind: Rollout
metadata:
  name: my-app-rollout
  labels:
    schedule: business-hours
spec:
  # ... rollout spec
```

### ClusterRolloutSchedule Example: Block Peak Hours

Prevent deployments during peak traffic hours across production namespaces:

```yaml
apiVersion: kuberik.com/v1alpha1
kind: ClusterRolloutSchedule
metadata:
  name: production-peak-hours-deny
spec:
  rolloutSelector:
    matchLabels:
      tier: frontend
  namespaceSelector:
    matchLabels:
      environment: production
  rules:
    - name: "weekday-peak-hours"
      timeRange:
        start: "09:00"
        end: "17:00"
      daysOfWeek:
        - Monday
        - Tuesday
        - Wednesday
        - Thursday
        - Friday
    - name: "saturday-morning"
      timeRange:
        start: "09:00"
        end: "12:00"
      daysOfWeek:
        - Saturday
  timezone: "America/New_York"
  action: Deny  # Block rollouts during peak hours
```

### Common Use Cases

#### Maintenance Windows

Allow deployments only during scheduled maintenance windows:

```yaml
apiVersion: kuberik.com/v1alpha1
kind: RolloutSchedule
metadata:
  name: maintenance-window
  namespace: production
spec:
  rolloutSelector:
    matchLabels:
      maintenance: "true"
  rules:
    - name: "sunday-early-morning"
      timeRange:
        start: "02:00"
        end: "06:00"
      daysOfWeek:
        - Sunday
  timezone: "UTC"
  action: Allow
```

#### Holiday Deployment Freeze

Block all deployments during holiday periods:

```yaml
apiVersion: kuberik.com/v1alpha1
kind: ClusterRolloutSchedule
metadata:
  name: holiday-freeze
spec:
  rolloutSelector:
    matchLabels:
      freeze: "holiday"
  rules:
    - name: "christmas-freeze"
      dateRange:
        start: "2026-12-23"
        end: "2026-12-26"
    - name: "new-year-freeze"
      dateRange:
        start: "2026-12-31"
        end: "2027-01-02"
  timezone: "America/New_York"
  action: Deny
```

#### Weekend-Only Deployments

Restrict certain rollouts to weekends only:

```yaml
apiVersion: kuberik.com/v1alpha1
kind: RolloutSchedule
metadata:
  name: weekend-only
  namespace: default
spec:
  rolloutSelector:
    matchLabels:
      schedule: weekend
  rules:
    - name: "weekend-deployment"
      daysOfWeek:
        - Saturday
        - Sunday
  timezone: "America/Los_Angeles"
  action: Allow
```

#### Cross-Midnight Time Windows

Time ranges automatically handle cross-midnight windows:

```yaml
apiVersion: kuberik.com/v1alpha1
kind: RolloutSchedule
metadata:
  name: night-deployment
  namespace: default
spec:
  rolloutSelector:
    matchLabels:
      schedule: night
  rules:
    - name: "overnight-window"
      timeRange:
        start: "22:00"  # 10 PM
        end: "06:00"    # 6 AM (next day)
      daysOfWeek:
        - Monday
        - Tuesday
        - Wednesday
        - Thursday
        - Friday
  timezone: "UTC"
  action: Allow
```

### Schedule Status

View the current status of schedules:

```bash
kubectl get rolloutschedules
kubectl get clusterrolloutschedules
```

Output shows:
- **ACTION**: Allow or Deny
- **ACTIVE**: Current state (true/false)
- **MATCHING**: Number of rollouts matched by selectors

Describe a schedule for detailed information:

```bash
kubectl describe rolloutschedule business-hours-allow
```

Status includes:
- `active`: Whether the schedule is currently active
- `activeRules`: Names of rules currently matching
- `nextTransition`: When the active state will next change
- `managedGates`: List of RolloutGate names managed by this schedule
- `matchingRollouts`: Count of rollouts matched by selectors

### Multiple Rules (OR Logic)

A schedule is active if **ANY** rule matches. This enables flexible scheduling:

```yaml
apiVersion: kuberik.com/v1alpha1
kind: RolloutSchedule
metadata:
  name: flexible-window
  namespace: default
spec:
  rolloutSelector:
    matchLabels:
      schedule: flexible
  rules:
    - name: "morning-window"
      timeRange:
        start: "09:00"
        end: "11:00"
    - name: "afternoon-window"
      timeRange:
        start: "14:00"
        end: "16:00"
    - name: "weekend-anytime"
      daysOfWeek:
        - Saturday
        - Sunday
  timezone: "America/New_York"
  action: Allow
```

This schedule allows deployments:
- 9-11 AM on any day
- 2-4 PM on any day
- Anytime on Saturday or Sunday

### Integration with RolloutGate

Schedules work by automatically creating and managing RolloutGate resources, one per matching rollout, with generated names (`schedule-gate-<random>`) and the labels `gate.kuberik.com/schedule-name` and `gate.kuberik.com/rollout-name`.

You can view the gates created by schedules:

```bash
kubectl get rolloutgates -l "app.kubernetes.io/managed-by=rollout-schedule"
```

The gates are automatically cleaned up when:
- The schedule is deleted
- A rollout no longer matches the selector
- The rollout is deleted

### Timezone Support

All schedules use IANA timezone database names. Common examples:

- **UTC**: "UTC"
- **US Eastern**: "America/New_York"
- **US Pacific**: "America/Los_Angeles"
- **UK**: "Europe/London"
- **Central European**: "Europe/Paris"
- **Japan**: "Asia/Tokyo"

If no timezone is specified, UTC is used by default.

### Troubleshooting

**Schedule not activating:**
1. Check the schedule status: `kubectl describe rolloutschedule <name>`
2. Verify the timezone is correct
3. Check that rollouts match the `rolloutSelector` labels
4. Review the time range and day of week settings
5. Check the `activeRules` in status to see which rules are matching

**Deployments still blocked:**
1. Verify the action is correct (Allow vs Deny)
2. Check if other RolloutGates are blocking the rollout
3. Review rollout events: `kubectl describe rollout <name>`

**Cross-namespace schedules not working:**
1. Ensure you're using ClusterRolloutSchedule (not RolloutSchedule)
2. Check the `namespaceSelector` matches target namespaces
3. Verify RBAC permissions for the controller

## Overview

The Rollout Controller manages application deployments by:
- Reading available releases from a release-controller source (`OCIReleaseSource` or `HTTPReleaseSource`) catalogue
- Evaluating deployment gates
- Managing bake time for health checks
- Patching annotated OCIRepositories and Kustomizations to the selected release

## Release Sources

A Rollout reads its releases from a release source (release-controller) and its `ReleaseSlice`
catalogue. This is the only release path: `spec.releaseSourceRef` names the source, by `kind` and
`name`, in the Rollout's namespace. `kind` is `OCIReleaseSource` or `HTTPReleaseSource` and
defaults to `OCIReleaseSource` (the default exists only so Rollouts written before the field keep
working; set it explicitly). The release-controller CRDs must be installed; each kind is picked up
when its CRD appears, and a Rollout naming a kind whose CRD is missing reports
`ReleaseSourceNotFound` ("the HTTPReleaseSource CRD is not installed").

The controller never imports a source's types. It reads the source as an unstructured object and
uses only `status.conditions[Ready]`, `status.newest`, `status.count`, `status.backfillComplete`
and `status.artifact`, and lists the source's slices by the `kuberik.com/release-source` label
filtered by `kuberik.com/release-source-kind` (no kind label means the deprecated `ReleaseSource`).
Two sources of different kinds may share a name.

### Setup

1. **Create a release source** (release-controller):
```yaml
apiVersion: kuberik.com/v1alpha1
kind: OCIReleaseSource
metadata:
  name: my-app-source
spec:
  image: ghcr.io/myorg/myapp
  policy:
    semver:
      range: '>=1.0.0'
```

2. **Create a Rollout** (this controller):
```yaml
apiVersion: kuberik.com/v1alpha1
kind: Rollout
metadata:
  name: my-app-rollout
spec:
  releaseSourceRef:
    kind: OCIReleaseSource
    name: my-app-source

  versionHistoryLimit: 10

  # Optional: bake time for health checks
  bakeTime: "10m"
  healthCheckSelector:
    matchLabels:
      app: myapp
```

The controller writes `status.releaseSource` (with `kind`, the kind actually resolved) and
`status.candidates` (the release status), and nothing else about releases.

### Migrating from a Flux ImagePolicy

`spec.releasesImagePolicy` and `status.availableReleases`, `status.releaseCandidates` and
`status.gatedReleaseCandidates` are ignored and will be removed in the next release; the status
lists are cleared on reconcile. To keep an existing Flux ImagePolicy, create an OCIReleaseSource that
references it in one object and point the Rollout at that:
```yaml
apiVersion: kuberik.com/v1alpha1
kind: OCIReleaseSource
metadata:
  name: my-app-source
spec:
  imagePolicyRef:
    name: my-app-policy
```

**Upgrading:** create an OCIReleaseSource per app and set `spec.releaseSourceRef` on its Rollouts. Keep
the ImagePolicy objects until the new path is verified: downgrading the controller restores the old
release path only while they exist.

### Migrating from ReleaseSource

`ReleaseSource` is deprecated in favour of `OCIReleaseSource` (the `spec.oci` fields move up one
level). Upgrade the chart first, then rename in Git; the catalogue is rebuilt by the new source.
While the rename is in progress a Rollout naming `OCIReleaseSource` `api` reads the
`OCIReleaseSource` once it is `Ready` and reports `status.backfillComplete`; until then, if a
`Ready` `ReleaseSource` of the same name exists, it reads that one, reports
`status.releaseSource.kind: ReleaseSource` and the message "using deprecated ReleaseSource api;
rename it to OCIReleaseSource". The two catalogues are never mixed. The fallback exists for
`OCIReleaseSource` only and is removed together with the `ReleaseSource` kind.

### Conditions

| Situation | Condition | Reason |
|---|---|---|
| No `spec.releaseSourceRef` | `ReleasesUpdated=False` and `Ready=False` | `ReleaseSourceRequired` |
| `spec.releasesImagePolicy` set | `ReleasesImagePolicyIgnored=True` | `ReleasesImagePolicyIgnored` |
| catalogue is empty | `Ready=False` | `NoReleases` (derived from the deployment history again once releases return) |
| the catalogue has releases but the controller selects none to deploy (no `spec.wantedVersion` or force-deploy, and no gate-passing candidate) | `Ready=False` | `NoReleaseCandidates` ("No release candidates found"); a safety net that gates and the first-deploy fallback normally pre-empt. Inspect `status.candidates` and the gates in `status.gates`, then open the blocking RolloutGate or pin a version with `spec.wantedVersion` |
| release-controller CRDs not installed | `ReleasesUpdated=False` and `Ready=False` | `ReleaseCatalogueUnavailable` |
| source missing, its kind's CRD not installed, not Ready, or (`OCIReleaseSource`) still on its first listing | `ReleaseSourceReady=False` | `ReleaseSourceNotFound` / `ReleaseSourceNotReady` |

Each Warning Event is emitted once per change, not on every reconcile.

### How it Works

1. **Release Discovery**: The controller reads the ReleaseSlice catalogue of the Rollout's release source.

2. **Version Selection**: The controller applies semver logic to select the next release to deploy, considering:
   - Current deployed version
   - Releases in the release source's catalogue
   - Gates and constraints

   The candidates are the catalogue releases after the deployed one, newest first. When the
   deployed tag has expired from the catalogue, candidates start after the newest release created
   before it, in catalogue order, so an older release is never offered as an upgrade.

3. **Resource Patching**: The controller finds and patches Flux resources with specific annotations:
   - **OCIRepositories**: Updates `spec.ref.tag` for resources with `rollout.kuberik.com/rollout: <rollout-name>`
   - **Kustomizations**: Updates `spec.postBuild.substitute.<NAME>` for resources with `rollout.kuberik.com/substitute.<NAME>.from: <rollout-name>`

4. **Health Monitoring**: During bake time, the controller monitors HealthChecks to ensure deployment stability.

### Annotations

The rollout controller uses annotations to identify which Flux resources should be managed:

#### OCIRepository
```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata:
  name: my-app-repo
  annotations:
    rollout.kuberik.com/rollout: "my-app-rollout"  # References the rollout name
spec:
  url: oci://ghcr.io/myorg/myapp
  # no spec.ref.tag here: the rollout writes it
```

#### Kustomization
```yaml
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: my-app-kustomization
  annotations:
    rollout.kuberik.com/substitute.IMAGE_TAG.from: "my-app-rollout"  # References the rollout name
spec:
  postBuild:
    substitute:
      environment: production  # IMAGE_TAG is written by the rollout; use ${IMAGE_TAG:=1.0.0} in manifests
```

#### Gate bypass

Two annotations on a Rollout let one build past its gates once:

```yaml
apiVersion: kuberik.com/v1alpha1
kind: Rollout
metadata:
  name: my-app-rollout
  annotations:
    # The build allowed past the gates. Must be a release candidate.
    rollout.kuberik.com/bypass-gates: "1.4.2"
    # Optional: only these RolloutGates are skipped (comma-separated names).
    rollout.kuberik.com/bypass-gates-only: "schedule-gate-x7k2p"
```

- **`bypass-gates` alone** skips every gate for that build. It is cleared by
  the next deploy of any build, as it always was.
- **With `bypass-gates-only`**, only the listed gates are skipped, and only for
  that build. Every other gate still applies: the build deploys once all the
  unlisted gates pass and allow it. Until then nothing is bypassed: the listed
  gates keep holding every build, other builds can deploy normally, and both
  annotations stay in place. They are cleared by the deploy of the named build.
- An empty list counts as absent (every gate). `bypass-gates-only` without
  `bypass-gates` does nothing. Names that match no gate of the Rollout are
  ignored, reported in a `BypassGatesUnknown` warning event and named in the
  history message; a list where no name matches skips no gate.
- A bypass for a build that is not a release candidate is ignored.
- `status.gates[].bypassGates` is true (message `Gate bypassed for version
  <build>`) only on the gates actually skipped, in the reconcile that lets the
  build through. While a partial bypass waits on other gates,
  `status.candidates[].blockedBy` for that build already leaves the listed gates
  out, so it names only what still holds it.
- The history entry's message says `with gate bypass` (every gate) or
  `with gate bypass of <gate>, <gate>`. It does not record who set the
  annotations. An approval gate that was not skipped still records its approval.

Use the RolloutGate names as they exist on the cluster. Managed gates have
generated names (`schedule-gate-<random>`, `approval-gate-<random>`,
`dependency-<name>`), so find them by label, per Rollout:

```bash
kubectl get rolloutgates -n my-app -l gate.kuberik.com/schedule-name=business-hours \
  -o custom-columns=GATE:.metadata.name,ROLLOUT:.spec.rolloutRef.name
```

Other labels: `gate.kuberik.com/approval-policy-name`,
`gate.kuberik.com/dependency-name`. One schedule or policy creates one gate per
Rollout, so skipping it across many Rollouts means setting both annotations on
each Rollout with that Rollout's own gate name.

### Kustomization Health Checks

A `HealthCheck` with `class: kustomization` and the `healthcheck.kuberik.com/kustomization: [namespace/]name` annotation tracks the health of a Flux Kustomization.

By default, the controller computes the health of every resource in the Kustomization's inventory itself. This lets you run Kustomizations with `wait: false`: with `wait: true`, kustomize-controller blocks on a failing revision until `spec.timeout` expires, so a fix cannot roll out until then.

Flux 2.7+ adds the `CancelHealthCheckOnNewRevision` feature gate to kustomize-controller ([extended in Flux 2.8](https://fluxcd.io/blog/2026/02/flux-v2.8.0/)). It cancels in-flight health checks when a new revision arrives, so `wait: true` no longer blocks fixes.

**Setting `wait: true` on a Kustomization tells the rollout controller that this gate is enabled.** The rollout controller then relies on kustomize-controller's own health checking and only reads the Kustomization's `Ready` condition:

| `Ready` condition | HealthCheck status |
|---|---|
| `True` (for the current generation) | Healthy |
| `False`, reason `HealthCheckCanceled`, `DependencyNotReady`, `ArtifactFailed`, `Progressing` or `ProgressingWithRetry` | Pending |
| `False`, any other reason (e.g. `HealthCheckFailed`, `BuildFailed`) | Unhealthy |
| `Unknown` / missing | Pending |

Enable the gate on kustomize-controller before using `wait: true`, for example with a patch in your `flux-system` kustomization:

```yaml
patches:
  - target:
      kind: Deployment
      name: kustomize-controller
    patch: |
      - op: add
        path: /spec/template/spec/containers/0/args/-
        value: --feature-gates=CancelHealthCheckOnNewRevision=true
```

Without the gate, a Kustomization with `wait: true` stays stuck on a failing revision until `spec.timeout` expires, and the next release can't roll out until then. Kustomizations with `wait: false` keep the per-resource check.

### Benefits

- **GitOps Integration**: Deploys through Flux sources (OCIRepository, GitRepository, Bucket) and Kustomizations for auditable releases
- **Separation of Concerns**: Release discovery is handled by a release source (release-controller, which scans the registry itself), deployment by the rollout controller
- **Policy-Driven**: An OCIReleaseSource's `spec.policy` (with optional `filterTags`) decides which tags are releases and their order
- **Observability**: Reads Kustomization status (Ready and per-resource health) for deploy health

## Installation

### Prerequisites

- Kubernetes cluster
- Flux 2.6 or later with the source and kustomize controllers (any Flux source works). The Flux image automation CRDs are optional: they are only needed if an OCIReleaseSource reads an existing ImagePolicy through `imagePolicyRef`, which requires Flux 2.7 or later (`image.toolkit.fluxcd.io/v1`). release-controller reads only the spec of the ImagePolicy and its ImageRepository (never status), so image-reflector-controller itself does not have to run
- release-controller installed, for OCIReleaseSource and HTTPReleaseSource releases
- kubectl configured

### Install the Controller

```bash
# Install CRDs
kubectl apply -f config/crd/bases/

# Install the controller
kubectl apply -k config/default/
```

### Approvals: Kubernetes 1.30 and the approver role

`kubectl apply -k config/default/` also installs two ValidatingAdmissionPolicies and the `kuberik-rollout-approver` ClusterRole.

- **Kubernetes 1.30 is the minimum for a trusted `approval.kuberik.com/by`.** The policies use ValidatingAdmissionPolicy, which is GA in 1.30. `kuberik-rolloutapproval-by` makes `by` on a RolloutApproval equal the requesting user and immutable. `kuberik-approval-gate-guard` lets only the controller change a gate owned by an ApprovalPolicy. On an older cluster, apply only the rest of the install. Approvals and policies still work, but `by` cannot be trusted and policy-owned gates can be edited by anyone who may update RolloutGates.
- **Approving is an explicit grant.** `kuberik-rollout-approver` may get, list, watch, create and delete `rolloutapprovals`, and get `rollouts` (`kuberik approve` reads the Rollout to own the approval). It is not aggregated into `edit` or `admin`, so bind it yourself, for example per namespace:

  ```bash
  kubectl create rolebinding shop-approvers -n shop \
    --clusterrole=kuberik-rollout-approver --group=shop-oncall
  ```
- **The first deploy is not gated.** A Rollout with no deployment history deploys its newest candidate even when no gate allows it, so a new Rollout always reaches an initial version. This applies to approval gates like any other gate. From the second deploy on, every build needs its own RolloutApproval.

## Usage Examples

See the `config/samples/` directory for complete examples including the following. `config/samples/kustomization.yaml` also includes the Flux ImagePolicy and ImageRepository samples, so applying the whole directory needs the Flux image automation CRDs installed:
- `v1alpha1_imagerepository.yaml` - Flux ImageRepository example (optional, only for the ImagePolicy migration path)
- `v1alpha1_releasesource.yaml` - deprecated ReleaseSource samples (`oci.image` + `policy`; the fields are top-level on OCIReleaseSource)
- `v1alpha1_releasesource_from_imagepolicy.yaml` - deprecated ReleaseSource migrating a Flux ImagePolicy (`oci.imagePolicyRef`; `imagePolicyRef` on OCIReleaseSource)
- `v1alpha1_imagepolicy.yaml` - Flux ImagePolicy example, referenced by the migration sample
- `v1alpha1_rollout.yaml` - Rollout controller example
- `v1alpha1_rolloutschedule.yaml` - RolloutSchedule example
- `v1alpha1_clusterrolloutschedule.yaml` - ClusterRolloutSchedule example
- `v1alpha1_rolloutschedule_*.yaml` - Additional scheduling scenarios

## Development

### Building

```bash
make build
```

### Testing

```bash
make test
```

### Running Locally

```bash
make run
```

## Contributing

1. Fork the repository
2. Create a feature branch
3. Make your changes
4. Add tests
5. Submit a pull request

## License

Apache 2.0
