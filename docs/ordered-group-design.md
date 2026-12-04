# Make `g.OrderedGroup()` containers run as one unit in openshift-tests

**Summary.** openshift-tests runs every Ginkgo spec in its own process. That breaks `g.Ordered` containers: `BeforeAll`/`AfterAll` run around every `It`, and the `It`s are shuffled. This design adds an opt-in decorator, `g.OrderedGroup()`. origin schedules a container that uses it as a single unit and runs it in a single child process. The child runs it as a single Ginkgo execution group, so `BeforeAll`/`AfterAll` run once and the `It`s run in definition order. Results are still reported per `It`. The change spans three repositories: the Ginkgo fork, openshift-tests-extension (OTE) and origin.

Contents:
1. [Problem](#1-problem)
2. [Goals and scope](#2-goals-and-scope)
3. [Background: the three repositories](#3-background-the-three-repositories)
4. [Background: Ginkgo primer](#4-background-ginkgo-primer)
5. [Design](#5-design)
6. [Correctness](#6-correctness)
7. [Verification](#7-verification)
8. [Next steps (after v1)](#8-next-steps-after-v1)
9. [Appendix: implementation status](#appendix-implementation-status)

---

## 1. Problem

`openshift-tests` runs every spec in its own `run-test` child process. It does this for origin's own tests and for every OTE extension binary.
- The parent calls `TestBinary.RunTests(..., test.name)` with exactly one name (`pkg/test/ginkgo/test_runner.go:340`).
- In the child, the OTE adapter calls the Ginkgo fork's `Suite.RunSpec(spec, ...)`. That function always passes a one-element slice to `runSpecs` (`vendor/github.com/onsi/ginkgo/v2/internal/suite_patch.go:118`).
- Ginkgo keeps `BeforeAll`/`AfterAll` state per execution group, in `group.runOnceTracker` and `isLastSpecWithPair` (`internal/group.go`). Every group here has one spec, so `BeforeAll`/`AfterAll` run around each `It`, which makes them behave like `BeforeEach`/`AfterEach`.
- Origin also shuffles tests, so the order of the `It`s is lost.

About 20 files use `g.Ordered`. Several of them document this limitation in comments: `test/extended/authentication/oidc.go:45,1306` and `test/extended/node/gomaxprocs.go:78`.

The details of why this happens inside Ginkgo are in the [Ginkgo primer](#4-background-ginkgo-primer).

## 2. Goals and scope

### Goals

**End goal:** every `g.Ordered` container runs the way Ginkgo intends:
- scheduled as one unit;
- run in one process;
- run in definition order, inside a single Ginkgo execution group, so `BeforeAll`/`AfterAll` run once.

**v1 goal:** get there with the smallest change that lets origin's own tests run this way on CI. Tests opt in with a new decorator, `g.OrderedGroup()`, which implies `Ordered`. Containers that use plain `g.Ordered` keep exactly today's behaviour. Once opt-in has proven itself, grouping is extended to all `Ordered` containers and the decorator is deprecated (see [Next steps](#8-next-steps-after-v1)).

Example:
```go
var _ = g.Describe("[sig-auth][Serial] OIDC", g.OrderedGroup(), func() {
    g.BeforeAll(func() { /* runs once */ })
    g.It("step 1", ...)
    g.It("step 2", ...)   // sees step 1's state
})
```

### Design principles

- **Restore Ginkgo semantics, don't invent new ones.** Ginkgo's own parallel mode already hands a whole Ordered container to one process. openshift-tests should do the same.
- **Keep the fork patch small and in `*_patch.go` files**, so rebasing onto upstream Ginkgo stays cheap.
- **The fork reports facts; OTE decides what to group.** The fork describes every Ordered container and whether it opted in. OTE decides which containers get grouped. Moving from opt-in to "all `Ordered`" is then an OTE change, not a fork change.
- **The only path v1 needs is origin's `run-test -n a -n b`.** origin doesn't use OTE's own scheduler (`run-suite`). Making it group-aware comes later. Until then, `run-suite` refuses groups instead of running them wrongly.

### v1 scope

In v1:
- the `g.OrderedGroup()` decorator (opt-in only);
- group info in the fork and in `list` output;
- OTE runs a whole group in-process when `run-test` is given exactly the members of one group;
- OTE `run-suite` fails when the selected tests include two or more members of one group (the guard), so the limitation is visible;
- origin schedules, shards and runs each group as one unit and reports per-test results.

Not in v1 (see [Next steps](#8-next-steps-after-v1)):
- OTE `run-suite` grouping. Standalone extension suites can't run groups yet; the guard makes them fail instead.
- Retrying groups. Failed members are not retried.
- Grouping plain `g.Ordered` containers.

---

## 3. Background: the three repositories

### Roles

| Repository | What it is | What it hosts |
|---|---|---|
| `onsi/ginkgo` (upstream) → `openshift/onsi-ginkgo` (fork) | The Ginkgo test framework. The fork has a branch per Ginkgo release (for example `v2.32.0-openshift-5.1`) that carries OpenShift patches on top of upstream. | The DSL (`Describe`, `It`, `Ordered`, ...), tree building, ordering and execution. The fork adds an API for running individual specs instead of the whole suite: `Suite.WalkTests`, `RunSpec`, `GetReport`, `ClearBeforeAndAfterSuiteNodes`, the `TestSpec` interface. Patches live in `*_patch.go` files. |
| `openshift-eng/openshift-tests-extension` (OTE) | A library for building **extension binaries**: test binaries that a component ships in its payload image, and that origin can list and run. | The JSON contract (`list -o jsonl`, `run-test -o jsonl`, `info`). The CLI commands that implement it (`pkg/cmd`: `list`, `run-test`, `run-suite`, `info`, `images`). The test model (`pkg/extension/extensiontests`: `ExtensionTestSpec`, `ExtensionTestResult`, `ExtensionTestSpecs.Run`, a scheduler for `run-suite`). The Ginkgo adapter (`pkg/ginkgo`: `BuildExtensionTestSpecsFromOpenShiftGinkgoSuite`, which turns each Ginkgo spec into an `ExtensionTestSpec` with a `Run` func). |
| `openshift/origin` | Builds the `openshift-tests` binary. | Two roles: **(1)** an extension binary itself, for origin's own tests in `test/extended/` (`InitializeOpenShiftTestsExtensionFramework` in `pkg/test/extensions/binary.go`); **(2)** the **orchestrator**: `openshift-tests run <suite>` collects every extension binary, lists their tests, filters, shards and schedules them, runs each test in a child process, and writes monitor intervals, JUnit and retry statistics (`pkg/test/ginkgo/`). |

### Build time

Every extension binary is a Go program that imports OTE and, through it, Ginkgo. Because the fork keeps the upstream module path, consumers select it with a `replace` line in `go.mod`:

```
replace github.com/onsi/ginkgo/v2 => github.com/openshift/onsi-ginkgo/v2 <pseudo-version>
```

```
   onsi/ginkgo (upstream)
          │ rebased onto, plus *_patch.go
          ▼
   openshift/onsi-ginkgo (fork) ◄───────────── replace line in every go.mod below
          ▲            ▲                    ▲
          │ imports    │ imports            │ imports
          │            │                    │
   openshift-tests-extension (OTE) ◄─────── imports ─── component repos, e.g.
          ▲   library + CLI + Ginkgo adapter            cluster-kube-apiserver-operator,
          │                                             openshift/kubernetes (k8s-tests-ext)
          │ imports (vendored)                                   │
          │                                                      │ build
   openshift/origin ──── build ──► openshift-tests               ▼
                                   (orchestrator + origin's   <component>-tests-ext
                                    own tests)                 (shipped gzipped in the
                                                                component's payload image)
```

origin vendors both OTE and the fork (`vendor/github.com/openshift-eng/openshift-tests-extension`, `vendor/github.com/onsi/ginkgo/v2`). Component repos pin their own versions. So in one release payload, different extension binaries can be built with different OTE and fork versions.

### Run time

origin and the extension binaries share no Go code at run time. They talk only through the CLI and JSON contract defined by OTE.

**Processes.** A run involves three kinds of processes. Each has its own memory and its own Ginkgo suite, so Ginkgo state never crosses a process boundary.

| Process | Executable | How many | Lives for | Runs |
|---|---|---|---|---|
| **P0, parent** | `openshift-tests run <suite>` | 1 | the whole run | origin's orchestration: discovery, filtering, scheduling, result handling. **No test code.** |
| **P1, list child** | `<binary> info` / `<binary> list` | 2 per binary | seconds | builds the Ginkgo tree and prints metadata. **No test code.** |
| **P2, run-test child** | `<binary> run-test -n …` | 1 per test, or **1 per group unit** | one test, or one whole group | the test code: `BeforeAll`, every `It`, `AfterAll`, in one Ginkgo run |

For origin's own tests, `<binary>` is `openshift-tests` itself (`os.Args[0]`). It's the same executable as P0, but P1 and P2 are still separate processes.

Steps this design adds are marked `(new)`.

```
╔═ P0: parent ═══ openshift-tests run openshift/conformance/parallel ══════ origin ═════════╗
║                                                                                           ║
║  ExtractAllTestBinaries: pull the *-tests-ext.gz binaries out of the release payload      ║
║  images (extensionBinaries in pkg/test/extensions/binary.go; the first entry is           ║
║  os.Args[0], meaning openshift-tests itself, for origin's own tests)                      ║
║                                                                                           ║
║  for each binary, exec:                                                                   ║
║    ┌─ P1: <binary> info ─────────────┐  ┌─ P1: <binary> list -o jsonl ──────────────────┐ ║
║    │ component, suites               │  │ builds the Ginkgo tree (WalkTests), prints    │ ║
║    └─────────────────────────────────┘  │ one ExtensionTestSpec per line, including     │ ║
║                                         │ orderedGroup {id, name}               (new)   │ ║
║                                         │ group IDs are valid only for this listing     │ ║
║                                         └───────────────────────────────────────────────┘ ║
║                                                                                           ║
║  filter by suite → collapse ordered groups into units (new) → shuffle → split off         ║
║  [Early]/[Late] (run in every shard) → shard the rest → bucket                            ║
║                                                                                           ║
║  queue: up to --max-parallel-tests P2 children at a time, one per test or unit:           ║
║    ┌─ P2: <binary> run-test -n <name> [-n <name> …] -o jsonl ── OTE + Ginkgo fork ──────┐ ║
║    │  builds the Ginkgo tree again, as its own listing; it gets names, never IDs        │ ║
║    │  selects the requested specs by name                                               │ ║
║    │  run-test picks the path:                                                          │ ║
║    │   ├─ one name, or names that aren't one group                                      │ ║
║    │   │     → ExtensionTestSpecs.Run → spec.Run → Suite.RunSpec                        │ ║
║    │   │       (with several names, Run spawns one more run-test process per spec;      │ ║
║    │   │        origin never sends such a mix)                                          │ ║
║    │   └─ all names are members of one group                                    (new)   │ ║
║    │         → RunOrderedGroup → OrderedGroup.Run → Suite.RunSpecGroup                  │ ║
║    │           BeforeAll, It 1 … It N, AfterAll: all in THIS process, one Ginkgo run    │ ║
║    │  prints one ExtensionTestResult per test as JSONL, then exits                      │ ║
║    └────────────────────────────────────────────────────────────────────────────────────┘ ║
║  parses the JSONL → per-test state, monitor intervals, progress output                    ║
║                                                                                           ║
║  retries (each retry is a new P2), expand units back into members (new),                  ║
║  JUnit, summaries, retry statistics                                                       ║
╚═══════════════════════════════════════════════════════════════════════════════════════════╝
```

What this means:
- **Shared state lives only in P2.** Variables set in `BeforeAll`, clients and namespaces exist only in the P2 process running the group. They are gone when P2 exits. That's why a whole group must go to **one** P2. A group split over two P2s (by sharding, bucketing, or a partial retry) would run its later `It`s without the earlier steps.
- **P0 never runs test code.** It only sees names, metadata and JSON results. Grouping in P0 is scheduling (deciding which names go to which P2), not execution.
- **Every P1 and P2 rebuilds the Ginkgo tree from scratch.** IDs from P1's listing mean nothing in P2. P2 identifies members by name and builds its own groups.
- **Today, each `It` gets its own P2.** That is the bug this design fixes: `BeforeAll` runs once per P2, so once per `It`.

`run-suite` (OTE's own standalone runner, not used by origin) has the same shape, with the `run-suite` process in the place of P0. In v1 it still sends one name per child, which is why it refuses groups (see the [`run-suite` guard](#run-suite-guard-pkgcmdcmdrunrunsuitego)).

### Constraints that follow

- **Each child process builds its own listing.** The child never receives group IDs, only test names. So a group ID only has to be consistent within one listing (see [Group ID](#group-id)).
- **OTE has its own runner, `run-suite`,** which components use to run their suites standalone, outside origin. origin doesn't use it. In v1 it doesn't group, and it fails when the selected tests contain two or more members of one group. So a component can't opt in to `g.OrderedGroup()` for tests that its own CI runs with `run-suite` until next step 2.
- **Old and new binaries mix in one payload, and that has to work.** A binary built with an older OTE has no `orderedGroup` field in its `list` output, so origin treats every test from it as an ordinary test, as today. Going the other way, an older origin can still parse the `list` output: it ignores the unknown field, sends one name per child, and the binary runs each member through the unchanged single-spec path. That is JSON compatibility, not behavioural compatibility: the members run in separate processes, as today, so `BeforeAll` runs once per member and state shared between members is lost. Neither direction fails to parse or run, but a group whose members depend on shared state only works correctly with a group-aware origin.
- **Building a binary requires matching OTE and fork versions.** A component that bumps OTE must bump its fork `replace` line at the same time, otherwise it fails to compile (new fork API such as `RunSpecGroup` and `OrderedContainer`).
- **Bumping OTE also bumps Ginkgo and Go.** OTE `main` pins a 2024 build of the fork (based on Ginkgo v2.21) and `go 1.23`. The new fork API only exists on the v2.32-based fork branch (`v2.32.0-openshift-5.1`), so the OTE change moves its pin there and raises `go` to 1.25 (the new code also uses `sync.WaitGroup.Go`). origin already uses the v2.32-based fork and Go 1.26, so origin is not affected. Other consumers of OTE are.
- **Changes merge in dependency order:** fork, then OTE, then origin.

---

## 4. Background: Ginkgo primer

This section explains the Ginkgo concepts the design depends on, and where to read the code to check each claim yourself.

File paths are relative to the fork (`openshift/onsi-ginkgo`). In origin, the same files are under `vendor/github.com/onsi/ginkgo/v2/`. Functions are named rather than line numbers, because line numbers drift. Upstream documentation: https://onsi.github.io/ginkgo/, especially "Ordered Containers" and "Spec Parallelization".

### Nodes, decorators and the tree

Everything you write in a test file becomes a **node** (`internal/node.go`, `type Node`):
- **Containers**: `Describe`, `Context`, `When`. They only group other nodes. Their body (the `func()`) runs while the tree is built, not while tests run.
- **Subjects**: `It` (and `Entry` of a table). These are the tests.
- **Setup nodes**: `BeforeEach`, `AfterEach`, `JustBeforeEach`, `JustAfterEach`, `BeforeAll`, `AfterAll`, `DeferCleanup`.

The nodes form a **tree** (`internal/tree.go`, `TreeNode`): a container's children are the nodes created while its body ran.

**Decorators** are extra arguments to a node, such as `Ordered`, `Serial`, `Label("x")`, `FlakeAttempts(2)`. `NewNode` (`internal/node.go`) reads them into fields on the node (`MarkedOrdered`, `MarkedSerial`, `Labels`, ...). Before that it calls `UnrollInterfaceSlice`, which flattens any `[]any` argument into separate decorators. That is what makes `g.OrderedGroup()`, which returns `[]any{Ordered, Label("OrderedGroup")}`, behave exactly like writing `Ordered, Label("OrderedGroup")` by hand.
- Check: `UnrollInterfaceSlice` in `internal/node.go`, and the "markFlaky := []any{...}" example in `docs/index.md`.
- Note: `Labels` is a slice type too, but `UnrollInterfaceSlice` special-cases it so a `Label(...)` inside the slice stays one decorator.

Ginkgo's `Serial` decorator and origin's `[Serial]` name tag are different things. origin schedules by the tag in the name. The decorator only matters for Ginkgo's own parallel mode. Don't mix them up when reading Ginkgo code.

### Node IDs

Every node gets an ID from a global counter when it is created (`UniqueNodeID()` in `internal/node.go`, called from `NewNode`). Consequences:
- IDs are unique within a process, including for two containers created by the same line of code, for example in a helper function or a loop. Code locations are not unique in those cases.
- IDs grow in creation order. Within one container, an `It` defined later has a larger ID. Ginkgo uses this to keep the specs of an Ordered container in definition order (see [Ordering and execution groups](#ordering-and-execution-groups)).
- IDs depend on the order nodes are created. That order comes from package initialisation order and from the container bodies. It is the same for every run of the same binary, unless a container body iterates over a Go map to create nodes. So IDs must never be compared across processes.

### Suite phases

A `Suite` (`internal/suite.go`) goes through three phases (`PhaseBuildTopLevel`, `PhaseBuildTree`, `PhaseRun`):
1. **Build top level.** Go package initialisation evaluates `var _ = g.Describe(...)`. The top-level container node is created and stored, but its body does not run yet (`PushNode`, the `topLevelContainers = append(...)` branch).
2. **Build tree.** `BuildTree()` pushes each top-level container, which runs its body, which creates and pushes the child nodes, recursively. This is where Ginkgo checks the rules, for example "BeforeAll must be inside an Ordered container" (`PushNode`).
3. **Run.** Specs are generated from the tree, ordered, and executed.

**Which process reaches which phase** (processes as in [Run time](#run-time)):

| Phase | P0 (`openshift-tests run`) | P1 (`list`, `info`) | P2 (`run-test`) |
|---|---|---|---|
| 1. Build top level | yes, for origin's tests | yes | yes |
| 2. Build tree | yes, for origin's tests | yes | yes |
| 3. Run | no | no | **yes, only here** |

- Phase 1 is Go package initialisation, so it happens in every process that executes the binary. P0 *is* `openshift-tests`, which imports all of origin's test packages (`test/extended/include.go`).
- Phase 2 also happens in P0. origin's `main` calls `InitializeOpenShiftTestsExtensionFramework()` for every subcommand (`cmd/openshift-tests/openshift-tests.go`), which calls `BuildExtensionTestSpecsFromOpenShiftGinkgoSuite`, then `configureGinkgo`, then `BuildTree()`. P0 never reaches phase 3.
- External extension binaries are never executed by P0, so for them only P1 and P2 apply.

Consequence for test authors: **container bodies run in every process**, including P0 and each `list`, before any test targets a cluster. This is all code inside a `Describe` that isn't in an `It` or a setup node. Only `It`s and setup nodes (`BeforeAll`, `BeforeEach`, `AfterAll`, ...) run in P2, during phase 3. So state shared by a group must be created in `BeforeAll`, not in the container body. That is exactly what grouping makes work.

A suite is meant to run **once per process**. `RunSpec`/`RunSpecGroup` (`internal/suite_patch.go`) panic unless the suite is in `PhaseBuildTree`, and switch it to `PhaseRun`. OTE's `configureGinkgo` would call `BuildTree()` again for a second run, but the tree is not reset, so a second run in the same process is not something to rely on. The design keeps this rule: a `run-test` child makes exactly one Ginkgo run (one `RunSpec` or one `RunSpecGroup` call).

### Specs

A **spec** is one `It` together with everything that applies to it (`internal/spec.go`, `type Spec`). `GenerateSpecsFromTreeRoot` (`internal/tree.go`) walks the tree. For each `It`, `Spec.Nodes` is the chain of its containers plus the setup nodes that apply, in nesting order, and the `It` itself.

Useful methods:
- `Spec.Text()`: the texts of all nodes joined with spaces. This is the test name OTE starts from, before any renaming.
- `Spec.Labels()` (`internal/spec_patch.go`): the union of the labels of **all** nodes, so labels are inherited from containers. `Node.Labels` holds only that node's own labels.
- `Nodes.FirstNodeMarkedOrdered()` / `IndexOfFirstNodeMarkedOrdered()` (`internal/node.go`): the **outermost** Ordered container of the spec, because `Spec.Nodes` starts at the root.

### Ordered containers

`Ordered` on a container means (upstream docs, "Ordered Containers"):
- its specs run in definition order, never shuffled;
- they run as one **execution group**, one after the other, in the same process;
- `BeforeAll`/`AfterAll` are allowed inside it, and run once for the whole group;
- by default, after a spec fails, the remaining specs of the group are skipped. With `ContinueOnFailure` they still run.

Ordered containers can be nested. Only the **outermost** one defines the group: every check in Ginkgo uses `FirstNodeMarkedOrdered()`. That is why `OrderedGroup` must decorate the outermost Ordered container, and why OTE rejects it anywhere else.

### Ordering and execution groups

`runSpecs` (`internal/suite.go`) receives the list of specs to run. It calls `OrderSpecs` (`internal/ordering.go`), then runs each execution group with `newGroup(suite).run(...)`.

`OrderSpecs`:
1. Sorts all specs by code location, then text, then ID (`SortableSpecs.Less`). This gives a deterministic order, which Ginkgo's parallel mode depends on. For two specs in the same Ordered container, it compares the `It` IDs instead, so they stay in definition order.
2. Builds execution groups. The key is the ID of `FirstNodeMarkedOrdered()`, or the `It`'s own ID when the spec is not in an Ordered container. So all specs of one Ordered container end up in one group, and every other spec is a group of one.
3. Shuffles groups, never the specs inside a group. With `RandomizeAllSpecs` (which OTE sets in `configureGinkgo`) all groups are shuffled, but still as whole groups.

**This is the key fact for the design:** `OrderSpecs` only sees the specs it is given. Today `RunSpec` gives it one spec, so every group has one spec. `RunSpecGroup` gives it all members of a group, so they form one execution group again, exactly as in a normal `ginkgo` run.

Check: `OrderSpecs` in `internal/ordering.go`. The upstream test `internal/ordering_test.go` covers Ordered containers.

### How a group runs BeforeAll/AfterAll once

`group.run` (`internal/group.go`) runs the specs of one execution group in order. For each spec, `attemptSpec` runs the setup nodes, the `It`, and the teardown nodes.

**Run-once tracking.** `runOncePairsForSpec` lists the spec's `BeforeAll`/`AfterAll` nodes (and `BeforeEach`/`AfterEach` marked `OncePerOrdered`) as `runOncePair{nodeID, containerID}`. The group keeps `runOnceTracker map[runOncePair]SpecState`:
- **Before nodes:** `attemptSpec` skips a `BeforeAll` whose pair is already recorded as passed. So it runs for the first spec and is skipped for the others.
- **After nodes:** an `AfterAll` runs only when `isLastSpecWithPair` is true, meaning no later spec **in this group** shares the pair. It also runs early when the spec failed and no more specs will run.

`runOnceTracker` lives on the `group` value, and a new `group` is created for every execution group. That is the whole reason for today's limitation: with one spec per run, every spec gets a fresh tracker, so `BeforeAll` runs every time.

`isLastSpecWithPair` only looks at the specs passed to the group. So when only some members of a container are requested (a partial group), `AfterAll` still runs after the last requested one. Teardown is never skipped because a member is missing.

**Failures.** After a spec fails, `g.succeeded` is false. `evaluateSkipStatus` then marks every later spec as skipped with "Spec skipped because an earlier spec in an ordered container failed", unless the container has `ContinueOnFailure`.

If `BeforeAll` fails, the failure is reported on the **first** spec, because that is the spec during which it ran. The later specs are skipped. So in JUnit, a broken group shows one failed test and N skipped ones, and the failure message of the first test points at the `BeforeAll`.

`FlakeAttempts` retries a single spec inside the group. A `BeforeAll` that failed is re-run on the next attempt, because its pair is not recorded as passed.

Check: `group.run`, `attemptSpec`, `isLastSpecWithPair` and `evaluateSkipStatus` in `internal/group.go`. The upstream tests in `internal/internal_integration/ordered_test.go` show the exact sequence of calls in many cases, including failures and `ContinueOnFailure`.

### Reports

Each spec run produces a `types.SpecReport`: state, failure, captured output, start and end times. `runSpecs` resets `suite.report` at the start of each run and `processCurrentSpecReport` appends one `SpecReport` per spec. So after `RunSpecGroup`, `GetSuite().GetReport().SpecReports` holds exactly the reports of that run.

A report doesn't point back to the `Spec` value. You identify it by `LeafNodeLocation` (the `It`'s code location) and `FullText()` (container texts plus the `It` text). Use both: two members may have the same text, for example table entries with the same description.

Skipped specs have `NumAttempts == 0`. OTE's `findSpecReport` relies on this.

### How Ginkgo's own parallel mode compares

`ginkgo -p` starts several processes. Each one builds the same tree, computes the same `OrderSpecs` result (that is why the sort is deterministic), and asks a server for the index of the next execution group to run (`FetchNextCounter` in `runSpecs`). A whole Ordered container is always handed to one process.

openshift-tests will do the same thing at a coarser level: origin hands a whole group to one `run-test` child, and the child runs it as one execution group. The design restores semantics Ginkgo already has, which today's one-spec-per-run approach breaks.

---

## 5. Design

### In plain words

The subsections 5.1–5.4 are detailed. This part explains the idea without the details.

#### How it works today

- **Test (spec).** One `It` block. openshift-tests knows it by its full name, for example `[sig-auth] OIDC step 1`.
- **Extension binary.** A program that contains tests: `openshift-tests` itself for origin's tests, or a `*-tests-ext` binary shipped by a component. It can list its tests (`list`) and run tests by name (`run-test -n <name>`).
- **The orchestrator.** `openshift-tests run <suite>` collects the tests of all binaries, then decides which tests run, in which order and how many at once.
- **One test, one process.** For every test, the orchestrator starts a fresh `run-test` process with that one name. The process runs the test, prints the result and exits.

Because every `It` runs in its own process, a `g.Ordered` container doesn't work as written:
- `BeforeAll` runs again for every `It`, since every process starts from scratch;
- state set up by one `It` is gone when the next one runs;
- the `It`s are shuffled, so they don't run in the order they're written.

```
today:   Describe(Ordered) { BeforeAll; It 1; It 2; It 3 }

         process A: BeforeAll → It 2 → AfterAll
         process B: BeforeAll → It 3 → AfterAll      (each process starts from scratch,
         process C: BeforeAll → It 1 → AfterAll       in shuffled order)
```

#### New concepts

- **`g.OrderedGroup()`.** A decorator a test author puts on a container instead of `g.Ordered`. It means "run these `It`s together, in order, with `BeforeAll`/`AfterAll` once". It implies `Ordered`, so the test also works correctly under plain `ginkgo`.
- **Group.** All `It`s of one `g.OrderedGroup()` container. Each test reports which group it belongs to (`orderedGroup` in `list` output). A group has an ID that is only meaningful within one listing, and a name, the container's text.
- **Group unit.** Inside the orchestrator, a whole group is treated as one item: it is scheduled, sharded and run as if it were a single test. Results are still reported per `It`.
- **Running a group.** The orchestrator starts one `run-test` process with all member names (`run-test -n "It 1" -n "It 2" -n "It 3"`). That process runs them as a single Ginkgo run, which is how Ginkgo itself runs an Ordered container.

```
new:     Describe(OrderedGroup) { BeforeAll; It 1; It 2; It 3 }

         process A: BeforeAll → It 1 → It 2 → It 3 → AfterAll
```

If an `It` fails, the ones after it are reported as skipped, as in a normal Ginkgo run.

#### What changes, per repository

- **Ginkgo fork (5.1).** Gains the `g.OrderedGroup()` decorator. It can now tell which Ordered container a test belongs to, and it can run several tests in one Ginkgo run (`RunSpecGroup`) instead of only one.
- **openshift-tests-extension (5.2).**
  - `list` reports each test's group.
  - `run-test` given exactly the members of one group runs them together in its own process.
  - `run-suite`, OTE's standalone runner that origin doesn't use, can't run groups yet. It refuses to run them instead of running them wrongly.
- **origin (5.3).** Before scheduling, the orchestrator replaces each group's tests with one group unit. It runs the unit in one `run-test` process, then splits the results back into one result per `It`. So JUnit, summaries and monitoring still see individual tests. Group members are not retried in v1.
- **Tests (5.4).** A pilot test switches from `g.Ordered` to `g.OrderedGroup()`.

#### What doesn't change

- Tests that don't use `g.OrderedGroup()`, including plain `g.Ordered` ones, run exactly as today: one process per `It`.
- Test names, JUnit entries and suite membership are unchanged. A group shows up as its individual `It`s.
- Binaries built with an older OTE keep working with a new origin, and the other way round.

### Overview

| Part | Repository | Files |
|---|---|---|
| `OrderedGroup()` decorator | fork | `decorator_dsl_patch.go` |
| `TestSpec.OrderedContainer()`, `OrderedContainerInfo` | fork | `types/types_patch.go`, `internal/spec_patch.go` |
| `Suite.RunSpecGroup` | fork | `internal/suite_patch.go` |
| `orderedGroup` field in `list` output, `OrderedGroup.Run` hook | OTE | `pkg/extension/extensiontests/types.go` |
| Collecting groups, placement and name checks, running a group, report matching | OTE | `pkg/ginkgo/ordered_group.go` (new) |
| Serialised in-process runner, `SpecReport` conversion | OTE | `pkg/ginkgo/util.go` |
| Running a whole group in-process in the child | OTE | `pkg/cmd/cmdrun/runtest.go`, `pkg/extension/extensiontests/spec.go` (`SharedOrderedGroup`, `RunOrderedGroup`) |
| Refusing groups in `run-suite` (guard) | OTE | `pkg/cmd/cmdrun/runsuite.go`, helper in `pkg/extension/extensiontests/spec.go` |
| Collapsing groups into units and expanding them back | origin | `pkg/test/ginkgo/test_suite.go`, wiring in `cmd_runsuite.go` |
| Running a unit in one child, per-member results | origin | `pkg/test/ginkgo/test_runner.go`, `queue.go` |
| Excluding group members from retries | origin | `pkg/test/ginkgo/cmd_runsuite.go` (`performRetries`) |
| Pilot tests | origin | `test/extended/...` |

The work is three PRs, merged in order: Ginkgo fork (5.1), then OTE (5.2), then origin (5.3). A fourth PR converts pilot tests (5.4).

During development, the `replace` lines in origin and OTE point at personal forks of the fork and OTE. Before merging, they must point at the merged `openshift/onsi-ginkgo` and `openshift-eng/openshift-tests-extension` commits.

### 5.1 Ginkgo fork (`openshift/onsi-ginkgo`)

All changes go into patch files. `node.go`, `suite.go` and `errors.go` are not touched.

#### The `OrderedGroup()` decorator (`decorator_dsl_patch.go`, new)

Ginkgo already accepts a slice of decorators and flattens it (see [Nodes, decorators and the tree](#nodes-decorators-and-the-tree)). So the decorator is a function that returns a decorator slice. The label constant is defined in `internal/spec_patch.go`, because `OrderedContainer()` needs it there, and re-exported:

```go
// OrderedGroupLabel marks the outermost Ordered container of a group.
const OrderedGroupLabel = internal.OrderedGroupLabel // "OrderedGroup"

// OrderedGroup marks an Ordered container whose specs openshift-tests runs as one unit:
// in one process, in definition order, sharing BeforeAll/AfterAll.
// It must decorate the outermost Ordered container. Note the call: g.OrderedGroup(), not g.OrderedGroup.
func OrderedGroup() []any { return []any{Ordered, Label(OrderedGroupLabel)} }
```

Why a function and not `var OrderedGroup = []any{...}`:
- A package-level slice variable can be changed by any package that imports Ginkgo, for example `g.OrderedGroup = nil` or `g.OrderedGroup[0] = g.Serial`. That would change every container in the binary. A function returns a new slice on each call, so nothing is shared and nothing can be changed globally.
- It matches upstream: decorators that build a value are functions (`Label(...)`, `FlakeAttempts(n)`, `SpecTimeout(d)`). Only plain flags like `Ordered` are constants, and Go has no constant slices.

Forgetting the parentheses (`g.Describe("x", g.OrderedGroup, func() {...})`) fails loudly, not silently. `NewNode` treats every function argument of a container as its body. `func() []any` returns a value, so Ginkgo reports `InvalidBodyTypeForContainer` while building the tree, and `list` fails. The message doesn't mention OrderedGroup, which is why the doc comment spells out the call.

What this gives for free:
- "Implies Ordered": the existing Ordered machinery (grouping in `OrderSpecs`, `BeforeAll` validation, `ContinueOnFailure`) works unchanged.
- Using it on an `It` already fails, because `Ordered` is rejected on non-containers.
- The label shows up in OTE `Labels` and can be filtered on.

What it does not give: an error when it decorates a nested Ordered container. OTE checks that at listing time (5.2).

#### Exposing Ordered containers (`types/types_patch.go`, `internal/spec_patch.go`)

```go
// OrderedContainerInfo describes the outermost Ordered container a spec belongs to.
type OrderedContainerInfo struct {
    // ID is the container's node ID. Unique within one suite, see "Group ID".
    ID uint
    // Text is the concatenated container texts down to the container.
    Text string
    // MarkedOrderedGroup is true when the container itself is decorated with OrderedGroup.
    // Labels inherited from enclosing containers do not count.
    MarkedOrderedGroup bool
}

type TestSpec interface {
    // OrderedContainer returns info about the outermost Ordered container of the spec,
    // and false when the spec is not in an Ordered container.
    OrderedContainer() (OrderedContainerInfo, bool)
    ...
}
```

- `Spec` implements it with `s.Nodes.IndexOfFirstNodeMarkedOrdered()`.
- It returns info for **every** Ordered container, not only opted-in ones. That keeps the API unchanged when grouping is extended to all `Ordered` containers.
- `MarkedOrderedGroup` is `slices.Contains(s.Nodes[idx].Labels, OrderedGroupLabel)`. It checks the container's own labels on purpose, not the inherited ones.

#### Group ID

The ID tells the orchestrator which specs belong to the same group. It is the container's `Node.ID` (see [Node IDs](#node-ids)). That makes it unique within the suite, including for containers created by the same line of code (helper functions, loops, table helpers). Neither the code location nor the text is unique in those cases.

Rule for consumers: **an ID is meaningful only within one listing of one binary.** Never persist IDs or compare them across processes, binaries or builds. Nothing needs to:
- origin runs `list` once per binary and keys groups by `binary + ID`;
- the `run-test` child gets member **names** and does its own listing;
- the sharder hashes the group's name, not its ID.

OTE formats the ID as a decimal string in its JSON. Node IDs start at 1, so an empty string still means "no group".

#### Running several specs at once (`internal/suite_patch.go`)

- Add `RunSpecGroup(specs []types.TestSpec, ...)` with the same parameters as `RunSpec`.
- Make `RunSpec` a one-line wrapper around it.
- `RunSpecGroup` converts every `TestSpec` back to `internal.Spec` before switching the suite to `PhaseRun`. A `TestSpec` that didn't come from this suite panics with a clear message, instead of the bare type assertion panic `RunSpec` used to give.
- Nothing else is needed: `runSpecs` already groups the specs by Ordered container (`OrderSpecs`), keeps their definition order (also with `RandomizeAllSpecs`), and runs each group through one `newGroup(...).run(...)`. So `runOnceTracker` is shared, and after a failure the remaining specs are skipped.
- `GetSuite()` already exposes the suite, so no new DSL export is needed.

#### Unit tests

`internal/ordered_group_patch_test.go`, the decorator:
- `OrderedGroup()` implies `Ordered` and adds the label. It is rejected on an `It`.
- Each call returns a new slice: changing the result of one call does not affect the next.
- Passing `OrderedGroup` without calling it fails tree construction with `InvalidBodyTypeForContainer`.

`internal/spec_test.go`, `OrderedContainer()`:
- Returns ok/ID/Text with `MarkedOrderedGroup` true for `OrderedGroup` and false for plain `Ordered`.
- Returns false outside Ordered containers.
- Returns `MarkedOrderedGroup` false when the label is only on a nested container.

`internal/internal_integration/ordered_group_test.go`, `RunSpecGroup`:
- Over three specs with counters in `BeforeAll`/`AfterAll`, it gives 1/1 and runs them in definition order.
- Members passed in reverse order still run in definition order.
- A failing middle spec makes the later specs skipped.
- A subset of members (a partial group) runs together, with `BeforeAll`/`AfterAll` once.
- Two groups declared from the same helper get different IDs.

### 5.2 openshift-tests-extension

v1 only adds what origin's child process needs, plus a guard in `run-suite`.

#### Types (`pkg/extension/extensiontests/types.go`)

```go
// On ExtensionTestSpec:
OrderedGroup *OrderedGroup `json:"orderedGroup,omitempty"`

type OrderedGroup struct {
    ID   string `json:"id"`   // opaque, unique only within one listing of one binary
    Name string `json:"name"` // full text of the group's container
    // Run runs the given members in-process, in a single run and in definition order (whatever
    // their order in members). It must not call back into `run-test`. Results are index-aligned
    // with members; a nil entry means the member produced no result.
    Run func(ctx context.Context, members ExtensionTestSpecs) []*ExtensionTestResult `json:"-"`
}
```

- `OrderedGroup` shows up in `list -o jsonl`. See [Group ID](#group-id) for the ID rules.
- The runner hangs off the **group**, not off each spec, and all members of a group share one `*OrderedGroup` value. It takes the member specs rather than names. That way the adapter identifies members by pointer, so renaming a test after listing (as origin does when it appends `[Serial]` or suite tags) doesn't break matching. It also avoids a `name → spec` lookup.

#### Ginkgo adapter (`pkg/ginkgo/util.go`, `pkg/ginkgo/ordered_group.go`)

`util.go`:
- `ginkgoRunner` replaces the `enforceSerialExecutionForGinkgo` mutex. It holds the working directory and a mutex, and has two methods:
  - `runSpec(spec)` calls `configureGinkgo()` and then `RunSpec`, and returns the report (the existing single-spec path);
  - `runSpecGroup(specs)` calls `configureGinkgo()` and then `RunSpecGroup`, and returns all reports of the run.
- The `SpecReport` → `ExtensionTestResult` switch has moved out of `Run` into `specReportToResult(result, report)`. Both paths use it.
- `BuildExtensionTestSpecsFromOpenShiftGinkgoSuite` passes every spec to `orderedGroups.add` while walking. If any errors were collected, listing fails with all of them, joined.

`ordered_group.go`:
- `orderedGroups` collects groups during the walk, keyed by `OrderedContainerInfo.ID`. `add(testCase, spec)`:
  - **Validates placement** (`validateOrderedGroupPlacement`). If `spec.Labels()` contains `OrderedGroupLabel` but `OrderedContainer()` doesn't report `MarkedOrderedGroup`, the decorator sits on a nested container or on a node that isn't Ordered. This is recorded as an error.
  - Skips specs that are not in an opted-in container.
  - Otherwise, adds the spec to its `orderedGroup`, creating the group on first use with `ID: strconv.FormatUint(info.ID, 10)` and `Name: info.Text`.
- `orderedGroup.add` sets `testCase.OrderedGroup` and records the member: the spec pointer, the Ginkgo spec, and the `It`'s code location. **Duplicate test names within a group are an error**, because origin maps results back to members by name.
- `orderedGroup.run` implements `OrderedGroup.Run`:
  1. Walks the group's members in definition order and picks the requested ones, by pointer. Specs that aren't members get a nil result.
  2. Calls `runSpecGroup` once with their Ginkgo specs.
  3. Matches each report to a member with `reportPool.take`, using `LeafNodeLocation` and `FullText()`. Each report is used at most once, so members with the same text, such as table entries, still get their own report.
  4. Converts each report with `specReportToResult`, and keeps the report's own start and end time. If `configureGinkgo` fails, every requested member fails with that error.
- `Run` and `RunParallel` on each spec are unchanged.

#### Running a group in the child (`pkg/cmd/cmdrun/runtest.go`, `pkg/extension/extensiontests/spec.go`)

Grouping happens **only in `run-test`**, the command origin's child runs. `ExtensionTestSpecs.Run`, which `run-suite` and custom runners use, never groups specs.

`run-test` picks the path:
```go
if specs.SharedOrderedGroup() != nil {
    _, err = specs.RunOrderedGroup(ctx, w)
} else {
    _, err = specs.Run(ctx, w, opts.concurrencyFlags.MaxConcurency)
}
```

- **`SharedOrderedGroup()`** returns the group only when there are **at least two** specs, none of them nil, all sharing one non-empty `OrderedGroup.ID`, and each with a non-nil `OrderedGroup.Run`. Otherwise it returns nil. So a single requested member, members mixed with other specs, and members of different groups all go through `Run` exactly as today.
- **`RunOrderedGroup(ctx, w)`** runs the members together. It returns an error if the specs are not a shared group.
- **`Run(ctx, w, maxConcurrent, ...)`** is unchanged in behaviour: a single spec runs in-process, and several specs each spawn a child through `RunParallel`.

Both share `execute`, which does the steps common to both paths:
1. `NewScheduler(specs, ...)` validates the specs (nil specs, duplicate pointers, invalid resource demands) before anything runs. `RunOrderedGroup` doesn't dispatch through the scheduler. It only uses it for this validation.
2. All `BeforeAll` hooks run.
3. The path-specific part runs:
   - `Run` calls `runScheduled`, the existing worker loop.
   - `RunOrderedGroup` calls `runOrderedGroup`:
     - If the context is already cancelled, nothing starts. This is the same as the scheduler.
     - Every member's `BeforeEach` hooks run, then `group.Run` is called once, then for each member in order:
       - a nil or missing result becomes a failure ("ordered group … produced no result for test …");
       - `res.Name` is set to the member's name, so `AfterEach` sees it, also for failures created here;
       - `finalizeResult` runs, then the member's `AfterEach` hooks;
       - the result is recorded.
     - `BeforeSpawn` hooks don't run, because nothing is spawned.
4. All `AfterAll` hooks run, including when the context was cancelled.
5. `resultRecorder.finish()` returns the results, and an error if a terminal-lifecycle test failed.

Helpers extracted so both paths share them:
- the hook runners: `runBeforeAll`, `runAfterAll`, `runBeforeSpawn`, `runBeforeEach`, `runAfterEach`;
- `resultRecorder`, which handles failure counting by lifecycle, setting `res.Name`, and writing the result through `ResultWriter`;
- `finalizeResult`, which sets the lifecycle, fills in missing timestamps and normalises unknown result types.

**Behaviour change in `finalizeResult`:** `Duration` is now computed from the result's own `StartTime`/`EndTime`, not from the caller's measured window. In a group, the window covers every member. On the single-spec path the two are the same unless a runner sets its own timestamps.

origin doesn't pass `--timeout` to the child. It interrupts the whole child (SIGINT, then SIGABRT a minute later) once the group's timeout has passed (see 5.3). The group path doesn't apply per-spec timeouts.

#### `run-suite` guard (`pkg/cmd/cmdrun/runsuite.go`)

`run-suite` runs every spec in its own child process. A test that opts in to `g.OrderedGroup()` and relies on shared `BeforeAll` state would silently break there: every `It` after the first would run without the earlier steps. Full grouping in `run-suite` is [next step 2](#8-next-steps-after-v1). Until then, `run-suite` refuses to run what it can't run correctly:

- After the suite's specs are selected and before anything runs, group them by `OrderedGroup.ID`.
- If any group has **two or more** selected members, fail with an error that names each such group (`OrderedGroup.Name`) and its member count, for example:
  `ordered groups are only supported when run via openshift-tests: "[sig-x] Foo" (3 tests); remove g.OrderedGroup() or run the suite through openshift-tests`.
- A group with only one selected member is allowed, because running it alone is already correct.
- Put the check in one exported helper next to `SharedOrderedGroup`, for example `ExtensionTestSpecs.OrderedGroupsWithMultipleMembers()`, so custom runners can use it too. `Run` itself doesn't call it, because `run-test` with several names (for example a debug run) still goes through `Run` and should keep working.

Why fail rather than warn: the only reason to opt in is to rely on shared state, so running such a group one `It` at a time gives misleading results. Failing makes the limitation visible when a component first opts in, not later as flaky tests.

#### Unit tests

`pkg/extension/extensiontests/ordered_group_test.go`:
- `RunOrderedGroup`:
  - all members of one group run with a single `Run` call, and nothing goes through the ordinary path;
  - specs that aren't one shared group are rejected.
- Missing results:
  - a nil result, or a result slice that is too short, fails the member and keeps its lifecycle;
  - `AfterEach` sees the member name, also for a missing result;
  - a missing result for a blocking test fails the run.
- Unknown result types are normalised to failed.
- Each member's duration comes from its own timestamps.
- Hooks:
  - `BeforeEach`/`AfterEach` run per member, and `BeforeAll`/`AfterAll` run once;
  - the hooks bracket the group run;
  - with a cancelled context nothing starts, but `AfterAll` still runs.
- `Run` never groups, even for members of one group (`TestExtensionTestSpecs_Run_NeverGroups`).
- `SharedOrderedGroup` returns nil for: a single member, members mixed with other specs, members of different groups, members without an ID, and members without a group runner.
- Validation errors (a nil spec, a duplicate pointer) are rejected before any hook or the group runner runs.
- The guard: `run-suite` fails for a group with two or more selected members, names the group in the error, and passes for a single selected member and for specs without a group.

`pkg/ginkgo/ordered_group_test.go`:
- Placement validation, table-driven: not ordered; plain `Ordered`; opted-in outermost container; label on a nested container (error); label on a node that isn't Ordered (error).
- `orderedGroups.add`:
  - members of one container share one group;
  - specs outside an opted-in container get no group;
  - duplicate names and misplaced labels are rejected.
- `orderedGroup.run` gives nil results to specs that aren't members.
- `reportPool.take` matches on location and text, and uses each report only once.

### 5.3 origin

Vendor-bump the fork (`go.mod` replace at line 443) and OTE, then run `go mod tidy && go mod vendor`. Origin's `extensions.ExtensionTestSpec` embeds the OTE type, so `OrderedGroup` arrives via `ListTests` for free.

The idea: right after filtering, each group is collapsed into a single **group unit**, a `testCase` that the scheduler handles like any other test. The unit runs in one child. Just before results are processed, units are expanded back into their members, so everything downstream sees individual tests.

#### Group unit (`pkg/test/ginkgo/test_suite.go`)

- Add `members []*testCase` to `testCase`. A testCase with members is a group unit. The members hold the per-test results.
- Add `tests()`: returns `members` for a group unit and `[]*testCase{t}` otherwise, meaning "the tests that run in this process". The runner works on `tests()` and so needs no separate group path.
- Add `collapseOrderedGroups(tests []*testCase, totals) []*testCase`, keyed by `binary + OrderedGroup.ID`. `totals` holds the group sizes before filtering, for the partial-group warning. The unit takes the place of its first member.
  - `name` is the group `Name`. It is only used for display and sharding.
  - Scheduling decisions don't look at the unit's name but at its members' names, through `anyTestName`/`anyTestNameContains`: the bucket checks in `cmd_runsuite.go`, the `k8sTestNames` lookup and `isSerialTest`. **Policy:** a unit goes to the first bucket, in the order of the checks, that any of its members matches, and runs serially when any member is `[Serial]`. This covers tags and plain text alike (`oc adm must-gather`, `Netpol`, `OrderedNamespaceDeletion`). For a single test it is the same check as before.
  - Log a warning when members disagree on scheduling tags (`[Serial]`, `[Early]`, `[Late]`, `[Disruptive]`). In particular `[Early]` and `[Late]` in one group makes the bucket depend on the order of the checks. Rule for test authors: put scheduling tags on the group container.
  - `spec` is a copy of the first member's spec with `OrderedGroup` cleared (the unit is not itself a member) and the members' `Resources.Isolation` merged, so `queue.go` honours it: union of conflicts and taints, **intersection of tolerations** (the unit may only run under a taint every member tolerates).
  - `binary` is shared by all members.
  - If a group contains NodeResource tests, log a warning and do not collapse it. Nothing does this today.
  - If some members of a group were filtered out (suite selection, `--run`), collapse the rest and log a warning. The remaining members run without the earlier steps. That is no worse than today, but it should be visible.
  - A group with a single remaining member is not collapsed: running one test needs no grouping, so it stays an ordinary test (and can be retried).
  - The members of a unit get `inOrderedGroupUnit` set. Retries use this flag (see below), so members of groups that were not collapsed are retried as usual.
- Add `expandOrderedGroups(tests)`, which replaces each unit with its members, and `countTests(tests)`, which counts members.
- Make `copyTests` deep-copy `members`.
- `k8sTestNames` lookups go through `anyTestName` too; all members of a unit come from the same binary anyway.

#### Wiring (`pkg/test/ginkgo/cmd_runsuite.go`)

- Call `tests = collapseOrderedGroups(tests)` right after `extensionTestSpecsToOriginTestCases` (around line 409): after filtering, **before** shuffling and sharding. The hash sharder (`sharder.go`) then hashes the unit's name, which keeps the group in one shard.
- `--dry-run` prints `expandOrderedGroups(tests)`.
- Call `tests = expandOrderedGroups(tests)` right after the last bucket (before "calculate the effective test set", around line 799). Summaries, JUnit (`junit.go`) and extension results then see the individual tests.
- The `len(tests) == 1 && count == 1` include-success check uses `countTests`.

#### Running a unit (`pkg/test/ginkgo/test_runner.go`)

One path for single tests and groups, using `tests()`:
- `RunTestInNewProcess` returns one `*testRunResult` per unit:
  - the skipped and missing-binary handling is applied to every unit;
  - it calls `test.binary.RunTests(ctx, timeout, env, unitNames...)`. `binary.go:491` already supports several names;
  - it maps results to units by name with `applyExtensionResult` (the existing switch, extracted). A unit without a result is failed with "no result from external binary";
  - the timeout is `effectiveTimeout(test)`: the sum over `tests()` of each test's own timeout, or the suite timeout when it has none. For a single test that is just its timeout. origin enforces it by interrupting the child; it isn't passed as `--timeout`.
- `RunOneTest`:
  - for a group, logs one `starting ordered group: <group name> (N tests)` line up front, so the log isn't silent for the whole run of a long group. It deliberately doesn't start with `started:`, so tools parsing the per-test `started: f/i/t` lines don't match it;
  - runs the process, then for each unit and its result: records the monitor "started" and "finished" intervals at the result's start and end times, writes the progress and log lines, and calls `mutateTestCaseWithResults`;
  - calls `maybeAbortOnFailureFn` with each test's result, so `--fail-fast` aborts on the first failed member. The unit itself carries no result.
- `newTestSuiteProgress` uses `countTests`.
- `commandString` lists all unit names, as `-n <name>` each, because `run-test` accepts only one positional name.

#### Retries (`performRetries`, around `cmd_runsuite.go:1036`)

- Do not retry failed members of a group unit. Exclude them the same way NodeResource tests are excluded, and log why.
- The exclusion checks `inOrderedGroupUnit`, not the spec's `OrderedGroup`, so only tests that actually ran in a unit are excluded. It has a TODO pointing at [Next steps](#8-next-steps-after-v1).

#### Unit tests (table-driven, in `pkg/test/ginkgo/`)

- Collapse and expand:
  - the unit name and the conflicting-tag warning;
  - bucket checks and `isSerialTest` match on any member's name, including text outside tags;
  - isolation merge;
  - partial groups;
  - groups from different binaries with the same ID kept separate;
  - a single remaining member is not collapsed;
  - the unit is not itself a member, and only members of a unit get `inOrderedGroupUnit`;
  - NodeResource fallback.
- Sharding keeps all members of a group together.
- `RunTestInNewProcess`: a single test still works. A group spreads several results to its members, and a missing result becomes a failure. The group timeout is the sum.
- `RunOneTest` for a group: per-member state, and `--fail-fast` aborts when a member fails but not when members are skipped.
- `commandString` uses `-n` for each member of a group.
- The retry exclusion.

### 5.4 Pilot conversion (separate PR)

Convert one test to `g.OrderedGroup()` and add an example in `test/extended/operators/example.go`. The pilot is `test/extended/authentication/component_proxy.go`: it deploys the authentication proxy and Keycloak once in `BeforeAll` instead of once per spec, keeps restoring cluster state per spec in `BeforeEach`/`AfterEach`, and uses `ContinueOnFailure`. The specs that delete the proxy (fallback on `spec.proxy` removal, `noProxy` bypass) or rotate its certificates (CA hot reload) deploy their own proxy, so later specs still get an intact shared one. That is the general rule for a group: shared state set up in `BeforeAll` must not be destroyed or changed by a spec.

Risk: members of a group are not retried in v1, while the converted tests could be retried before. A flaky pilot test therefore fails the serial suite where it used to pass on retry. Watch it on CI and revert the conversion if needed until group retries land.

Other extension binaries see no change until they bump OTE and the fork and opt in.

---

## 6. Correctness

### Invariants

The approach is correct if these hold. Each one says why it holds and where to check it. The terms are explained in the [Ginkgo primer](#4-background-ginkgo-primer).

1. **The members of one group form one Ginkgo execution group.**
   Why: `OrderSpecs` keys groups by `FirstNodeMarkedOrdered().ID`. All members share their outermost Ordered container, and the placement check guarantees that this container is the one with `OrderedGroup`.
   Check: `OrderSpecs` in `internal/ordering.go`. Fork test: `RunSpecGroup` with `BeforeAll`/`AfterAll` counters gives 1/1.

2. **Members run in definition order, even with `RandomizeAllSpecs`.**
   Why: `SortableSpecs.Less` compares `It` IDs for specs in the same Ordered container, and shuffling moves whole groups only.
   Check: `internal/ordering_test.go` (the Ordered cases). Fork test: members passed to `RunSpecGroup` in reverse order still run in definition order.

3. **`BeforeAll` runs once, `AfterAll` runs once and always runs.**
   Why: one `group` value means one `runOnceTracker`. `isLastSpecWithPair` looks only at the specs that were passed in, so a partial group still tears down after its last member. A failure triggers the `AfterAll` early.
   Check: `attemptSpec` and `isLastSpecWithPair` in `internal/group.go`. Upstream cases in `internal/internal_integration/ordered_test.go`.

4. **The group ID is unique per container and consistent within one listing.**
   Why: it is the container's `Node.ID` from a global counter. All members of a container read the same node.
   Check: `UniqueNodeID()` in `internal/node.go`. Fork test: two groups from the same helper get different IDs.
   **Not** guaranteed: the same ID in another process. Nothing may depend on that. To check, search OTE and origin for every use of `OrderedGroup.ID`. Each one must work on a single listing: origin's `collapseOrderedGroups` (keyed by binary too), OTE's `orderedGroups.byID` (filled during one walk) and `ExtensionTestSpecs.SharedOrderedGroup()` (compares specs from one listing).

5. **The child runs exactly the requested members, in one Ginkgo run.**
   Why: origin passes member names. OTE resolves them against its own listing (`FindSpecsByName` returns the registered spec pointers). `run-test` sees `SharedOrderedGroup()` and calls `RunOrderedGroup`, which calls `OrderedGroup.Run` once. That calls `RunSpecGroup` once, with the requested members in definition order.
   Check: the OTE unit test "all members of one group run with a single group Run call". Manually: `run-test -n a -n b` shows one "Running Suite" header and `BeforeAll` output once.

6. **Every member gets exactly one result.**
   Why: OTE picks members by pointer and matches reports by `LeafNodeLocation` and full text, using each report only once. Duplicate names within a group are rejected at listing time, so origin's name-based mapping is unambiguous. Members without a report are failed by OTE, and members without a result are failed again by origin.
   Check: the unit tests for missing results in OTE and origin.

7. **The group lands in one shard and one bucket, and runs in one process.**
   Why: `collapseOrderedGroups` runs before shuffling, sharding and bucketing. After that, the unit is a single `testCase`.
   Exception: a unit with an `[Early]` or `[Late]` member is split off before sharding, like any `[Early]`/`[Late]` test, and runs in **every** shard. So with several shards its setup and its tests run once per shard, each time still as one unit in one process.
   Check: the origin sharding unit test. In a real run, there is one `run-test` child command line listing all member names.

8. **The group gets enough time.**
   Why: the timeout is the sum of the members' timeouts. origin interrupts the child only after it has passed.
   Check: the origin `RunTestInNewProcess` timeout test.

9. **Nothing changes for tests that don't opt in.**
   Why: OTE sets `OrderedGroup` only for containers with `MarkedOrderedGroup` set, and every other code path checks `OrderedGroup`/`members` first.
   Check: diff `list -o jsonl` output before and after, apart from the new field. Plain `g.Ordered` specs still run as one child each.

### Known limits (by design in v1)

- If filtering removes the first members of a group, the remaining members run without the state those members would have set up. This is logged. It matches today's behaviour.
- When members match different buckets, the unit goes to the first matching one (for example `[Early]` wins over `[Late]`). For scheduling tags a warning is logged. Put these tags on the container.
- A failed member is not retried, and neither are the members skipped after it.
- `run-suite` can't run groups. It fails when the selected tests include two or more members of one group.

---

## 7. Verification

### Automated tests

- Fork: `go test ./internal/... ./types/...`.
- OTE: `go test ./...`.
- Origin: `go test ./pkg/test/...` and `make verify`.

### Manual checks

After `make openshift-tests`:
1. `./openshift-tests list -o jsonl | jq 'select(.orderedGroup)'` shows the pilot specs with a shared ID and the `OrderedGroup` label.
2. Moving `g.OrderedGroup()` to a nested container makes `list` fail with the placement error.
   - With an OTE example binary that has a group: `run-suite` over a suite containing two of its members fails with the guard's error, and passes when only one member is selected.
3. `./openshift-tests run-test -n "<it1>" -n "<it2>"` against a cluster: `BeforeAll` output appears once, results come back in definition order, and with a forced failure the later specs are reported as skipped.
4. `./openshift-tests run openshift/conformance/serial --dry-run` (or `--run '<regex>'`) lists the members individually. A real run shows one `run-test` child with all member names, and individual JUnit entries per `It`.

### CI

- A pull request job in origin that includes the pilot test shows the members as individual JUnit entries, with one `BeforeAll` in the output.
- Regression: plain `g.Ordered` tests produce the same `list` output as before and still run one per process.

### Hands-on: watching it work

The quickest way to build confidence is to run the fork's integration tests and watch the call order.

- `cd onsi-ginkgo && go test ./internal/internal_integration/ -ginkgo.focus "RunSpecGroup" -ginkgo.v` runs the fork's group tests (`ordered_group_test.go`). Drop the focus to run the upstream ordered tests too.
- Node bodies are written as `rt.T("name")`, which records the name when the node runs. The tests then assert the sequence with `HaveTracked(...)`. For example `HaveTracked("BA", "A", "B", "AA")` means `BeforeAll`, `It` A, `It` B, `AfterAll`.
- Change `RunSpecGroup` to `RunSpec` for one member, or pass a subset of members, and see how the tracked sequence changes.
- `internal/internal_integration/ordered_test.go` contains the upstream cases for failures, `ContinueOnFailure`, `FlakeAttempts` and `OncePerOrdered`. They are the reference for what "correct" means.

---

## 8. Next steps (after v1)

In order. Each step can ship on its own.

1. **Group retries.**
   - Collapse failed members back to their group unit.
   - Retry the unit only if `strategy.ShouldContinue` is true for **every** failed blocking member. With the "once" strategy, that means all of them are on the allowlist.
   - Rerun via `Retry()`, which must then deep-copy `members`.
   - Record attempts only for the members that failed originally, so `DecideOutcome` stays per test.
2. **OTE `run-suite` grouping**, for extension binaries that run their own suites. It replaces the v1 guard. Estimated at 2–3 days plus review, because it restructures `ExtensionTestSpecs.Run` around execution units. A working draft from before the v1 scope cut exists in OTE commit `a7d3a17` (in the reflog, not on a branch; save it before the reflog expires). Its `SpawnProcessToRunTests` and `newTestResultsFromOutput` are reusable; its unit and merge code is superseded by the design below.

   The design keeps three concerns apart:

   | Piece | Concern | Where |
   |---|---|---|
   | `executionUnit` (struct, pure data) | what the scheduler reserves and dispatches | `extensiontests` |
   | `unitExecutor` | how a unit runs; holds the `GroupRunner` as a dependency | `extensiontests` |
   | `GroupRunner` (interface) | how a group actually runs, in-process or spawned | implemented by `pkg/ginkgo` |

   ```go
   type executionUnit struct {
       members   ExtensionTestSpecs // len > 1 means a group; a one-member group is just a test
       resources Resources          // merged for a group
       timeout   time.Duration      // summed for a group
   }

   type GroupRunner interface {
       RunGroup(ctx context.Context, members ExtensionTestSpecs) []*ExtensionTestResult
       SpawnGroup(ctx context.Context, members ExtensionTestSpecs, opts SpawnOptions) []*ExtensionTestResult
   }

   type unitExecutor struct{ groups GroupRunner }

   // The one place that distinguishes single tests from groups.
   func (e *unitExecutor) run(ctx context.Context, u *executionUnit, inProcess bool) []*ExtensionTestResult
   ```

   - **`partition`** turns specs into units: specs sharing an `OrderedGroup.ID` become one unit, everything else (and a group with one selected member) a single-member unit. Scheduling, hooks and result recording work on units as lists of members, and don't care which kind they get.
   - **`Run`** runs one unit in-process, and schedules several units with one child each. This generalises today's "one spec in-process, several spawn" rule and keeps the recursion guard: a child always receives exactly one unit. `run-test` and `run-suite` call `Run` unchanged, so `SharedOrderedGroup`, `RunOrderedGroup`, the `run-test` branch and the v1 guard go away.
   - **`OrderedGroup` becomes data only** (`ID`, `Name`). `OrderedGroup.Run` is replaced by the adapter's `GroupRunner`. There is no runner kind field: only the Ginkgo adapter produces groups. One can be added later as an `omitempty` field if that changes.
   - **Getting the runner from the adapter to the executor.** With no package-level variable and no consumer wiring, it has to travel with the specs. `BuildExtensionTestSpecsFromOpenShiftGinkgoSuite` attaches its runner with `AttachGroupRunner(specs, r)` (an unexported field, not in JSON). `Run` reads it once, checks that all grouped specs share it, and passes it to the `unitExecutor`. Units, the scheduler and the run loop never see it. Each build attaches its own runner, so repeated builds and unit tests need no shared state.
   - **The scheduler** becomes generic internally over anything with `Resources()` and pointer identity (`testScheduler[T]`). The public, spec-typed API (`Scheduler`, `NewScheduler`, `GetNextTestToRun`, `MarkTestComplete`, `WithSchedulerAccessor`, `SchedulerDiagnostics`, `WithResourcePoolCapacity`) stays unchanged, so `scheduler_test.go` and `run-suite` need no changes. origin has its own scheduler and isn't affected.
   - **What a group unit reserves and how it spawns:**
     - conflicts and taints: union;
     - **tolerations: intersection**, so the unit only runs under a taint every member tolerates (the `a7d3a17` draft uses a union, which is a bug);
     - resource pools: max per pool, because members run one after another;
     - timeout: the sum;
     - `BeforeSpawn` env merged across members; two members setting the same key to different values is an error;
     - if the child times out partway, members without a result fail, with the child's output attached.
   - Export the merge helpers and switch origin's `collapseOrderedGroups` to them, so the rules exist once.
   - Why this isn't in v1: v1 only needs origin's `run-test` path, where `OrderedGroup.Run` plus a branch in `run-test` is much smaller. The unit split only pays for itself once the scheduler has to reserve merged resources for a group, which is exactly what `run-suite` grouping needs.
3. **Group all `Ordered` containers.**
   - Add an OTE option such as `ext.GroupAllOrderedContainers()` to `BuildExtensionTestSpecsFromOpenShiftGinkgoSuite`. With it, `orderedGroups.add` groups every spec where `OrderedContainer()` is ok, not only where `MarkedOrderedGroup` is set. No fork change is needed.
   - First check the ~20 files that use `g.Ordered` today, for tests that rely on per-It `BeforeAll`, `[Serial]`/`[Early]`/`[Late]` on single `It`s, or per-It timeouts.
   - Enable the option **per binary**, starting with origin. `k8s-tests-ext` runs vendored upstream e2e tests that use `Ordered` and should only flip after its own review.
4. **Deprecate `g.OrderedGroup()`.**
   - Change it to `// Deprecated: use Ordered.` with `func OrderedGroup() []any { return []any{Ordered} }`. Existing code keeps compiling, and staticcheck (SA1019) flags every call.
   - Migrating is a search and replace: `g.OrderedGroup()` becomes `g.Ordered`.
   - Nesting it then becomes legal, because Ginkgo allows nested `Ordered`. That is a relaxation, so it is compatible.
   - Drop `validateOrderedGroupPlacement` in the OTE adapter, and remove the decorator once no binary uses it.

The `orderedGroup` field in `list` output keeps its name and meaning through all of these steps.

---

## Appendix: implementation status

| Repository | Branch | Commits | Matches this design |
|---|---|---|---|
| `onsi-ginkgo` | `ordered-group` (on `v2.32.0-openshift-5.1`) | `92bc612` (fixes tests failing on a downstream fork checkout), `16defe9` (the feature) | yes |
| `openshift-tests-extension` | `ordered-group-support` | up to `8927ca6` (vendored in origin) | yes |
| `origin` | `ordered-group-origin` | | yes |

Open items before the PRs can merge:

- **Fork:**
  - The `OrderedContainer()` tests were added to the upstream file `internal/spec_test.go`. Move them to a `*_patch_test.go` file, as the patch-files-only rule requires, so rebases don't conflict.
  - The working tree has an uncommitted change to `integration/_fixtures/version_mismatch_fixture/go.mod` (`go 1.19` to `go 1.23.0`). Revert it or commit it on purpose.
  - Decide whether `92bc612` goes in with the feature PR or as its own PR.
- **OTE:**
  - The `replace` line points at the personal fork (`github.com/tchap/onsi-ginkgo/v2`). Switch it to `openshift/onsi-ginkgo` once the fork PR merges.
  - The branch bundles the Ginkgo base upgrade (v2.21-based fork to v2.32-based fork), the `go 1.23` to `go 1.25` bump, and the resulting vendor churn with the feature. Consider landing the dependency bump as its own PR first, so the feature PR stays reviewable and the bump can be reverted on its own (see [Constraints](#constraints-that-follow)).
- **origin:**
  - Both `replace` lines (the fork and OTE) point at personal forks. Switch them once the fork and OTE PRs merge.
  - The vendored OTE also brings in OTE changes unrelated to this design (`BeforeSpawn`/`Env`, scheduler reservation snapshots, `JUNIT_SUITE_NAME_PREFIX`, unknown-result handling). Confirm they come from OTE `main`, and mention them in the PR so reviewers of the vendor diff know.
