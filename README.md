# prober

<a name="readme-top"></a>

<div align="center">
<img height="535" alt="ymr-logo" src="./assets/prober.png" />

<br />

<p align="center">
<strong>prober</strong> is a lightweight HTTP(S) uptime probe CLI for CI and monitoring. It reads a YAML manifest, runs probes in parallel, evaluates CEL assertions, publishes results, and can fail the process when any target is down.

</div>

## Features

- YAML-driven target definitions
- Parallel HTTP(S) probing
- Per-target `depends_on` ordering and `always_run` cleanup targets
- CEL-based assertions
- Per-target `timeout` and `retries`
- Default `User-Agent: prober`
- `lint` command for manifest parsing and CEL assertion validation
- Modular outputs selected with repeated `-o, --output`
- Built-in outputs for summary, JUnit XML, stdout JSON, file logs, Datadog StatsD, and GCP StatsD

## Installation

### Go install

```bash
go install github.com/lnrdll/prober@latest
```

### Mise

```bash
[tools]
"github:lnrdll/prober" = "latest"  
```

### Build locally

```bash
go build -o prober .
```

### Run without building

```bash
go run main.go run -c targets.yaml
```

Try the bundled example manifest:

```bash
go run main.go run -c example.yaml -o summary
```

## Usage

`prober` uses subcommands:

```bash
prober run -c targets.yaml
prober lint -c targets.yaml
prober version
```

Root help:

```bash
go run main.go
```

Run command help:

```bash
go run main.go run --help
```

## Manifest format

Example `targets.yaml`:

```yaml
targets:
  - name: homepage
    url: https://example.com
    method: GET
    timeout: 10
    retries: 2
    headers:
      X-Env: prod
    assertions:
      - status == 200
      - latency_ms < 2000
      - body.contains("Example Domain")
    tags:
      service: web
      environment: prod

  - name: tls-check
    url: https://example.com
    assertions:
      - status >= 200 && status < 400
      - ssl_days_left > 7
```

Ordered lifecycle probes use `depends_on` and `always_run`:

```yaml
targets:
  - name: create-event
    url: https://api.example.com/events
    method: POST
    headers:
      Content-Type: application/json
    body: '{"id":"synthetic-probe"}'
    assertions:
      - status == 201

  - name: update-event
    url: https://api.example.com/events/synthetic-probe
    method: PUT
    depends_on:
      - create-event
    headers:
      Content-Type: application/json
    body: '{"id":"synthetic-probe","title":"updated"}'
    assertions:
      - status == 200

  - name: delete-event
    url: https://api.example.com/events/synthetic-probe
    method: DELETE
    depends_on:
      - create-event
      - update-event
    always_run: true
    assertions:
      - status == 204
```

A richer example manifest is available at [`example.yaml`](./example.yaml). It uses public endpoints from SampleAPIs and demonstrates every target field, including `depends_on` ordering, an `always_run` cleanup target, and a disabled target for documentation-only settings.

## Target fields

Each target supports:

- `name`: unique target name, required
- `url`: HTTP(S) URL, required
- `method`: optional uppercase HTTP method
- `timeout`: optional per-target timeout in seconds, default `60`
- `retries`: optional retry count, default `0`
- `disabled`: skip this target
- `ssl_skip_verify`: disable TLS verification
- `headers`: request headers
- `body`: request body
- `assertions`: CEL expressions
- `tags`: metadata forwarded to publishers
- `depends_on`: optional list of target names that must settle before this target runs
- `always_run`: optional boolean, default `false`; when `true`, this cleanup target still runs after its dependencies settle even when a dependency failed or was skipped

Validation rules include:

- at least one target is required
- `name` must be unique
- `url` must be valid
- `method` must be uppercase and supported
- `timeout` and `retries` must be `>= 0`
- header names must be non-empty RFC 9110 tokens and must not collide case-insensitively within a target
- header values cannot contain ASCII control bytes `0x00` through `0x08`, `0x0a` through `0x1f`, or `0x7f`; horizontal tabs and empty values on non-`Host` headers are allowed
- a `Host` header override in any letter case must be a non-empty valid host or `host:port` authority with a port in `1` through `65535`
- a `User-Agent` header in any letter case overrides the default `User-Agent: prober`
- `depends_on` entries must be non-empty and not whitespace-only, unique within a target, and match a target name defined in the manifest
- forward references in `depends_on` to targets declared later in the manifest are allowed
- a target cannot depend on itself, and dependencies across all targets cannot form a cycle
- an enabled target cannot depend on a disabled target, while disabled targets may depend on enabled or disabled targets when the referenced names exist and form no cycle
- `always_run: true` requires a non-empty `depends_on` list
- structural checks, including header and dependency rules, apply to both enabled and disabled targets

## Assertions

Assertions use CEL and are evaluated against these fields:

- `status`
- `body`
- `latency_ms`
- `ssl_days_left`
- `ssl_issuer`
- `ssl_subject`
- `ssl_dns_names`
- `headers`

Each assertion must return a boolean. `prober lint` and `prober run` reject one that doesn't, such as `status + 1`.

If no assertions are provided, the default is:

```cel
status >= 200 && status < 400
```

Examples:

```cel
status == 200
latency_ms < 1000
headers["Content-Type"].contains("application/json")
body.contains("ok")
ssl_days_left > 14
```

## Commands

### `prober run`

Run probes from a manifest:

```bash
prober run -c targets.yaml
```

Useful flags:

- `-c, --config`: path to manifest YAML, required
- `-o, --output <name>`: enable an output backend, repeatable
- `--fail-on-target-failure`: exit non-zero when any target fails
- `--file <path>`: configure the `file` output
- `--junit <path>`: configure the `junit` output
- `--statsd-datadog <addr>`: configure the `statsd-datadog` output
- `--statsd-gcp <addr>`: configure the `statsd-gcp` output

Examples:

```bash
prober run -c targets.yaml
prober run -c targets.yaml -o summary
prober run -c targets.yaml -o summary --fail-on-target-failure
prober run -c targets.yaml -o stdout
prober run -c targets.yaml -o file --file prober.log
prober run -c targets.yaml -o junit --junit prober.xml
prober run -c targets.yaml -o statsd-datadog --statsd-datadog 127.0.0.1:8125
prober run -c targets.yaml -o statsd-gcp --statsd-gcp 127.0.0.1:8125
prober run -c targets.yaml -o summary -o file --file prober.log
prober run -c targets.yaml -o file
prober run -c targets.yaml -o junit
```

Summary output looks like:

```text
Summary: total=2 passed=1 failed=1 skipped=0 duration=1.234s
FAILED https://example.com status=500 reason=status == 200
```

### `prober lint`

Check the manifest without probing. `prober lint` runs the same target preparation as `prober run`. It validates target names, URLs, methods, timeouts, retries, headers, and dependency graphs, and compiles every enabled target's CEL assertions, so it rejects the same manifests with the same error text:

```bash
prober lint -c targets.yaml
```

## Output publishers

Outputs are selected with repeated `-o, --output` flags. Outputs that need additional configuration use a same-named flag and ship with sensible defaults, which you can override when needed.

If no output is selected, `stdout` JSON logging is enabled by default.

The streaming outputs `stdout`, `file`, `statsd-datadog`, and `statsd-gcp` receive only probed targets and omit skipped targets.

### Summary

```bash
prober run -c targets.yaml -o summary
```

Summary counts both disabled targets and dependency-skipped targets under `skipped` rather than `failed`.

### JUnit XML

```bash
prober run -c targets.yaml -o junit --junit prober.xml
```

Default path: `prober.xml`

JUnit XML writes each skipped target as a `<testcase>` with a `<skipped message="...">` element. Disabled targets use `target disabled`. Dependency-skipped targets record the first non-passing dependency in `depends_on` order as `dependency "<name>" failed` when that dependency failed or `dependency "<name>" skipped` when it was skipped.

### Stdout

```bash
prober run -c targets.yaml -o stdout
```

### File

```bash
prober run -c targets.yaml -o file --file prober.log
```

Default path: `prober.log`

### Datadog StatsD

```bash
prober run -c targets.yaml -o statsd-datadog --statsd-datadog 127.0.0.1:8125
```

Default address: `127.0.0.1:8125`

### GCP StatsD

```bash
prober run -c targets.yaml -o statsd-gcp --statsd-gcp 127.0.0.1:8125
```

Default address: `127.0.0.1:8125`

## Behavior notes

- Requests do not follow redirects.
- Response bodies are truncated to 1024 bytes before being stored in results.
- A `Host` header override is supported.
- Targets without `depends_on` run in parallel. Targets with `depends_on` run in directed acyclic graph order, and each dependent target waits until every listed dependency settles after all of its configured retries. Target graphs support fan-out and fan-in dependencies, with no manifest-level sequential option or `--sequential` CLI flag.
- If any dependency fails or is skipped, normal dependent targets become skipped targets and send no HTTP request. A cleanup target with `always_run: true` still runs after all of its dependencies settle.
- Context cancellation stops new HTTP attempts for every target, including cleanup targets with `always_run: true`.
- Random pre-probe startup stagger of up to 1500 milliseconds applies only to targets with no `depends_on`. Dependent targets start immediately once all of their dependencies settle.
- Summary and JUnit count disabled targets and dependency-skipped targets as skipped rather than failed, and streaming outputs omit them. Because enabled targets cannot depend on disabled targets, every dependency-skipped target follows an upstream failure, so `--fail-on-target-failure` exits non-zero.
- Target URLs, headers, and bodies are static. `prober` does not capture responses or interpolate variables across targets.
- Selecting any explicit output suppresses the default stdout fallback.

## Development

Run tests:

```bash
go test ./...
```

Using `mise`:

```bash
mise run test
mise run lint
mise run build
mise run build-linux
```

## Bugs and Features

With the proliferation of AI agents, simply submit a PR for review that includes bug fixes or new features.

## License

See [LICENSE](./LICENSE).
