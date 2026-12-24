# models

The model catalog of one installation. It lists the models that Magi can
use, with their endpoints, tags, attributes, costs, eval scores, and the
calibrations of decision questions. It keeps the default model selection
of each task. Magi asks it for the models of a call (`select`).

Contract: `contracts/models.csil`, service `ModelService`. Design:
`docs/models.md`.

## API

| Operation | Who | Result |
| --- | --- | --- |
| `put_model`, `delete_model` | `models:admin` | Adds, replaces, or removes a model |
| `score` | `models:admin` | Adds or replaces scores and calibrations (an eval result) |
| `measure` | `models:measure` or `models:admin` | Records the GPU memory that a host measured for the engine of a model ("Models of the inference hosts") |
| `reset_need` | `models:measure` or `models:admin` | Removes the need that the catalog learned from the measures of a model |
| `put_task` | `models:admin` | Sets the default selector of a task |
| `get_model`, `list_models`, `get_task`, `list_tasks` | any valid token | Reads |
| `select` | any valid token | The models for a task and a selector, in order, with a reason for each |

## Selection

A selector has these fields. Each given field must match:

| Field | Meaning |
| --- | --- |
| `name` | This model first. The other models that match the other fields come after it as a fallback. |
| `only_name` | Only the named model, with no fallback |
| `all` | The model has each of these tags |
| `any` | The model has one or more of these tags |
| `none` | The model has none of these tags |
| `attributes` | The model has these attribute values |
| `max_input_cost`, `max_output_cost` | The most cost (micro-dollars for each million tokens) |
| `rank_by` | A score key; a higher score comes first, and a model with no score comes after the models with a score |

After the rank, a lower cost comes first, then the name.

`select` takes a task and a selector. The given fields of the selector
replace the fields of the default of the task. A task with no default uses
only the selector. With `strict`, a named model must also match the other
fields: Magi uses it for the requests of a person, so that a person can
narrow the default but not go past its limits (for example, its cost).

A disabled model is never selected.

## Models of the inference hosts

A model that an inference host runs has `inference` and no
`endpoint.base_url`: Magi selects the host of each request
(`docs/models.md`, "Placement"). `put_model` refuses:

- a model with neither `base_url` nor `inference`, or with both;
- a `base_url` of an inference host (`http://<host>.revconn/v1`): the
  catalog has one entry for each model, not one for each model on each
  host;
- an `inference.file` with no artifact, a sha256 that is not 64 lowercase
  hex digits, or the size 0.

`inference.host` names the one host of a model that can run only there
(a pin).

`measure` records a GPU memory measure of the engine of a model. Magi
sends it when a host reports the memory of a ready engine:

- When the model has `need_mib` and no `need_measured`, an operator set
  the need by hand. `measure` does not change it.
- Else the catalog keeps the highest measure of the last 7 days in
  `need_measured` (`mib`, `at_ms`), and it sets `need_mib` to that
  measure plus 512 MiB. A lower measure replaces a measure that is older
  than 7 days.
- `measure` refuses a model with no `inference` (400), and a model that
  is not there (404).

`reset_need` removes a learned need (`need_mib` and `need_measured`) at
once. Use it when a wrong measure made the need too large: otherwise the
catalog keeps that measure for 7 days. The next measure sets the need
again, also a lower one. The answer has the model and the measure that
the reset removed (`was`).

- `reset_need` refuses a need that an operator set by hand (400). Put
  the model to change such a need.
- `reset_need` refuses a model with no `inference` (400), and a model
  that is not there (404).
- An operator calls it with `tools/models.py reset-need NAME` or with
  `magi admin reset-need NAME`.

A task default can have `importance`: the order of the roles when Magi
places the models on the hosts (`docs/models.md`, "Placement
controller").

## Keys

The catalog has no keys. `endpoint.key_ref` names a key that Magi has:
`provider` (the key of `MAGI_MODEL_*`) or `inference` (the token for the
inference hosts). Magi skips a model whose key it does not have.

## Configuration

| Variable | Meaning |
| --- | --- |
| `MAGI_LISTEN` | Listen address (default `:8080`) |
| `MAGI_LINKCHAIN_ISSUER`, `MAGI_LINKCHAIN_JWKS` | The issuer of the linkchain tokens and its JWKS (required; `lib/authn/README.md`) |
| `MAGI_DATABASE_URL` | PostgreSQL (database `models`) |

## Tests

```sh
MAGI_TEST_DATABASE_URL=postgres://magi:magi-test@127.0.0.1:55432/postgres?sslmode=disable go test ./...
```

`server/select_test.go` tests the selection without a database.
`server/server_test.go` tests each operation through the HTTP transport.
