# 0016 Magi places the models on the hosts

Status: done

## Decision

A model is not a property of a host. Magi decides which host runs which
model, and it changes that when a host leaves or when a different layout
is better.

- A model in the registry has no host in its name. Its record has the
  model file (an artifact with a hash), the arguments of the engine, the
  GPU memory that it needs, its adapters, and its measured scores.
- A host reports what it has: its GPUs with the total and the free memory,
  the model files on its disk, the models that are loaded, and if its
  owner uses the machine.
- A placement is a decision of Magi: this model runs on this host now.
  Magi tells the host to load or to unload a model. A host that does not
  have the file gets it from the artifacts of the installation and checks
  the hash.
- A request names a role or a model, not a host. Magi sends it to a host
  that has the model loaded. When no host has it, Magi loads it on a host
  with room, or it uses the next model of the role.
- The rules of the owner of a machine come first. A host that is busy with
  the work of its owner refuses a load and can drop a model. Magi then
  places the model on a different host.
- A host that leaves is an incident (record 0015). The repair is a new
  placement, and code does it.
- Code decides a placement: the roles in the order of their importance,
  the memory that each model needs, the free memory of each host, and the
  measured speed. A model does not decide it.

A decision must be fast. A model for decisions runs on a GPU. Magi does
not serve a decision from a CPU when that takes seconds.

## Reason

Each inference host has one engine with one model that a file on that
machine names, and the registry has one entry for each model on each host
(`qwen3.6-35b-a3b-vr1`, `gemma-4-12b-studiodt`). Magi can select between
these entries. It cannot load a model, and it does not know the free
memory of a host.

The result: a better decision model (the scoring head on Qwen3.5-4B,
`evals/egress/README.md`) had no place, because the one host of the
decision models has no free GPU memory. Other hosts have GPUs. An
orchestrator that cannot use them is only a list of endpoints, and a
person can make such a list with no Magi.

## Done when

- [x] A host reports its GPUs with the total and the used memory, the
      memory of its engine, and the model names that it serves (`status`
      with `detail`).
- [x] A host reports the model files on its disk. An admin can read the
      reports of all hosts (`status` with `detail`, `model_files`;
      `admin-inference-hosts`, `magi admin hosts`).
- [x] A host with more than one engine loads a model when Magi tells it
      to, and goes back to its first engine after a hold (`load`). Magi
      loads the model that a code change names or prefers
      (`magi/compose/placement.go`).
- [x] Each host runs the current version of the host program: a host
      updates itself to the inference host release of Magi, and goes back
      to its old version when the new one does not start. The admin
      report shows the version and the update error of each host
      (`primitives/inference/README.md`, "Updates").
- [x] A host runs more than one engine at the same time when the memory
      permits. It gets a file that it does not have from the artifacts
      (`load` with `file`, `get-model-file`; a file larger than one
      artifact is in parts, `magi admin model-file`;
      `primitives/inference/README.md`, "More than one engine", "Model
      downloads").
- [x] The registry has models with no host in the name, and the routes of
      the roles use them. A request goes to a host that has the model
      loaded, or Magi loads it on a host with room, or the route goes on
      to its next model (`inference` in `contracts/models.csil`,
      `magi/compose/placement.go`; `docs/models.md`, "Placement";
      `tools/models.py convert`; `magi admin models`).
- [x] Magi makes the placement from the roles and the reports of the
      hosts, and makes a new one when a host leaves. The placement
      controller places the model of each role in the order of
      importance, learns the memory of each model from the hosts
      (`measure`), and repairs a host that leaves; the admin view shows
      the placement (`magi/compose/placectl.go`; `docs/models.md`,
      "Placement controller").
- [x] The scoring head for the host question runs on a GPU that Magi
      selected, with the adapter as the fallback ("Live test").

Not tested live: a host leaves, and a role then has no loaded model. This
is the incident path. When the repair loads end in 5 minutes, Magi sends
one entry with urgency "low" to the system feed of each admin. Else Magi
sends a notice with the loss class of the roles (today "high") (record
0025). The tests in `magi/compose/placectl_test.go` cover it.

## Live test

The dev installation ran this test on 2026-12-08.

The placement controller (PR 106) placed the role `decide.host` on the
first model of its route. That model is the scoring head
`qwen3.5-4b-host-head`, on `ht0-gamelt1` (an RTX 4060 laptop GPU). The
route of `decide.host` has the scoring head first. The decision models of
the task `decide` come after it: the adapter `gemma-4-e4b-decide`.

1. At 11:19 local time, the operator (a coding agent) stopped the
   inference host service on `ht0-gamelt1`.
2. Approximately 70 seconds later, Magi logged "inference host left; each
   of its roles has a loaded model". The placement showed `decide.host` on
   `gemma-4-e4b-decide` (`lab-nas`), with the state `ready`. The role
   always had a loaded model. Thus Magi opened no incident and sent no
   notice.
3. At 11:22, the operator (a coding agent) started the service again. In
   less than 60 seconds, `decide.host` was on the scoring head on
   `ht0-gamelt1` again.
   The controller stopped no engine and moved no engine for it.

Correction: the role did not go back because of the controller. The host
program started the first engine of `ht0-gamelt1` when the service
started (`keep_warm`). The engine of the scoring head was ready, and the
role took the first loaded model of its route. The controller of that
time did not load an earlier model of a route for a role that had a
loaded model.

PR 111 removed `keep_warm`. On 2026-12-08, after that change, `decide.host`
stayed on the adapter `gemma-4-e4b-decide` on `lab-nas`. `ht0-gamelt1`
was connected and ready to load. Its RTX 4060 was empty (0 of 8188 MiB
used), and the scoring head was not loaded. A fallback that never ends
does not meet this record.

The new rule: in each round, when a later model of the route serves a
role, the controller loads the earliest model before it that a host can
load with no stop of an engine. The host must have free memory for
`need_mib`, or an empty GPU for a model with no need yet. The role stays
on its current model until the earlier model is ready. The controller does
not stop the later model: its hold ends. When the load fails, or the host
leaves or becomes busy during the load, the controller does not try that
model on that host for 15 minutes (`docs/models.md`, "Placement
controller").

The hosts measured these GPU memory needs, and Magi learned them (PR 107,
PR 108):

| Model | Need | Measure |
| --- | --- | --- |
| `qwen3.5-4b-host-head` | 5045 MiB | used GPU memory, on Windows |
| `gemma-4-e4b-decide` | 4049 MiB | AMD GPU |
| `gemma-4-12b` | 10908 MiB | memory of the engine process |
| `qwen3.6-35b-a3b` | 24031 MiB | not recorded |
