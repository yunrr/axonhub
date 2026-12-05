# Startup recovery and override template migration

Server and desktop use the same startup recovery hook from the business module. Recovery finishes before the HTTP listener starts. A recovery database error fails startup and is returned by the FX lifecycle; inspect the startup error, correct the database problem and retry. There is no second asynchronous sweep.

## Choose the recovery policy

The default is `request_recovery.mode: conservative`. It preserves the upstream policy: cancel only `processing` requests and executions created more than one hour ago. Fresh processing rows, pending rows and terminal rows remain untouched. This is the default for shared databases and unknown topology. The age threshold is a conservative heuristic, not a distributed ownership guarantee: a request running for over an hour can still be canceled.

For a database used exclusively by one AxonHub process, explicitly configure:

```yaml
request_recovery:
  mode: single_instance_immediate
```

This mode is an operator assertion that the old process has stopped and no other server or desktop process uses this database. Confirm those conditions before enabling it. On startup, all pending and processing requests and executions become `failed` in one transaction. Executions show `interrupted by server restart`. Terminal statuses and persisted payloads remain intact, allowing request lists and details to leave the live processing state. Lost in-memory stream data cannot be reconstructed. If either table update fails, the transaction rolls back and startup reports the error.

For the server, `AXONHUB_REQUEST_RECOVERY_MODE=single_instance_immediate` is the equivalent environment setting. Desktop deliberately clears `AXONHUB_*` environment variables, so set the policy in its selected YAML file. Desktop configuration edits preserve other keys. Recovery is startup-only; reloading configuration does not run recovery or change the current process's policy. Invalid mode names fail configuration loading. Omitting the setting, or using an empty mode, selects conservative behavior; topology is never inferred from SQLite/PostgreSQL or a connection string.

To stop using immediate recovery, select `conservative` for the next startup. This cannot undo terminal status changes already committed. Multi-instance immediate recovery would need request ownership or a lease protocol and is outside this option.

## Template function contracts

The override engine uses these deterministic contracts:

| Function | Contract | Example |
| --- | --- | --- |
| `contains` | substring, value | `{{contains "claude" .Model}}` or `{{.Model | contains "claude"}}` |
| `regexMatch` | pattern, value | `{{.Model | regexMatch "^claude-"}}` |
| `globMatch` | pattern, value | `{{.Model | globMatch "claude-*"}}` |
| `lower` | value | `{{.Model | lower}}` |
| `match` | value, regex pattern | `{{match .Model "^claude-"}}` |
| `containsValue` | value, substring; explicit legacy migration target | `{{containsValue .Model "claude"}}` |

`contains` always follows the upstream substring-first contract. Two string arguments never trigger order detection. `containsValue` preserves the old value-first capability under a distinct name. JSON operation arrays, legacy override maps, conditions and value fields keep their existing storage format. Only an explicitly reviewed function identifier needs changing; do not reverse arbitrary strings or rewrite whole override objects.

## Read-only local audit and preview

`axonhub template-audit` runs without loading server configuration, connecting to a database or starting services. It reads one explicit JSON inventory inside the current workspace, including a check that symbolic links resolve inside that workspace. It does not search for configuration, read a production database or write templates. Use the compiled executable containing this command from the workspace root:

```text
axonhub template-audit --input .mcode-flow/local-template-inventory.json
axonhub template-audit --input .mcode-flow/local-template-inventory.json --preview
```

First obtain authorization for the exact configuration/export source. Extract only relevant condition/value templates into a private, ignored local inventory. Do not copy tokens or production payloads into repository files. Preserve your private mapping from inventory index to source field. The command consumes the following format (synthetic example):

```json
[
  {
    "template": "{{contains (lower .Model) (index .Metadata \"needle\")}}",
    "syntax": "legacy-value-first",
    "inputs": [
      {"model": "CLAUDE-sonnet", "metadata": {"needle": "claude"}},
      {"model": "gpt-4", "metadata": {"needle": "claude"}}
    ]
  },
  {
    "template": "{{.Model | contains \"claude\"}}",
    "syntax": "upstream",
    "inputs": [{"model": "claude-sonnet"}]
  }
]
```

`syntax` is a provenance decision for each whole template, not a guess based on its arguments. `legacy-value-first` means all `contains` calls in that entry were authored under the old contract. `upstream` means all use the current contract. Leave syntax absent when provenance is unknown. A template mixing both contracts must be reviewed manually; do not assign one syntax to it. An explicit `containsValue` call can coexist with upstream `contains` after that review.

The command uses Go's actual template parser and AST to locate direct `contains` calls in literals, pipelines, dynamic expressions, branches and named templates. For a declared legacy entry it replaces only the function name with `containsValue`, retaining whitespace, comments, quoted text and argument order. Optional `inputs` render the source under its declared semantics and the proposal under current semantics; unequal results or rendering errors block that entry. Supply representative positive, negative and boundary inputs from the approved deployment context. `checked_inputs: 0` is a preview without behavioral evidence, not migration verification.

Default output contains only inventory indices, statuses, call counts, checked-input counts and exception codes. `--preview` additionally prints proposed template text to stdout; keep it private and do not attach it to public logs. Neither form writes back to the source. Any exception returns a nonzero exit code while still emitting the structural report. Unknown syntax/order, parse errors and legacy/unknown indirect function calls (`call`) are explicit exceptions with no partial proposal. Resolve them manually before applying any migration.

Review the preview, compare the same inputs, and obtain separate approval for writing each actual source and selecting the deployment recovery setting. This utility does not perform those writes or prove a real deployment has migrated.
