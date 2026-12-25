# release

The release controller applies container images to Kubernetes Deployments.
It waits for each rollout, checks the health of the new pods, and rolls back
all items of a release if one item fails. With the render of the released
commit, it also applies the new and changed objects of the installation
before the images (see [Render](#render)). It is written in Rust.

## API

The contract is `contracts/release.csil`. The transport is the same as
`lib/rpc`: `POST /rpc/ReleaseService/{op}` with a CBOR body. An error is a
non-2xx status with a JSON body `{"code": <status>, "message": "..."}`.
`GET /healthz` returns `ok`.

The controller answers `/healthz` and the operations while a release runs.
The operations and the writes of the release records wait for the disk or
the API server, so they run on threads for blocking work, not on the
threads of the async runtime. A read of the records does not wait for a
write. The runtime has at least 4 worker threads: a CPU limit below 1 CPU
gives the runtime only one thread for each CPU.

| Operation | Scope | Result |
| --- | --- | --- |
| `create` | `release:operate` | Records the release with status `pending` and puts it in the queue. With `manifests` (the render of the released commit), the targets come from the ConfigMap `release-targets` of the render. |
| `get` | `release:read`, or the owner | One release. |
| `list` | `release:read` (all), else the caller's own releases | Newest first. Default limit 50, maximum 500. |
| `rollback` | `release:operate` | Starts a new release that restores the previous images of a `succeeded` release. When it succeeds, the old release becomes `rolled-back`. |
| `list-targets` | `release:read` | The configured targets. With `name`, the target also has `image`: the image that its container has now. |
| `health-status` | `release:read` | The workloads that the controller watches (database instances and services), as the watch saw them last. A service whose Deployment or StatefulSet has `spec.replicas` 0 is ready, with the state `scaled to 0`. A service with a missing pod is not ready, with a state such as `no pod, 1 wanted`. `controller_image` is the image of the controller pod (see [The image of the controller](#the-image-of-the-controller)). |
| `list-incidents` | `release:read` | The incidents of the watch after a sequence number, the oldest first. |
| `diagnose` | `release:read` | The facts of the pods of one workload: state, last exit, the last 40 lines of the log of each container, the last 10 events. For a service also the facts of its Deployment or StatefulSet (`workload`): the replicas, the conditions, the conditions of the newest ReplicaSet, and the last 10 events of these objects. A service with no pod has only these facts. |
| `restart-workload` | `release:operate` | Deletes the pods of one workload that are not ready, and records the incident `restarted`. Only a workload that the watch saw. |

`release:admin`, `release:*`, and `*` permit all operations. The owner of a
release is the subject of the caller.

Every call needs a bearer token: a linkchain token for the audience
`magi`. The crate `lib/authn-rs` verifies it with the rules of
`lib/authn` (`lib/authn-rs/README.md`). A magi1 token gets 401.

### Release process

1. Validate the targets and images. Reject an unknown or repeated target.
   With `manifests`, also reject a render that is not valid.
2. In the queue, run one release at a time.
3. With `manifests`: make the plan of the render. It changes nothing. An
   entry twice in a pod, a missing Secret, or a refusal of a guard stops
   the release here (see
   [Render](#render) and [Guards](#guards)).
4. Read and record the current image of each item (`previous_image`). A
   Deployment that the render makes has no previous image.
5. With `manifests`, when the plan has a new or changed object: apply the
   rendered objects. Then wait for the rollouts that the apply started
   (see [Rollouts of the apply](#rollouts-of-the-apply)).
6. For each item, in the order of the list:
   1. Preflight, when the target has `preflight_args`: make one pod with
      the pod spec of the Deployment, only the target container, the new
      image, and the preflight arguments. The pod has no probes, no
      restart, no Deployment labels (no Service sends requests to it), and
      the label `magi.release/preflight`. Exit code 0 passes. The `message`
      of a failure has the last 5 lines of the log. The controller deletes
      the pod.
   2. Patch the container image of the Deployment. Add the annotations
      `magi.release/id` and `magi.release/previous-image`.
   3. Wait for the rollout: `observedGeneration`, `updatedReplicas`,
      `replicas`, and `availableReplicas`. Stop at the timeout, at
      `ProgressDeadlineExceeded`, or when a new pod shows `ImagePullBackOff`,
      `InvalidImageName`, `CrashLoopBackOff`, or `CreateContainerConfigError`.

   Thus the preflight of an item runs against the items before it. List a
   server before its clients.
7. During the stabilization window, check all pods of the new ReplicaSet of
   each item every 2 seconds. Each pod must be ready and must not restart.
   A pod that is not ready or that restarts fails the item at once.
   If the target has `health_path`, each pod must answer `GET <health_path>`
   with 2xx in `health_timeout_seconds` (default 10). One failed probe does
   not fail the item. The item fails when the probes of a pod fail in 3
   polls in a row. The item also fails when the last probe of the window
   fails. The controller logs each failed probe with the full chain of
   causes, for example `operation timed out`.
8. Set the status to `succeeded`.

If one item fails, the controller sets `rolling-back`, restores the previous
image of each item that it applied, and waits for each rollout. An item that
it did not reach gets `rolled-back` with the message `not applied: ...`. The
result is `rolled-back`. If a restore fails, the result is `failed`. The
`message` of an item gives the cause.

Status values: `pending`, `rolling`, `verifying`, `succeeded`,
`rolling-back`, `rolled-back`, `failed`. An item can also be
`rolling-itself` (see below).

If the process stops during a release, the next start restores the previous
images of that release. The exception is the release of the controller
itself.

A Deployment that the render of the release made has no previous image.
A restore leaves it with the message `not restored: the release created
this Deployment, and a release does not delete objects`. A rollback of the
release leaves it out.

### Render

`deploy/render.py --release` renders the objects of the installation with
the placeholder image `magi-release-image/<name>`. Magi gives this render
of the released commit in `manifests` (`magi/README.md`). The render of
run_2VIh had a new Deployment, a new Service, a new route rule, a new env
of `magi`, and a new target: a person applied them by hand. Now the
release applies them.

1. The plan first checks each rendered pod for an entry twice: a volume
   name, and in each container and initContainer an env name, a
   volumeMount `mountPath`, or a port name. Server-side apply refuses such
   a list. kubectl client-side apply merged it silently, so a manual
   render did not show it (rel_0I5z3TAr5Vog3TXZ). The release fails before
   any change. The message names the object, the container, and the key:
   `not applied: the render has an entry twice, and server-side apply
   refuses it: Deployment/magi container magi: env MAGI_MODELS_URL comes
   twice. Nothing was changed. Remove the duplicate from deploy/render.py,
   then release again`.
2. The plan checks each Secret that a rendered Deployment needs: the
   Secret volumes, the env values from a Secret, `envFrom`, and the pull
   secrets. A reference with `optional: true` does not count. The
   controller reads only the metadata of a Secret. When a Secret does not
   exist, the release fails before any change. The message of each item
   names the Secret, the object, and the fix: `not applied: the render
   needs the Secret magi-credentials (for Deployment/credentials) in
   namespace magi, which does not exist. Nothing was changed. Create the
   Secret (deploy/README.md tells the keys of each Secret), then release
   again`. A read of a Secret that fails is not a missing Secret: the
   release fails before any change with the cause.
3. The plan reads the live object of each rendered object. Each container
   of an existing Deployment keeps its live image. A new Deployment or a
   new container gets the image of the release item of its target. A new
   container with no item fails the release before any change.
4. An object is new when it does not exist. It is changed when one field
   of the rendered object is not in the live object with the same value.
   Defaults and the status of the live object do not count. A render that
   only removes fields has all its fields in the live object. Thus the
   plan also reads `metadata.managedFields` of the live object. The object
   is changed in these two conditions:
   1. The object has an `Update` entry of a client-side apply manager
      (`kubectl-client-side-apply` or `kubectl`) on the main resource. The
      first release after this change thus applies each such object one
      time, and removes the fields that the render no longer has.
   2. The `Apply` entry of `magi-release` has a field that the rendered
      object does not have. The plan walks the `fieldsV1` set of the
      entry. `f:name` is a field of a map. `k:{json}` is a list item: a
      rendered item agrees when each field of the key has the same value,
      for example `k:{"name":"MAGI_AUTH_KEYS"}` for an env. A port without
      a protocol agrees with the protocol `TCP`, the default of
      Kubernetes. `v:json` is an item of a set with that value. `.` is the
      node itself.

   The plan reads only the `Apply` entry. The release puts no field in
   that entry that the render does not have: the rendered object has the
   images. The image patch of the rollout and its annotations
   (`magi.release/*`) are in the `Update` entry of `magi-release`. The
   entries of other managers do not count. The controller logs the line
   `the object counts as changed` with the object and the cause: the
   fields of a client-side apply, or the first dropped field, for example
   `spec.template.spec.containers[name=magi].env is a field of
   magi-release, and the render no longer has it`.
5. The controller applies each new or changed object with server-side
   apply, field manager `magi-release`, and `force`. It does not apply an
   object that stays the same: a forced apply removes the fields that the
   render dropped. The objects of a manual render belong to the field manager of
   kubectl: the release takes over the fields of the render. The fields of
   other managers stay.
6. The release owns all fields of the objects of the render. This is also
   true for the fields of a first install with a client-side
   `kubectl apply`. Server-side apply removes only the fields of its own
   field manager. Thus a field of a client-side apply stayed on the live
   object after the render dropped it (commit 8d88a57f: `MAGI_AUTH_KEYS`
   and the volume `auth-public` stayed). Before the apply of an object,
   the controller takes over the fields of a client-side apply, as
   `kubectl apply --server-side` does (`csaupgrade` of client-go):
   1. It reads the object. It looks in `metadata.managedFields` for an
      entry with the operation `Update` of the manager
      `kubectl-client-side-apply`, or of `kubectl` (the old name).
   2. It adds the fields of that entry to the `Apply` entry of
      `magi-release`. When there is no such entry, it makes one.
   3. It removes the old entry and the annotation
      `kubectl.kubernetes.io/last-applied-configuration`.
   4. It sends one patch of `metadata.managedFields` with the
      `resourceVersion` of the read. When an other client changed the
      object, the API server refuses the patch. Then the controller reads
      the object again, at most 5 times.
   5. It logs the line `took over the fields of a client-side kubectl
      apply` with the object and the old managers.

   The entries of other managers stay, for example the entries of k3s,
   and the `Update` entries of `magi-release` and `kubectl-set`. An object
   without an entry of a client-side apply gets no patch. Then the apply
   removes each field that the render no longer has. A
   PersistentVolumeClaim keeps its spec: the render still sets it.

   For a hand apply of the render, use the field manager of the release:
   `kubectl apply --server-side --field-manager=magi-release -f out.json`.
   A client-side `kubectl apply` gives the fields to kubectl again.
7. The Deployment of this controller is the exception: a new pod template
   restarts this process. The controller applies it last: with its own
   new image ("Release of the controller itself"), or after the release
   succeeded, with the image that runs.
8. `applied` in the release has each object that the release created or
   changed, for example `created Deployment/credentials`, and each rule
   that it added to an HTTPRoute, for example `HTTPRoute/magi: added the
   rule /rpc/CredentialsService/ (Service credentials)`.
   `not_rendered` has each live object of the kinds of `KINDS`, with the
   label `app.kubernetes.io/part-of=magi`, in a namespace of the render,
   that the render does not have. The field manager does not count: an
   object that a person applied with kubectl is in the list too. A list
   that fails is only a warning in the log. The release never deletes an
   object.

The release applies only Deployments, Services, ConfigMaps,
PersistentVolumeClaims, NetworkPolicies, and HTTPRoutes (`KINDS` in
`src/render.rs`, and the Role). A render with an other kind, or with no
valid ConfigMap `release-targets`, is refused at `create`.

#### Rollouts of the apply

The apply can change the pod template of a Deployment, for example when
the render removes an env or a volume. Then the Deployment starts a
rollout. A Deployment with the strategy Recreate (a ReadWriteOnce volume)
has no pod for some seconds. In rel_d8ZXz9qw7F9_LoMy, the preflight of
magi ran during the rollout of artifacts. It could not connect to
artifacts, and the release rolled back with no fault in the change. Thus
the release waits for these rollouts before the first item:

1. The release compares `metadata.generation` of the live object before
   the apply with the generation of the result of the apply. A different
   generation tells that the apply changed the spec, and thus the pod
   template. A new Deployment also counts. An apply that changes only the
   metadata, for example a label, keeps the generation. Then the release
   does not wait.
2. The release does not wait for the Deployment of an item: the item rolls
   it out. The Deployment of this controller is not in the apply.
3. The release waits for all these rollouts at the same time. The wait is
   the same as the rollout wait of an item (step 6.3 of the release
   process). The time limit is `timeout_seconds` of the target of the
   Deployment (default `--timeout`). For a Deployment with no target, the
   time limit is 300 seconds. The wait does not do the health probes or
   the stabilization window of a target.
4. The controller logs one line for each Deployment:
   `waited for the rollout that the apply of the render started`, with
   the object, the namespace, and the time in `seconds`. A failed wait
   gives a warning with the `error`.
5. When a rollout fails (the timeout, `ProgressDeadlineExceeded`, or a
   fatal state of a new pod such as `CrashLoopBackOff`), the release fails
   before its items. It rolls back as for a failed item. The message of
   each item tells the Deployment and its state, for example
   `not applied: the rollout that the apply of the render started failed:
   Deployment/artifacts in namespace magi: timed out after 300s: updated
   0/1, available 0/1`. The result is `rolled-back`.

The rollback does not change the objects of the render apply. They stay as
the apply made them: a release does not delete an object, and it does not
put back an earlier version of an object. `applied` in the release lists
them. The rollback restores only the images of the items. After a failure
in the wait, no item has a new image, so the rollback changes nothing. To
undo the apply, release the render of the earlier commit.

#### Guards

Before, a release changed only images. The apply lets a commit create or
change a Deployment, a NetworkPolicy, or an HTTPRoute. The plan refuses a
render that asks for more than the installation gives. Then the release
fails before any change. The message of each item names each object and
field, and ends with `apply it by hand (deploy/README.md)`, for example:
`not applied: the render asks for more than the installation gives:
Deployment/credentials: spec.template.spec.hostNetwork is true. Nothing was
changed. A release does not change privileges, the network isolation, or
the public routes; apply it by hand (deploy/README.md)`.

The guards look at the objects that the release creates or changes. They
also compare each NetworkPolicy and HTTPRoute of the render with its live
object when the rendered fields are all in the live object: a forced apply
removes a field that the render dropped.

1. A Deployment: no `privileged`; `allowPrivilegeEscalation` is false in
   each container (not set is true in Kubernetes); no added capability
   other than `NET_BIND_SERVICE`; no `hostPath` volume; no `hostNetwork`,
   `hostPID`, or `hostIPC`; no `hostPort`. The `serviceAccountName` is the
   one of the live object, or `default` for a new Deployment. The pod
   mounts the token of its service account (`automountServiceAccountToken`
   true or not set) only when the live object mounts it. The Deployment of
   this controller mounts it.
2. A NetworkPolicy: the release creates a new one. It refuses a change of
   an existing one. A field of the live object that the render does not
   have is a change too, for example `ports` or `from` of an ingress rule,
   or `policyTypes`: the rules are atomic lists, and the change opens the
   isolation. The defaults of the API server do not count (the protocol
   TCP of a port, and the `policyTypes` that Kubernetes gives). It also
   refuses a render that does not have a
   NetworkPolicy of the installation: each NetworkPolicy in a namespace of
   the render with the label `app.kubernetes.io/part-of=magi`. A list that
   fails stops the release too.
3. An HTTPRoute: the release adds a rule when each backend of the rule
   (also of its filters) is a Service of the render in the namespace of
   the route. It refuses a new HTTPRoute, and each difference between the
   rendered and the live `hostnames` and `parentRefs` in both directions.
   A render without `hostnames` is a change: with no hostnames, the route
   answers each hostname of the listener. It also refuses a change, a
   removal, or a new order of a live rule, and each other field of the
   live spec that the render drops or changes.
   The rules compare with the defaults of the Gateway API: a path type
   `PathPrefix`, a backend kind `Service` with weight 1.

The release never applies a Namespace. `deploy/render.py --base` renders
the Namespace with its pod security labels (`deploy/README.md`).

The targets of a release with a render are the targets of its ConfigMap
`release-targets`. The record keeps them. Thus a restore and the new
process of a rollout of the controller find the target of each item, also
before the mount of the ConfigMap shows the change.

### The image of the controller

At its start, the controller reads the image of its own pod. It uses
the target with `controller: true` and the pod name (`MAGI_RELEASE_POD`,
default `HOSTNAME`), as in a release of the controller itself. The log
line `release controller started` has this image in the field `image`.
`health-status` gives it in `controller_image`. When the controller
cannot read the image (no pod name, no controller target, no access, no
answer in 5 seconds), the value is `unknown`. The start continues.

### Release of the controller itself

The target with `controller: true` is the Deployment of this controller.
A release can have it as an item, like the other targets. The rollout
replaces the process that watches it. Thus the release ends in a
different way:

1. The controller puts its own item last. It rolls it out only after each
   other item passed its rollout and its stabilization window. When an
   other item fails, the controller does not change itself.
2. The old process runs the preflight of its item, when the target has
   `preflight_args`.
3. The old process starts a guard pod (label `magi.release/guard`). The
   guard pod has the pod spec of the Deployment, the previous image, the
   arguments `guard <JSON>`, and no volume.
4. The old process records the item as `rolling-itself` in
   `releases.jsonl`. Then it patches its own Deployment. The platform
   stops the old process.
5. The new process starts. It finds the item `rolling-itself` in its data.
   It reads the image of its own pod (`MAGI_RELEASE_POD`, default
   `HOSTNAME`). It waits for the rollout of the new revision of its
   Deployment (`observedGeneration` shows the patch: the status of the old
   pod does not count) and for the stabilization window.
6. When the new process is ready, it records the item and the release as
   `succeeded`, and it deletes the guard pod.
7. When the new process starts but does not get ready, it writes the
   cause in the item, and it puts the previous image back.
8. When the new pod does not start (for example `CrashLoopBackOff` or a
   missing image), the guard puts the previous image back.
9. Thus after a failure the old image starts again. It finds the item
   `rolling-itself` and sees that it runs the previous image. It records
   the item as `failed` with the message `the new controller did not get
   ready; the controller runs <image> again`, after the cause of step 7.
   It restores the other items, as for each failed release. The status of
   the release is `failed`. A failed rollout thus does not leave the
   installation without a release controller.

Magi tells the person the `message` of each item.

During the rollout, the controller does not answer for some seconds.
Magi waits for it (`magi/compose/release.go`, `waitRelease`).

The controller cannot change its own Role: that needs the verb
`escalate`. When a change changes `deploy/rbac.yaml`, a person applies it.
The release step of Magi tells the person, and the image still rolls out.
The guard and the new process use only the access of the Role that
exists: get and patch the Deployment, list the ReplicaSets, and get,
list, create, and delete pods.

## Watch

With `MAGI_RELEASE_DATABASE` or `MAGI_RELEASE_SERVICES`, the controller
looks at the workloads of one namespace each 15 seconds
(`docs/decisions/0015-health.md`). A workload is one instance of a
CloudNativePG cluster, or all pods of one Deployment or StatefulSet (the
pods with the same label `app.kubernetes.io/name`). The watch also lists
the Deployments and StatefulSets with the label of `MAGI_RELEASE_SERVICES`.
Thus it sees a service that has no pod. The watch is in this controller for
two reasons. The controller has the access to the cluster. The controller
keeps its records in a file, thus the watch works while the database does
not.

The operator of the database does the failover: it promotes the standby
when the primary fails. The watch records it and repairs what stays
broken.

| Incident | When |
| --- | --- |
| `failover` | The ready primary is a different instance than before. |
| `restarted` | A database instance was not ready for 90 seconds, or a service for 3 minutes. The controller deleted the pods that were not ready. The platform starts them again with the same data. Also: a caller asked for the restart (`restart-workload`). |
| `unhealthy` | The workload is still not ready 10 minutes after the restart, or the restart failed. Also: a service misses a pod for 3 minutes. The rules have no more to do. Magi looks at it with a model. |
| `recovered` | A workload of an earlier incident is ready again. |

- The controller restarts a workload one time. It restarts the workload
  again only after the workload was ready.
- The controller does not restart a pod that is ready.
- A service has fewer ready pods than `spec.replicas` of its Deployment
  or StatefulSet, and no pod that is not ready. Example: the ReplicaSet
  cannot make a pod because of a quota or a missing ServiceAccount. A
  restart deletes pods, so it can do nothing. After 3 minutes the
  controller records `unhealthy` with the facts of `diagnose`: the
  conditions of the Deployment and of its newest ReplicaSet (for example
  `FailedCreate` and its message), and their last events.
- A Deployment or StatefulSet with `spec.replicas` 0 is not an incident.
  The controller never changes the replicas. A person decides them.
- The controller lists the Deployments and StatefulSets with the label of
  the services. When it cannot list them (for example, an old Role), it
  logs a warning and watches the pods only.
- The controller does not act on a service while the database has no
  ready primary, or while a release runs.
- The controller deletes a pod with 30 seconds to stop. The default of a
  database pod is 30 minutes, and the operator of the database does not
  promote the standby before the old primary is gone.
- The incidents are in `incidents.jsonl` in the data directory.
- Magi reads `list-incidents` and sends each incident to the admins as a
  notice (`magi/compose/health.go`).
- A service can be ready and still fail each call. The watch does not see
  this. Magi finds it with its own calls (`magi/compose/depwatch.go`): a
  dependency check each minute, and the failed claims of its workers. When
  `health-status` shows the service as not ready, Magi sends no notice:
  the incidents of the watch tell about it.
- A pod is ready when all its containers are ready. Thus a container in
  the pod can make the readiness signal for a part. The pod of the queue
  (Corndogs) has a write probe: `workflow probe-queue`
  (`primitives/workflow`). When the queue accepts connections but cannot
  write, the pod is not ready, and this rule restarts it.
- `diagnose` reads the log of each container. A pod with more than one
  container gets the line `--- container <name>` before the log of each
  container.
- Example: the volume of an instance gets an input/output error. The pod
  of the instance starts again and again, and it does not become ready.
  After 90 seconds the controller deletes the pod (`restarted`). With two
  instances, the operator promotes the standby (`failover`). The volume
  attaches again, and the instance joins as the standby (`recovered`).

## Configuration

Each flag has an environment variable default.

| Flag | Variable | Default |
| --- | --- | --- |
| `--listen` | `MAGI_LISTEN` | `:8080` |
| | `MAGI_LINKCHAIN_ISSUER`, `MAGI_LINKCHAIN_JWKS` | required: the controller does not start without the two. The JWKS must be `https`. |
| `--targets` | `MAGI_RELEASE_TARGETS` | `/etc/magi/release/targets.yaml` |
| `--data` | `MAGI_RELEASE_DATA` | `/var/lib/magi-release`. The controller writes `releases.jsonl` here. |
| `--timeout` | `MAGI_RELEASE_TIMEOUT` | `180` seconds for each rollout |
| `--stabilize` | `MAGI_RELEASE_STABILIZE` | `20` seconds |
| `--health` | `MAGI_RELEASE_HEALTH` | `direct`: probe `podIP:port`. `proxy`: probe through the API server pod proxy (needs `pods/proxy` get). |
| `--database` | `MAGI_RELEASE_DATABASE` | none. `namespace/cluster` of a CloudNativePG cluster to watch. |
| `--services` | `MAGI_RELEASE_SERVICES` | none. `namespace/label=value`: the pods of the services to watch. The namespace is the same as of the database. |
| `--database-restart-after` | `MAGI_RELEASE_DATABASE_RESTART_AFTER` | `90` seconds that a database instance is not ready before the restart |
| `--service-restart-after` | `MAGI_RELEASE_SERVICE_RESTART_AFTER` | `180` seconds that a service is not ready before the restart |
| `--give-up-after` | `MAGI_RELEASE_GIVE_UP_AFTER` | `600` seconds after the restart before the incident `unhealthy` |
| `--kube-context` | `MAGI_KUBE_CONTEXT` | none. Without it, the controller uses the in-cluster configuration, then the default kubeconfig. |
| `--pod-name` | `MAGI_RELEASE_POD` | `HOSTNAME`. The pod of this process. The new process of a release of the controller reads its own image from it. |

`RUST_LOG` sets the log level. Logs are JSON on stdout.

### Targets file

YAML or JSON. Use a list, or a map with a `targets` list.

```yaml
targets:
  - name: web                # name in API calls
    namespace: magi
    deployment: web
    container: web
    health_path: /healthz    # optional; must start with /
    health_port: 8080        # optional; default: first containerPort, else 8080
    health_timeout_seconds: 10      # optional; default 10; more than 0
    preflight_args: [preflight]     # optional; the arguments of the preflight run
    preflight_timeout_seconds: 120  # optional; default 120
    timeout_seconds: 180     # optional; local only
    stabilize_seconds: 20    # optional; local only
    controller: false        # optional; true for the Deployment of this controller (one target only)
```

`health_timeout_seconds` is the time limit of one health probe. Make it
longer than the slowest health answer of the target. For example,
`/healthz/deps` of magi-server can take 5 seconds.

The controller reads the file again at each use: at `create`,
`list-targets`, and each release. A new ConfigMap needs no restart. When
the file cannot be read or is not valid, the controller keeps the targets
of the last good read and logs a warning.

## Install

1. Edit the namespace in `deploy/rbac.yaml`. The Role must be in the
   namespace of the target Deployments. For more namespaces, copy the Role
   and RoleBinding into each namespace.
2. Apply `deploy/rbac.yaml`.
3. Edit and apply `deploy/release.yaml`. It has an example ConfigMap, a PVC,
   a Deployment with one replica, and a Service.

Install the first version that releases itself by hand. After that,
Magi builds and releases the controller with a change of it
(`magi/README.md`). Apply `deploy/rbac.yaml` by hand after each change of
it.

Build the image from the repository root:

```sh
docker build -f primitives/release/Dockerfile -t localhost:30500/magi/release:<tag> .
```

The binary is static: cargo builds it for `x86_64-unknown-linux-musl`.
The runtime image is `distroless/static`, as for the Go services, and
runs as user 65532. The release step of Magi builds the same kind of
image (`magi/README.md`). A binary for the C library of the build host
does not start on this base: do not build it for
`x86_64-unknown-linux-gnu`.
`Dockerfile.dockerignore` limits the context when BuildKit is used.

## Tests

```sh
cd primitives/release
cargo test                     # unit and transport tests with a fake cluster
MAGI_TEST_KUBE=1 cargo test    # also the live test
```

- `lib/authn-rs` tests the token rules with
  `lib/authn-rs/testdata/authn-vector.json`: linkchain tokens and their
  JWKS that Go signs with ML-DSA-44 from a fixed seed, and a magi1 token
  that the verifier must refuse. To make it again:
  `cd testdata/gen && GOWORK=off go run . > ../../../../lib/authn-rs/testdata/authn-vector.json`.
- `tests/service.rs` sends linkchain tokens of the interop fixture of
  linkchain through the HTTP server. The verifier gets the JWKS from a
  real HTTP server with the client of the controller (`auth::HttpFetch`).
- `tests/service.rs` calls every operation through the HTTP transport with
  a fake cluster. It tests success, manual rollback, rollout failure, health
  failure, restore failure, queue order, item order with preflight,
  preflight failure of the first and of a later item, restart recovery,
  validation, and authorization. It tests a release with a render that
  adds a service: the target comes from the render, the release applies
  the new and changed objects with the live images before the rollout,
  records them and the objects that the render no longer has, and a
  second release of the same render applies nothing. It tests a missing
  Secret and a Secret that cannot be read (both fail before any change),
  a render that is not valid, and the late apply of the Deployment of the
  controller. It tests the guards: a new route rule to a Service of the
  render and a new NetworkPolicy are applied and recorded; each refusal of
  a guard fails the release before any change with the object and the
  field; a render that drops a field of a NetworkPolicy fails too, and
  the same policy without its defaults is not applied; a failed list of the NetworkPolicies stops the release. It also
  tests the release of the
  controller itself: the controller goes last and writes its record
  before the patch; the new process finishes the release; the old image
  that starts again records `failed`; a new process that is not healthy
  restores the previous image. It also tests that `/healthz`,
  `list-targets`, and `get` answer in 200 ms during a release on a runtime
  with one worker thread and a slow disk.
- `src/cluster.rs` tests the release of the controller itself against a
  fake API server: the guard restores the previous image of a new pod that
  does not get ready, and the old image records `failed`. The new process
  waits for the status of its own revision. It also tests the health
  probe in the stabilization window against a fake health endpoint: an
  answer in 4 seconds passes; one failed probe and then passed probes
  pass; a passed probe resets the count of failed polls; 3 failed polls
  in a row fail; a failed last probe fails; a probe over the time limit of
  the target fails with the timeout in the message; a pod that is not
  ready fails at once.
- `src/cluster.rs` tests the apply against a fake API server with a small
  model of server-side apply. A Deployment of a client-side apply loses
  the env and the volume that the new render does not have. The take-over
  is one patch with the `resourceVersion` of the read and one log line.
  The entries of other managers and their fields stay. An object with no
  entry of a client-side apply gets no take-over patch. A
  PersistentVolumeClaim of the old manager `kubectl` keeps its spec. After
  a conflict, the take-over reads the object again; after 5 conflicts,
  the release does not apply the object.
- `src/cluster.rs` also tests the plan and the apply against the fake API
  server. A Deployment of a client-side apply with a render that changes
  no field is changed one time: it loses the env and the volume of the
  client-side apply, and the next plan applies nothing. A render that
  only drops an env of the `Apply` entry of `magi-release` is changed,
  and the env is gone. Each test checks the log line with the cause.
- `src/cluster.rs` tests the rollouts of the apply through a release
  against the fake API server. The fake server increments the generation
  of an object when its spec changes. An apply that changes the pod
  template of a Deployment with no item makes the release wait until the
  new pod is ready. Only then does the release patch the image of the
  item. The test checks the log line and its time. An apply that changes
  only a label of a Deployment does not make the release wait, also when
  its pods are not ready. A rollout that times out fails the release
  before its items: no image patch, the message with the Deployment and
  its state, and the result `rolled-back`.
- `src/render.rs` tests the walk of a `fieldsV1` set: map fields, list
  items by `name`, `mountPath`, and port with the default protocol,
  fields of a list item, set items, and null fields. It also tests that
  only a client-side `Update` entry on the main resource and the `Apply`
  entry of `magi-release` count.
- `tests/service.rs` tests the same through a release: a render that only
  drops an env is applied, and the env is gone; an unchanged render with
  the fields of the `Apply` entry is not applied; an object with a
  client-side entry is applied one time, the entries of other managers
  stay, and the next release applies nothing.
- `tests/kube.rs` uses kube context `default` (`MAGI_TEST_KUBE_CONTEXT`) and
  namespace `magi-release-test` only. It creates Deployment `release-probe`
  with a public image. It releases a good image, then a missing image tag,
  then an image with a failed health path, then a failed and a passed
  preflight. It makes sure that the failed ones roll back and that no
  preflight pod stays. It deletes the Deployment at the end. It uses `proxy` health
  checks, because the test host cannot reach pod IPs.

## Limits

- One replica only. The JSON-lines file is not shared.
- The watch does not see its own controller stop.
- One release at a time. There is no cancel operation.
- Only Deployments, and only one container of each Deployment.
- The restore does not do a health check. It waits for the rollout only.
- A restart during a release restores the previous images. The release
  of the controller itself is the exception.
- The controller cannot apply its own Role. A person applies
  `deploy/rbac.yaml`.
- The guard pod runs the previous image. Thus the first version that
  releases itself must be installed by hand.
- The live test covers `proxy` health checks only. `direct` checks need a
  network path from the controller pod to the target pods.
- The image is built for amd64 only.
