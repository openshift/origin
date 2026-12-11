# Make `g.OrderedGroup()` containers run as one unit in openshift-tests

**Summary.** openshift-tests runs every Ginkgo spec in its own process. That breaks `g.Ordered` containers: `BeforeAll`/`AfterAll` run around every `It`, and the `It`s are shuffled. This design adds an opt-in decorator, `g.OrderedGroup()`. origin schedules a container that uses it as a single unit and runs it in a single child process. The child runs it as a single Ginkgo execution group, so `BeforeAll`/`AfterAll` run once and the `It`s run in definition order. Results are still reported per `It`. The change spans three repositories: the Ginkgo fork, openshift-tests-extension (OTE) and origin.

Section 5 explains the idea and the Ginkgo fork. Section 9 specifies how OTE and origin schedule, dispatch and report groups. [Unified execution framework](#9-unified-unit-based-execution-framework)

**Contents**

1. [Problem](#1-problem)
2. [Goals and scope](#2-goals-and-scope)
3. [Background: the three repositories](#3-background-the-three-repositories)
4. [Background: Ginkgo primer](#4-background-ginkgo-primer)
5. [Design](#5-design)
6. [Correctness](#6-correctness)
7. [Verification](#7-verification)
8. [Next steps (after v1)](#8-next-steps-after-v1)
9. [Unified unit-based execution framework](#9-unified-unit-based-execution-framework)
10. [Appendix: implementation status](#appendix-implementation-status)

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

**First release.** Support opt-in groups in origin CI and standalone OTE suites. `g.OrderedGroup()` implies `Ordered`. Grouping plain `g.Ordered` containers and deprecating the decorator follow the opt-in rollout. [Next steps](#8-next-steps-after-v1)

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
- **Keep the unit intact at dispatch.** Both origin and standalone OTE suites send the selected members of a group to one `run-test` child.

### v1 scope

- Expose opt-in group metadata during Ginkgo discovery and in `list` output.
- Schedule each selected multi-member group atomically, including across origin's sharding and bucketing.
- Run its members in one Ginkgo execution and publish one result per requested test.
- Preserve ordinary singleton execution and retry eligibility. Whole-group retries and grouping plain `Ordered` containers are follow-ups. [Next steps](#8-next-steps-after-v1)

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

The proposed path for one group is:

```text
P0  openshift-tests run <suite>
    ├─ P1  <binary> list -o jsonl
    │      returns A and B, each with group {id, name, kind}
    │
    ├─ filter → partition into units → shuffle
    │  → split Early/Late → shard remaining units → assign buckets
    │
    ├─ P2  <binary> run-test --require-group -n B -n A -o jsonl
    │      resolve names against this process's listing
    │      → one group runner → one Ginkgo execution
    │      → BeforeAll, A, B, AfterAll → per-name results
    │
    └─ match results to requested members → monitor intervals, JUnit, summaries
```

What this means:
- **Shared state lives only in P2.** Variables set in `BeforeAll`, clients and namespaces exist only in the P2 process running the group. They are gone when P2 exits. That's why a whole group must go to **one** P2. A group split over two P2s (by sharding, bucketing, or a partial retry) would run its later `It`s without the earlier steps.
- **P0 never runs test code.** It only sees names, metadata and JSON results. Grouping in P0 is scheduling (deciding which names go to which P2), not execution.
- **Every P1 and P2 rebuilds the Ginkgo tree from scratch.** IDs from P1's listing mean nothing in P2. P2 identifies members by name and builds its own groups.
- **Today, each `It` gets its own P2.** That is the bug this design fixes: `BeforeAll` runs once per P2, so once per `It`.

OTE's standalone `run-suite` plans from its in-process registration and dispatches each multi-member group to a child, including when the suite selects only that group. [OTE process roles](#96-ote-on-the-framework)

### Constraints that follow

- **Each child process builds its own listing.** The child never receives group IDs, only test names. So a group ID only has to be consistent within one listing (see [Group ID](#group-id)).
- **Mixed payloads.** A new parent treats a listing without `group` as ordinary tests. An old parent ignores the new field and sends one name at a time. Both can parse the listing. A group that depends on shared state requires a group-aware parent.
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

This part explains the idea without the details. §5.1 covers the Ginkgo fork, §5.2 the pilot, and §9 how OTE and origin run groups.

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
- **Group.** All `It`s of one `g.OrderedGroup()` container. Each test reports which group it belongs to (`group` in `list` output). The field carries a listing-local ID, the container name and the runner kind.
- **Group unit.** Inside the orchestrator, a whole group is treated as one item: it is scheduled, sharded and run as if it were a single test. Results are still reported per `It`.
- **Running a group.** The orchestrator starts one `run-test` process with all member names (`run-test --require-group -n "It 1" -n "It 2" -n "It 3"`). That process runs them as a single Ginkgo run, which is how Ginkgo itself runs an Ordered container.

```
new:     Describe(OrderedGroup) { BeforeAll; It 1; It 2; It 3 }

         process A: BeforeAll → It 1 → It 2 → It 3 → AfterAll
```

By default Ginkgo skips the remaining members after a failure. A container with `ContinueOnFailure` can continue.

#### What changes, per repository

- **Ginkgo fork (5.1).** Gains the `g.OrderedGroup()` decorator. It can now tell which Ordered container a test belongs to, and it can run several tests in one Ginkgo run (`RunSpecGroup`) instead of only one.
- **OTE (§9.6).** `list` advertises groups, `run-suite` dispatches them, and `run-test` can run selected members together in its own process.
- **Origin (§9.8).** The orchestrator places each group as one unit and reports per-test JUnit, summaries and monitor intervals.
- **Tests (§5.2).** The example demonstrates shared state. A separate pilot conversion exercises a real cluster test.

#### What doesn't change

- Tests that don't use `g.OrderedGroup()`, including plain `g.Ordered` ones, run exactly as today: one process per `It`.
- Test names, JUnit entries and suite membership are unchanged. A group shows up as its individual `It`s.
- A new origin can run existing binaries. An older origin can run a new binary one spec at a time. Shared group state requires support at both ends.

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

What it does not give: an error when it decorates a nested Ordered container. OTE checks that at listing time ([§9.6](#96-ote-on-the-framework)).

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
    LeafNodeLocation() CodeLocation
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
- `RunSpecGroup` converts every `TestSpec` back to `internal.Spec` before switching the suite to `PhaseRun`. Callers supply specs from the same suite. The type assertion rejects unsupported implementations of `TestSpec`.
- Nothing else is needed: `runSpecs` already groups the specs by Ordered container (`OrderSpecs`), keeps their definition order (also with `RandomizeAllSpecs`), and runs each group through one `newGroup(...).run(...)`. So `runOnceTracker` is shared, and after a failure the remaining specs are skipped.
- `GetSuite()` already exposes the suite, so no new DSL export is needed.

#### Unit tests

`internal/ordered_group_patch_test.go`, the decorator:
- `OrderedGroup()` implies `Ordered` and adds the label. It is rejected on an `It`.
- Each call returns a new slice: changing the result of one call does not affect the next.
- Passing `OrderedGroup` without calling it fails tree construction with `InvalidBodyTypeForContainer`.

`internal/ordered_group_patch_test.go`, `OrderedContainer()`:
- Returns ok/ID/Text with `MarkedOrderedGroup` true for `OrderedGroup` and false for plain `Ordered`.
- Returns false outside Ordered containers.
- Returns `MarkedOrderedGroup` false when the label is only on a nested container.

`internal/internal_integration/ordered_group_test.go`, `RunSpecGroup`:
- Over three specs with counters in `BeforeAll`/`AfterAll`, it gives 1/1 and runs them in definition order.
- Members passed in reverse order still run in definition order.
- A failing middle spec makes the later specs skipped.
- A subset of members (a partial group) runs together, with `BeforeAll`/`AfterAll` once.
- Two groups declared from the same helper get different IDs.

### 5.2 Pilot conversion (separate PR)

Convert one test to `g.OrderedGroup()` and add an example in `test/extended/operators/example.go`. The pilot is `test/extended/authentication/component_proxy.go`: it deploys the authentication proxy and Keycloak once in `BeforeAll` instead of once per spec, keeps restoring cluster state per spec in `BeforeEach`/`AfterEach`, and uses `ContinueOnFailure`. The specs that delete the proxy (fallback on `spec.proxy` removal, `noProxy` bypass) or rotate its certificates (CA hot reload) deploy their own proxy, so later specs still get an intact shared one. Each spec leaves the shared proxy in the state the next spec expects.

Risk: members of a group are not retried in v1, while the converted tests could be retried before. A flaky pilot test therefore fails the serial suite where it used to pass on retry. Watch it on CI and revert the conversion if needed until group retries land.

Other extension binaries see no change until they bump OTE and the fork and opt in.

---

## 6. Correctness

### Invariants

These invariants apply to the first release.

1. **One Ginkgo execution group per dispatched group.** `OrderSpecs` groups by the outermost ordered container's ID and sorts the group's leaves by their IDs. The fork's reversed-input test verifies definition order even with randomisation.
2. **Shared setup and cleanup follow Ginkgo semantics.** Ginkgo tracks `BeforeAll` and `AfterAll` across the selected members. The subset and failure cases in `internal/internal_integration/ordered_group_test.go` exercise cleanup after the last selected member and after a failure. Forced process termination can interrupt cleanup.
3. **Group identity is scoped to one listing of one binary.** Origin partitions by binary and group ID. Independent shard processes hash the stable display name. The child resolves requested names against its local registrations.
4. **Every dispatched group runs in one child.** Filtering selects its members. Shuffling, sharding and bucketing keep those members together. Early and late units run once per shard. OTE's standalone suite dispatches a multi-member group even when it is the only unit. [Process roles](#96-ote-on-the-framework)
5. **Each requested member of a dispatched unit gets one result.** Execution order is framework-defined. The adapter correlates by member and returns request-order slots, including failures for missing results. Reports buffered inside a terminated child may be lost. [Process boundary](#98-origin-on-the-framework)
6. **The parent enforces the group timeout.** Sum the effective budgets for the selected members. OTE resolves spawn-hook overrides before computing this sum. [OTE lifecycle](#96-ote-on-the-framework)
7. **A group has one lifecycle.** So no blocking member can be skipped behind an informing failure. Listing and `RequireGroup` enforce it. [One lifecycle per group](#97-ginkgo-fork)
8. **Existing singleton entry points keep their execution and hook behaviour.** Test one selected spec, a singleton alongside other units, a custom parallel callback and the in-process fallback. Plain `g.Ordered` containers continue to use the singleton paths.

### Known limits of the first release

- Filtering can omit a prerequisite. Only the requested members run. Origin warns when its filters reduce a group below the membership returned by the binary's listing.
- The first matching bucket wins for ordinary groups. Origin warns about mixed scheduling tags. A multi-member group requiring the dedicated NodeResource pool is a planning error.
- A member that ran as part of a multi-member unit cannot be retried individually. [Retry semantics](#99-retries-at-the-unit-level)

---

## 7. Verification

### Automated tests

- Fork: `go test ./internal/... ./types/...`.
- OTE: `go test ./...`.
- Origin: `go test ./pkg/test/...` and `make verify`.

### Manual checks

After implementing §9 and building `openshift-tests`:

1. `./openshift-tests list -o jsonl | jq 'select(.group) | {name, group}'` shows the example members with the same ID, name and kind. Moving the decorator inside an outer plain `Ordered` container makes listing fail with the placement error.
2. Run an OTE example suite containing only the group, then add an unrelated singleton. In both runs check the group members share one child PID distinct from the suite controller. [Subprocess acceptance test](#911-diff-against-the-current-branches-and-rollout)
3. Use `./openshift-tests run-test --require-group -n "<step 2>" -n "<step 1>" -o jsonl` against the example. Check setup once, execution in definition order and one correctly named record per request. With a forced failure in step 1, step 2 should be skipped.
4. `./openshift-tests run openshift/conformance/serial --dry-run` lists the selected tests individually. A real run containing the pilot should show one child invocation for the unit and one JUnit entry per member.

### Live authentication proxy pilot

On 2026-12-10, origin ran two of the six `AuthenticationComponentProxy` members on an AWS cluster running `5.2.0-0.ci-2026-12-09-204649` with the feature gate enabled. The binary combined the section 9 runner with the pilot test file from commit `04651cf07e` on `ordered-group-proxy-tests`. An exact-name selection and the `e2e-test-analyzer` monitor exercised origin's suite runner with retries disabled.

| Selected OIDC IdP validation | Result | Member duration |
|---|---|---|
| Through the HTTP component proxy | Passed | 5m26s |
| Through the HTTPS component proxy with a trusted CA | Passed | 8m36s |

Origin announced one two-member group. The first member's report contains the single deployment of both the proxy and Keycloak. The second contains the shared proxy teardown. Each member produced a passing JUnit entry and its own monitor start and finish events, matching the extension result to the second. Afterward the operator was available, the proxy and IdP configuration had returned to their initial empty state, and both temporary namespaces, the test CA ConfigMap and the IdP Secret were gone. The other four members and the full CI monitor set remain outside this run's coverage.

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

1. **Group retries.** Retain each original selected unit and all of its per-member attempts. Define how predecessor failures and skips affect the blocking outcome before enabling retries. [§9.9](#99-retries-at-the-unit-level)
2. **Group plain `Ordered` containers.** Add a per-binary opt-in at OTE discovery so `orderedGroups.add` attaches group metadata for every ordered container. Audit existing containers for per-spec setup or timeout assumptions and mixed scheduling tags. Start with origin, then let binaries such as `k8s-tests-ext` opt in after reviewing their vendored tests. Both parents already understand the wire contract.
3. **Deprecate `g.OrderedGroup()`.** Once consumers group plain `Ordered` containers, mark the decorator deprecated and migrate calls to `g.Ordered`. The compatibility wrapper can then return `Ordered` without the opt-in label. Remove the placement check when the label is retired, and remove the wrapper once callers have migrated.

---

## 9. Unified unit-based execution framework

The three branches implement this section. The compatibility baseline for existing callers is OTE `main`.

### 9.1 Why

Origin and OTE already have first-fit schedulers with conflicts, taints and tolerations. OTE also supports resource pools and snapshots the resources reserved at dispatch. Origin needs a unit it can shuffle, shard, put in a bucket and dispatch atomically. Sharing the unit and the worker loop lets both parents plan the same way and send the same request to a child.

### 9.2 Principles

- A unit contains the selected members of a group, or one test. Each member has its own name, lifecycle and result.
- The parent owns selection and placement. It sends all members of a multi-member unit to one child. The child owns execution order and shared state.
- The scheduler reserves resources for the lifetime of the unit. Each consumer owns its hooks, process handling and result reporting. These depend on facts available locally, such as a child's output or origin's monitor recorder.

### 9.3 Wire contract

An extension advertises group support in each grouped spec's `list -o jsonl` record. The relevant fields for one member look like this.

```json
{"name":"[sig-auth] OIDC step 1","group":{"id":"1234","name":"[sig-auth] OIDC","kind":"ordered"}}
```

The field uses `json:"group,omitempty"`. The opaque ID identifies a group within one listing of one binary. The display name supplies a deterministic input to origin's sharder across independent listings. Two groups with the same display name can land in the same shard and have separate reservations. The kind describes the runner for diagnostics. Origin groups every kind by the same rule.

**Request.** For a multi-member unit the parent invokes `run-test --require-group -n A -n B -o jsonl`. Only planned multi-member units carry the flag; ordinary lists of names keep the legacy invocation. The child accepts the request only if:
1. there are at least two names, none repeated;
2. each name resolves to exactly one spec in the selected component (exact lookup);
3. all specs are members of the same group, which has a runner in this process;
4. all members have the same lifecycle (see [§9.7](#97-ginkgo-fork)).

A filtered subset of a group is valid. A rejected request fails before any hook or test runs, which matters when the child's registration differs from the parent's listing. Names are the only identifiers on the wire. OTE re-executes in the registered component under the current registered names; origin dispatches to the default component it listed. An older parent ignores the `group` field and dispatches members one by one, so a group that depends on shared state needs a group-aware parent.

**Results.** Both parents decode the child's output with `extensiontests.DecodeGroupResults(members, stdout, stderr, cmdErr, start, end)`. It returns exactly one result per requested member, in request order, by four rules:
1. A member keeps its record when stdout has exactly one record for its name with a known outcome. The listing supplies the lifecycle; the observed child window fills in missing timestamps. Log lines and JSON without result fields are ignored, and stderr only adds diagnostics.
2. Any other member (no record, several records, an unknown outcome) fails, with both output streams, the command error and any `FRAMEWORK INITIALIZATION FAILED` line.
3. Records for unrequested names can't be attributed. They are named in the failures of rule 2, or fail every member when there are none.
4. An unsuccessful exit although every member has a valid record and none is a blocking failure fails every member: the exit status is the only sign something went wrong. A parent deadline counts as such a process error even when the interrupted child exits zero.

A child that dies after emitting some records still gets credit for them. Ginkgo collects reports before OTE emits them, so a child killed inside a spec can leave the parent with no records at all.

### 9.4 Core interfaces (`pkg/execution`)

The OTE package depends only on the standard library. The type parameter can be `*ExtensionTestSpec` in OTE or `*testCase` in origin. Consumers read their existing name fields directly.

```go
type Requirements struct {
    Conflicts   []string
    Taints      []string
    Tolerations []string
    Pools       map[string]int
}

type Unit[T any] struct {
    Name         string // display name and shard input
    Members      []T    // non-empty, in selection order
    Requirements Requirements
}

func GroupBy[T any, K comparable](tests []T, key func(T) (K, bool)) [][]T
func MergeRequirements(members []Requirements) Requirements

type Scheduler[T any] interface {
    Next(ctx context.Context) (*Unit[T], bool)
    Done(*Unit[T])
}

func Run[T any](ctx context.Context, scheduler Scheduler[T], workers int,
    runUnit func(context.Context, *Unit[T]))
```

`GroupBy` keeps the position of each group's first member and the selection order within it. A test without a key gets its own entry. Each consumer supplies the display name and reads requirements from its existing spec fields. OTE groups by the shared `*Group` pointer from registration. Origin groups by the comparable pair `{binary, group.ID}` from discovery. Each planned occurrence has its own `*Unit` identity, including repetitions with identical names.

Validate individual specs and their resource demands before merging. With configured pools, a negative demand could disappear under another member's positive demand for the same pool. Sequential members take the **maximum** demand per pool, the **union** of conflicts and taints, and the **intersection** of tolerations. The scheduler checks incoming tolerations against currently active taints, matching today's admission rule. Timeout is a dispatch setting because a spawn hook can change it.

The shared `ResourceScheduler` is constructed from the planned units and the caller's pool capacities. It reuses OTE's first-fit resource checks and exposes the queue and reservation snapshots used by the public OTE adapter. `Next` atomically removes and reserves one runnable unit. It waits while pending work is blocked and wakes on release or cancellation. A drained queue or cancelled context returns `ok == false`. Each worker defers `Done(unit)` around one call to `runUnit`. Completion releases the dispatch-time snapshot, even if a hook changed a member. The loop requires at least one worker and returns after all workers finish. Public OTE entry points reject zero or negative concurrency before setup. Undispatched tests keep today's cancellation behaviour. OTE emits no results for them and origin treats them as incomplete.

### 9.5 Extension points

| To change | Where |
|---|---|
| Which specs share a unit | The discovery adapter attaches group metadata. A parent supplies the grouping key or constructs units directly for another policy. |
| Which ready unit runs next | Supply another `Scheduler[T]` with the same reservation and cancellation contract. |
| Where a unit runs | Supply a per-unit function to `execution.Run`. OTE starts its own child process and origin invokes the binary that listed the tests. |
| How a framework runs a group | Register an in-process group function in the child. The scheduler and the parent use the existing unit and wire contract. |

### 9.6 OTE on the framework

**Registration.** Add `Group *Group` to `ExtensionTestSpec`. The Ginkgo adapter constructs one group and assigns the same pointer to each member. Its existing member lookup and `reportPool` preserve definition order and correlate reports by leaf location and full text. The unexported function holds the process-local binding.

```go
type GroupRunner func(context.Context, ExtensionTestSpecs) []*ExtensionTestResult

type Group struct {
    ID   string `json:"id"`
    Name string `json:"name"`
    Kind string `json:"kind"`
    run  GroupRunner
}

func NewGroup(id, name, kind string, run GroupRunner) *Group
```

The runner executes the selected members once in the framework's own order. Its returned slots correspond to the input members. A nil or missing slot means the runner produced no report for that member. JSON decoding supplies metadata for the parent. The child gets the runnable function from its own registration.

**Process roles.** A process plays one of two roles. The public `ExtensionTestSpecs.Run(ctx, w, maxConcurrent, opts...)` signature stays in place.

| Role | Invocation | Dispatch |
|---|---|---|
| Controller | `run-suite`, ordinary `run-test`, public `Run` | Plan the selection into units. Spawn every multi-member unit, even when it is the whole selection. A selection of one spec calls `spec.Run` locally. Singleton units in a larger selection use `RunParallel`, or `Run` when it is nil. |
| Group child | `run-test --require-group` | `RunGroup` validates the request and calls the local group runner once. A validation error ends the invocation. |

There is no third path that runs several members of one group in-process from a plain `run-test`: the controller dispatches them to a group child like any other unit.

The OTE group spawn helper re-executes the current binary with the selected component, names, `--timeout` and JSONL output. It sets `SpawnedChildEnv` to suppress a second round of spawn hooks. The public Ginkgo single-test spawn functions still wrap the process code in `extensiontests`.

**Lifecycle within an OTE invocation.** Keep the order in an ordinary function. OTE hooks registered in the parent and in the re-executed child have their usual per-process scope. Ginkgo's `BeforeAll` and `AfterAll` for the group run in the child.

1. Validate the selection, group registration, scheduler options and individual pool demands. Construct the live scheduler before running any OTE `BeforeAll` hook.
2. Run OTE `BeforeAll`. For each dispatched unit, run eligible `BeforeSpawn` hooks in registration order before that member's `BeforeEach`. Preserve the singleton fallback and the suppression of spawn hooks in marked children. Each `BeforeEach` sees the updated timeout and a snapshot of the member's environment.
3. For a group, run all members' `BeforeEach` hooks before invoking the runner. On the spawn path, merge member environments and sum effective timeouts **after** spawn overrides. Use each member's override, suite default or the existing 90-minute spawn default. A conflicting value for one environment key produces a failure for every member with the key and member names in the diagnostic. The parent enforces the group timeout even if the in-process runner ignores context cancellation.
4. Match group results to requested members. A missing result becomes a failure; missing timestamps are filled and unknown outcomes normalized. Each member's `AfterEach` hooks then run; the result is published under the registered name and lifecycle, and failures are counted on the result **as published**, so a group child's exit status always agrees with the records its parent decodes. Ordinary singleton hooks keep OTE's existing behaviour (failures are counted before the hooks).
5. Run OTE `AfterAll` after the workers finish, including a normal return after cancellation. A defer on the calling goroutine can cover its own return paths. An unrecovered panic on a worker or a killed process can prevent cleanup.

**Scheduler compatibility.** Standalone `NewScheduler(specs, opts...)` continues to hand out one original spec pointer at a time. Preserve duplicate-pointer rejection, pool validation, snapshots and completion against the original reservation. `WithSchedulerAccessor` supplied to `Run` must observe the scheduler actually dispatching that run. In a grouped run, queue length and active count are measured in units, and the front name and pool demand describe the whole unit. For the accessor's legacy get/complete pair, the first selected spec pointer identifies the whole reservation. Consumers monitoring a run read `GetSnapshot()`. The workers that drive the run use the unit interface to execute all its members. A live snapshot test during a blocked dispatch covers this adapter.

### 9.7 Ginkgo fork

The adapter selects members in definition order, calls `Suite.RunSpecGroup` once and fills result slots in request order. Each report matches one member by full Ginkgo text and the location of its `It`. The fork exposes `TestSpec.LeafNodeLocation()` and appends annotations to that same node. Teardown nodes may follow the `It` in the node slice. Registered wire names may differ from Ginkgo text.

The fork initializes its suite deadline from the configuration supplied to this run, including on a fresh suite. A dispatched group passes its remaining context deadline into Ginkgo. This lets interruptible specs and cleanup participate in the child timeout. OTE allows two minutes beyond the child's budget before interrupting a stuck runner. Origin enforces the budget from process launch. A member interrupted by the deadline fails, and Ginkgo skips the members after it as after any ordered failure.

**One lifecycle per group.** Ginkgo skips the members after a failure. If an informing member failed, a blocking member after it would be skipped and the blocking test would silently not run. So a group must have one lifecycle: the adapter rejects mixed lifecycles at listing time (put the lifecycle label on the group container), and `RequireGroup` rejects them for every group kind. With uniform lifecycles, every skip after a failure is covered by that failure.

**Suite-level failures.** Ginkgo doesn't attribute some failures to a member: a timeout or interrupt between specs, or a failing suite node such as `ReportAfterSuite`. When the suite failed but no member reports a failure, the adapter fails every requested member with the suite's reason. Otherwise the member failure already fails the group.

The opt-in remains at OTE discovery (`MarkedOrderedGroup`). Any upstream adapter must supply the same leaf identity, ordering, timeout and reporting behavior.

### 9.8 origin on the framework

- **Plan and place.** After suite filtering, group by binary and listing-local ID. Warn whenever filtering reduces a listed group, including to a single surviving member. Warn when selected members disagree on scheduling tags. Shuffle and shard whole units. Apply the existing first-matching bucket rule to member names, including the `[Early]` and `[Late]` exemption from sharding. Keep bucket-specific parallelism and the serial-last barrier within each bucket. A unit with any `[Serial]` member runs in the serial phase.
- **Dedicated nodes.** Outside the dedicated NodeResource path, the label alone permits ordinary grouped execution. In `nodes/isolated`, if a selected member would require the dedicated pool as a singleton, reject its multi-member unit at planning time with the suite, group and member names. Apply the existing early/late precedence to each member independently. A pool-labelled member with its own `[Early]` or `[Late]` tag runs in that bucket. A peer's tag cannot exempt a dedicated member. A singleton still uses its existing placement. The dedicated runner provisions the pool and its scheduler can fail a test while acquiring nodes. Keep that runner separate until those outcomes have an explicit interface.
- **Dispatch and timeout.** Invoke the binary that listed the members. Sum each member's `[Timeout:…]` override or effective CLI/suite default and pass that budget to the group child. Origin also enforces the deadline and caller cancellation in the parent. It sends SIGINT, then SIGABRT after one minute, then kills a child still running after a further minute.
- **Progress and fail-fast.** Announce a singleton and record its start before launch. Announce a group once before launch. After child exit, `TestBinary.RunTestSpecs` attaches binary source metadata to the correlated records. `RunUnit` publishes each member, records monitor start/finish events with that member's timestamps and invokes the existing fail-fast callback. Finalization at exit lets the parent detect duplicates, missing records and an inconsistent exit before acting on a pass. Other workers may continue while that child is alive.
- **Report and repeat.** Keep each planned occurrence and its own member state through retries, including `--count` copies. Progress totals, dry-run output, JUnit and extension result files remain per test.`TestBinary.RunTestSpecs` returns one result slot per member in member order, so results are applied by position.

### 9.9 Retries at the unit level

The first release retries eligible singleton occurrences through origin's existing strategy. Each original scheduled occurrence owns its retry history, rollup, flaky count and statistics row. Repeated names across binaries or `--count` copies keep independent histories. A genuine precondition skip replaces only its original failed occurrence. Cancellation before the strategy finishes leaves the original failure unresolved. A member dispatched with others is ineligible for an individual retry, including when an eligible singleton shares its name.

When group retries are introduced, rerun the **original selected unit** in a fresh process, starting at its first selected member. Keep a per-occurrence history for every member on every attempt. This preserves partial selections and keeps separate `--count` repetitions distinct. Origin still owns suite-wide retry budgets, per-member eligibility, the allowlist and JUnit outcomes.

For example, suppose A passes and B fails on the first attempt. On retry A fails, so Ginkgo skips B. Recording only B's second result would let today's `RetryOnceStrategy.DecideOutcome` classify B as skipped and remove its original blocking failure. Record A's new failure and keep B's unresolved failure when its retry was skipped because of a predecessor. Ship group retries only once the policy distinguishes that skip from a genuine precondition skip and tests cover both. The existing allowlist applies to every failed blocking member considered for another attempt.

### 9.10 Compatibility

OTE's published spec fields, `Run` and `RunParallel` callbacks, hooks, writers, scheduler API and existing CLI invocations keep their contracts for ordinary tests. The additive group contract is the optional listing field and the group-validation flag. A newly built extension can introduce another group kind by providing a local runner and the same per-name result contract. Two behaviour changes reach ordinary callers: failures of a group member are counted after its `AfterEach` hooks, and a group with mixed lifecycles fails at listing.

### 9.11 What changes compared to `main`, and rollout

Each branch is a series of commits. The commits before the feature are independent and can become their own PRs.

| Repository | Before the feature | Feature and follow-ups |
|---|---|---|
| fork `ordered-group` | Base repair of upstream tests (`92bc612`); Go directive of the version-mismatch fixture | `OrderedGroup()`, `TestSpec.OrderedContainer`/`LeafNodeLocation`, `Suite.RunSpecGroup`, fresh-suite deadline; test simplification |
| OTE `ordered-group-support` | Pure move of the spawn helpers into `extensiontests`; single-test spawn hardening (component re-exec, fail pass+nonzero exit, ms durations); Ginkgo fork and Go 1.25 bump | Groups, `pkg/execution`, controller/child roles, `DecodeGroupResults`; then: two process roles, one lifecycle per group, shared pool validation, decoder split into rules |
| origin `ordered-group-origin` | Retries tracked per scheduled occurrence; child process hardening (cancellation, kill escalation, fail pass+nonzero exit); OTE and fork bump | Unit planning, placement, dispatch, per-member reporting; then: positional results, test-only scheduler adapter, test cleanup; this document |

Rollout:
1. Publish the fork changes and run its internal integration suite.
2. Pin the published fork in OTE and regenerate its vendor tree. OTE's subprocess acceptance suite covers a group-only suite, a mixed suite, shared PID and hooks, reversed selection, invalid groups, component selection, deadline expiry and child exit.
3. Pin the published fork and OTE revisions in origin and regenerate its vendor tree. The cluster-free `TestOrderedGroupExtension` builds a real extension and exercises discovery, planning, execution, per-member monitor events, partial output, failure scenarios and repeated retries. Origin's planner tests cover filtering, sharding, bucket precedence, serial placement and dedicated-node restrictions.
4. Run the separate pilot conversion in cluster CI and inspect its per-member JUnit and monitor output before broadening discovery. Group retries remain a follow-up under §9.9.

---

## Appendix: implementation status

| Repository | Branch | Section 9 implementation |
|---|---|---|
| `onsi-ginkgo` | `ordered-group` | Decorator, discovery, leaf identity, grouped execution and deadline handling. Fork-specific discovery tests live in `internal/ordered_group_patch_test.go`. |
| `openshift-tests-extension` | `ordered-group-support` | Shared unit scheduler, controller and group-child roles, one lifecycle per group, component-aware re-exec and shared JSONL decoder. |
| `origin` | `ordered-group-origin` | Whole-unit planning, placement and dispatch, per-member monitoring and per-occurrence retry accounting. |

OTE and origin both pin Ginkgo commit `55a299394bcb` from `tchap/onsi-ginkgo`. Origin also pins OTE commit `01dcad272226` from `tchap/openshift-tests-extension`. Those pins predate the simplification commits; re-pin both after pushing the current branches. Origin's tests pass against the current local OTE and fork checkouts. Two pilot members passed on a live cluster. [Live authentication proxy pilot](#live-authentication-proxy-pilot)

OTE's local `main` baseline (`8782e72`) already contains `BeforeSpawn` and its environment overrides, dispatch-time reservation snapshots, `JUNIT_SUITE_NAME_PREFIX` and unknown-result handling. Those changes also appear when origin updates its vendor tree. The fork's version-mismatch test fixture requires Go 1.23.0 through its existing `golang.org/x/net v0.38.0` dependency.

### Open questions

- The preparatory commits are split out (§9.11). Which of them should become separate PRs, and which immutable fork and OTE revisions will the release PRs pin?
- Which cluster CI job will run the pilot and verify the member JUnit entries, shared setup and monitor intervals?
- Does CI need live member progress or fail-fast while a group is still running? That would require a streaming protocol that distinguishes provisional events from final records and defines how to handle child exit after a provisional pass.
- Before enabling group retries, how should the retry and JUnit formats distinguish an ordered predecessor skip from a genuine precondition skip across attempts? Keep the original selected unit and its per-occurrence history when evaluating that change.
