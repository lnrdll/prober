# Order targets with a per-target dependency DAG and opt-in cleanup

Lifecycle probes such as create, update, and delete requests against one synthetic resource cannot run concurrently without racing, while unrelated health checks in the same manifest still benefit from parallel probing. We order targets through an optional per-target `depends_on` list forming a directed acyclic graph, and gate execution on upstream success unless a dependent target opts into `always_run: true` as a cleanup target. Target preparation validates the graph for both `prober lint` and `prober run`, and startup stagger applies only to targets without dependencies so multi-step chains do not accumulate artificial idle delays.

## Considered options

- **Manifest-level `sequential: true` or CLI `--sequential`.** Rejected because serializing an entire manifest slows down independent checks in mixed manifests, a CLI flag hides ordering errors from `prober lint`, and file order does not identify which target is a cleanup step when an earlier check fails.
- **Strict skip on upstream failure without `always_run`.** Rejected because when a create step passes and a subsequent update step fails, skipping the delete step leaks the created test resource in the target environment.
- **Order-only dependencies that always execute downstream targets.** Rejected because when a create step fails, running normal update assertions against a missing resource adds cascading failures and retry latency.
