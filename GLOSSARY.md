# prober

## Language

### Probing

**Target preparation**:
The step that loads a manifest and turns its targets into a Plan, with structural checks, target defaults, the default assertion, and compiled assertions for enabled targets. Run and lint share it.
_Avoid_: compilation, target compiling, validation for the whole step

**Plan**:
The prepared, ready-to-execute form of a manifest's targets. It holds disabled targets and enabled targets with their compiled assertions and verified dependency graph, and execution accepts nothing else.
_Avoid_: compiled targets, prepared config

**Skipped target**:
A target in a manifest that is not probed during a run, either because it is disabled in the manifest or because one of its dependencies did not pass and it is not a cleanup target.
_Avoid_: blocked target, unrun target

**Cleanup target**:
A dependent target marked with always_run that still probes after its dependencies settle, even when an upstream dependency fails or is skipped.
_Avoid_: finalizer, teardown hook
