# release

The release controller applies container images to Kubernetes Deployments.
It waits for each rollout, checks the health of the new pods, and rolls back
all items of a release if one item fails. It is written in Rust.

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
| `create` | `release:operate` | Records the release with status `pending` and puts it in the queue. |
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

Every call needs a bearer token from `lib/authn`. The controller verifies the
issuer, the key ID, the Ed25519 signature, and the expiry.

### Release process

1. Validate the targets and images. Reject an unknown or repeated target.
2. In the queue, run one release at a time.
3. Read and record the current image of each item (`previous_image`).
4. For each item, in the order of the list:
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
5. During the stabilization window, check all pods of the new ReplicaSet of
   each item every 2 seconds. Each pod must be ready and must not restart.
   If the target has `health_path`, each pod must answer `GET <health_path>`
   with 2xx.
6. Set the status to `succeeded`.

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
| `--auth-keys` | `MAGI_AUTH_KEYS` | none. Comma-separated issuer key files. Only `public_key` is read. With no keys, all calls are rejected. |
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
    preflight_args: [preflight]     # optional; the arguments of the preflight run
    preflight_timeout_seconds: 120  # optional; default 120
    timeout_seconds: 180     # optional; local only
    stabilize_seconds: 20    # optional; local only
    controller: false        # optional; true for the Deployment of this controller (one target only)
```

The controller reads the file at start. Restart it after a change.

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

- `src/auth.rs` verifies tokens from `testdata/authn-vector.json`. Go
  `lib/authn` makes this file. To make it again:
  `cd testdata/gen && GOWORK=off go run . > ../authn-vector.json`.
- `tests/service.rs` calls every operation through the HTTP transport with
  a fake cluster. It tests success, manual rollback, rollout failure, health
  failure, restore failure, queue order, item order with preflight,
  preflight failure of the first and of a later item, restart recovery,
  validation, and authorization. It also tests the release of the
  controller itself: the controller goes last and writes its record
  before the patch; the new process finishes the release; the old image
  that starts again records `failed`; a new process that is not healthy
  restores the previous image. It also tests that `/healthz`,
  `list-targets`, and `get` answer in 200 ms during a release on a runtime
  with one worker thread and a slow disk.
- `src/cluster.rs` tests the release of the controller itself against a
  fake API server: the guard restores the previous image of a new pod that
  does not get ready, and the old image records `failed`. The new process
  waits for the status of its own revision.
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
- The targets file is read only at start.
- The live test covers `proxy` health checks only. `direct` checks need a
  network path from the controller pod to the target pods.
- The image is built for amd64 only.
