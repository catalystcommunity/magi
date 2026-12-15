# Deployment

This guide installs Magi in one Kubernetes namespace. Execution environments
run in a second namespace. Model and speech engines can run on other hosts.

The repository holds no private values. Keep them in a values file and in
credential files outside the repository.

## Parts

| Part | Where | Notes |
| --- | --- | --- |
| Primitives and `magi` | namespace `magi` | One Deployment and Service each |
| Model catalog | namespace `magi` | `primitives/models`; the models of each task (`docs/models.md`) |
| Apprentice worker | namespace `magi` | Claims `apprentice` workflow steps |
| Environments | namespace `magi-envs` | Pods that the execution service creates |
| PostgreSQL | namespace `magi` | CloudNativePG cluster `magi-db`, one database per primitive (`base/postgres.yaml`) |
| Corndogs | namespace `magi` | Task state for the workflow service; only workflow can connect |
| Image registry | namespace `magi` | `registry/registry.yaml`; Magi's own credentials |
| Model | any host | OpenAI-compatible Chat Completions endpoint |
| Speech engines | any host | `primitives/speech/engine/install.sh --provision HOST` |
| Egress proxy | namespace `magi` | Optional (`EGRESS=true`); the only route out for environments with network `proxy` and for Linux runner sandboxes |

## Image registry

The registry uses its own generated credential. Nodes pull from
`localhost:30500`, because kube-proxy accepts localhost NodePorts and
containerd uses plain HTTP for localhost. This needs kube-proxy in iptables
mode with localhost NodePorts (the default).

1. Make a credential file `registry.json` with `username` and `password`.
2. Make an htpasswd file with bcrypt (`htpasswd -nBi magi`).
3. Create Secret `registry-htpasswd` in `magi`. Then render and apply the
   registry with the PostgreSQL cluster ("Install or update").
4. Create Secret `magi-registry` (type `kubernetes.io/dockerconfigjson`, server
   `localhost:30500`) in each namespace that pulls Magi images.
5. Run `tools/registry-forward.sh` to push through a port-forward.

## Credentials

Make the issuer key and the service tokens with the identity command:

```sh
identity keygen --issuer magi --out issuer.json --public issuer-public.json
identity mint --key issuer.json --subject service:magi --ttl 2160h --out token-magi \
  --scopes conversation:act-as,conversation:admin,knowledge:act-as,knowledge:read-all,knowledge:undo,knowledge:promote,artifacts:act-as,workflow:act-as,workflow:worker,execution:act-as,source:act-as,release:operate,release:read,speech:lexicon,egress:review,egress:read,identity:act-as,identity:present,identity:roles,credentials:act-as,credentials:read,models:measure
identity mint --key issuer.json --subject service:apprentice --ttl 2160h --out token-apprentice \
  --scopes workflow:worker,execution:act-as,artifacts:act-as
```

The scopes of `service:magi` are the list `serviceScopes` in
`magi/compose/clients.go`, with the call of Magi that needs each scope. A
test keeps the two lists equal: when Magi needs a new scope, change both.

The scope `models:measure` lets Magi record the GPU memory of the models
of the inference hosts in the model catalog (`docs/models.md`, "Placement
controller"). A token with no such scope makes each measure fail with a
warning in the log, and the catalog learns no need. Mint the token again
with the scope.

Create these Secrets in namespace `magi`:

| Secret | Key | Content |
| --- | --- | --- |
| `magi-auth-public` | `issuer.json` | Public issuer key; every service mounts it |
| `magi-issuer` | `issuer.json` | Private issuer key; only identity mounts it |
| `magi-token-magi` | `token` | Service token of `magi` |
| `magi-token-apprentice` | `token` | Service token of the apprentice worker |
| `magi-model` | `api-key` | Model API key |
| `magi-speech-engine` | `token` | Speech engine token |
| `magi-inference-token` | `token` | With `PERSONA_LOCAL_URL`: a token with the scope `inference:use`, signed by an issuer key in the `auth_keys` of the inference host |
| `magi-linkkeys` | `runtime.json` | LinkKeys relying-party runtime file (see `primitives/identity/README.md`) |

## Values file

```sh
NAMESPACE=magi
ENV_NAMESPACE=magi-envs
PUBLIC_HOST=magi.example.local
PUBLIC_ROUTE=true
GATEWAY_NAME=contour
GATEWAY_NAMESPACE=projectcontour
GATEWAY_SECTION=http
MODEL_BASE_URL=http://model.example.local:8091/v1
MODEL_NAME=magi-coder
PERSONA_LOCAL_URL=            # optional: an inference host (primitives/inference) that the persona tries first; Secret magi-inference-token
PERSONA_LOCAL_MODEL=          # optional: the model name on that host (default "local")
PERSONA_PROVIDER_FIRST=       # optional: true puts MODEL_* before the local hosts for the persona (a model comparison); the librarian keeps the local hosts
LIBRARIAN_PROVIDER=           # optional: true puts MODEL_* first for the librarian and the note taker (a model comparison of the knowledge import)
STORAGE_CLASS=                # optional: the storage class of the volumes; empty: the default class of the cluster
DB_INSTANCES=                 # optional: the number of PostgreSQL instances; empty: 2 (a primary and a standby)
SPEECH_STT_URL=http://speech.example.local:8092
SPEECH_TTS_URL=http://speech.example.local:8093
SPEECH_TURN_URL=              # optional: speech detection and turn classifier engine (speech engine host, port 8095)
SPEECH_SPEAKER_URL=           # optional: voice print and extraction engine (speech engine host, port 8096)
ALLOWED_DOMAINS=example.local
SESSION_IDLE=                 # optional: a sign in ends after this time with no use (Go duration, for example 24h or 72h); empty: 24h
ENV_IMAGE=localhost:30500/magi/dev-env:TAG
RUNNER=                       # optional: default runner for code changes
PUBLISHER=                    # optional: runner that pushes merged changes upstream; its token needs the scope magi:publish
ADMINS=                       # optional: user subjects for operator calls, comma-separated
LEXICON_EDITORS=              # optional: user subjects that can change the household lexicon; empty: ADMINS
WATCHES=                      # optional: true mounts ConfigMap magi-watches (watches.json) into magi: the sites that Magi looks at
EGRESS=                       # optional: true adds the egress proxy (see "Egress proxy")
EGRESS_RULES=                 # optional: true mounts ConfigMap magi-egress-rules into magi
EGRESS_SSH=                   # optional: true lets the proxy end SSH (Secret magi-egress-ssh-key)
MODEL_EGRESS=                 # optional, with EGRESS: true sends the model calls of magi and apprentice through the proxy
GEMINI_KEY=                   # optional: the key of the catalog models with key_ref "gemini" (MAGI_MODEL_KEY_GEMINI on magi); with MODEL_EGRESS: magi-secret-gemini
DETECTOR_URL=                 # optional: the prompt injection detector engine (speech engine host, port 8094; Secret magi-speech-engine)
DETECTOR_MODE=                # optional: flag (default; pass now, tell the person later) or review (block a finding for an admin)
DETECTOR_THRESHOLD=           # optional: 0.98
```

The PostgreSQL cluster has two instances. When the primary fails, the
operator promotes the standby, and the services connect again through
`magi-db-rw`. The release controller watches the database instances and
the services (`MAGI_RELEASE_DATABASE` and `MAGI_RELEASE_SERVICES`, set by
`render.py`): it restarts a part that stays not ready, and Magi tells the
admins each incident and looks with a model at what the restart did not
repair (`docs/decisions/0015-health.md`, `primitives/release/README.md`,
"Watch"). Apply `primitives/release/deploy/rbac.yaml` again after an
update: the diagnosis reads the events of a pod.

A database that `postgres.yaml` adds later is not made in an existing
cluster (`postInitSQL` runs one time). Make it by hand, for example:
`kubectl -n magi exec magi-db-1 -- psql -c 'CREATE DATABASE speech OWNER magi'`.

## Egress proxy

The egress proxy (`primitives/egress`) is optional. With `EGRESS=true`, an
environment with network `proxy` can connect only to the proxy, and the
proxy is its only route out. Read `docs/egress-proxy.md` first.

1. Make the CA and the environment key with the proxy command. Keep the
   files outside the repository:

   ```sh
   magi-egress ca --out DIR          # DIR/ca.crt, DIR/ca.key (mode 600)
   magi-egress key --out DIR/env.key # mode 600
   identity mint --key issuer.json --subject service:egress --ttl 2160h --out token-egress --scopes magi:egress
   ```

2. Make sure that the `service:magi` token has `egress:read` and
   `egress:review` (see "Credentials"). Mint it again if it does not.
   Magi keeps egress reviews in the artifacts service, so the token needs
   `artifacts:act-as` too.
3. Create these objects in namespace `magi`:

   | Object | Key | Content |
   | --- | --- | --- |
   | Secret `magi-egress-ca-key` | `ca.key` | CA private key; only the proxy mounts it |
   | ConfigMap `magi-egress-ca` | `ca.crt` | CA certificate; the proxy, execution, and Magi mount it |
   | Secret `magi-egress-env-key` | `key` | Environment key; the proxy, execution, and Magi mount it |
   | Secret `magi-token-egress` | `token` | Token of `service:egress` |
   | Secret `magi-egress-secrets` | one key for each secret | The secret values. The key is the secret id. It can be empty. |
   | ConfigMap `magi-egress-policy` | `policy.json` | Destinations, secret hosts, and plugin grants (`primitives/egress/README.md`) |
   | ConfigMap `magi-egress-rules` | `rules.json` | Optional (`EGRESS_RULES=true`): placeholder rules and review rules for Magi (`magi/README.md`) |
   | Secret `magi-egress-ssh-key` | `key` | Optional (`EGRESS_SSH=true`): the SSH host key of the proxy (`magi-egress ssh-key`) |
   | ConfigMap `magi-egress-ca` | `ssh.pub` | With `EGRESS_SSH=true`: the public key line that `magi-egress ssh-key` prints; Magi gives it to runner sandboxes, and execution gives it to Pods |
   | Secret `magi-egress-apprentice` | `url` | With `MODEL_EGRESS=true`: `http://svc_apprentice:CRED@egress.NAMESPACE.svc:3128`, where CRED is the hex HMAC-SHA256 of `magi-egress-env:svc_apprentice` with the environment key |

   With `MODEL_EGRESS=true`, Magi and the apprentice do not mount
   `magi-model`. They send the placeholder `magi-secret-model` as the key,
   and the proxy puts the key in its place:
   - `magi-egress-secrets` has the key `model` (the provider key). Copy it
     in the cluster, so that it is not written out:
     `m=$(kubectl -n magi get secret magi-model -o jsonpath='{.data.api-key}'); kubectl -n magi patch secret magi-egress-secrets --type merge -p "{\"data\":{\"model\":\"$m\"}}"`.
   - The policy has the secret `{"id": "model", "hosts": ["<provider host>"]}`
     and the destinations of the provider and of the inference host.
   - `rules.json` has the placeholder rule `{"placeholder":
     "magi-secret-model", "secret": "model", "hosts": ["<provider host>"],
     "place": "header:authorization", "owners": ["service:magi",
     "service:apprentice"]}`.
   - With `GEMINI_KEY=magi-secret-gemini`: `magi-egress-secrets` has the
     key `gemini` (the Gemini API key). The policy has the secret
     `{"id": "gemini", "hosts": ["generativelanguage.googleapis.com"]}` and
     the destination `generativelanguage.googleapis.com`. `rules.json` has
     the placeholder rule `{"placeholder": "magi-secret-gemini", "secret":
     "gemini", "hosts": ["generativelanguage.googleapis.com"], "place":
     "header:authorization", "owners": ["service:magi"]}`. Only Magi sends
     this placeholder: runners and the apprentice call the catalog models
     through the model proxy of Magi.
4. Get the plugin digests for the grants in the policy. The image has no
   shell, so copy the file out:
   `docker create --name e IMAGE && docker cp e:/opt/magi/plugins/SHA256SUMS - | tar -xO; docker rm e`.
   A release of a change of the proxy keeps the plugins of the running
   image, so the grants stay correct ("Services that a release rolls
   out").
5. Render and apply. Code-change environments in the cluster then use
   `network: "proxy"`. Runner sandboxes (bubblewrap) send their traffic
   through `GET /runner/egress` on Magi; the route has no request timeout.
   Put the hosts that the checks need (module proxies, crate registries)
   in the policy destinations.

## Calendar and Longhouse

`GRANTS=true` makes Magi a LinkKeys application that holds act-as grants
(`docs/connections.md`). Make the Secret `magi-grants` with the key
`app-keys.json` (from `identity app-keys generate` and `enroll`). Make the
Secret `magi-credentials` with the key `credential-key.txt` (from
`credentials keygen`). Only the credentials service mounts it. Set
`CATALYSTCAL_URL` and `LONGHOUSE_URL` to the public URLs. The service token
of Magi needs the scopes `identity:act-as` and `identity:present` (calendar
grants), and `credentials:act-as` and `credentials:read` (Longhouse
sessions). Magi also needs `identity:roles`, because it edits the role
assignments of the identity primitive.

The credentials service uses the database `identity`. At start it copies
the rows of `identity_credentials` one time
(`primitives/credentials/README.md`). An installation where identity kept
the credentials before must use the same key:

1. Make the Secret `magi-credentials` with the old `credential-key.txt` of
   the Secret `magi-grants`.
2. Mint the service token of Magi again with the new scopes ("Credentials").
3. Deploy. Then remove `credential-key.txt` from `magi-grants`.

With
`EGRESS=true`, the calls go through the egress proxy as `svc_magi`: put
both hosts in the policy destinations with `"environments": ["svc_magi"]`.

## Web search

`SEARCH=true` (with `EGRESS=true`) adds the SearXNG service `search`. Only
the Magi pod can reach it (NetworkPolicy). `SEARCH_IMAGE` is the image, for
example a copy of `docker.io/searxng/searxng:<tag>@sha256:<digest>` in the
Magi registry.

1. Write the settings and make the Secret. The file has the proxy
   credential of `svc_searxng`; the script does not print it:

   ```sh
   deploy/search-settings.py --namespace magi --env-key <egress env.key> --out settings.yml
   kubectl -n magi create secret generic magi-search-settings --from-file=settings.yml
   ```

2. Add to the egress policy the engine hosts for `svc_searxng`
   (`deploy/search-settings.py --hosts --namespace x --env-key x --out x`
   prints them) and `{"host": "*", "environments": ["svc_search"]}` for
   the pages that the personas read. Magi refuses private addresses for
   `svc_search` (`magi/compose/search.go`).
3. Restart the egress proxy, so that it reads the policy.

## Install or update

```sh
tools/build-web.sh                       # when the web client changed (builds tsgo with Go; no Node)
tools/build-images.sh                    # builds and pushes; writes .build/images.env
python3 deploy/render.py --base --values VALUES.env | kubectl apply -f -   # PostgreSQL and the registry
kubectl apply -f primitives/execution/deploy/rbac.yaml
kubectl apply -f primitives/release/deploy/rbac.yaml
python3 deploy/render.py --images .build/images.env --values VALUES.env > out.json
kubectl apply -f out.json
```

Corndogs is an image from outside of this repository. `tools/build-images.sh`
has its version and its digest, and writes them to `.build/images.env`. For a
new Corndogs version, change that line, and change the Go client in
`primitives/workflow/go.mod` to the commit of the same release. Apply
`corndogs` first, then `workflow`.

Use `--only name,name` to render a subset. The public route sends `/login/`
and `/rpc/IdentityService/` to identity and all other paths to `magi`.
Every API call except login needs a token.

## Model use

Each persona reply records the model that wrote it (`generated_by`). With
a local inference host first in `PERSONA_LOCAL_URL`, this shows how often
the local model answers and how often the remote provider answers. The
command uses the API with your sign-in, from any machine. It counts only
your own conversation:

```sh
magi usage -days 7    # your replies by model in the last 7 days
```

The `persona turn` log line of `magi` also gives the time and the endpoints
that were skipped, with the reason.

With `PERSONA_LOCAL_URL`, the librarian (`MAGI_LIBRARIAN_MODELS`) uses only
the local host. When the host is busy, utterances stay private and not
classified until it is free.

## Source repository

Code changes use the repository named by `MAGI_REPO` (default `magi`) in the
source service. Create it once from a Git bundle with `create-repo`.

## Restarts

A restart or release of a service without a volume drops no request:

- The new pod starts and becomes ready before the old pod stops
  (`maxUnavailable: 0`, `maxSurge: 1`).
- On SIGTERM, `lib/rpc` drains. Responses close their connections, so
  clients connect to the new pod. The server accepts requests for 5 s, then
  waits up to 35 s for open requests, also long polls (25 s maximum).
- `terminationGracePeriodSeconds` is 50, longer than the drain.

A service with a volume (`artifacts`, `source`, `release`, `corndogs`) uses
`Recreate`, because its volume is ReadWriteOnce. Calls to it fail while its
pod restarts.

The pod of `corndogs` has a second container, `probe`, with the workflow
image. Its readiness probe writes to the queue. When the volume cannot
write, the pod becomes not ready, and the release controller restarts it
(`primitives/workflow/README.md`, "Write probe").

A task must live through a restart of each other part. Record 0020
(`docs/decisions/0020-restarts.md`) has the rules and what is not done
yet.

## Release order and checks

Apply a service before the services that call it, also by hand. A client
that is built from a newer contract can need a field that an older server
does not send ("csil cbor: missing field").

Each release of `magi` through the release controller does these checks:

1. Preflight: the new image runs `magi-server preflight` in one pod, with
   the pod spec of the Deployment. It calls one read operation of each
   service that Magi uses. When a call fails, the release stops before it
   changes the Deployment.
2. Stabilization: each new pod must answer `GET /healthz/deps` (the same
   calls) with 200. Else the controller rolls back.

The readiness probe stays `/healthz`. A release with more items applies
them in the order of the list, and runs the preflight of each item after
the items before it are applied: list a server before its clients.

With `EGRESS=true`, the egress proxy is a server of Magi. The preflight
and `/healthz/deps` also call `list-flows` of the egress API. The
NetworkPolicy `egress` lets the preflight pod of Magi (label
`magi.release/preflight=magi`) reach port 8080. It also lets the release
controller (label `app.kubernetes.io/name=release`) reach port 8080: the
controller checks `GET /healthz` of a new egress pod. A change that adds a
NetworkPolicy rule that the release needs must be applied with
`render.py` before the release, because a release does not apply
`render.py`.

## Services that a release rolls out

The release step of a merged change rolls out these services with Magi
when the change touches them (`magi/README.md`). They go before Magi,
because Magi is their client. The release controller goes last:

| Service | Image of the release |
| --- | --- |
| artifacts, conversation, credentials, identity, knowledge, models, speech, workflow | The Go binary on the static base |
| `release` (the release controller) | The static Rust binary on the static base; it rolls out last |
| `egress` (with `EGRESS=true`) | The static proxy binary, and the plugins of the image that egress runs now |

`render.py` gives each of them a release target in the ConfigMap
`release-targets`. The Role of the release controller covers each
Deployment of the namespace.

The release does not roll out these parts:

- `execution` and `source`. Their images come from a Dockerfile.
- `egress`, when the change touches its plugins
  (`primitives/egress/plugins/`, `contracts/egress.wit`). The policy grants
  each plugin by its digest, so a person must change the grants. The
  release also leaves egress out when it has no release target or when it
  runs an image from another registry.
- The Role of the release controller (`primitives/release/deploy/rbac.yaml`).
  The step tells it in the task.

For each service that a release leaves out, Magi sends a health event to
the system feed of each admin. The urgency is `normal`. The title is
"Deploy by hand:" and the names. Magi sends no second event about a
service while an event that names it is open. Do these steps from a
checkout of the default branch:

1. Build and push the images, for example:
   `tools/build-images.sh execution source`.
2. When the plugins of egress changed, get the new digests (step 4 of
   "Egress proxy"). Put them in the plugin grants of the ConfigMap
   `magi-egress-policy`, and apply it.
3. Render and apply only these services:

   ```sh
   python3 deploy/render.py --images .build/images.env --values VALUES.env --only execution,source > out.json
   kubectl apply -f out.json
   ```

4. Acknowledge the event.

## Limits

- One replica of each service. The source service and the release controller
  must stay at one replica.
- All primitives use one PostgreSQL owner role, in separate databases.
- Magi releases its own `magi` Deployment, the Go services that are one
  static binary, the release controller, and the egress proxy
  (`magi/README.md`). A merged change to execution or source is not
  released: Magi sends a health event, and you deploy it as in "Services
  that a release rolls out". The release controller cannot apply its own
  Role: apply `primitives/release/deploy/rbac.yaml` after a change of it.
- Without a runner, the hosted `magi` repository does not follow GitHub.
  Update it with `tools/seed-repo.py --update` after you push, or a release
  rebuilds old code. With a runner (`RUNNER` in the values file, see
  `magi/README.md`), tasks start from the upstream and publish to it.
