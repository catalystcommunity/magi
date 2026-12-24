#!/usr/bin/env python3
"""Render the Kubernetes manifests of one Magi installation.

    deploy/render.py --images .build/images.env --values PRIVATE.env > out.json
    deploy/render.py --base --values PRIVATE.env > base.yaml   (Namespace, PostgreSQL, registry)

The repository holds no private values. The values file supplies them:
  NAMESPACE, ENV_NAMESPACE, PUBLIC_HOST, MODEL_BASE_URL, MODEL_NAME,
  SPEECH_STT_URL, SPEECH_TTS_URL, GATEWAY_NAME, GATEWAY_NAMESPACE,
  GATEWAY_SECTION, ENV_IMAGE, LINKCHAIN_URL.
Optional: STORAGE_CLASS for the volumes (empty: the default class of the
cluster).
Optional: DB_INSTANCES is the number of PostgreSQL instances (default 2:
a primary and a standby).
Optional: PERSONA_LOCAL_URL and PERSONA_LOCAL_MODEL (inference hosts that
the persona tries first, comma-separated in order, one model for each URL;
they need the secret magi-inference-token). http://<name>.revconn/v1 is a
host that connects out to Magi.
Optional: EGRESS=true adds the egress proxy (primitives/egress) and the
"proxy" network for task environments; see deploy/README.md for its secrets
and ConfigMaps. MODEL_EGRESS=true (with EGRESS) sends the model calls of
Magi and the apprentice through the proxy; the provider key is then the
proxy secret "model", and Magi holds only its placeholder.
Optional: GEMINI_KEY is the key of the catalog models with key_ref
"gemini" (MAGI_MODEL_KEY_GEMINI on magi). With MODEL_EGRESS it is the
placeholder magi-secret-gemini of the proxy secret "gemini".
Optional: DETECTOR_URL is the prompt injection detector engine (the engine
"detect" of primitives/speech/engine, with the speech engine token);
DETECTOR_MODE is "flag" (default) or "review", DETECTOR_THRESHOLD 0.98.
Optional: SEARCH=true (with EGRESS) adds SearXNG for web_search (image
SEARCH_IMAGE, Secret magi-search-settings); see deploy/README.md.
Optional: SPEECH_TURN_URL is the speech detection and turn classifier engine
(the engine "turn"), for detect-speech and classify-turn.
Optional: SPEECH_SPEAKER_URL is the voice print and extraction engine (the
engine "speaker"), for verify-speaker.
Optional: LINKCHAIN_ISSUER and LINKCHAIN_JWKS (set both or neither) let
the Go services, magi, egress, and release accept linkchain tokens
(MAGI_LINKCHAIN_ISSUER, MAGI_LINKCHAIN_JWKS; see lib/authn/README.md and
lib/authn-rs/README.md).
LINKCHAIN_URL is the public URL of linkchain. People sign in there: Magi
gives the URL to the web client, the CLI, and the Android app
(MAGI_LINKCHAIN_PUBLIC_URL). Magi also gets its own tokens from linkchain
(MAGI_LINKCHAIN_URL, MAGI_LINKCHAIN_CREDENTIAL_FILE; see
lib/authn/README.md). It needs the Secret magi-linkchain-magi with the
service credential (deploy/README.md, "Linkchain credential of magi").
Optional: EGRESS_LINKCHAIN_SECRET and APPRENTICE_LINKCHAIN_SECRET name the
Secrets with the linkchain credentials of the egress proxy and of the
apprentice (for example magi-linkchain-egress, magi-linkchain-apprentice).
With a value, that program gets its own tokens from linkchain, as magi
does. Without it, the program keeps its token file.
Secrets are created separately (see deploy/README.md).

    deploy/render.py --release --values PRIVATE.env > out.json

renders the objects with the placeholder magi-release-image/<name> as each
image. The release step of Magi renders the released commit this way: the
release controller applies the rendered objects, and the images come from
the release (primitives/release/README.md, "Render"). The ConfigMap
magi-render-values holds the values; Magi gives them to the runner that
builds a release.
"""
import argparse
import collections
import json
import sys
import pathlib


def load_env(path):
    out = {}
    for line in open(path):
        line = line.strip()
        if line and not line.startswith("#") and "=" in line:
            k, v = line.split("=", 1)
            out[k] = v
    return out


LABELS = {"app.kubernetes.io/part-of": "magi"}

# The key placeholder of the model provider (MODEL_EGRESS).
MODEL_PLACEHOLDER = "magi-secret-model"
# The prefix of each key placeholder of the egress proxy.
PLACEHOLDER_PREFIX = "magi-secret-"
# The image of each container in a render for a release (--release). The
# release controller keeps the image of an existing Deployment and gives a
# new Deployment the image of its release item
# (primitives/release/src/render.rs, IMAGE_PLACEHOLDER).
IMAGE_PLACEHOLDER = "magi-release-image/"
# The ConfigMap with the values of the installation, and where magi mounts
# it (MAGI_RENDER_VALUES).
VALUES_CONFIGMAP = "magi-render-values"
VALUES_DIR = "/etc/magi/render"
# The label of the preflight pods of the release controller
# (primitives/release/src/cluster.rs, LABEL_PREFLIGHT); the value is the
# Deployment.
PREFLIGHT_LABEL = "magi.release/preflight"
# The pod security levels of the Namespace of the installation (namespace()).
POD_SECURITY = {"pod-security.kubernetes.io/enforce": "baseline",
                "pod-security.kubernetes.io/warn": "restricted",
                "pod-security.kubernetes.io/audit": "restricted"}


def db_env(name):
    """MAGI_DATABASE_URL for database `name`, built from the CNPG app secret."""
    ref = lambda key: {"valueFrom": {"secretKeyRef": {"name": "magi-db-app", "key": key}}}
    return [
        {"name": "DB_USER", **ref("username")},
        {"name": "DB_PASSWORD", **ref("password")},
        {"name": "MAGI_DATABASE_URL", "value": f"postgres://$(DB_USER):$(DB_PASSWORD)@magi-db-rw:5432/{name}?sslmode=require"},
    ]


# The services that verify tokens: the Go services with lib/authn, and the
# Rust services (egress, release) with lib/authn-rs. The apprentice does
# not verify tokens.
TOKEN_SERVICES = {"artifacts", "conversation", "credentials", "execution", "identity", "knowledge",
                  "magi", "models", "source", "speech", "workflow", "egress", "release"}


def linkchain_env(v):
    """MAGI_LINKCHAIN_ISSUER and MAGI_LINKCHAIN_JWKS of lib/authn and lib/authn-rs; absent when not in the values."""
    return [{"name": f"MAGI_{k}", "value": v[k]} for k in ("LINKCHAIN_ISSUER", "LINKCHAIN_JWKS") if v.get(k)]


# The Secret with the linkchain credential of magi (service:magi), and where
# magi mounts it. A person creates the Secret (deploy/README.md); render
# only references it. The release controller stops a release whose objects
# need a Secret that is not there.
LINKCHAIN_SECRET = "magi-linkchain-magi"
LINKCHAIN_DIR = "/etc/magi/linkchain"


def linkchain_credential(v, secret=LINKCHAIN_SECRET):
    """The env and the Secret mount of a linkchain credential (lib/authn/tokens);
    empty without LINKCHAIN_URL. With them, the program gets its tokens from
    linkchain and not from its token file."""
    if not v.get("LINKCHAIN_URL"):
        return [], []
    return ([{"name": "MAGI_LINKCHAIN_URL", "value": v["LINKCHAIN_URL"]},
             {"name": "MAGI_LINKCHAIN_CREDENTIAL_FILE", "value": f"{LINKCHAIN_DIR}/credential"}],
            [(secret, LINKCHAIN_DIR)])


# The values that name the Secret with the linkchain credential of the egress
# proxy (service:egress) and of the apprentice (service:apprentice), for
# example magi-linkchain-egress and magi-linkchain-apprentice. The Secret has
# the same form as magi-linkchain-magi. Without the value, the program keeps
# its token file.
OWN_LINKCHAIN_SECRETS = {"egress": "EGRESS_LINKCHAIN_SECRET", "apprentice": "APPRENTICE_LINKCHAIN_SECRET"}


def own_linkchain_credential(v, name):
    """The env and the Secret mount of the linkchain credential of the egress
    proxy or the apprentice (primitives/egress/src/linkchain.rs,
    primitives/apprentice/magi_apprentice/linkchain.py); empty without its
    value. The token file stays: the program uses it again when the value is
    removed."""
    key = OWN_LINKCHAIN_SECRETS[name]
    secret = v.get(key)
    if not secret:
        return [], []
    if not v.get("LINKCHAIN_URL"):
        sys.exit(f"{key} needs LINKCHAIN_URL: {name} gets its tokens from linkchain at this URL")
    return linkchain_credential(v, secret)


def signin_env(v):
    """MAGI_LINKCHAIN_PUBLIC_URL of magi: people sign in through linkchain,
    and the page gives its URL to the web client, the CLI, and the Android
    app (magi/web, web.SignIn)."""
    if not v.get("LINKCHAIN_URL"):
        sys.exit("LINKCHAIN_URL is required: people sign in through linkchain at this public URL")
    return [{"name": "MAGI_LINKCHAIN_PUBLIC_URL", "value": v["LINKCHAIN_URL"]}]


def service(v, name, image, env=(), secrets=(), volumes=(), args=None, sa=None, port=8080, cpu="500m", mem="256Mi", extra_ports=(), mem_request="32Mi"):
    """A Deployment and Service for one Magi process."""
    mounts = [{"name": "auth-public", "mountPath": "/etc/magi/auth", "readOnly": True}]
    vols = [{"name": "auth-public", "secret": {"secretName": "magi-auth-public"}}]
    for sname, path in secrets:
        mounts.append({"name": sname, "mountPath": path, "readOnly": True})
        vols.append({"name": sname, "secret": {"secretName": sname, "defaultMode": 0o440}})
    for vname, path, claim in volumes:
        mounts.append({"name": vname, "mountPath": path})
        vols.append({"name": vname, "persistentVolumeClaim": {"claimName": claim}})
    labels = {**LABELS, "app.kubernetes.io/name": name}
    container = {
        "name": name, "image": image,
        "env": [{"name": "MAGI_LISTEN", "value": f":{port}"}, {"name": "MAGI_AUTH_KEYS", "value": "/etc/magi/auth/issuer.json"},
                *(linkchain_env(v) if name in TOKEN_SERVICES else []), *env],
        "ports": [{"name": "http", "containerPort": port}, *extra_ports],
        "readinessProbe": {"httpGet": {"path": "/healthz", "port": "http"}, "periodSeconds": 10},
        "resources": {"requests": {"cpu": "20m", "memory": mem_request}, "limits": {"cpu": cpu, "memory": mem}},
        "securityContext": {"allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]}},
        "volumeMounts": mounts,
    }
    if args:
        container["args"] = args
    spec = {
        "automountServiceAccountToken": sa is not None,
        "nodeSelector": {"kubernetes.io/arch": "amd64"},
        "imagePullSecrets": [{"name": "magi-registry"}],
        "securityContext": {"runAsNonRoot": True, "fsGroup": 65532, "seccompProfile": {"type": "RuntimeDefault"}},
        "containers": [container], "volumes": vols,
        # lib/rpc drains for 5 s + up to 35 s on SIGTERM (long polls finish).
        "terminationGracePeriodSeconds": 50,
    }
    if sa:
        spec["serviceAccountName"] = sa
    # A volume is ReadWriteOnce, so those pods cannot overlap. The others
    # start the new pod and wait for it to be ready before they stop the old one.
    strategy = {"type": "Recreate"} if volumes else {"type": "RollingUpdate", "rollingUpdate": {"maxUnavailable": 0, "maxSurge": 1}}
    return [
        {"apiVersion": "apps/v1", "kind": "Deployment",
         "metadata": {"name": name, "namespace": v["NAMESPACE"], "labels": labels},
         "spec": {"replicas": 1, "strategy": strategy, "selector": {"matchLabels": {"app.kubernetes.io/name": name}},
                  "template": {"metadata": {"labels": labels}, "spec": spec}}},
        {"apiVersion": "v1", "kind": "Service", "metadata": {"name": name, "namespace": v["NAMESPACE"], "labels": labels},
         "spec": {"selector": {"app.kubernetes.io/name": name}, "ports": [{"name": "http", "port": 8080, "targetPort": "http"}]}},
    ]


def secret_mount(objs, name, path):
    """Mounts Secret `name` at `path` in the Deployment of `objs`."""
    pod = objs[0]["spec"]["template"]["spec"]
    pod["containers"][0]["volumeMounts"].append({"name": name, "mountPath": path, "readOnly": True})
    pod["volumes"].append({"name": name, "secret": {"secretName": name, "defaultMode": 0o440}})


def configmap(objs, name, path):
    """Mounts ConfigMap `name` at `path` in the Deployment of `objs`."""
    pod = objs[0]["spec"]["template"]["spec"]
    pod["containers"][0]["volumeMounts"].append({"name": name, "mountPath": path, "readOnly": True})
    pod["volumes"].append({"name": name, "configMap": {"name": name}})


def egress_proxy(img, v):
    """The egress proxy: API on 8080 (Magi), proxy on 3128 (environments)."""
    ns = v["NAMESPACE"]
    lc_env, lc_secrets = own_linkchain_credential(v, "egress")
    objs = service(v, "egress", img["IMAGE_EGRESS"], [
        *lc_env,
        {"name": "MAGI_EGRESS_POLICY", "value": "/etc/magi/egress-policy/policy.json"},
        {"name": "MAGI_EGRESS_CA_CERT", "value": "/etc/magi/egress-ca/ca.crt"},
        {"name": "MAGI_EGRESS_CA_KEY", "value": "/etc/magi/egress-ca-key/ca.key"},
        {"name": "MAGI_EGRESS_ENV_KEY", "value": "/etc/magi/egress-key/key"},
        {"name": "MAGI_EGRESS_SECRETS_DIR", "value": "/etc/magi/egress-secrets"},
        {"name": "MAGI_URL", "value": f"http://magi.{ns}.svc:8080"},
        {"name": "MAGI_EGRESS_TOKEN_FILE", "value": "/etc/magi/token/token"}],
        secrets=[("magi-egress-ca-key", "/etc/magi/egress-ca-key"), ("magi-egress-env-key", "/etc/magi/egress-key"),
                 ("magi-egress-secrets", "/etc/magi/egress-secrets"), ("magi-token-egress", "/etc/magi/token"), *lc_secrets],
        extra_ports=[{"name": "proxy", "containerPort": 3128}], mem="512Mi")
    if v.get("EGRESS_SSH") == "true":
        # The proxy ends SSH with this host key (Secret magi-egress-ssh-key).
        objs[0]["spec"]["template"]["spec"]["containers"][0]["env"].append(
            {"name": "MAGI_EGRESS_SSH_HOST_KEY", "value": "/etc/magi/egress-ssh-key/key"})
        secret_mount(objs, "magi-egress-ssh-key", "/etc/magi/egress-ssh-key")
    configmap(objs, "magi-egress-ca", "/etc/magi/egress-ca")
    configmap(objs, "magi-egress-policy", "/etc/magi/egress-policy")
    objs[1]["spec"]["ports"].append({"name": "proxy", "port": 3128, "targetPort": "proxy"})
    # Environments reach the proxy port only; the API is for Magi.
    objs.append({"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": {"name": "egress", "namespace": ns, "labels": LABELS},
                 "spec": {"podSelector": {"matchLabels": {"app.kubernetes.io/name": "egress"}}, "policyTypes": ["Ingress"],
                          "ingress": [
                              {"from": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": v["ENV_NAMESPACE"]}}},
                                        {"podSelector": {"matchLabels": {"app.kubernetes.io/name": "magi"}}},
                                        {"podSelector": {"matchLabels": {"app.kubernetes.io/name": "apprentice"}}},
                                        # SearXNG (SEARCH=true) sends the queries to the engines.
                                        {"podSelector": {"matchLabels": {"app.kubernetes.io/name": "search"}}}],
                               "ports": [{"protocol": "TCP", "port": 3128}]},
                              # The preflight pod of a release of Magi checks the
                              # API too (magi/compose/deps.go): it has the label of
                              # the release controller, not the label of Magi.
                              # The release controller checks GET /healthz of a
                              # new egress pod (its release target).
                              {"from": [{"podSelector": {"matchLabels": {"app.kubernetes.io/name": "magi"}}},
                                        {"podSelector": {"matchLabels": {PREFLIGHT_LABEL: "magi"}}},
                                        {"podSelector": {"matchLabels": {"app.kubernetes.io/name": "release"}}}],
                               "ports": [{"protocol": "TCP", "port": 8080}]}]}})
    return objs


def search(v):
    """SearXNG for web_search (magi/compose/search.go). Only Magi calls it.
    The Secret magi-search-settings has settings.yml: its outgoing proxy is
    the egress proxy as svc_searxng (the URL holds the credential), so the
    engine hosts must be in the policy for that user (deploy/README.md)."""
    ns = v["NAMESPACE"]
    labels = {**LABELS, "app.kubernetes.io/name": "search"}
    container = {
        "name": "search", "image": v["SEARCH_IMAGE"],
        # All its traffic goes through the egress proxy, so it trusts only
        # the proxy CA. SearXNG gives SSL_CERT_FILE to curl over the
        # "verify" setting.
        "env": [{"name": "SEARXNG_BASE_URL", "value": f"http://search.{ns}.svc:8080/"},
                {"name": "SSL_CERT_FILE", "value": "/etc/magi/egress-ca/ca.crt"}, {"name": "SSL_CERT_DIR", "value": ""}],
        "ports": [{"name": "http", "containerPort": 8080}],
        "readinessProbe": {"httpGet": {"path": "/healthz", "port": "http"}, "periodSeconds": 10},
        "resources": {"requests": {"cpu": "20m", "memory": "96Mi"}, "limits": {"cpu": "1", "memory": "512Mi"}},
        "securityContext": {"allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]}},
        "volumeMounts": [{"name": "settings", "mountPath": "/etc/searxng", "readOnly": True},
                         {"name": "cache", "mountPath": "/var/cache/searxng"},
                         {"name": "magi-egress-ca", "mountPath": "/etc/magi/egress-ca", "readOnly": True}],
    }
    spec = {"automountServiceAccountToken": False, "nodeSelector": {"kubernetes.io/arch": "amd64"},
            "imagePullSecrets": [{"name": "magi-registry"}],
            "securityContext": {"runAsNonRoot": True, "runAsUser": 977, "runAsGroup": 977, "fsGroup": 977, "seccompProfile": {"type": "RuntimeDefault"}},
            "containers": [container],
            "volumes": [{"name": "settings", "secret": {"secretName": "magi-search-settings", "defaultMode": 0o440}},
                        {"name": "cache", "emptyDir": {"sizeLimit": "256Mi"}},
                        {"name": "magi-egress-ca", "configMap": {"name": "magi-egress-ca"}}]}
    return [
        {"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": "search", "namespace": ns, "labels": labels},
         "spec": {"replicas": 1, "selector": {"matchLabels": {"app.kubernetes.io/name": "search"}},
                  "template": {"metadata": {"labels": labels}, "spec": spec}}},
        {"apiVersion": "v1", "kind": "Service", "metadata": {"name": "search", "namespace": ns, "labels": labels},
         "spec": {"selector": {"app.kubernetes.io/name": "search"}, "ports": [{"name": "http", "port": 8080, "targetPort": "http"}]}},
        {"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": {"name": "search", "namespace": ns, "labels": LABELS},
         "spec": {"podSelector": {"matchLabels": {"app.kubernetes.io/name": "search"}}, "policyTypes": ["Ingress"],
                  "ingress": [{"from": [{"podSelector": {"matchLabels": {"app.kubernetes.io/name": "magi"}}}],
                               "ports": [{"protocol": "TCP", "port": 8080}]}]}},
    ]


def pvc(v, name, size):
    return {"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": {"name": name, "namespace": v["NAMESPACE"], "labels": LABELS},
            "spec": {"accessModes": ["ReadWriteOnce"], "resources": {"requests": {"storage": size}},
                     **({"storageClassName": v["STORAGE_CLASS"]} if v.get("STORAGE_CLASS") else {})}}


def namespace(v):
    """The Namespace of the installation. Pod security refuses a privileged
    pod, a host path, and a host namespace (baseline), and warns and audits
    for each pod that is not restricted. The release controller never
    applies a Namespace (primitives/release/src/render.rs, KINDS), so a
    commit cannot change these labels: they are in --base."""
    return {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": v["NAMESPACE"], "labels": dict(POD_SECURITY)}}


def base(v):
    """The Namespace, and deploy/base/postgres.yaml and
    deploy/registry/registry.yaml with the namespace and the storage class
    of the installation. A line with ${STORAGE_CLASS} goes when
    STORAGE_CLASS is empty."""
    here = pathlib.Path(__file__).parent
    # JSON is YAML: kubectl reads the Namespace as the first document.
    out = [json.dumps(namespace(v), indent=1)]
    for f in [here / "base/postgres.yaml", here / "registry/registry.yaml"]:
        lines = []
        for line in f.read_text().splitlines():
            if "${STORAGE_CLASS}" in line and not v.get("STORAGE_CLASS"):
                continue
            lines.append(line.replace("${STORAGE_CLASS}", v.get("STORAGE_CLASS", "")).replace("${NAMESPACE}", v["NAMESPACE"])
                         .replace("${DB_INSTANCES}", v.get("DB_INSTANCES", "2")))
        out.append("\n".join(lines))
    return "\n---\n".join(out) + "\n"


def render(img, v):
    ns = v["NAMESPACE"]
    urls = {k: f"http://{k}.{ns}.svc:8080" for k in ["artifacts", "conversation", "execution", "knowledge", "models", "source", "speech", "workflow", "release"]}
    model_egress = v.get("EGRESS") == "true" and v.get("MODEL_EGRESS") == "true"
    # With MODEL_EGRESS, the proxy puts the key (proxy secret "model") in
    # place of this placeholder; see deploy/README.md.
    model_key = ({"name": "MAGI_MODEL_API_KEY", "value": MODEL_PLACEHOLDER} if model_egress
                 else {"name": "MAGI_MODEL_API_KEY_FILE", "value": "/etc/magi/model/api-key"})
    model_secret = [] if model_egress else [("magi-model", "/etc/magi/model")]
    model = [
        {"name": "MAGI_MODEL_BASE_URL", "value": v["MODEL_BASE_URL"]},
        {"name": "MAGI_MODEL_NAME", "value": v["MODEL_NAME"]},
        model_key,
    ]
    # Named keys of catalog models (MAGI_MODEL_KEY_<REF>). Only magi
    # needs them: runners and the apprentice call the catalog models
    # through the model proxy of magi.
    model_keys = []
    if v.get("GEMINI_KEY"):
        if not v["GEMINI_KEY"].startswith(PLACEHOLDER_PREFIX):
            print("render.py: GEMINI_KEY is not a placeholder (magi-secret-...): the manifest holds the key. "
                  "Use MODEL_EGRESS and the placeholder magi-secret-gemini.", file=sys.stderr)
        model_keys.append({"name": "MAGI_MODEL_KEY_GEMINI", "value": v["GEMINI_KEY"]})
    out = [pvc(v, "artifacts", "20Gi"), pvc(v, "source", "10Gi"), pvc(v, "corndogs", "2Gi")]
    # Corndogs holds workflow task state. Only the workflow service talks to it.
    cd_labels = {**LABELS, "app.kubernetes.io/name": "corndogs"}
    # Corndogs can accept connections and fail or hang on each write (a
    # volume with an input/output error). The probe container writes one
    # task for each readiness probe (5 s limit, "workflow probe-queue").
    # After 3 failed probes the pod is not ready, and the watch of the
    # release controller restarts it (docs/decisions/0015-health.md).
    # Corndogs keeps completed tasks in its archive. Without a retention the
    # archive grows for ever on the volume. Workflow reads a closed task only
    # in the minutes after it closes, and a submit replays through a receipt
    # (CORNDOGS_RECEIPT_RETENTION, default 1h). The archive must keep a task
    # at least as long as its receipt, so a replay finds the task.
    corndogs_env = [{"name": "STORAGE_BACKEND", "value": "file"}, {"name": "CORNDOGS_FILESTORE_DIR", "value": "/data"},
                    {"name": "CORNDOGS_SUBMISSION_KEY_POLICY", "value": "required"}, {"name": "CORNDOGS_TASK_GUARD_POLICY", "value": "required"},
                    {"name": "CORNDOGS_ARCHIVE_RETENTION", "value": "720h"}]
    write_probe = {"name": "probe", "image": img["IMAGE_WORKFLOW"], "args": ["probe-queue"],
                   "env": [{"name": "MAGI_LISTEN", "value": ":8081"}, {"name": "MAGI_CORNDOGS_URL", "value": "127.0.0.1:5080"}],
                   "ports": [{"name": "probe", "containerPort": 8081}],
                   "readinessProbe": {"httpGet": {"path": "/healthz/write", "port": "probe"}, "periodSeconds": 20, "timeoutSeconds": 8, "failureThreshold": 3},
                   "resources": {"requests": {"cpu": "5m", "memory": "16Mi"}, "limits": {"cpu": "100m", "memory": "64Mi"}},
                   "securityContext": {"allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]}}}
    out += [
        {"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": "corndogs", "namespace": ns, "labels": cd_labels},
         "spec": {"replicas": 1, "strategy": {"type": "Recreate"}, "selector": {"matchLabels": {"app.kubernetes.io/name": "corndogs"}},
                  "template": {"metadata": {"labels": cd_labels}, "spec": {
                      "automountServiceAccountToken": False, "nodeSelector": {"kubernetes.io/arch": "amd64"},
                      "imagePullSecrets": [{"name": "magi-registry"}],
                      "securityContext": {"runAsNonRoot": True, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532, "seccompProfile": {"type": "RuntimeDefault"}},
                      "containers": [{"name": "corndogs", "image": img["IMAGE_CORNDOGS"],
                                      "env": corndogs_env,
                                      "ports": [{"name": "rpc", "containerPort": 5080}],
                                      "readinessProbe": {"tcpSocket": {"port": "rpc"}, "periodSeconds": 10},
                                      "resources": {"requests": {"cpu": "20m", "memory": "32Mi"}, "limits": {"cpu": "500m", "memory": "256Mi"}},
                                      "securityContext": {"allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]}},
                                      "volumeMounts": [{"name": "data", "mountPath": "/data"}]},
                                     write_probe],
                      "volumes": [{"name": "data", "persistentVolumeClaim": {"claimName": "corndogs"}}]}}}},
        {"apiVersion": "v1", "kind": "Service", "metadata": {"name": "corndogs", "namespace": ns, "labels": cd_labels},
         "spec": {"selector": {"app.kubernetes.io/name": "corndogs"}, "ports": [{"name": "rpc", "port": 5080, "targetPort": "rpc"}]}},
        {"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": {"name": "corndogs", "namespace": ns, "labels": LABELS},
         "spec": {"podSelector": {"matchLabels": {"app.kubernetes.io/name": "corndogs"}}, "policyTypes": ["Ingress"],
                  "ingress": [{"from": [{"podSelector": {"matchLabels": {"app.kubernetes.io/name": "workflow"}}}]}]}},
    ]
    out += service(v, "artifacts", img["IMAGE_ARTIFACTS"], db_env("artifacts") + [{"name": "MAGI_ARTIFACT_DIR", "value": "/data"}],
                   volumes=[("data", "/data", "artifacts")], mem="512Mi")
    out += service(v, "conversation", img["IMAGE_CONVERSATION"], db_env("conversation"))
    out += service(v, "knowledge", img["IMAGE_KNOWLEDGE"], db_env("knowledge"))
    out += service(v, "models", img["IMAGE_MODELS"], db_env("models"), mem="64Mi")
    out += service(v, "workflow", img["IMAGE_WORKFLOW"], db_env("workflow") + [{"name": "MAGI_CORNDOGS_URL", "value": f"corndogs.{ns}.svc:5080"}])
    out += service(v, "source", img["IMAGE_SOURCE"], [{"name": "MAGI_SOURCE_DIR", "value": "/data"}], volumes=[("data", "/data", "source")], mem="512Mi")
    out += service(v, "speech", img["IMAGE_SPEECH"], db_env("speech") + [
        {"name": "MAGI_SPEECH_STT_URL", "value": v["SPEECH_STT_URL"]}, {"name": "MAGI_SPEECH_TTS_URL", "value": v["SPEECH_TTS_URL"]},
        {"name": "MAGI_SPEECH_ENGINE_TOKEN_FILE", "value": "/etc/magi/speech/token"}] +
        ([{"name": "MAGI_SPEECH_TURN_URL", "value": v["SPEECH_TURN_URL"]}] if v.get("SPEECH_TURN_URL") else []) +
        ([{"name": "MAGI_SPEECH_SPEAKER_URL", "value": v["SPEECH_SPEAKER_URL"]}] if v.get("SPEECH_SPEAKER_URL") else []),
        secrets=[("magi-speech-engine", "/etc/magi/speech")])
    egress = v.get("EGRESS") == "true"
    exec_env, exec_secrets = [], []
    if egress:
        exec_env = [{"name": "MAGI_EXEC_EGRESS_PROXY", "value": f"egress.{ns}.svc:3128"}, {"name": "MAGI_EXEC_EGRESS_NAMESPACE", "value": ns},
                    {"name": "MAGI_EXEC_EGRESS_ENV_KEY", "value": "/etc/magi/egress-key/key"}, {"name": "MAGI_EXEC_EGRESS_CA", "value": "/etc/magi/egress-ca/ca.crt"}]
        exec_secrets = [("magi-egress-env-key", "/etc/magi/egress-key")]
        if v.get("EGRESS_SSH") == "true":
            # Pods with network "proxy" trust the SSH host key of the proxy.
            exec_env.append({"name": "MAGI_EXEC_EGRESS_SSH_PUB", "value": "/etc/magi/egress-ca/ssh.pub"})
    ex = service(v, "execution", img["IMAGE_EXECUTION"], db_env("execution") + [
        {"name": "MAGI_EXEC_BACKEND", "value": "kubernetes"}, {"name": "MAGI_EXEC_NAMESPACE", "value": v["ENV_NAMESPACE"]},
        {"name": "MAGI_EXEC_PUBLIC_URL", "value": urls["execution"]}, {"name": "MAGI_EXEC_PULL_SECRET", "value": "magi-registry"}, *exec_env],
        secrets=exec_secrets, sa="execution", mem="512Mi")
    if egress:
        configmap(ex, "magi-egress-ca", "/etc/magi/egress-ca")
    out += ex
    if egress:
        out += egress_proxy(img, v)
    # GRANTS=true: Magi is a LinkKeys application that holds act-as grants
    # (Secret magi-grants: app-keys.json; Secret magi-linkkeys: the RP
    # runtime file), and it keeps the Longhouse sessions of people (Secret
    # magi-credentials: credential-key.txt). People sign in through
    # linkchain, so identity needs LinkKeys only for the grants.
    grants = v.get("GRANTS") == "true"
    out += service(v, "identity", img["IMAGE_IDENTITY"], db_env("identity") + [
        {"name": "MAGI_ISSUER_KEY", "value": "/etc/magi/issuer/issuer.json"},
        {"name": "MAGI_PUBLIC_URL", "value": f"https://{v['PUBLIC_HOST']}"},
        *([{"name": "MAGI_SESSION_IDLE", "value": v["SESSION_IDLE"]}] if v.get("SESSION_IDLE") else []),
        *([{"name": "MAGI_LINKKEYS_RUNTIME", "value": "/etc/magi/linkkeys/runtime.json"},
           {"name": "MAGI_APP_KEYS", "value": "/etc/magi/grants/app-keys.json"}] if grants else [])],
        secrets=[("magi-issuer", "/etc/magi/issuer"),
                 *([("magi-linkkeys", "/etc/magi/linkkeys"), ("magi-grants", "/etc/magi/grants")] if grants else [])])
    # The credentials primitive uses the database of identity: its copy
    # migration reads identity_credentials there (primitives/credentials/README.md).
    # Only it mounts the credential key.
    out += service(v, "credentials", img["IMAGE_CREDENTIALS"], db_env("identity") + [
        *([{"name": "MAGI_CREDENTIAL_KEY", "value": "/etc/magi/credentials/credential-key.txt"}] if grants else [])],
        secrets=[*([("magi-credentials", "/etc/magi/credentials")] if grants else [])])
    # The release controller changes the magi Deployment; magi releases itself.
    # Before the change, the new image runs "magi-server preflight": it calls
    # each service that Magi uses. During the stabilization window, each new
    # pod must answer /healthz/deps (the same calls). The readiness probe
    # stays /healthz, so that one service that stops does not stop Magi.
    targets = {"targets": [{"name": "magi", "namespace": ns, "deployment": "magi", "container": "magi",
                            "health_path": "/healthz/deps", "health_port": 8080,
                            "preflight_args": ["preflight"], "preflight_timeout_seconds": 90}]}
    # The Go services: the release of a change that touches one of them
    # rolls it out with Magi. Keep this list equal to autoServices in
    # magi/compose/release.go (TestRenderTargetsAreTheAutoServices).
    # execution and source have a Dockerfile for the first install
    # (tools/build-images.sh). A release keeps the base of each image.
    for name in ("artifacts", "conversation", "credentials", "execution", "identity", "knowledge", "models", "source", "speech", "workflow"):
        targets["targets"].append({"name": name, "namespace": ns, "deployment": name, "container": name,
                                   "health_path": "/healthz", "health_port": 8080})
    # The egress proxy (egressService in magi/compose/release.go): a release
    # rolls out a new proxy binary with the plugins of the running image,
    # before Magi. The Role of the controller covers each Deployment of the
    # namespace, so it needs no change.
    if egress:
        targets["targets"].append({"name": "egress", "namespace": ns, "deployment": "egress", "container": "egress",
                                   "health_path": "/healthz", "health_port": 8080})
    # The release controller itself: a release rolls it out last, and the
    # new process finishes the release (primitives/release/README.md).
    targets["targets"].append({"name": "release", "namespace": ns, "deployment": "release", "container": "release",
                               "health_path": "/healthz", "health_port": 8080, "controller": True})
    out += [
        {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "release-targets", "namespace": ns, "labels": LABELS},
         "data": {"targets.json": json.dumps(targets)}},
        pvc(v, "release-data", "1Gi"),
        # The values of this render. The release of a change renders the
        # released commit with them (render.py --release), so that a new
        # primitive needs no manual render. The values file holds no
        # secrets: they are Secrets.
        {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": VALUES_CONFIGMAP, "namespace": ns, "labels": LABELS},
         "data": {"values.env": values_text(v)}},
    ]
    rel = service(v, "release", img["IMAGE_RELEASE"], [
        {"name": "MAGI_RELEASE_TARGETS", "value": "/etc/magi/release/targets.json"},
        {"name": "MAGI_RELEASE_DATA", "value": "/var/lib/magi-release"},
        # The watch: deploy/base/postgres.yaml names the cluster, and
        # LABELS is on the pods of each service.
        {"name": "MAGI_RELEASE_DATABASE", "value": f"{ns}/magi-db"},
        {"name": "MAGI_RELEASE_SERVICES", "value": f"{ns}/app.kubernetes.io/part-of=magi"}],
        # A limit of 500m throttled the controller during each release, and
        # its readiness probe timed out (dev, 2026-12-13). The request stays
        # small: the controller is idle between releases.
        volumes=[("data", "/var/lib/magi-release", "release-data")], sa="release", cpu="1", mem="128Mi")
    pod = rel[0]["spec"]["template"]["spec"]
    pod["containers"][0]["volumeMounts"].append({"name": "targets", "mountPath": "/etc/magi/release", "readOnly": True})
    pod["volumes"].append({"name": "targets", "configMap": {"name": "release-targets"}})
    out += rel
    svc_token = [{"name": "MAGI_SERVICE_TOKEN_FILE", "value": "/etc/magi/token/token"}]
    # Optional local inference host for the persona. The provider in
    # MODEL_* is the fallback when the host is busy, starting, or down.
    persona, persona_secrets = [], []
    if v.get("PERSONA_LOCAL_URL"):
        # Comma-separated, in order of preference, with one model name for
        # each URL. http://<name>.revconn/v1 is a host that connects out to
        # Magi (primitives/inference, "Connect out").
        urls_l = [u.strip() for u in v["PERSONA_LOCAL_URL"].split(",") if u.strip()]
        names = [m.strip() for m in v.get("PERSONA_LOCAL_MODEL", "local").split(",")]
        if len(names) != len(urls_l):
            sys.exit("PERSONA_LOCAL_MODEL needs one model name for each URL of PERSONA_LOCAL_URL")
        local = [{"base_url": u, "model": m, "key_file": "/etc/magi/inference/token", "attempts": 1, "timeout_s": 120}
                 for u, m in zip(urls_l, names)]
        provider = {"base_url": v["MODEL_BASE_URL"], "model": v["MODEL_NAME"],
                    **({"key": MODEL_PLACEHOLDER} if model_egress else {"key_file": "/etc/magi/model/api-key"})}
        # PERSONA_PROVIDER_FIRST=true: the persona uses the provider first
        # (a model comparison); the librarian keeps the local hosts.
        chain = [provider, *local] if v.get("PERSONA_PROVIDER_FIRST") == "true" else [*local, provider]
        # The librarian works in the background, so it waits for the local
        # hosts instead of using the provider.
        # LIBRARIAN_PROVIDER=true: the librarian and the note taker use the
        # provider first (a model comparison of the knowledge import).
        librarian = [provider, *local] if v.get("LIBRARIAN_PROVIDER") == "true" else local
        persona = [{"name": "MAGI_PERSONA_MODELS", "value": json.dumps(chain)},
                   {"name": "MAGI_LIBRARIAN_MODELS", "value": json.dumps(librarian)}]
        persona_secrets = [("magi-inference-token", "/etc/magi/inference")]
        # The key of catalog models with key_ref "inference" (compose/models.go).
        persona.append({"name": "MAGI_INFERENCE_KEY_FILE", "value": "/etc/magi/inference/token"})
    egress_env = []
    if egress:
        # EGRESS_RULES=true: the ConfigMap magi-egress-rules has rules.json.
        # Runner sandboxes reach the proxy port through /runner/egress.
        egress_env = [{"name": "MAGI_EGRESS_URL", "value": f"http://egress.{ns}.svc:8080"},
                      {"name": "MAGI_EGRESS_PROXY", "value": f"egress.{ns}.svc:3128"},
                      {"name": "MAGI_EGRESS_ENV_KEY_FILE", "value": "/etc/magi/egress-key/key"},
                      {"name": "MAGI_EGRESS_CA", "value": "/etc/magi/egress-ca/ca.crt"}]
        if v.get("EGRESS_RULES") == "true":
            egress_env.append({"name": "MAGI_EGRESS_RULES", "value": "/etc/magi/egress-rules/rules.json"})
        if v.get("EGRESS_SSH") == "true":
            # The public SSH host key of the proxy, for task VMs.
            egress_env.append({"name": "MAGI_EGRESS_SSH_PUB", "value": "/etc/magi/egress-ca/ssh.pub"})
        if model_egress:
            egress_env.append({"name": "MAGI_MODEL_EGRESS", "value": "true"})
    detector_env, detector_secrets = [], []
    if v.get("DETECTOR_URL"):
        detector_env = [{"name": "MAGI_DETECTOR_URL", "value": v["DETECTOR_URL"]},
                        {"name": "MAGI_DETECTOR_TOKEN_FILE", "value": "/etc/magi/detector/token"},
                        {"name": "MAGI_DETECTOR_MODE", "value": v.get("DETECTOR_MODE", "flag")},
                        {"name": "MAGI_DETECTOR_THRESHOLD", "value": v.get("DETECTOR_THRESHOLD", "0.98")}]
        detector_secrets = [("magi-speech-engine", "/etc/magi/detector")]
    search_env = []
    if v.get("SEARCH") == "true":
        if not egress:
            sys.exit("SEARCH needs EGRESS: SearXNG and the pages go through the egress proxy")
        search_env = [{"name": "MAGI_SEARCH_URL", "value": f"http://search.{ns}.svc:8080"}]
        out += search(v)
    # WATCHES=true: the ConfigMap magi-watches has watches.json, the sites
    # that Magi looks at (docs/attention.md, "Watches").
    watch_env = []
    if v.get("WATCHES") == "true":
        watch_env = [{"name": "MAGI_WATCHES", "value": "/etc/magi/watches/watches.json"}]
    lc_env, lc_secrets = linkchain_credential(v)
    mg = service(v, "magi", img["IMAGE_MAGI"], [
        *model, *model_keys, *svc_token, *lc_env, *signin_env(v), *persona, *egress_env, *detector_env, *search_env, *watch_env,
        # MAGI_MODELS_URL is in this loop: a name that comes twice fails
        # the server-side apply of the release.
        *[{"name": f"MAGI_{k.upper()}_URL", "value": u} for k, u in urls.items()],
        {"name": "MAGI_ENV_IMAGE", "value": v["ENV_IMAGE"]},
        # RUNNER: the default runner for code changes (RunnerService).
        # PUBLISHER: the runner that pushes; default: one that can. A
        # runner pushes and builds releases only with the scope
        # magi:publish on its token (magi/README.md, "Runners").
        # ADMINS: user subjects that can make operator calls.
        # LEXICON_EDITORS: user subjects that can change the household
        # lexicon; empty means ADMINS.
        {"name": "MAGI_RUNNER", "value": v.get("RUNNER", "")},
        {"name": "MAGI_PUBLISHER", "value": v.get("PUBLISHER", "")},
        {"name": "MAGI_ADMINS", "value": v.get("ADMINS", "")},
        {"name": "MAGI_LEXICON_EDITORS", "value": v.get("LEXICON_EDITORS", "")},
        # TIME_ZONE: the time zone of the household (IANA name), for the
        # time in the persona prompt and the times of tasks.
        {"name": "MAGI_TIME_ZONE", "value": v.get("TIME_ZONE", "UTC")},
        # GRANTS=true with CATALYSTCAL_URL and LONGHOUSE_URL: the calendar
        # and Longhouse tools (calls go through the egress proxy).
        *([{"name": "MAGI_IDENTITY_URL", "value": f"http://identity.{ns}.svc:8080"},
           {"name": "MAGI_CREDENTIALS_URL", "value": f"http://credentials.{ns}.svc:8080"},
           {"name": "MAGI_CATALYSTCAL_URL", "value": v.get("CATALYSTCAL_URL", "")},
           {"name": "MAGI_LONGHOUSE_URL", "value": v.get("LONGHOUSE_URL", "")}] if grants else []),
        {"name": "MAGI_PUBLIC_URL", "value": f"https://{v['PUBLIC_HOST']}"},
        {"name": "MAGI_RENDER_VALUES", "value": f"{VALUES_DIR}/values.env"},
        {"name": "MAGI_IMAGE_REGISTRY", "value": f"registry.{ns}.svc:5000"},
        {"name": "MAGI_IMAGE_CREDENTIALS_FILE", "value": "/etc/magi/registry/registry.json"}],
        secrets=[*model_secret, ("magi-token-magi", "/etc/magi/token"), *lc_secrets, ("magi-registry-push", "/etc/magi/registry"), *persona_secrets, *detector_secrets,
                 *([("magi-egress-env-key", "/etc/magi/egress-key")] if egress else [])],
        # The release step holds the build of one service at a time, and
        # makes and pushes its image: the limit has room for the largest
        # build (the archive of execution). At 512Mi the release of a change
        # of lib/ was OOMKilled. The request is what magi uses at rest.
        mem="1Gi", mem_request="128Mi")
    configmap(mg, VALUES_CONFIGMAP, VALUES_DIR)
    if egress:
        configmap(mg, "magi-egress-ca", "/etc/magi/egress-ca")
    if egress and v.get("EGRESS_RULES") == "true":
        configmap(mg, "magi-egress-rules", "/etc/magi/egress-rules")
    if v.get("WATCHES") == "true":
        configmap(mg, "magi-watches", "/etc/magi/watches")
    out += mg
    # The apprentice worker has no Service; it only claims work.
    # With MODEL_EGRESS, the apprentice is the proxy user svc_apprentice:
    # Secret magi-egress-apprentice has its proxy URL with the credential.
    # Calls to the services of the namespace do not use the proxy.
    proxy_env = []
    if model_egress:
        url = {"valueFrom": {"secretKeyRef": {"name": "magi-egress-apprentice", "key": "url"}}}
        proxy_env = [{"name": "HTTPS_PROXY", **url}, {"name": "HTTP_PROXY", **url},
                     {"name": "NO_PROXY", "value": ".svc,.svc.cluster.local,localhost,127.0.0.1"},
                     {"name": "SSL_CERT_FILE", "value": "/etc/magi/egress-ca/ca.crt"}]
    app_lc_env, app_lc_secrets = own_linkchain_credential(v, "apprentice")
    apprentice = service(v, "apprentice", img["IMAGE_APPRENTICE"], [
        *model, *proxy_env, {"name": "MAGI_TOKEN_FILE", "value": "/etc/magi/token/token"}, *app_lc_env,
        {"name": "MAGI_WORKFLOW_URL", "value": urls["workflow"]}, {"name": "MAGI_EXECUTION_URL", "value": urls["execution"]},
        {"name": "MAGI_ARTIFACTS_URL", "value": urls["artifacts"]},
        # The provider model has a large context; see magi/runner/steps.go.
        {"name": "MAGI_APPRENTICE_CONTEXT_TOKENS", "value": "100000"}, {"name": "MAGI_MODEL_MAX_TOKENS", "value": "16384"},
        {"name": "MAGI_APPRENTICE_TOOL_OUTPUT_CHARS", "value": "16000"}, {"name": "MAGI_APPRENTICE_MAX_SECONDS", "value": "3600"}],
        secrets=[*model_secret, ("magi-token-apprentice", "/etc/magi/token"), *app_lc_secrets], mem="512Mi")
    if model_egress:
        configmap(apprentice, "magi-egress-ca", "/etc/magi/egress-ca")
    apprentice = apprentice[0]
    c = apprentice["spec"]["template"]["spec"]["containers"][0]
    c["args"] = ["worker"]
    c.pop("readinessProbe")
    c["ports"] = []
    out.append(apprentice)
    # Public routes: only the act-as grant callback of identity, the
    # credentials of the owner, the Magi API, and the web client. People
    # sign in at linkchain.
    # Long polls wait up to 30 s; the gateway default timeout is shorter.
    timeouts = {"request": "120s", "backendRequest": "120s"}
    route_rules = [
        {"matches": [{"path": {"type": "PathPrefix", "value": "/login/grant/"}}], "backendRefs": [{"name": "identity", "port": 8080}], "timeouts": timeouts},
        {"matches": [{"path": {"type": "PathPrefix", "value": "/rpc/IdentityService/"}}], "backendRefs": [{"name": "identity", "port": 8080}], "timeouts": timeouts},
        {"matches": [{"path": {"type": "PathPrefix", "value": "/rpc/CredentialsService/"}}], "backendRefs": [{"name": "credentials", "port": 8080}], "timeouts": timeouts},
        {"matches": [{"path": {"type": "PathPrefix", "value": "/"}}], "backendRefs": [{"name": "magi", "port": 8080}], "timeouts": timeouts},
    ]
    if egress:
        # The egress tunnel of runner sandboxes: an upgraded connection that
        # stays open, so it has no request timeout.
        route_rules.insert(0, {"matches": [{"path": {"type": "Exact", "value": "/runner/egress"}}], "backendRefs": [{"name": "magi", "port": 8080}]})
    # Model calls of the coding apprentice (runner model proxy): a large
    # answer of a coding model takes minutes. With 120 s the gateway cut
    # each long call, and the apprentice repeated it many times.
    route_rules.insert(0, {"matches": [{"path": {"type": "PathPrefix", "value": "/runner/v1/"}}], "backendRefs": [{"name": "magi", "port": 8080}],
                           "timeouts": {"request": "900s", "backendRequest": "900s"}})
    # Inference hosts connect out and keep idle connections (lib/revconn):
    # no request timeout.
    route_rules.insert(0, {"matches": [{"path": {"type": "Exact", "value": "/inference/connect"}}], "backendRefs": [{"name": "magi", "port": 8080}]})
    if v.get("PUBLIC_ROUTE") == "true":
        out.append({"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
                    "metadata": {"name": "magi", "namespace": ns, "labels": LABELS},
                    "spec": {"parentRefs": [{"name": v["GATEWAY_NAME"], "namespace": v["GATEWAY_NAMESPACE"], "sectionName": v["GATEWAY_SECTION"]}],
                             "hostnames": [v["PUBLIC_HOST"]], "rules": route_rules}})
    return out


def values_text(v):
    """The values as a values file: one KEY=VALUE line each, sorted."""
    return "".join(f"{k}={v[k]}\n" for k in sorted(v))


class Placeholders(dict):
    """The images of a render for a release: IMAGE_CREDENTIALS gives
    magi-release-image/credentials."""

    def __missing__(self, key):
        return IMAGE_PLACEHOLDER + key.removeprefix("IMAGE_").lower().replace("_", "-")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--images")
    ap.add_argument("--values", required=True)
    ap.add_argument("--only", default="", help="comma-separated object names to keep")
    ap.add_argument("--base", action="store_true", help="print the Namespace, the PostgreSQL cluster, and the registry (YAML)")
    ap.add_argument("--release", action="store_true", help="placeholder images, for the release controller")
    a = ap.parse_args()
    if a.base:
        print(base(load_env(a.values)), end="")
        return
    if a.release:
        if a.images:
            ap.error("--release takes no --images: the images come from the release")
        images = Placeholders()
    elif not a.images:
        ap.error("--images is required")
    else:
        # A missing image renders as MISSING so --only can deploy part of the set.
        images = collections.defaultdict(lambda: "MISSING", load_env(a.images))
    objs = render(images, load_env(a.values))
    if a.only:
        keep = set(a.only.split(","))
        objs = [o for o in objs if o["metadata"]["name"] in keep]
    print(json.dumps({"apiVersion": "v1", "kind": "List", "items": objs}, indent=1))


if __name__ == "__main__":
    main()
