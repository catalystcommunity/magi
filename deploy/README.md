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
| `magi-linkkeys` | `runtime.json` | With `GRANTS=true`: LinkKeys relying-party runtime file of the act-as grants (see `primitives/identity/README.md`) |
| `magi-linkchain-magi` | `credential` | The linkchain service credential of `service:magi` (see "Linkchain credential of magi") |
| `magi-linkchain-apprentice` | `credential` | Optional (`APPRENTICE_LINKCHAIN_SECRET`): the linkchain service credential of `service:apprentice` (see "Linkchain credentials of the egress proxy and the apprentice") |

## Linkchain credential of magi

Magi gets its own tokens from linkchain (`lib/authn/README.md`, "Own
tokens"). Then magi does not use the token in `magi-token-magi`. Keep that
Secret: `render.py` still mounts it (`MAGI_SERVICE_TOKEN_FILE`).

1. In linkchain, give the subject `service:magi` a role, for example
   `svc.magi` (`set-subject-roles`). In the audience `magi`, map the role
   to the scopes of `service:magi` in "Credentials" (`set-role-scopes`).
   A linkchain token gets its scopes from this map.
2. Mint the service credential of `service:magi` in linkchain. Use the
   operation `mint` of `AdminService` with a token that has the scope
   `linkchain:admin`. Refer to the linkchain README ("Move from Magi",
   step 5) and to linkchain `docs/design.md` (section 5.1 and the
   "service credential" rows). A service credential lasts 365 days at
   most, and it does not renew.
3. Write the credential to a file with the name `credential`, with mode
   600.
4. Create the Secret:

   ```sh
   kubectl -n magi create secret generic magi-linkchain-magi --from-file=credential=./credential
   ```

5. Delete the local file `credential`.
6. Set `LINKCHAIN_URL` to the public URL of linkchain in the values file
   (see "Values file"). Render and apply.

`render.py` mounts the Secret at `/etc/magi/linkchain`. It sets
`MAGI_LINKCHAIN_URL` and `MAGI_LINKCHAIN_CREDENTIAL_FILE` for magi. It
does not make the Secret. When the Secret is not there, the release
controller stops the release before it changes an object.

Before the credential expires, mint a new one and replace the Secret:

```sh
kubectl -n magi create secret generic magi-linkchain-magi --from-file=credential=./credential \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl -n magi rollout restart deployment/magi
```

Magi reads the credential file only when it starts, so restart it.

The runners and the inference hosts get their own linkchain credentials
in their configuration files (`magi/README.md`, "Runners", and
`primitives/inference/README.md`).

## Linkchain credentials of the egress proxy and the apprentice

The egress proxy and the apprentice can get their own tokens from
linkchain, as magi does (`primitives/egress/README.md`, "Token for Magi",
and `primitives/apprentice/README.md`, "Own token for Magi"). Two values
select this:

| Value | Program | Example Secret | Subject |
| --- | --- | --- | --- |
| `EGRESS_LINKCHAIN_SECRET` | the egress proxy | `magi-linkchain-egress` | `service:egress` |
| `APPRENTICE_LINKCHAIN_SECRET` | the apprentice | `magi-linkchain-apprentice` | `service:apprentice` |

1. In linkchain, give the subject a role, and map the role to its scopes
   in the audience `magi`, as in step 1 of "Linkchain credential of
   magi". Use the scopes of the token of the subject in
   `magi-token-egress` or `magi-token-apprentice`.
2. Mint the service credential of the subject, as in step 2 of
   "Linkchain credential of magi".
3. Write the credential to a file with the name `credential`, with mode
   600.
4. Create the Secret, for example:

   ```sh
   kubectl -n magi create secret generic magi-linkchain-egress --from-file=credential=./credential
   ```

5. Delete the local file `credential`.
6. Set the value to the name of the Secret in the values file, for
   example `EGRESS_LINKCHAIN_SECRET=magi-linkchain-egress`. Render and
   apply.

With the value, `render.py` mounts the Secret at `/etc/magi/linkchain` in
the program. It sets `MAGI_LINKCHAIN_URL` (from `LINKCHAIN_URL`) and
`MAGI_LINKCHAIN_CREDENTIAL_FILE`. It does not make the Secret. When the
Secret is not there, the release controller stops the release before it
changes an object.

- A value needs `LINKCHAIN_URL`. Without it, the render stops.
- Keep the Secrets `magi-token-egress` and `magi-token-apprentice`.
  `render.py` still mounts them. The program uses its token file again
  when you remove the value.
- Without the value, the program uses its token file, and the render is
  the same as before.

Before the credential expires, mint a new one, and replace the Secret as
for magi. Then restart the program, for example
`kubectl -n magi rollout restart deployment/egress`. A service credential
does not renew.

## Sign-in through linkchain

People sign in through linkchain (`magi/README.md`, "Sign-in"). The
identity service of Magi has no sign-in.

1. Set `LINKCHAIN_URL` to the public URL of linkchain. `render.py` sets
   `MAGI_LINKCHAIN_PUBLIC_URL` for magi. The page of Magi gives this URL
   to the clients. `LINKCHAIN_URL` also needs the Secret
   `magi-linkchain-magi` (see "Linkchain credential of magi").
2. In linkchain, make sure that the audience `magi` has these
   `redirect_uris`:
   - the origin of Magi, for example `https://magi.example.local`. The
     web client returns there after the sign-in. The web client calls
     linkchain directly, and linkchain sends CORS headers only for these
     origins.
   - `community.catalyst.magi:`, for the Android app.

   The dev installation has them. Use `get-audience` to read them, and
   `put-audience` to change them.
3. Make sure that each person who uses Magi has a role in the audience
   `magi` (linkchain `docs/design.md`, section 6.2).

`render.py` stops with an error when the values file has no
`LINKCHAIN_URL`.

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
SESSION_IDLE=                 # optional: identity: a login session of the old sign-in ends after this time with no refresh (Go duration, for example 24h or 72h); empty: 24h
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
LINKCHAIN_URL=https://linkchain.example.local   # the public URL of linkchain: people sign in there (see "Sign-in through linkchain"), and magi gets its own tokens there (Secret magi-linkchain-magi, see "Linkchain credential of magi")
EGRESS_LINKCHAIN_SECRET=      # optional: the Secret with the linkchain credential of the egress proxy, for example magi-linkchain-egress; empty: the token file (see "Linkchain credentials of the egress proxy and the apprentice")
APPRENTICE_LINKCHAIN_SECRET=  # optional: the Secret with the linkchain credential of the apprentice, for example magi-linkchain-apprentice; empty: the token file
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
   | Secret `magi-linkchain-egress` | `credential` | Optional (`EGRESS_LINKCHAIN_SECRET`): the linkchain service credential of `service:egress`; with it, the proxy does not use `magi-token-egress` (see "Linkchain credentials of the egress proxy and the apprentice") |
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
`app-keys.json` (from `identity app-keys generate` and `enroll`), and the
Secret `magi-linkkeys` with the RP runtime file. Make the
Secret `magi-credentials` with the key `credential-key.txt` (from
`credentials keygen`). Only the credentials service mounts it. Set
`CATALYSTCAL_URL` and `LONGHOUSE_URL` to the public URLs. The service token
of Magi needs the scopes `identity:act-as` and `identity:present` (calendar
grants), and `credentials:act-as` and `credentials:read` (Longhouse
sessions). Magi also needs `identity:roles`, because it edits the role
assignments of the identity primitive.

LinkKeys refuses Ed25519 application keys after 2027-01-21. A file from
`generate` before the post-quantum keys has Ed25519 keys. Before that date,
run `identity app-keys pq-migrate` on that file and put the new file in
`magi-grants` ("Move to post-quantum keys" in
`primitives/identity/README.md`).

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
python3 deploy/render.py --base --values VALUES.env | kubectl apply -f -   # the Namespace, PostgreSQL, and the registry
kubectl apply -f primitives/execution/deploy/rbac.yaml
kubectl apply -f primitives/release/deploy/rbac.yaml
python3 deploy/render.py --images .build/images.env --values VALUES.env > out.json
kubectl apply -f out.json
```

After the first install, a merged change needs no manual render. The
release step of Magi renders the released commit and applies the rendered
objects before the image rollout ("Render of a release"). A change that
adds a primitive thus deploys it: the image, the Deployment, the Service,
the route rule, the env of `magi`, and the release target. A change that
asks for more privileges, changes the network isolation, or adds a public
host is the exception: the release refuses it, and a person applies it by
hand ("Guards of a release").

`--base` renders the Namespace with these pod security labels:

| Label | Value |
| --- | --- |
| `pod-security.kubernetes.io/enforce` | `baseline` |
| `pod-security.kubernetes.io/warn` | `restricted` |
| `pod-security.kubernetes.io/audit` | `restricted` |

Kubernetes thus refuses a privileged pod, a host path, and a host namespace
in the namespace, also from a person. The release never applies a
Namespace, so a commit cannot change these labels. Apply `--base` again to
add the labels to an installation from before this change.

Corndogs is an image from outside of this repository. `tools/build-images.sh`
has its version and its digest, and writes them to `.build/images.env`. For a
new Corndogs version, change that line, and change the Go client in
`primitives/workflow/go.mod` to the commit of the same release. Apply
`corndogs` first, then `workflow`.

Corndogs keeps each completed task in its archive for
`CORNDOGS_ARCHIVE_RETENTION`. The render sets 720h (30 days). After this
time, Corndogs deletes the task, so the volume does not fill. The workflow
database keeps the state of each run, so the delete loses no run. Workflow
reads a completed task from the queue only in the minutes after the task
completes. A repeated submit finds its task through a receipt. Corndogs keeps
each receipt for `CORNDOGS_RECEIPT_RETENTION` (default 1h). Do not set the
archive retention shorter than the receipt retention. The value needs
Corndogs 0.8.4 or later.

The first start of Corndogs 0.9.1 on an older volume makes an index of the
archive. This start takes longer than a usual start, and the pod can be not
ready during this time. The corndogs container has no liveness probe, so
Kubernetes does not stop it. The watch of the release controller restarts
the pod only when it is not ready for 3 minutes.

Use `--only name,name` to render a subset. The public route sends
`/login/grant/` (the act-as grant callback) and `/rpc/IdentityService/` to
identity and all other paths to `magi`. Every API call needs a token.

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
controller checks `GET /healthz` of a new egress pod. With `GRANTS=true`,
the preflight and `/healthz/deps` also call `list-credentials` of the
credentials service for the owner `persona:magi`. The service refuses a
list of a service with no owner, so the check names that owner. The
service token needs `credentials:read`. A release applies a new NetworkPolicy of its commit
before the preflight ("Render of a release"). A release does not change an
existing NetworkPolicy ("Guards of a release"). Apply a new rule of an
existing NetworkPolicy by hand before the release.

## Render of a release

A release of a merged change applies the deploy manifests of the released
commit. No person runs `render.py` for a change, also not for a new
primitive:

1. `render.py` puts the values file into the ConfigMap
   `magi-render-values`. `magi` mounts it (`MAGI_RENDER_VALUES`). The
   values file has no secrets: the secrets are Secrets.
2. The runner that builds the release (scope `magi:publish`) gets the
   values from Magi. It runs `render.py --release` on the released commit.
   Each image of that render is the placeholder `magi-release-image/<name>`.
3. The image list of the release comes from the ConfigMap
   `release-targets` of that render, not from the live targets. A new
   primitive has a target there, so the release builds and pushes its
   image.
4. The release controller compares each rendered object with the live
   object. When an object is new, or differs in more than its images (a
   new env, a new route rule, a changed ConfigMap), the controller applies
   each new or changed object before the image rollout. It uses server-side
   apply with the field manager `magi-release`. An existing Deployment
   keeps its image; the rollout then changes the image with its preflight
   and its health checks. A new Deployment gets the image of its release
   item.
5. The release record lists the objects that the release created or
   changed (`applied`). It also lists the objects of the installation that
   the render no longer has (`not_rendered`): each object of a kind below
   with the label `app.kubernetes.io/part-of=magi` in a namespace of the
   render. The field manager does not count, thus the list also has the
   objects that you applied with kubectl (for example the objects of
   `render.py --base`). The release never deletes an object. Delete such an
   object by hand when nothing uses it.

The controller applies only Deployments, Services, ConfigMaps,
PersistentVolumeClaims, NetworkPolicies, and HTTPRoutes. A render with an
other kind fails the release; apply that object by hand.

Secrets stay outside of the repository. Before the release changes
anything, it checks that each Secret of the render exists. When a Secret
is missing (for example `magi-credentials` with `GRANTS=true`), the
release fails and changes nothing. Its message names the Secret. Create
the Secret ("Credentials" and the other sections tell its keys), then
release again.

The first install and the installations before this render need these
steps one time:

1. Apply `primitives/release/deploy/rbac.yaml`. The Role lets the
   controller apply the kinds above and see if a Secret exists. It reads
   only the metadata of a Secret.
2. Render and apply as in "Install or update". This adds the ConfigMap
   `magi-render-values` and its mount in `magi`.

The release controller reads `release-targets` again at each use. A new
target needs no restart of the controller.

### Guards of a release

Before, a release changed only images. Now a commit can create or change
objects. The guards keep a commit from getting more than the installation
gives. When a guard refuses a render, the release fails before any change.
The message names each object and field, and ends with "apply it by hand
(deploy/README.md)". The release refuses these changes:

| Kind | The release refuses |
| --- | --- |
| Deployment (new or changed) | `privileged: true`; `allowPrivilegeEscalation` true or not set; an added capability other than `NET_BIND_SERVICE`; a `hostPath` volume; `hostNetwork`, `hostPID`, or `hostIPC`; a `hostPort`; a `serviceAccountName` other than the one of the live object (`default` for a new Deployment); `automountServiceAccountToken` true or not set, when the live object does not mount the token (the release controller and execution mount it) |
| NetworkPolicy | A change of an existing NetworkPolicy, also a field of the live object that the render does not have (for example `ports` or `from` of a rule, or `policyTypes`). A render that does not have a NetworkPolicy of the installation (label `app.kubernetes.io/part-of=magi`). A new NetworkPolicy is applied. |
| HTTPRoute | A new HTTPRoute. Each difference between the rendered and the live `hostnames` and `parentRefs`, in both directions: a hostname or a `parentRef` that is new or that the render does not have. A render without `hostnames` is a change too: with no hostnames, the route answers each hostname of the listener. A change, a removal, or a new order of an existing rule. Each other field of the live spec that the render does not have or changes. The release adds a new rule only when each backend is a Service of the render. `applied` has each added rule with its path. |
| Namespace | Each Namespace. The Namespace and its pod security labels are in `render.py --base`; a person applies them. |

The release compares each NetworkPolicy and HTTPRoute of the render with
its live object, also when the rendered fields are all in the live object.
A forced server-side apply removes a field that the render dropped.

`render.py` gives each container `allowPrivilegeEscalation: false`, and
each pod `automountServiceAccountToken: false`, except the pods with a
service account. Keep it so in a new service. `deploy/render_test.py`
checks that the render passes each guard.

To apply a refused change by hand:

1. Read the message of the release. Make sure that the change is correct.
2. Check out the merged commit. Run `tools/build-images.sh`.
3. Render the objects of the message:
   `python3 deploy/render.py --images .build/images.env --values VALUES.env --only NAME,NAME > out.json`.
4. Apply them:
   `kubectl apply --server-side --force-conflicts --field-manager=magi-release -f out.json`.
   With the field manager of the release, the next release sees the
   objects as its own.
5. For a NetworkPolicy that the render no longer has, delete it when
   nothing needs it: `kubectl -n magi delete networkpolicy NAME`.
6. Release the change again. The objects are the same as the render now,
   so the guards have nothing to refuse.

## Services that a release rolls out

The release step of a merged change rolls out these services with Magi
when the change touches them (`magi/README.md`). They go before Magi,
because Magi is their client. The release controller goes last:

| Service | Image of the release |
| --- | --- |
| artifacts, conversation, credentials, identity, knowledge, models, speech, workflow | The Go binary on the static base |
| `execution` | The service and envd for amd64 and arm64 on the static base, with the paths, the environment, and the entrypoint of `primitives/execution/Dockerfile` |
| `source` | The new binary on the image that source runs now: the base with git and the user 10001 stays |
| `release` (the release controller) | The static Rust binary on the static base; it rolls out last |
| `egress` (with `EGRESS=true`) | The static proxy binary, and the plugins of the image that egress runs now |

`render.py` gives each of them a release target in the ConfigMap
`release-targets`. The release takes the targets from the render of the
released commit, so a new Go primitive with a target in `render.py` is
released with the change that adds it. The Role of the release controller
covers each Deployment of the namespace.

`tools/build-images.sh` builds the first images of `execution` and
`source` from their Dockerfiles. After that, a release rolls them out when
a change touches `primitives/execution`, `primitives/source`,
`contracts/execution.csil`, `contracts/source.csil`, or `lib/` (but not
`lib/authn-rs`). A release does not change the base of the image of
source. To change that base, build and deploy source by hand (the steps
below).

The release does not roll out these parts:

- `egress`, when the change touches its plugins
  (`primitives/egress/plugins/`, `contracts/egress.wit`). The policy grants
  each plugin by its digest, so a person must change the grants. The
  release also leaves egress out when it has no release target or when it
  runs an image from another registry.
- The Role of the release controller (`primitives/release/deploy/rbac.yaml`).
  The step tells it in the task.
- A missing Secret. The release fails before any change ("Render of a
  release").

For each service that a release leaves out, Magi sends a health event to
the system feed of each admin. The urgency is `normal`. The title is
"Deploy by hand:" and the names. Magi sends no second event about a
service while an event that names it is open. Do these steps from a
checkout of the default branch:

1. Build and push the images, for example:
   `tools/build-images.sh egress`.
2. When the plugins of egress changed, get the new digests (step 4 of
   "Egress proxy"). Put them in the plugin grants of the ConfigMap
   `magi-egress-policy`, and apply it.
3. Render and apply only these services:

   ```sh
   python3 deploy/render.py --images .build/images.env --values VALUES.env --only egress > out.json
   kubectl apply -f out.json
   ```

4. Acknowledge the event.

## Limits

- One replica of each service. The source service and the release controller
  must stay at one replica.
- All primitives use one PostgreSQL owner role, in separate databases.
- Magi releases its own `magi` Deployment, the Go services (execution and
  source too), the release controller, and the egress proxy
  (`magi/README.md`). A release does not change the base of the image of
  source: deploy source by hand for that, as in "Services that a release
  rolls out". The release controller cannot apply its own Role: apply
  `primitives/release/deploy/rbac.yaml` after a change of it.
- Without a runner, the hosted `magi` repository does not follow GitHub.
  Update it with `tools/seed-repo.py --update` after you push, or a release
  rebuilds old code. With a runner (`RUNNER` in the values file, see
  `magi/README.md`), tasks start from the upstream and publish to it.
