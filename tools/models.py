"""Read and change the model catalog (primitives/models).

  tools/models.py --url URL --token-file F apply CATALOG.json
  tools/models.py --url URL --token-file F list
  tools/models.py --url URL --token-file F select [--task T] [--selector JSON] [--strict]
  tools/models.py --url URL --token-file F score NAME --scores JSON [--calibration JSON]
  tools/models.py --url URL --token-file F reset-need NAME
  tools/models.py convert OLD.json [--pin NAME ...] > CATALOG.json

CATALOG.json: {"models": [Model...], "tasks": [{"task": ..., "selector": {...}}],
"remove": [name...]} (contracts/models.csil, docs/models.md). apply puts each
model and task, then removes each model of "remove"; it removes nothing else.
Changes need a token with the scope models:admin. Keep the catalog file of
an installation outside the repository: it has host names.

reset-need removes the GPU memory need that the catalog learned from the
measures of the inference hosts for model NAME. Use it when a wrong
measure made the need too large: the catalog keeps a measure for 7 days.
It needs the scope models:measure or models:admin. It refuses a need that
an operator set by hand. Magi then does not send the gpu_used measure of
an engine that was ready before the reset: an engine that starts after
the reset, or a per-process measure, sets the need again.

convert reads a catalog of the earlier form, with one entry for each model
on each inference host (base_url http://<host>.revconn/v1, the host in the
name), and writes the form with no host (decision record 0016). It needs
no URL and no token. It writes what it cannot convert to stderr.
"""
import argparse
import json
import os
import re
import sys
import time
from urllib.parse import urlparse

sys.path.insert(0, os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "clients", "python"))
from magi_rpc import HttpTransport  # noqa: E402
from magi_models.client import ModelClient  # noqa: E402
from magi_models import types as T  # noqa: E402

REVCONN = ".revconn"
# Attributes of the earlier form that tell the host of an entry. A model
# with no host has none.
HOST_ATTRIBUTES = ("host", "gpu")


def selector(d):
    return T.Selector(**{k: d[k] for k in d})


def inference(d):
    d = dict(d)
    if d.get("file") is not None:
        f = d["file"]
        d["file"] = T.FileRef(artifact=f["artifact"], sha_256=f["sha256"], size=f["size"])
    if d.get("need_measured") is not None:
        d["need_measured"] = T.NeedMeasure(**d["need_measured"])
    return T.Inference(**d)


def model(d):
    d = dict(d)
    d["endpoint"] = T.Endpoint(**d["endpoint"])
    d["cost"] = T.Cost(**d.get("cost", {"input_per_mtok": 0, "output_per_mtok": 0}))
    if d.get("inference") is not None:
        d["inference"] = inference(d["inference"])
    for k, v in (("tags", []), ("attributes", {}), ("scores", {}), ("calibration", {}), ("enabled", True), ("updated_ms", 0), ("description", "")):
        d.setdefault(k, v)
    return T.Model(**d)


def cost(c):
    """$ per million tokens, and the date of the price."""
    if c.input_per_mtok + c.output_per_mtok == 0:
        return "free"
    when = time.strftime("%Y-%m-%d", time.gmtime(c.as_of_ms / 1000)) if c.as_of_ms else "date unknown"
    return f"${c.input_per_mtok / 1e6:g}/${c.output_per_mtok / 1e6:g} per MTok (as of {when})"


def where(m):
    """Where a model runs: its base URL, or the inference hosts."""
    if m.inference is None:
        return m.endpoint.base_url or "?"
    if m.inference.host:
        return "inference host " + m.inference.host
    return "inference hosts"


def apply(c, cat, out=print):
    """Puts the models and the tasks of cat, then removes the models of
    cat["remove"]: a route never names a model that is not there."""
    for m in cat.get("models", []):
        c.put_model(T.PutModelRequest(model=model(m)))
        out("model", m["name"])
    for t in cat.get("tasks", []):
        c.put_task(T.PutTaskRequest(task=T.TaskDefault(task=t["task"], selector=selector(t["selector"]),
                                                        description=t.get("description"), importance=t.get("importance"),
                                                        updated_ms=0)))
        out("task", t["task"])
    for name in cat.get("remove", []):
        deleted = c.delete_model(T.DeleteModelRequest(name=name)).deleted
        out("removed" if deleted else "not there", name)


def reset_need(c, name, out=print):
    """Removes the learned need of model name, and tells the measure that
    the reset removed."""
    was = c.reset_need(T.ResetNeedRequest(name=name)).was
    if was is None:
        out(f"{name} had no learned need")
    else:
        out(f"reset the learned need of {name} (the measure was {was.mib} MiB)")


def host_of(m):
    """The inference host of an entry of the earlier form, or None."""
    h = urlparse(m.get("endpoint", {}).get("base_url") or "").hostname or ""
    return h[:-len(REVCONN)] if h.endswith(REVCONN) else None


def host_suffixes(host):
    """The ends of a host name that a model name can have, longest first:
    the host rig0-lab gives rig0-lab and lab."""
    parts = re.split(r"[-.]", host)
    return [host] + ["-".join(parts[i:]) for i in range(len(parts)) if "-".join(parts[i:]) != host]


def without_host(m, host, pins, warn):
    """The name of entry m without its host. The catalog names an entry
    with the full host name or with its last parts (gemma-4-12b-lab on the
    host rig0-lab). A name with no part of the host stays, with a warning:
    the entries of one model then do not become one model. An agent and a
    pin keep their name and their host, so they need no warning."""
    name = m["name"]
    for s in host_suffixes(host):
        if name.endswith("-" + s) and len(name) > len(s) + 1:
            return name[:-len(s) - 1]
    if name != m["endpoint"].get("model") and "agent" not in m.get("tags", []) and name not in pins:
        warn(f"{name}: the name has no part of the host {host}; it keeps its name")
    return name


def convert(old, pins=(), warn=None):
    """Gives the catalog old in the form with no host.

    Each entry of an inference host loses its base_url and its host
    attributes, and gets "inference". Its new name is its name without
    "-<host>" or without the last parts of the host ("-lab" of rig0-lab).
    The entries of one model on several hosts become one model:
    the tags and the scores of all, the rest of the first by name. A model
    with the tag "agent" (a command-line agent with the sign-in of its
    machine) and a model in pins keep their host as a pin. The tasks name
    the new names, and "remove" has the names that are gone."""
    warn = warn or (lambda s: print("convert: " + s, file=sys.stderr))
    models, groups, renamed = [], {}, {}
    for m in sorted(old.get("models", []), key=lambda m: m["name"]):
        host = host_of(m)
        if host is None:
            models.append(m)
            continue
        new = without_host(m, host, pins, warn)
        groups.setdefault(new, []).append((host, m))
    for new, entries in groups.items():
        first_host, first = entries[0]
        pinned = "agent" in first.get("tags", []) or first["name"] in pins or new in pins
        keep = [(first_host, first)]
        for host, m in entries[1:]:
            if pinned or m["endpoint"].get("model") != first["endpoint"].get("model"):
                # Not the same model, or a pin of a different host: it
                # stays an entry of its own, pinned to its host.
                why = "a pin" if pinned else "a different engine model"
                warn(f"{m['name']}: {why} than {first['name']}; it keeps its name, pinned to {host}")
                models.append(merged(m["name"], [(host, m)], True, warn))
                continue
            keep.append((host, m))
        models.append(merged(new, keep, pinned, warn))
        for _, m in keep:
            renamed[m["name"]] = new
    by_engine = {m["endpoint"]["model"]: m for m in models if "inference" in m}
    for m in models:
        if "inference" not in m:
            continue
        base = m.get("attributes", {}).get("base")
        if base and base != m["endpoint"]["model"] and base in by_engine:
            adapters = by_engine[base]["inference"].setdefault("adapters", [])
            if m["endpoint"]["model"] not in adapters:
                adapters.append(m["endpoint"]["model"])
    for m in models:
        if "adapters" in m.get("inference", {}):
            m["inference"]["adapters"].sort()
    tasks = []
    for t in old.get("tasks", []):
        t = json.loads(json.dumps(t))
        sel = t.get("selector", {})
        if sel.get("name") in renamed:
            sel["name"] = renamed[sel["name"]]
        for k in HOST_ATTRIBUTES:
            if k in sel.get("attributes", {}):
                warn(f"task {t['task']}: the selector names the attribute {k}, which a model with no host does not have")
        tasks.append(t)
    names = {m["name"] for m in models}
    remove = sorted(n for n in renamed if n not in names)
    return {"models": models, "tasks": tasks, "remove": remove}


def merged(name, entries, pinned, warn):
    """One model with no host from the entries of one model on its hosts."""
    host, first = entries[0]
    m = json.loads(json.dumps(first))
    m["name"] = name
    m["endpoint"].pop("base_url", None)
    attrs = m.setdefault("attributes", {})
    inf = {}
    if pinned:
        inf["host"] = host
    for k in HOST_ATTRIBUTES:
        attrs.pop(k, None)
    attrs.pop("gpu_mib", None)
    # The GPU memory of the engine is the same on each host: the first
    # entry that tells it.
    for _, o in entries:
        if "gpu_mib" in o.get("attributes", {}):
            inf["need_mib"] = int(o["attributes"]["gpu_mib"])
            break
    m["inference"] = inf
    for other_host, o in entries[1:]:
        for t in o.get("tags", []):
            if t not in m.setdefault("tags", []):
                m["tags"].append(t)
        for field in ("scores", "calibration"):
            for k, v in o.get(field, {}).items():
                have = m.setdefault(field, {}).setdefault(k, v)
                if have != v:
                    warn(f"{name}: {field} {k} is {have} on {host} and {v} on {other_host}; kept {have}")
        for k, v in o.get("attributes", {}).items():
            if k not in HOST_ATTRIBUTES and k != "gpu_mib" and attrs.setdefault(k, v) != v:
                warn(f"{name}: attribute {k} is {attrs[k]} on {host} and {v} on {other_host}; kept {attrs[k]}")
        m["enabled"] = m.get("enabled", True) or o.get("enabled", True)
    return m


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url")
    ap.add_argument("--token-file")
    sub = ap.add_subparsers(dest="cmd", required=True)
    a = sub.add_parser("apply")
    a.add_argument("file")
    sub.add_parser("list")
    s = sub.add_parser("select")
    s.add_argument("--task", default="")
    s.add_argument("--selector", default="")
    s.add_argument("--strict", action="store_true")
    sc = sub.add_parser("score")
    sc.add_argument("name")
    sc.add_argument("--scores", default="{}")
    sc.add_argument("--calibration", default="{}")
    rn = sub.add_parser("reset-need")
    rn.add_argument("name")
    cv = sub.add_parser("convert")
    cv.add_argument("file")
    cv.add_argument("--pin", action="append", default=[], help="a model that keeps its host as a pin")
    args = ap.parse_args()
    if args.cmd == "convert":
        json.dump(convert(json.load(open(args.file)), args.pin), sys.stdout, indent=2)
        print()
        return
    if not args.url or not args.token_file:
        ap.error("--url and --token-file are required")
    c = ModelClient(HttpTransport(args.url, open(args.token_file).read().strip()))
    if args.cmd == "apply":
        apply(c, json.load(open(args.file)))
    elif args.cmd == "list":
        for m in c.list_models(T.ListModelsRequest(include_disabled=True)).models:
            print(f"{m.name:28} {'on ' if m.enabled else 'off'} {where(m)} {m.endpoint.model} tags={','.join(m.tags)} {cost(m.cost)}")
        for t in c.list_tasks(T.ListTasksRequest()).tasks:
            print(f"task {t.task:20} {t.selector}")
    elif args.cmd == "reset-need":
        reset_need(c, args.name)
    elif args.cmd == "select":
        req = T.SelectRequest(task=args.task or None, selector=selector(json.loads(args.selector)) if args.selector else None,
                              strict=args.strict or None)
        for x in c.select(req).candidates:
            print(f"{x.model.name:28} {x.reason}")
    else:
        m = c.score(T.ScoreRequest(name=args.name, scores=json.loads(args.scores), calibration=json.loads(args.calibration)))
        print(m.name, m.scores, m.calibration)


if __name__ == "__main__":
    main()
