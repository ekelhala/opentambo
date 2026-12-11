# Getting started

OpenTambo is a lightweight llama.cpp process manager and persistent KV-cache
proxy with a web control panel. It manages native `llama-server` processes for
one model directory on one host. All you need is the binary and your own
working `llama-server` build.

## Flags

| Flag             | Default               | Purpose                                                           |
| ---------------- | --------------------- | ----------------------------------------------------------------- |
| `--listen`       | `127.0.0.1:8090`      | HTTP listen address (env `OPENTAMBO_LISTEN`)                      |
| `--models`       | `./models`            | model directory (must already be mounted when on a separate disk) |
| `--llama-server` | `llama-server` (PATH) | native llama-server executable to launch                          |
| `--data`         | `./data`              | job history, launch settings, prompt cache                        |
| `--downloads`    | `3`                   | maximum parallel downloads                                        |

## Downloads

Enter a Hugging Face repository (`owner/name`) and a GGUF filename, including
any subdirectory; multiple filenames on separate lines queue together.
Revision defaults to `main`, with an optional branch/tag/commit field.

Transfers run with bounded parallelism, byte progress, speed, cancel and
resume. Downloads remain `.part` files until size/header checks pass; resume
uses ETag and If-Range, and changed files restart from byte zero. Existing
files are never replaced.

The same can be queued over the API:

```sh
curl http://127.0.0.1:8090/api/downloads \
  -H 'Content-Type: application/json' \
  -d '{"repo":"ggml-org/models","files":["tinyllamas/stories260K.gguf"]}'
```

## Models

The model directory is scanned recursively (symlinks excluded). Each file
shows path, size, modification time, and saved launch settings. Existing
GGUFs appear automatically; deletion is always explicit.

## Servers

Launch a model with context size, GPU layers, port, extra arguments, and
environment settings. The server page shows PID, process state, bounded live
logs, an explicit Health action, and the exact argument vector and environment
overrides. Stop is graceful, then kill after five seconds; _Run again_ reopens
the saved launch form.

Extra arguments go **one per line**, with each value on its own line. No shell
evaluation here:

```text
--parallel
1
--jinja
```

Environment overrides use `NAME=value`, one per line — for example
`CUDA_VISIBLE_DEVICES=GPU-9682481c-...`. The model, API alias, host, and port
are set by the manager, so use arguments instead of `LLAMA_ARG_*` variables.
Managed inference processes bind to `127.0.0.1`.

Tick **Start when OpenTambo starts** in the launch dialog to keep this server
definition and relaunch it automatically whenever the manager starts,
including after a host reboot. Opted-in servers reappear under the same API
model name and port with one launch attempt per start; failures are reported
per server and never block the panel. **Stop** only ends the current run —
the saved setting stays. Review and manage everything under _Saved servers_
on the Servers page: the autostart badge toggles there without stopping or
relaunching anything, and it stays editable even when a model file is
temporarily missing.

## State

Files are the model inventory. Durable state — download jobs with resume
checkpoints, saved launch profiles, run history, and prompt-cache policy and
snapshot metadata — lives in an embedded SQLite database at
`--data/opentambo.db` with owner-only permissions. Environment overrides are
stored there in plaintext. Existing `state.json` and `index.json` installations
are imported once at startup, and the originals are kept aside as `*.migrated`.
Interrupted downloads can be resumed after a restart. Model servers are
stopped with the manager and don't automatically restart. See
[deployment.md](deployment.md) to run opentambo under systemd. For data layout,
crash recovery and backup and restore: [storage.md](storage.md).
