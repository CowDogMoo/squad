# Configuration

Configuration uses XDG paths with environment variable and CLI flag overrides.

## Precedence (highest to lowest)

1. CLI flags
2. Environment variables (`SQUAD_*`)
3. Configuration file
4. Built-in defaults

## File locations

Squad searches for `config.yaml` in the following order (first match wins):

1. `--config <path>` flag (explicit path, highest priority)
2. `$XDG_CONFIG_HOME/squad/config.yaml` (typically `~/.config/squad/config.yaml`)
3. `~/.squad/config.yaml` (legacy fallback)
4. Linux/BSD only: `$XDG_CONFIG_DIRS/squad/config.yaml` (typically `/etc/xdg/squad/config.yaml`)
5. `./config.yaml` (current working directory)

Run `squad config path` to see which file is active.

## Commands

```bash
# Initialize config file at the default XDG location
squad config init

# Show current configuration (all sources merged)
squad config show

# Show the path of the active config file
squad config path

# Set a value
squad config set provider.default openai
squad config set model.default gpt-4.1-mini

# Get a value
squad config get provider.default
```

## Token resolution

The `provider.token` field (and only this field) supports dynamic value
resolution, so you never have to store secrets in plaintext YAML.

| Syntax | Behavior |
| -------------------------------- | --------------------------------------- |
| `$VAR` or `${VAR}` | Replaced by the environment variable |
| `$(command args)` | Replaced by the command's stdout output |
| `$$` | Literal `$` character |

Commands run via `sh -c` with a 10-second timeout. An unset variable or a
failed command is a hard error; squad will not start with an empty token.

```yaml
provider:
  # Read from environment variable
  token: $OPENAI_API_KEY

  # Read from a secrets manager at startup
  token: $(aws secretsmanager get-secret-value --secret-id my-key | jq -r .SecretString)

  # Short-lived OAuth token for Databricks
  token: $(databricks auth token --host https://<workspace-url> 2>/dev/null | jq -r .access_token)
```

## Configuration reference

All keys can be set in the config file, overridden by the matching `SQUAD_*`
environment variable (replace `.` → `_`, uppercase), and further overridden by
the corresponding CLI flag.

### log

| Key | Type | Default | Description |
| ------------ | ------ | ------- | --------------------------------------------- |
| `log.level` | string | `info` | Minimum log level: `debug`, `info`, `warn`, `error` |
| `log.format` | string | `text` | Output format: `text`, `json`, `color` |

### provider

| Key | Type | Default | Description |
| ------------------------------------ | ------ | ------- | --------------------------------------------------------- |
| `provider.default` | string | `openai` | Provider name when none is specified on the CLI or in an agent manifest |
| `provider.token` | string | `""` | API key or bearer token; supports `$VAR` and `$(cmd)` resolution |
| `provider.base_url` | string | `""` | Override the provider's default API endpoint URL |
| `provider.organization` | string | `""` | OpenAI organization ID |
| `provider.api_version` | string | `""` | API version for Azure OpenAI and other versioned APIs |
| `provider.api_type` | string | `""` | API variant: `openai` or `azure` |
| `provider.openai_compat_max_tokens` | bool | `false` | Enforce `max_tokens` in requests for OpenAI-compatible endpoints that require it |
| `provider.num_ctx` | int | `32768` | Context window size for Ollama models |
| `provider.ollama_think` | bool | `false` | Let an Ollama thinking model think before it replies |
| `provider.ollama_timeout` | duration | `0s` | Longest wait for one Ollama reply, such as `45m`; `0s` keeps the default of 30 minutes, or 60 with thinking on. Values under 1s are rejected |

### model

| Key | Type | Default | Description |
| ---------------------------- | ------- | ----------- | -------------------------------------------------------- |
| `model.default` | string | `""` | Model identifier (**no built-in default; must be set**) |
| `model.temperature` | float | `0.2` | Sampling randomness: `0.0` = deterministic, `1.0` = creative |
| `model.max_tokens` | int | `1024` | Output token budget per request |
| `model.reasoning_prefixes` | []string | `["gpt-5"]` | Model name prefixes that receive extended reasoning token budgets |
| `model.iteration_factor` | map[string]float | `{}` | Per-model multiplier on an agent's base iteration budget. Keyed by model name; a `default` key applies to unlisted models. See below. |

#### Per-model iteration budgets

An agent's iteration budget has two independent inputs: how big the task is
(the agent's base) and how efficiently a model converges. `model.iteration_factor`
scales the base per model so a slow-to-converge model can be given more room (or
capped tighter) without re-tuning every agent.

The effective cap is resolved as:

```
effective = clamp( base × factor[model] , 10 , 1000 )
```

- **base** — the agent manifest's `max_iterations`, or `run.max_iterations` (default `100`) when the manifest leaves it unset.
- **factor[model]** — resolved with this precedence: the **agent manifest's** `iteration_factor[<model>]` (then its `default` key), then the global `model.iteration_factor[<model>]` (then its `default` key), then `1.0`. Non-positive values are ignored.
- An explicit `--max-iterations` flag, or a routine's non-zero `max_iterations`, overrides all of the above and is used verbatim.

```yaml
model:
  default: gpt-oss-120b
  iteration_factor:
    gpt-oss-120b: 3.0      # slow to converge — give it room
    claude-sonnet-4-6: 1.0
    default: 1.0
```

An individual agent can override the global factor for specific models in its
`agent.yaml` manifest — useful when one agent converges faster or slower than
the global default on a given model:

```yaml
# agent.yaml
name: go-review
max_iterations: 40        # this agent's base budget
iteration_factor:
  gpt-oss-120b: 1.5       # overrides the global 3.0 for this agent only
```

### agents

| Key | Type | Default | Description |
| ------------------------- | ----------- | ------------------------------- | ------------------------------------------------ |
| `agents.cache_dir` | string | `~/.cache/squad/agents` | Directory where cloned agent git repos are cached |
| `agents.repositories` | map | `{official: <squad-agents>}` | Named git sources to fetch agents from — see [Repository pinning](#repository-pinning) |
| `agents.local_paths` | []string | `[]` | Local directories searched for agents |

#### Repository pinning

Each entry under `agents.repositories` (and `skills.repositories`) accepts
two shapes. The plain-string form tracks the default branch, the mapping
form pins the source to a specific commit, tag, or branch:

```yaml
agents:
  repositories:
    # Legacy form: tracks the default branch (origin/HEAD)
    official: https://github.com/cowdogmoo/squad-agents.git

    # Pinned form: locked to a specific ref
    private:
      url: git@github.com:myorg/private-agents.git
      ref: v1.2.0
```

`ref` accepts a commit SHA (full or abbreviated), an annotated or
lightweight tag, or a branch name. Resolution order is SHA → tag →
remote-tracking branch → local branch.

Use the CLI to add or change pins without editing YAML by hand:

```bash
squad agents add official https://github.com/cowdogmoo/squad-agents.git --ref v0.4.2
squad agents pin official v0.5.0
squad agents pin official --unset           # back to tracking the default branch
squad agents update                          # skips pinned repositories
squad agents update --force                  # re-resolves and updates pinned ones too
```

The same `--ref` flag and `pin`/`unset` semantics work for
`squad skill add` and `squad skill pin`.

### skills

| Key | Type | Default | Description |
| ------------------------- | ----------- | ------- | ------------------------------------------------ |
| `skills.cache_dir` | string | `~/.cache/squad/skills` | Directory where cloned skill catalog repos are cached |
| `skills.repositories` | map | `{}` | Named git sources to fetch skills from — same shape as `agents.repositories`, see [Repository pinning](#repository-pinning) |
| `skills.local_paths` | []string | `[]` | Local catalog directories searched for skills |

The official catalog lives at
<https://github.com/cowdogmoo/squad-skills>; register it with:

```bash
squad skill add official https://github.com/cowdogmoo/squad-skills.git
```

### otel

| Key | Type | Default | Description |
| --------------- | ------ | ------- | ------------------------------------------------------ |
| `otel.endpoint` | string | `""` | OTLP/HTTP endpoint (e.g., `localhost:4318`); empty disables telemetry |

### run

These options can be persisted in the config file under the `run:` key,
overridden by `SQUAD_RUN_*` environment variables, and further overridden
by the corresponding `squad run` flags.

> `run.dry_run` and `run.apply` are mutually exclusive.

| Key | Type | Default | Description |
| ----------------------------- | ------- | ------- | --------------------------------------------------------- |
| `run.agent` | string | `""` | Agent name to run |
| `run.agents_dir` | string | `""` | Agents directory override |
| `run.working_dir` | string | `""` | Working directory (defaults to current directory) |
| `run.system` | string | `""` | System prompt override |
| `run.out` | string | `""` | Write response to a file |
| `run.print` | bool | `true` | Print response to stdout |
| `run.bundle_out` | string | `""` | Write agent bundle to a file |
| `run.print_bundle` | bool | `false` | Print agent bundle to stdout |
| `run.dry_run` | bool | `false` | Build bundle without calling the model |
| `run.require_actionable` | bool | `true` | Require actionable output (diff/files/no changes). When set to false for `squad run`, the edit deadline, phase nudges, and read blocking are also off, for the agent, every stage of a composed agent, and their Task children |
| `run.apply` | bool | `false` | Apply unified diff from response to the working directory |
| `run.apply_fallback` | bool | `false` | Fallback to `patch(1)` if `git apply` fails (may create `.rej`/`.orig` files) |
| `run.mode` | string | `""` | Agent mode override (e.g., `readonly`) |
| `run.max_iterations` | int | `100` | Max tool-calling iterations, clamped to 10–1000 |
| `run.max_cost` | float | `5.0` | Max cost budget in USD; `0` = unlimited |
| `run.stream` | bool | `false` | Stream model output tokens to stderr as they arrive |
| `run.max_concurrent_tasks` | int | `0` (→4) | Max concurrent background child tasks; `0` uses default of 4 |
| `run.resume` | string | `""` | Resume a prior session by ID (see `./.squad/sessions/`) |

## Environment variables

All `SQUAD_*` variables follow the rule: config key with `.` replaced by `_`,
uppercased, prefixed with `SQUAD_`.

| Variable | Config Key | Description |
| ----------------------------------------------- | ----------------------------------- | --------------------------------------- |
| `SQUAD_LOG_LEVEL` | `log.level` | Log level |
| `SQUAD_LOG_FORMAT` | `log.format` | Log format |
| `SQUAD_PROVIDER_DEFAULT` | `provider.default` | Default provider |
| `SQUAD_PROVIDER_TOKEN` | `provider.token` | API key or bearer token |
| `SQUAD_PROVIDER_BASE_URL` | `provider.base_url` | Base URL override |
| `SQUAD_PROVIDER_ORGANIZATION` | `provider.organization` | OpenAI organization ID |
| `SQUAD_PROVIDER_API_VERSION` | `provider.api_version` | API version |
| `SQUAD_PROVIDER_API_TYPE` | `provider.api_type` | API type (`openai` or `azure`) |
| `SQUAD_PROVIDER_OPENAI_COMPAT_MAX_TOKENS` | `provider.openai_compat_max_tokens` | Enforce `max_tokens` for compat endpoints |
| `SQUAD_PROVIDER_NUM_CTX` | `provider.num_ctx` | Ollama context window size |
| `SQUAD_PROVIDER_OLLAMA_THINK` | `provider.ollama_think` | Let an Ollama thinking model think (`true` or `false`) |
| `SQUAD_PROVIDER_OLLAMA_TIMEOUT` | `provider.ollama_timeout` | Longest wait for one Ollama reply (a duration with a unit, such as `45m`) |
| `SQUAD_MODEL_DEFAULT` | `model.default` | Default model |
| `SQUAD_MODEL_TEMPERATURE` | `model.temperature` | Sampling temperature |
| `SQUAD_MODEL_MAX_TOKENS` | `model.max_tokens` | Output token budget |
| `SQUAD_MODEL_REASONING_PREFIXES` | `model.reasoning_prefixes` | Reasoning model name prefixes |
| `SQUAD_AGENTS_CACHE_DIR` | `agents.cache_dir` | Agent repo cache directory |
| `SQUAD_AGENTS_LOCAL_PATHS` | `agents.local_paths` | Local agent search paths |
| `SQUAD_OTEL_ENDPOINT` | `otel.endpoint` | OTLP endpoint |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `otel.endpoint` | Standard OTEL endpoint (alias) |
| `SQUAD_RUN_MAX_ITERATIONS` | `run.max_iterations` | Max tool-calling iterations |
| `SQUAD_RUN_MAX_COST` | `run.max_cost` | Max cost budget in USD |
| `SQUAD_RUN_STREAM` | `run.stream` | Stream output tokens |
| `SQUAD_RUN_REQUIRE_ACTIONABLE` | `run.require_actionable` | Require actionable output |
| `SQUAD_RUN_APPLY` | `run.apply` | Apply diff to working directory |
| `SQUAD_RUN_DRY_RUN` | `run.dry_run` | Build bundle without calling the model |
| `SQUAD_RUN_MAX_CONCURRENT_TASKS` | `run.max_concurrent_tasks` | Concurrent background task limit |

## Example config

`~/.config/squad/config.yaml`:

```yaml
log:
  level: info
  format: color

provider:
  default: ollama
  base_url: http://localhost:11434/v1

model:
  default: qwen2.5-coder:7b-instruct
  temperature: 0.3

agents:
  repositories:
    official: https://github.com/cowdogmoo/squad-agents.git
    private: git@github.com:myorg/private-agents.git
  local_paths:
    - ~/dev/my-agents

otel:
  endpoint: localhost:4318
```

Persisting common `run` options:

```yaml
run:
  max_iterations: 50
  max_cost: 2.0
  stream: true
  require_actionable: false
```

## Providers

Providers are OpenAI-compatible by default. Configure with flags, environment
variables, or config file.

### Provider matrix

| Provider | Status | Base URL | API Key | Notes |
| ---------------------- | --------- | --------------------------------------------- | -------- | -------------------------------------------- |
| OpenAI | supported | `https://api.openai.com/v1` (default) | required | Supports `--api-type azure` for Azure OpenAI |
| OpenAI Responses | supported | `https://api.openai.com/v1` (default) | required | Uses the Responses API instead of Chat Completions; remote base URLs require HTTPS |
| Anthropic | supported | `https://api.anthropic.com/v1` | required | Claude models via LangChainGo |
| Google AI | supported | Google AI endpoints | required | Gemini models via LangChainGo |
| Ollama | supported | `http://localhost:11434/v1` (default) | optional | Local models; use `--num-ctx` for context size |
| OpenAI-compatible | supported | provider-specific (required) | optional | Any `/v1/chat/completions` endpoint; use `--base-url` |
| Claude Code CLI | supported | n/a | not needed | `claude-code`; runs the installed `claude` binary in print mode on your subscription |
| Antigravity CLI | supported | n/a | not needed | `antigravity` (alias `agy`); runs Google Antigravity's installed `agy` binary in print mode on your subscription |

### OpenAI

```bash
squad run --agent go-review --provider openai --model gpt-4.1-mini
```

The Responses API path (`--provider openai-responses`, or `--provider openai`
with a reasoning model matching `model.reasoning_prefixes` such as `gpt-5*`)
uses `openai-go` v4 and requires HTTPS for remote endpoints. A remote `http://`
base URL configured via `--base-url`, `provider.base_url`, or `OPENAI_BASE_URL`
is rejected; plaintext `http://` is permitted only for direct loopback endpoints
(`localhost`, `127.0.0.1`, `[::1]`).

### Anthropic

```bash
squad run --agent go-review --provider anthropic --model claude-sonnet-4-6
```

### Google AI

```bash
squad run --agent go-review --provider gemini --model gemini-2.5-flash
```

### OpenAI-compatible endpoints

The `openai-compat` provider works with any service that exposes a
`/v1/chat/completions` API — NVIDIA NIM, Databricks AI Gateway, DeepInfra,
Together AI, Fireworks, Groq, Perplexity, LM Studio, vLLM, and more. Only
`--base-url` and (optionally) `--api-key` are required; no per-service provider
name is needed.

```bash
# DeepInfra
squad run --agent go-review \
  --provider openai-compat \
  --base-url "https://api.deepinfra.com/v1/openai" \
  --api-key "$DEEPINFRA_API_KEY" \
  --model "meta-llama/Meta-Llama-3-70B-Instruct"

# Together AI
squad run --agent go-review \
  --provider openai-compat \
  --base-url "https://api.together.xyz/v1" \
  --api-key "$TOGETHER_API_KEY" \
  --model "mistralai/Mixtral-8x7B-Instruct-v0.1"

# LM Studio (local, no auth)
squad run --agent go-review \
  --provider openai-compat \
  --base-url "http://localhost:1234/v1" \
  --model "lmstudio-community/Meta-Llama-3-8B-Instruct-GGUF"

# vLLM self-hosted
squad run --agent go-review \
  --provider openai-compat \
  --base-url "http://my-vllm-host:8000/v1" \
  --model "mistral-7b-instruct"
```

#### NVIDIA NIM

```bash
squad run --agent go-review \
  --provider openai-compat \
  --base-url https://integrate.api.nvidia.com/v1 \
  --api-key $NVIDIA_API_KEY \
  --model meta/llama-3.1-8b-instruct
```

#### Databricks AI Gateway

Databricks AI Gateway is an OpenAI-compatible proxy that routes requests to
foundation models hosted on Databricks. It is currently in **beta** (no charges
during beta; unavailable on GovCloud/Azure Government).

The base URL uses the `ai-gateway` subdomain, not the workspace URL. The path is
always `/mlflow/v1` regardless of which model you target; langchaingo appends
`/chat/completions` automatically:

```
https://<id>.ai-gateway.cloud.databricks.com/mlflow/v1
```

Send a Databricks PAT (`dapi-` prefix) or OAuth access token via `--api-key` /
`SQUAD_PROVIDER_TOKEN`. The `--model` value is the name of the deployed gateway
endpoint (e.g. `databricks-gpt-5-5-pro`), not a model family.

Rate limiting is configured on the Databricks side per endpoint, per user, and
per group, not in squad.

```bash
# CLI flags
squad run --agent go-review \
  --provider openai-compat \
  --base-url "https://<id>.ai-gateway.cloud.databricks.com/mlflow/v1" \
  --api-key "dapi-your-databricks-token" \
  --model databricks-gpt-5-5-pro

# Environment variables
export SQUAD_PROVIDER_DEFAULT=openai-compat
export SQUAD_PROVIDER_BASE_URL=https://<id>.ai-gateway.cloud.databricks.com/mlflow/v1
export SQUAD_PROVIDER_TOKEN=dapi-your-databricks-token
export SQUAD_MODEL_DEFAULT=databricks-gpt-5-5-pro
squad run --agent go-review
```

Config file with short-lived OAuth token via shell substitution:

```yaml
provider:
  default: openai-compat
  base_url: https://<id>.ai-gateway.cloud.databricks.com/mlflow/v1
  token: $(databricks auth token --host https://<workspace-url> 2>/dev/null | jq -r .access_token)
model:
  default: databricks-gpt-5-5-pro
```

### Agentic CLI providers (no API key)

The `claude-code` and `antigravity` providers run an installed agentic CLI —
Claude Code's `claude` or Google Antigravity's `agy` — in non-interactive
print mode instead of calling a model API. The CLI brings its own tools,
permissions, and authentication (typically a subscription login), so no API
key or token is needed; squad assembles the agent's prompt bundle, hands it
to the CLI in the working directory, and records the reported token usage and
turn count from the CLI's JSON output. `claude-code` runs with
`--output-format stream-json --verbose`, so squad also records each turn and
tool call in the session's `events.jsonl` and as spans while the CLI works
(see [Observability](observability.md#eventsjsonl)).

```bash
# Claude Code (uses the CLI's default model when --model is omitted)
squad run --agent go-review --provider claude-code

# Pin a model alias understood by the CLI
squad run --agent go-review --provider claude-code --model sonnet

# Antigravity CLI (`agy` is accepted as a legacy alias)
squad run --agent go-review --provider antigravity
squad run --agent go-review --provider antigravity --model gemini-3.1-pro-high
```

`claude-code` runs with `--setting-sources ""`, so the `claude` subprocess
loads none of your `settings.json` files. Squad already assembles the whole
prompt, sets the tool list and MCP servers, and bypasses the CLI's permission
rules, and inherited hooks corrupt the result: a `Stop` hook that answers `block` keeps a
`--print` run alive after the model has produced its answer, and the CLI's
JSON envelope returns only the *last* assistant message — so the model's
argument with the hook replaces the run's real output. Set
`SQUAD_CLAUDE_SETTING_SOURCES` to a comma-separated list (`user`, `project`,
`local`) to load those sources anyway, or to `inherit` to drop the flag
entirely (also the escape hatch for a `claude` CLI older than
`--setting-sources`).

Independently of that, every `claude-code` run also passes
`--settings '{"attribution":{"commit":"","pr":"","sessionUrl":false}}'`. Claude
Code otherwise instructs the model to end pull request descriptions with
a "Generated with Claude Code" footer and commit messages with a
`Co-Authored-By: Claude` trailer, and a pattern that asks for a PR body or a
commit message gets that text appended to its output. The inline `--settings`
layer sits above every settings file, so the footer stays off even when
`SQUAD_CLAUDE_SETTING_SOURCES` loads your own files.

Agent manifests can rank a CLI ahead of an API fallback; the CLI entry is
selected only when its binary is on `PATH`:

```yaml
models:
  - provider: claude-code
    model: sonnet
  - provider: anthropic
    model: claude-sonnet-4-6
```

When no CLI-specific entry pins a model, the CLI borrows the manifest entry
of its backing API provider so agent tuning stays calibrated: `claude-code`
uses the `anthropic` entry as-is, and `antigravity` uses the `gemini` entry
mapped onto Antigravity's tiered model IDs (a bare `gemini-3.1-pro` becomes
`gemini-3.1-pro-low`; `-preview`/`-latest` suffixes are dropped). Antigravity
also serves Claude and GPT-OSS models, but those must be pinned explicitly
with a `provider: antigravity` entry — squad never guesses that mapping.

Behavior differences from API providers:

- The CLI runs its own agent loop, so `--temperature`, `--max-tokens`, and
  `--stream` do not apply to either CLI. For `antigravity`, squad's tool
  surface, `--max-iterations`, and `--max-cost` do not apply either.
- `claude-code` runs get the same limits as squad's own loop:
  - Built-in tools are limited with `--tools` to the Claude Code tools that
    match what squad would register for the agent: `Bash`, `Edit`, `Glob`,
    `Grep`, `Read`, and `Write` for an agent with a working directory; only
    `Read` (to load `SKILL.md` files) for a `working_dir: none` agent with
    skills; and `Task` unless the manifest sets `disable_task`. Readonly and
    plan mode drop `Edit` and `Write`.
  - The built-in pure-text transform (`squad run --system ...` with no
    `--agent`) gets no tools at all, not even MCP servers. Its input is
    untrusted text, such as a diff, so a hostile input has no tool to call.
  - The resolved iteration budget is passed as `--max-turns`, and
    `--max-cost` as `--max-budget-usd`. An explicit `--max-iterations` or a
    routine's non-zero `max_iterations` is passed verbatim; otherwise the
    budget is the manifest's `max_iterations` (or `run.max_iterations`)
    scaled by the model's iteration factor. A run that hits the spend cap is recorded as a budget
    stop, like an API-provider run that reaches `max_cost`.
- Usage is billed through the CLI's subscription, so the cost squad reports is
  an estimate at API prices (see
  [Cost budgeting](./observability.md#cost-budgeting)). A model name with no
  published price, such as the alias `sonnet` or the CLI's own default, is
  reported as `$0.00 (subscription)`.
- `--mode readonly` maps to `claude`'s native restrictions (edit tools
  disallowed). `antigravity` is rejected in readonly and plan mode: the agy
  CLI's print mode auto-approves permissions and its plan mode does not block
  writes, so squad fails loudly instead of pretending the guarantee holds.
- Permission prompts are bypassed (`--dangerously-skip-permissions`), matching
  squad's unattended tool loop. The exception is `--interactive` with
  `claude-code`: squad then drives the CLI through its stream-json permission
  protocol, answering each edit-permission request from the sign-off gate, so
  file modifications stay locked until you approve the agent's plan at the
  terminal. `antigravity` does not support `--interactive` — headless agy
  settles every choice itself and exposes no permission protocol for squad to
  intercept.
- Antigravity roots its session in its own workspace rather than the
  invocation directory, so squad passes `--add-dir` and pins the working
  directory in the prompt; the agent is told to `cd` there for shell commands
  and resolve every relative path against it.
- `environment` types other than `local`, `comments_only`, and `ascii_only`
  are rejected — those guarantees live in squad's own tool gates.
- `claude-code` gets the manifest's `mcp_servers` and any `--mcp-server`
  flags through a private `--mcp-config` file, with `--strict-mcp-config`, so
  servers registered in the CLI itself are never loaded. A server that
  cannot be expressed as CLI config (no command or url, a malformed `KEY=VALUE`
  entry, an unknown transport) fails the run before the CLI starts. squad
  starts the CLI with `MCP_CONNECTION_NONBLOCKING=0`, so every server has
  finished connecting when the session starts, and a server the CLI then
  reports as anything but connected (failed, needs-auth, still pending)
  aborts the run.
  `max_result_bytes` does not apply. `antigravity` does not forward MCP
  servers; configure them in that CLI.

Example Databricks endpoint names: `databricks-gpt-5-5-pro`,
`databricks-claude-sonnet-4-5`, `databricks-meta-llama-3-3-70b-instruct`.

#### Agent manifest with base_url

Include `base_url` in the manifest so agents that require a specific endpoint
are self-contained — no `--base-url` flag needed at runtime:

```yaml
models:
  - provider: openai-compat
    model: meta-llama/Meta-Llama-3-70B-Instruct
    base_url: https://api.deepinfra.com/v1/openai
```

Only `--api-key` (or the env var) is still required at runtime; keys are never
stored in manifests.

### Ollama

Use `--num-ctx` (or `SQUAD_PROVIDER_NUM_CTX`) to control the context window size.
The default is 32768 tokens. Increase it for agents that process large files.

The window is shared between the prompt and the reply. squad gives the reply
an eighth of `num_ctx` (4096 tokens at the default), or a quarter with
`--ollama-think`. It sends that amount to Ollama as `num_predict` and sets the
same amount aside when it sizes the prompt, so the two always fit the window
together. Raise `--num-ctx` to give the reply more room.

`--max-tokens` rarely matters for Ollama. squad raises it to at least 16384
for every agent run, and it lowers the reply budget only when it is below the
reply's share of the window. That takes a `num_ctx` above 131072, or above
65536 with `--ollama-think`.

Ollama cuts a prompt that does not fit `num_ctx` from the front, which loses
the system prompt and agent instructions. So before each request, squad
estimates the prompt size and, if it would not fit in `num_ctx` with the
reply's share and a tenth of the window as headroom left free, compacts the
conversation in two steps, stopping as soon as it fits:

1. Older tool outputs are replaced with
   `[tool output compacted — was N bytes]`, oldest first and only as many as
   needed, so every recent output that fits stays whole.
2. The largest tool outputs of the latest turn are shortened. The start and
   end of each stay, around a
   `... [N lines omitted from tool output — total N bytes] ...` marker.

Only tool outputs are changed. The system prompt, the agent instructions,
every prompt (including the new prompt of a resumed run), and the model's own
messages are always kept whole; if those alone no longer fit, squad logs a
warning to raise `--num-ctx`. Each compaction is logged. When the agent reads
a file again after its earlier `Read` output was compacted, it gets the file's
content back instead of a note that the content was already provided. The
token thresholds that compact long conversations for every provider still
apply on top of this.

squad cannot run the model's tokenizer, so the estimate starts from a cautious
2.5 bytes per token. After each reply it compares that with the
`prompt_eval_count` Ollama reports and, when the real count ran higher, lowers
the ratio for the rest of the run so the conversation is compacted sooner. It
logs a warning whenever `prompt_eval_count` comes within 5% of `num_ctx`,
because Ollama drops the oldest part of a prompt that does not fit.

Use `--ollama-think` (or `provider.ollama_think: true`) to set Ollama's
`think` option. It takes `true` or `false`. squad sends `think: false` by
default: a thinking model such as qwen3 otherwise spends minutes, and often
its whole output budget, reasoning before each tool call. With it on, squad
gives the reply a quarter of `num_ctx` instead of an eighth, so the reasoning
cannot use the whole reply, and waits up to 60 minutes for each reply instead
of 30, since a longer reply takes longer to generate. squad sends each
turn's reasoning back to the model on later turns, sends mid-loop nudges as
tool messages so templates that drop reasoning before the latest user message
keep it, and saves the reasoning in `transcript.json` so `--resume` replays
it. Whether earlier reasoning reaches the prompt still depends on the
model's Ollama template. A model that cannot
think rejects `think: true`, and the run fails with Ollama's error. If a turn
comes back with no text and no tool call, squad retries once with thinking
off and a nudge, then fails with an error that names the cause.

squad waits up to 30 minutes for each Ollama reply by default, measured from
sending the request to reading the whole reply. Tool-calling requests are not
streamed, so that wait includes the time Ollama spends reading the prompt
before it writes anything. On a slow host that time dominates: when its prompt
cache misses, a host that reads about 100 prompt tokens a second needs over ten
minutes for a 70k-token prompt, and a long agent conversation grows past that.
A request that runs out of time fails with `Client.Timeout exceeded`. Set
`provider.ollama_timeout` (or `SQUAD_PROVIDER_OLLAMA_TIMEOUT`) to a duration
such as `45m` or `2h` to change the wait. It applies whether thinking is on or
off, and `0s`, the default, keeps the built-in 30 or 60 minutes. Write the
unit: a number without one counts as nanoseconds, so squad refuses to load a
value under 1s, such as `3600`, and asks for a duration like `30m` instead.

```bash
# Local Ollama
squad run --agent go-review \
  --provider ollama \
  --base-url http://localhost:11434/v1 \
  --model qwen2.5-coder:7b-instruct

# Local Ollama with larger context window
squad run --agent go-review \
  --provider ollama \
  --base-url http://localhost:11434/v1 \
  --model qwen2.5-coder:7b-instruct \
  --num-ctx 65536

# Thinking model with thinking on
squad run --agent go-review \
  --provider ollama \
  --model qwen3:32b \
  --num-ctx 65536 \
  --ollama-think

# Remote Ollama (Kubernetes ingress)
squad run --agent go-review \
  --provider ollama \
  --base-url https://ollama.example.com/v1 \
  --model qwen2.5-coder:7b-instruct
```

## Running Squad Safely

`squad` is dual-use software: it drives LLM agents through filesystem, shell, and network tools. A misbehaving agent (whether hallucinating, prompt-injected, or misconfigured) can mutate files, run shell commands, or burn budget unless you constrain it at config time.

When you integrate squad into a production workflow:

- **Cap cost on every run.** Set `--max-cost` (or `run.max_cost` in the config file) to a sane USD ceiling. A budget cap is the only universally reliable stop.
- **Pick an explicit `--auto-confirm` policy** for unattended execution. The default `abort` is correct for interactive runs; for routines, choose `yes` only when you've audited the agent's tool surface.
- **Use `--interactive` when you want to review before anything changes.** The agent investigates, then presents a plan via the `ProposePlan` tool; `Write`/`Edit`/`MultiEdit` stay locked until you approve it at the terminal. Answer `yes` to approve, `no` to reject, or give feedback — anything else you type or paste (multi-line is fine; finish with an empty line or ctrl-d) goes back to the agent, which revises the plan and proposes again. One approval covers the whole run, including shards and Task-spawned child agents. Requires a TTY — non-TTY runs fail loudly rather than auto-approving, and the flag is not supported for composed agents or the `antigravity` provider (headless agy has no permission protocol for squad to gate). With `--provider claude-code` the gate rides the CLI's own permission protocol: instead of calling a `ProposePlan` tool, the agent writes its plan as a message, and squad presents that plan (plus the pending edit) for the same approve/reject/feedback review before any file modification is allowed.
- **Sandbox writes** with `--isolate worktree` (separate dir + branch) or the `environment: docker` execution backend ([docs/execution-backends.md](./execution-backends.md)) so a bad edit lands in a throwaway tree, not your working copy.
- **Review `agent.yaml` and the prompt files like code.** The `Bash` tool runs arbitrary shell; treat every manifest change in PR review the same way you'd treat a change to a CI workflow.
- **Never hard-code API keys** in `agent.yaml` or shell history. Use `$VAR` or `$(command)` token resolution to pull from a secret manager — see [Token resolution](#token-resolution) above.
- **Pin agent and skill sources by SHA when it matters.** Routines fire unattended; an unpinned `agents.repositories` entry runs whatever HEAD happens to be at trigger time. Pass `--ref <sha-or-tag>` to `squad agents add`/`squad skill add` or use `squad agents pin <name> <ref>` to lock in a reviewed version — see [Repository pinning](#repository-pinning).
