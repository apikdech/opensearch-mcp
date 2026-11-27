# opensearch-mcp

A read-only, env-aware log search MCP server for OpenSearch and Elasticsearch. Every query is forced into the index and namespaces of one env, so a client cannot read outside it. The tools are `search`, `count`, `histogram` and `fields`.

## Install

Download the archive for your system and `SHA256SUMS` from the [releases page](../../releases). Archives are named `opensearch-mcp_<version>_<os>_<arch>.tar.gz` (`linux` or `darwin`; `amd64` or `arm64`).

```sh
sha256sum -c --ignore-missing SHA256SUMS          # Linux
shasum -a 256 -c --ignore-missing SHA256SUMS      # macOS
tar -xzf opensearch-mcp_<version>_<os>_<arch>.tar.gz
```

The archive holds one binary, `opensearch-mcp`.

## Use with stdio

Stdio serves one local MCP client (for example Claude Code) on stdin and stdout.

```sh
opensearch-mcp --stdio --config config.yaml --secrets ~/.opensearch-mcp.env
```

`--secrets` names a file of `KEY=VALUE` lines (blank lines and lines that start with `#` are skipped: only whole-line comments are allowed, and a `#` after a value is part of the value; `export ` and one pair of quotes around a value are allowed). The file must be `chmod 600`, or the server refuses it. A variable that is already set in the shell wins over the file.

```sh
OPENSEARCH_PASSWORD=...        # the variables named by password_env in the config
ES_PROD_PASSWORD=...
```

Stdio needs no `listen` and no token. It is lenient:

- A cluster without a `url`, or whose `password_env` variable is unset or empty, is turned off. One warning on stderr names the cluster and the variable.
- The envs of a turned-off cluster are dropped.
- Logs go to stderr; stdout carries the protocol.

## Use over HTTP

```sh
export OPENSEARCH_PASSWORD=... OPENSEARCH_MCP_TOKEN=$(openssl rand -hex 32)
opensearch-mcp --config config.yaml
```

- `listen` is required. The MCP endpoint is `/mcp`; it needs `Authorization: Bearer <token>`.
- The token comes from the variable named by `token_env` (default `OPENSEARCH_MCP_TOKEN`). It must have at least 32 characters.
- `GET /healthz` needs no token and answers `ok`.
- `opensearch-mcp health [--url http://127.0.0.1:8091/healthz]` does that request and exits 1 unless the answer is 200. Use it as a container health check.
- Every cluster needs its password; a missing one stops the start.

The default config path is `/etc/opensearch-mcp/config.yaml`. A `Dockerfile` is in the repo (`docker build -t opensearch-mcp:dev .`).

## Check

```sh
opensearch-mcp check --config config.yaml --secrets ~/.opensearch-mcp.env
```

`check` loads the config leniently and runs one empty search on each enabled cluster. It prints one line per cluster:

```
ok   <cluster>
fail <cluster>: <reason>
off  <cluster>: no credentials
```

The default cluster is called `opensearch`. The exit code is 1 if any cluster fails, otherwise 0.

## Config reference

See `config.example.yaml`. The file is strict: an unknown key is an error.

| Key | Meaning |
| --- | --- |
| `listen` | HTTP address. Required in HTTP mode. |
| `opensearch` | The default cluster: `url` (https), `username`, `password_env`, `ca_file` (optional). |
| `clusters` | More clusters by name, with the same four keys. |
| `envs_file` | Path of the env file. Required. |
| `token_env` | Variable that holds the HTTP bearer token. Default `OPENSEARCH_MCP_TOKEN`. |
| `default_fields` | Default `_source` fields of `search`. |
| `query_default_field` | Field that query text without a field name searches. Default `message`. |
| `error_markers` | Markers of an error inside a long log line, case-sensitive, in priority order. Defaults: `'msg':`, `"msg":`, `error_message`, `Error:`, `Exception`, `Traceback`. |
| `limits` | `max_window` (168h), `max_size` (100), `max_message_chars` (2000), `max_result_bytes` (102400), `search_timeout` (20s), `max_buckets` (200). |

## Env file

The env file lists the envs the tools can search. It has `defaults`, `repos` and `envs`:

```yaml
defaults:
  repo: app
  namespace_field: kubernetes.namespace.keyword   # use a keyword field
  time_field: "@timestamp"
repos:
  app: {}
envs:
  staging:
    index: logs-staging-*
    namespace: app-staging
    # upstream: [other-service-staging]   # more namespaces, logs only
    # cluster: es-prod                    # a key of `clusters`; default is opensearch
    # message_field: log_text             # field with the log text
```

Per env, `index` and `namespace` are required. `namespace_field` and `time_field` fall back to `defaults`. A namespace can belong to only one env. `cluster` must name a key of `clusters`. The file can hold more keys (`also_called`, `health`, `database`, `sentry`) that other tools read; this server ignores them. See `examples/envs.yaml` for a full file.
