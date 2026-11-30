# Make `g.OrderedGroup` containers run as one unit in openshift-tests

## Context

`openshift-tests` runs every spec in its own `run-test` child process. It does this for origin's own tests and for every OTE extension binary.
- The parent calls `TestBinary.RunTests(..., test.name)` with exactly one name (`pkg/test/ginkgo/test_runner.go:340`).
- In the child, the OTE adapter calls the Ginkgo fork's `Suite.RunSpec(spec, ...)`. That function always passes a one-element slice to `runSpecs` (`vendor/github.com/onsi/ginkgo/v2/internal/suite_patch.go:118`).
- Ginkgo keeps BeforeAll/AfterAll state per execution group, in `group.runOnceTracker` and `isLastSpecWithPair` (`internal/group.go`). Every group here has one spec, so `BeforeAll`/`AfterAll` run around each `It`, which makes them behave like `BeforeEach`/`AfterEach`.
- Origin also shuffles tests, so the order of `It`s is lost.
- About 20 files use `g.Ordered`. Several of them document this limitation in comments: `test/extended/authentication/oidc.go:45,1306` and `test/extended/node/gomaxprocs.go:78`.

**Goal:** add a new decorator, `g.OrderedGroup`, which implies `Ordered`. All specs of a container marked with it are:
- scheduled as one unit;
- run in one process;
- run in definition order, inside a single Ginkgo group, so `BeforeAll`/`AfterAll` run once.

Containers that use plain `g.Ordered` keep exactly today's behaviour.

Retries are out of scope for v1. The structure still has to allow retrying a whole group later, when the failed members are on the allowlist.

Example:
```go
var _ = g.Describe("[sig-auth][Serial] OIDC", g.OrderedGroup, func() {
    g.BeforeAll(func() { /* runs once */ })
    g.It("step 1", ...)
    g.It("step 2", ...)   // sees step 1's state
})
```

The work is three PRs, merged in order: Ginkgo fork, then OTE, then origin. A fourth PR converts pilot tests.

---

## 1. Ginkgo fork (`openshift/onsi-ginkgo`)

**The decorator**
- Add `type orderedGroupType bool` and `const OrderedGroup = orderedGroupType(true)` to `internal/node.go`, next to `Ordered` (around line 74).
- Register it in `isDecoration`.
- Add `MarkedOrderedGroup bool` to `Node`.
- In `NewNode`:
  - It is valid only on `NodeTypeContainer`. Use `InvalidDecoratorForNodeType` otherwise.
  - Set **both** `MarkedOrdered = true` and `MarkedOrderedGroup = true`. That is how "implies Ordered" works: all existing Ordered machinery (grouping in `OrderSpecs`, BeforeAll validation, ContinueOnFailure) works unchanged.
  - Auto-append the label `"OrderedGroup"`, the same way `Serial` adds `"Serial"` (around lines 302–305). This makes it visible in OTE `Labels` and filterable.
- In `suite.PushNode`, validate that an `OrderedGroup` container is the **outermost** Ordered container, because Ginkgo groups by `FirstNodeMarkedOrdered()`. Otherwise, error. Add a new error to `types/errors.go` next to the Ordered errors (around lines 282–305).
- Export it in `decorator_dsl.go`: `const OrderedGroup = internal.OrderedGroup`.

**Exposing group membership** (`types/types_patch.go`, `internal/spec_patch.go`)
- Add `type OrderedGroupInfo struct { ID, Text string }`.
- Add `OrderedGroup() (OrderedGroupInfo, bool)` to the `TestSpec` interface.
- `Spec` implements it with `s.Nodes.FirstNodeMarkedOrdered()`. It returns ok only when that node has `MarkedOrderedGroup`.
  - `ID` is the container's code location (`file:line`), which is unique and stable across processes of the same binary.
  - `Text` is the concatenated container texts down to that node.

**Running several specs at once** (`internal/suite_patch.go`)
- Add `RunSpecGroup(specs []types.TestSpec, ...)` with the same parameters as `RunSpec`.
- Refactor `RunSpec` into a one-line wrapper around it.
- `runSpecs` already groups the specs by ordered container (`OrderSpecs`) and keeps their definition order. It then executes them through one `newGroup(...).run(...)`, so `runOnceTracker` is shared. When a spec fails, the specs after it are skipped ("earlier spec in an ordered container failed").
- Export it via `core_dsl_patch.go` only if that is needed. `GetSuite()` already exposes the suite.

**Unit tests**
- Decorator validation: on a non-container, nested inside another Ordered container, and the implied `Ordered`.
- `OrderedGroup()` returns ok/ID/Text, and returns false for plain `Ordered`.
- `RunSpecGroup` over three specs with a counter in `BeforeAll`/`AfterAll` gives 1/1. A failing middle spec makes the later specs skipped.

## 2. openshift-tests-extension

**Types** (`pkg/extension/extensiontests/types.go`)
- Add `OrderedGroup *OrderedGroup \`json:"orderedGroup,omitempty"\`` to `ExtensionTestSpec`, with `type OrderedGroup struct { ID, Name string }`. It shows up in `list -o jsonl`, so the orchestrator can see it.
- Add a hook field, `RunGroup func(ctx context.Context, names []string) []*ExtensionTestResult \`json:"-"\``.

**Ginkgo adapter** (`pkg/ginkgo/util.go`, `BuildExtensionTestSpecsFromOpenShiftGinkgoSuite`)
- Extract the big `SpecReport` → `ExtensionTestResult` switch (currently inside `Run`) into `specReportToResult(report)`.
- In `WalkTests`, collect `name → types.TestSpec`. For specs where `OrderedGroup()` is ok:
  - set `OrderedGroup{ID, Name: Text}`;
  - set a `RunGroup` closure that:
    1. takes the same `enforceSerialExecutionForGinkgo` lock;
    2. calls `configureGinkgo()`;
    3. calls `GetSuite().RunSpecGroup(specs...)`;
    4. maps each `SpecReport` in `GetReport().SpecReports` to a result by name, using `specReportToResult`.
- `Run` and `RunParallel` stay as they are. A single grouped name run alone behaves like today.

**Running** (`pkg/extension/extensiontests/spec.go`, `ExtensionTestSpecs.Run`)
- Partition the requested specs by `OrderedGroup.ID`. Ungrouped specs keep the current path.
- For each group:
  - If the whole invocation is that one group and `RunGroup != nil`, run it **in-process** with `RunGroup(ctx, names)`.
  - Otherwise, run it in **one** child process with a new `SpawnProcessToRunTests(ctx, names, timeout)` in `pkg/ginkgo/parallel.go`. It is the multi-name variant of `SpawnProcessToRunTest` and parses JSONL into several results.
- Groups count as one unit against `--max-concurrency`. Write the results through `ResultWriter` when the group finishes. Keep the per-result `Lifecycle` and the existing before/after hooks.
- If only some members of a group are requested (debugging, or retries later), run just those, together.

**Unit tests:** `Run` with a mix of grouped and ungrouped fake specs. Check that `RunGroup` is called once per group with the right names and that ungrouped specs are untouched.

## 3. origin

Vendor-bump the fork (`go.mod` replace at line 443) and OTE, then run `go mod tidy && go mod vendor`. Origin's `extensions.ExtensionTestSpec` embeds the OTE type, so `OrderedGroup` arrives via `ListTests` for free.

**Group test case** (`pkg/test/ginkgo/test_suite.go`)
- Add `members []*testCase` to `testCase`. A testCase with members is a **group unit**: the queue and scheduler schedule it like any other test, and the members carry the per-test results.
- Add `collapseOrderedGroups(tests []*testCase) []*testCase`, keyed by `binary + OrderedGroup.ID`:
  - `name` is the group `Name`, followed by the union of all `[...]` tags in the member names (`[Serial]`, `[Early]`, `[Late]`, `[sig-*]`, `[Suite:*]`, `[Disruptive]`). That way all existing name-substring bucketing (`cmd_runsuite.go:581-660`) and `isSerialTest` (`queue.go:304`) just work.
  - `spec` is a synthetic spec with the members' `Resources.Isolation` (conflicts, taints, tolerations) merged, so `queue.go` honours the union.
  - `testTimeout` is the sum of the members' effective timeouts.
  - `binary` is shared by all members.
- Add `expandOrderedGroups(tests)`, which replaces each group unit with its members.
- Make `Retry()` and `copyTests` deep-copy `members`. That makes a group retry copy possible later.
- Edge cases:
  - If a group contains NodeResource tests, log a warning and do not collapse it in v1. Nothing does this today.
  - Make `k8sTestNames` lookups check the first member.

**Wiring** (`pkg/test/ginkgo/cmd_runsuite.go`)
- Call `tests = collapseOrderedGroups(tests)` right after `extensionTestSpecsToOriginTestCases` (around line 409), after filtering and **before** shuffling and sharding. Filtered-out members simply aren't in the group. The hash sharder (`sharder.go`) then hashes the group's name, which keeps the group in one shard.
- Call `tests = expandOrderedGroups(tests)` right after the last bucket (before "calculate the effective test set", around line 799). Summaries, retries, JUnit (`junit.go`) and extension results then see the individual tests unchanged.
- The `len(tests) == 1 && count == 1` include-success check should count members.

**Running** (`pkg/test/ginkgo/test_runner.go`)
- In `RunTestInNewProcess`, if `len(test.members) > 0`:
  - call `test.binary.RunTests(ctx, timeout, env, memberNames...)`. `binary.go:491` already supports several names and records missing results as failures;
  - map each result to its member by name, using the existing per-result switch, extracted into a helper.
- In `RunOneTest`, for a group:
  - write the monitor "started"/"finished" intervals and progress lines per member, using each result's start and end times. Then `mutateTestCaseWithResults` runs per member;
  - set the group unit's own state to failed if any member failed, so `maybeAbortOnFailureFn` behaves.
  - `testSuiteProgress` counts members, not units.

**Retries:** v1 does not retry groups, but leaves room for it.
- In `performRetries` (around `cmd_runsuite.go:1036`), exclude failed members of an ordered group, the same way NodeResource tests are excluded at lines 1041–1046, and log why.
- Isolate the exclusion in one helper, `isOrderedGroupMember(t)`, so a later change can swap it for "retry the whole group".
- The follow-up design, written as a short comment or TODO and not built now:
  1. Collapse the failed members back to their group unit.
  2. Retry the unit only if `strategy.ShouldContinue` is true for **every** failed blocking member. With the "once" strategy, that means all of them are on the allowlist.
  3. Rerun via `groupUnit.Retry()`, which reruns all members.
  4. Record attempts only for the members that failed originally, so `DecideOutcome` stays per test.

**origin unit tests** (table-driven, in `pkg/test/ginkgo/`)
- Collapse and expand:
  - name/tag union;
  - isolation merge;
  - timeout sum;
  - partial groups;
  - groups from different binaries with the same ID kept separate;
  - NodeResource fallback.
- Sharding keeps all members of a group together.
- `RunTestInNewProcess` for a group spreads multiple results to the members, and a missing result becomes a failure.
- The retry exclusion.

## 4. Pilot conversion (separate PR)

Convert one small test from `g.Ordered` to `g.OrderedGroup`, for example `test/extended/node/gomaxprocs.go`, and remove its "runs once per It" workaround comment. Add an example in `test/extended/operators/example.go`. Other teams opt in later by bumping OTE and the fork in their extension binaries. Until they do, nothing changes for them.

## Verification

- Fork: `go test ./internal/... ./types/...`. OTE: `go test ./...`. Origin: `go test ./pkg/test/...` and `make verify`.
- `make openshift-tests`, then check the following:
  1. `./openshift-tests list -o jsonl | jq 'select(.orderedGroup)'` shows the pilot specs with a shared ID and the `OrderedGroup` label.
  2. `./openshift-tests run-test -n "<it1>" -n "<it2>"` against a cluster: `BeforeAll` output appears once, results come back in definition order, and with a forced failure the later specs are reported as skipped.
  3. `./openshift-tests run openshift/conformance/serial --dry-run` (or `--run '<regex>'`) lists the members individually. A real run shows one `run-test` child with all member names, and individual JUnit entries per `It`.
- Regression: plain `g.Ordered` tests produce the same `list` output as before, apart from the new empty field, and still run one per process.
