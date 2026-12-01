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
9. [Appendix: changes needed on the current branches](#appendix-changes-needed-on-the-current-branches)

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
- **The only path v1 needs is origin's `run-test -n a -n b`.** origin doesn't use OTE's own scheduler (`run-suite`). Making it group-aware comes later.

### v1 scope

In v1:
- the `g.OrderedGroup()` decorator (opt-in only);
- group info in the fork and in `list` output;
- OTE runs a whole group in-process when `run-test` is given exactly the members of one group;
- origin schedules, shards and runs each group as one unit and reports per-test results.

Not in v1 (see [Next steps](#8-next-steps-after-v1)):
- OTE `run-suite` grouping. Standalone extension suites keep running one `It` per process, as today.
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

origin and the extension binaries share no Go code at run time. They talk only through the CLI and JSON contract defined by OTE. The steps this design adds are marked.

```
openshift-tests run openshift/conformance/parallel                  (parent process, origin)
│
├─ ExtractAllTestBinaries: pull the *-tests-ext.gz binaries out of the release payload images.
│  The list is extensionBinaries in pkg/test/extensions/binary.go; its first entry is
│  os.Args[0], meaning openshift-tests itself, for origin's own tests.
│
├─ for each binary:  <binary> info            → component, suites
│                    <binary> list -o jsonl   → one ExtensionTestSpec per line
│                                               (name, labels, lifecycle, resources, ...;
│                                                with this design also orderedGroup)
│
├─ filter by suite → [collapse ordered groups] → shuffle → shard → bucket (early/late/serial/...)
│
├─ queue: for each test (or group unit), in parallel up to --max-parallel-tests:
│     <binary> run-test -n <name> [-n <name> ...] -o jsonl                 (child process)
│     │
│     │  inside the child (OTE + fork):
│     │    list specs again (BuildExtensionTestSpecsFromOpenShiftGinkgoSuite → fork WalkTests)
│     │    select the requested names
│     │    ExtensionTestSpecs.Run
│     │      ├─ one spec                    → spec.Run       → fork Suite.RunSpec
│     │      └─ all members of one group    → spec.RunGroup  → fork Suite.RunSpecGroup   (new)
│     │    print one ExtensionTestResult per test as JSONL
│     ▼
│  parse results → per-test state, monitor intervals, progress output
│
├─ retries (performRetries), [expand groups back to members before results are processed]
└─ JUnit, summaries, retry statistics
```

### Constraints that follow

- **Each child process builds its own listing.** The child never receives group IDs, only test names. So a group ID only has to be consistent within one listing (see [Group ID](#group-id)).
- **OTE has its own runner, `run-suite`,** which components use to run their suites standalone, outside origin. origin doesn't use it, and v1 leaves it unchanged.
- **Old and new binaries mix in one payload, and that has to work.** A binary built with an older OTE has no `orderedGroup` field in its `list` output, so origin treats every test from it as an ordinary test, as today. Going the other way, an older origin ignores the unknown field, sends one name per child, and the binary runs it through the unchanged single-spec path. Neither direction breaks.
- **Building a binary requires matching OTE and fork versions.** A component that bumps OTE must bump its fork `replace` line at the same time, otherwise it fails to compile (new fork API such as `RunSpecGroup` and `OrderedContainer`).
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

### Overview

| Part | Repository | Files |
|---|---|---|
| `OrderedGroup()` decorator | fork | `decorator_dsl_patch.go` |
| `TestSpec.OrderedContainer()`, `OrderedContainerInfo` | fork | `types/types_patch.go`, `internal/spec_patch.go` |
| `Suite.RunSpecGroup` | fork | `internal/suite_patch.go` |
| `orderedGroup` field in `list` output, `RunGroup` hook | OTE | `pkg/extension/extensiontests/types.go` |
| Setting `OrderedGroup`/`RunGroup`, placement check, report matching | OTE | `pkg/ginkgo/util.go` |
| Running a whole group in-process in the child | OTE | `pkg/extension/extensiontests/spec.go` (`ExtensionTestSpecs.Run`) |
| Collapsing groups into units and expanding them back | origin | `pkg/test/ginkgo/test_suite.go`, wiring in `cmd_runsuite.go` |
| Running a unit in one child, per-member results | origin | `pkg/test/ginkgo/test_runner.go`, `queue.go` |
| Excluding group members from retries | origin | `pkg/test/ginkgo/cmd_runsuite.go` (`performRetries`) |
| Pilot tests | origin | `test/extended/...` |

The work is three PRs, merged in order: Ginkgo fork (5.1), then OTE (5.2), then origin (5.3). A fourth PR converts pilot tests (5.4).

During development, the `replace` lines in origin and OTE point at personal forks of the fork and OTE. Before merging, they must point at the merged `openshift/onsi-ginkgo` and `openshift-eng/openshift-tests-extension` commits.

### 5.1 Ginkgo fork (`openshift/onsi-ginkgo`)

All changes go into patch files. `node.go`, `suite.go` and `errors.go` are not touched.

#### The `OrderedGroup()` decorator (`decorator_dsl_patch.go`, new)

Ginkgo already accepts a slice of decorators and flattens it (see [Nodes, decorators and the tree](#nodes-decorators-and-the-tree)). So the decorator is a function that returns a decorator slice:

```go
// OrderedGroupLabel marks the outermost Ordered container of a group.
const OrderedGroupLabel = "OrderedGroup"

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
- Nothing else is needed: `runSpecs` already groups the specs by Ordered container (`OrderSpecs`), keeps their definition order (also with `RandomizeAllSpecs`), and runs each group through one `newGroup(...).run(...)`. So `runOnceTracker` is shared, and after a failure the remaining specs are skipped.
- `GetSuite()` already exposes the suite, so no new DSL export is needed.

#### Unit tests

- `OrderedGroup()` implies `Ordered` and adds the label. It is rejected on an `It`.
- Each call returns a new slice: changing the result of one call does not affect the next.
- Passing `OrderedGroup` without calling it fails tree construction with `InvalidBodyTypeForContainer`.
- `OrderedContainer()`: returns ok/ID/Text with `MarkedOrderedGroup` true for `OrderedGroup` and false for plain `Ordered`. Returns false outside Ordered containers. Returns `MarkedOrderedGroup` false when the label is only on a nested container.
- Two groups declared from the same helper get different IDs.
- `RunSpecGroup` over three specs with counters in `BeforeAll`/`AfterAll` gives 1/1. A failing middle spec makes the later specs skipped.
- `RunSpecGroup` with the members passed in reverse order still runs them in definition order.

These live in `internal/internal_integration/ordered_group_test.go`.

### 5.2 openshift-tests-extension

v1 only adds what origin's child process needs. `run-suite` is unchanged.

#### Types (`pkg/extension/extensiontests/types.go`)

- Add `OrderedGroup *OrderedGroup \`json:"orderedGroup,omitempty"\`` to `ExtensionTestSpec`, with `type OrderedGroup struct { ID, Name string }`. It shows up in `list -o jsonl`. `ID` is opaque and unique only within one listing of one binary (see [Group ID](#group-id)).
- Add a hook, `RunGroup func(ctx context.Context, names []string) []*ExtensionTestResult \`json:"-"\``. It runs the named members of one group in-process, in a single Ginkgo run.

#### Ginkgo adapter (`pkg/ginkgo/util.go`, `BuildExtensionTestSpecsFromOpenShiftGinkgoSuite`)

- Extract the `SpecReport` → `ExtensionTestResult` switch from `Run` into `specReportToResult(result, report)`.
- In `WalkTests`, for each spec:
  - **Validate placement.** If `spec.Labels()` contains `OrderedGroupLabel` but `OrderedContainer()` does not report `MarkedOrderedGroup`, the decorator sits on a nested container or on a non-Ordered node. Return an error, so the binary's `list` fails.
  - If `OrderedContainer()` reports `MarkedOrderedGroup`:
    - set `OrderedGroup{ID: strconv.FormatUint(info.ID, 10), Name: info.Text}`;
    - set `RunGroup` to a closure that:
      1. resolves the names to specs through a `name → spec` map, built when it's called (names may have been changed after listing);
      2. takes the same `enforceSerialExecutionForGinkgo` lock and calls `configureGinkgo()`;
      3. calls `GetSuite().RunSpecGroup(specs...)`;
      4. matches each `SpecReport` to its member by `LeafNodeLocation` and full text (text alone breaks when two members have the same text), converts it with `specReportToResult`, and keeps the report's start and end times.
- `Run` and `RunParallel` stay as they are.

#### Running a group in the child (`pkg/extension/extensiontests/spec.go`, `ExtensionTestSpecs.Run`)

This is the code origin's `run-test -n a -n b` child reaches. One new branch goes before the existing code:
- If there is more than one spec, they all share one non-empty `OrderedGroup.ID`, and `RunGroup != nil`, then:
  - run each member's `BeforeEach` hooks;
  - call `RunGroup(ctx, names)` once;
  - for each member, in order: report a missing result as failed, then do what the normal path does: `finalizeResult` (lifecycle, timing, result normalisation), failure counters, `AfterEach` hooks, set `res.Name`, write it through `ResultWriter`.
  - Extract that per-result handling from the existing loop into a helper, so both paths share it.
- Everything else goes through the unchanged path. In particular, a group with one requested member runs exactly like today, and `run-suite` spawns one child per spec as today.

The child gets `--timeout` set to the whole group's timeout (see 5.3).

#### Unit tests

- `Run` with all members of one fake group calls `RunGroup` once with the names in order, writes one result per member, and fails missing ones.
- Mixed or multi-group invocations and single specs take the existing path.
- Adapter: a misplaced `OrderedGroup` label makes listing fail. `OrderedGroup` is set only for opted-in containers.

### 5.3 origin

Vendor-bump the fork (`go.mod` replace at line 443) and OTE, then run `go mod tidy && go mod vendor`. Origin's `extensions.ExtensionTestSpec` embeds the OTE type, so `OrderedGroup` arrives via `ListTests` for free.

The idea: right after filtering, each group is collapsed into a single **group unit**, a `testCase` that the scheduler handles like any other test. The unit runs in one child. Just before results are processed, units are expanded back into their members, so everything downstream sees individual tests.

#### Group unit (`pkg/test/ginkgo/test_suite.go`)

- Add `members []*testCase` to `testCase`. A testCase with members is a group unit. The members hold the per-test results.
- Add `units()`: returns `members` for a group unit and `[]*testCase{t}` otherwise. The runner works on `units()` and so needs no separate group path.
- Add `collapseOrderedGroups(tests []*testCase) []*testCase`, keyed by `binary + OrderedGroup.ID`. The unit takes the place of its first member.
  - `name` is the group `Name`, followed by the union of all `[...]` tags in the member names (`[Serial]`, `[Early]`, `[Late]`, `[sig-*]`, `[Suite:*]`, `[Disruptive]`). That way name-based bucketing (`cmd_runsuite.go:581-660`) and `isSerialTest` (`queue.go:304`) work unchanged.
  - Log a warning when members disagree on scheduling tags (`[Serial]`, `[Early]`, `[Late]`, `[Disruptive]`). In particular `[Early]` and `[Late]` in one group makes the bucket depend on the order of the checks. Rule for test authors: put scheduling tags on the group container.
  - `spec` is a copy of the first member's spec with the members' `Resources.Isolation` (conflicts, taints, tolerations) merged, so `queue.go` honours the union.
  - `binary` is shared by all members.
  - If a group contains NodeResource tests, log a warning and do not collapse it. Nothing does this today.
  - If some members of a group were filtered out (suite selection, `--run`), collapse the rest and log a warning. The remaining members run without the earlier steps. That is no worse than today, but it should be visible.
- Add `expandOrderedGroups(tests)`, which replaces each unit with its members, and `countTests(tests)`, which counts members.
- Make `copyTests` deep-copy `members`.
- `k8sTestNames` lookups use the first member's name.

#### Wiring (`pkg/test/ginkgo/cmd_runsuite.go`)

- Call `tests = collapseOrderedGroups(tests)` right after `extensionTestSpecsToOriginTestCases` (around line 409): after filtering, **before** shuffling and sharding. The hash sharder (`sharder.go`) then hashes the unit's name, which keeps the group in one shard.
- `--dry-run` prints `expandOrderedGroups(tests)`.
- Call `tests = expandOrderedGroups(tests)` right after the last bucket (before "calculate the effective test set", around line 799). Summaries, JUnit (`junit.go`) and extension results then see the individual tests.
- The `len(tests) == 1 && count == 1` include-success check uses `countTests`.

#### Running a unit (`pkg/test/ginkgo/test_runner.go`)

One path for single tests and groups, using `units()`:
- `RunTestInNewProcess` returns one `*testRunResult` per unit:
  - the skipped and missing-binary handling is applied to every unit;
  - it calls `test.binary.RunTests(ctx, timeout, env, unitNames...)`. `binary.go:491` already supports several names;
  - it maps results to units by name with `applyExtensionResult` (the existing switch, extracted). A unit without a result is failed with "no result from external binary";
  - the timeout is `effectiveTimeout(test)`: the test's own timeout, or for a group the sum of the members' effective timeouts.
- `RunOneTest`:
  - for a group, logs one `started: <group name> (N tests)` line up front, so the log isn't silent for the whole run of a long group;
  - runs the process, then for each unit and its result: records the monitor "started" and "finished" intervals at the result's start and end times, writes the progress and log lines, and calls `mutateTestCaseWithResults`;
  - for a group, marks the unit itself failed if any member failed, so `maybeAbortOnFailureFn` behaves.
- `newTestSuiteProgress` uses `countTests`.
- `commandString` lists all unit names.

#### Retries (`performRetries`, around `cmd_runsuite.go:1036`)

- Do not retry failed members of an ordered group. Exclude them the same way NodeResource tests are excluded (lines 1041–1046), and log why.
- Put the exclusion in one helper, `isOrderedGroupMember(t)`, with a TODO pointing at [Next steps](#8-next-steps-after-v1).

#### Unit tests (table-driven, in `pkg/test/ginkgo/`)

- Collapse and expand:
  - name/tag union and the conflicting-tag warning;
  - isolation merge;
  - partial groups;
  - groups from different binaries with the same ID kept separate;
  - NodeResource fallback.
- Sharding keeps all members of a group together.
- `RunTestInNewProcess`: a single test still works. A group spreads several results to its members, and a missing result becomes a failure. The group timeout is the sum.
- `RunOneTest` for a group: per-member state, and the unit is failed when a member fails.
- The retry exclusion.

### 5.4 Pilot conversion (separate PR)

Convert one small test from `g.Ordered` to `g.OrderedGroup()`, for example `test/extended/node/gomaxprocs.go`, and remove its "runs once per It" workaround comment. Add an example in `test/extended/operators/example.go`.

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
   **Not** guaranteed: the same ID in another process. Nothing may depend on that. To check, search OTE and origin for every use of `OrderedGroup.ID`. Each one must work on a single listing: origin's `collapseOrderedGroups` (keyed by binary too) and the OTE `Run` branch.

5. **The child runs exactly the requested members, in one Ginkgo run.**
   Why: origin passes member names. OTE resolves them against its own listing, and the new `Run` branch calls `RunGroup` once. `RunGroup` calls `RunSpecGroup` once.
   Check: the OTE unit test that `RunGroup` is called once. Manually: `run-test -n a -n b` shows one "Running Suite" header and `BeforeAll` output once.

6. **Every member gets exactly one result.**
   Why: OTE matches reports by `LeafNodeLocation` and full text. Members without a report are failed by OTE, and members without a result are failed again by origin.
   Check: the unit tests for missing results in OTE and origin.

7. **The group lands in one shard and one bucket, and runs in one process.**
   Why: `collapseOrderedGroups` runs before shuffling, sharding and bucketing. After that, the unit is a single `testCase`.
   Check: the origin sharding unit test. In a real run, there is one `run-test` child command line listing all member names.

8. **The group gets enough time.**
   Why: the timeout is the sum of the members' timeouts. It is passed to the child as `--timeout`.
   Check: the origin `RunTestInNewProcess` timeout test.

9. **Nothing changes for tests that don't opt in.**
   Why: OTE sets `OrderedGroup` only for containers with `MarkedOrderedGroup` set, and every other code path checks `OrderedGroup`/`members` first.
   Check: diff `list -o jsonl` output before and after, apart from the new field. Plain `g.Ordered` specs still run as one child each.

### Known limits (by design in v1)

- If filtering removes the first members of a group, the remaining members run without the state those members would have set up. This is logged. It matches today's behaviour.
- `[Early]`/`[Late]`/`[Serial]` tags that differ between members are merged into the unit name. A warning is logged. Put these tags on the container.
- A failed member is not retried, and neither are the members skipped after it.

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
2. **OTE `run-suite` grouping**, for extension binaries that run their own suites.
   - Partition specs by `OrderedGroup.ID` into units. A unit counts as one against `--max-concurrency`.
   - Add a `RunGroupParallel` hook. `extensiontests` cannot import `pkg/ginkgo`, so spawning goes through a hook, backed by a multi-name `SpawnProcessToRunTests` in `parallel.go`.
   - Merge the members' `BeforeSpawn` env and timeouts.
   - Export the isolation, resource-pool and timeout merging as helpers, and switch origin's `collapseOrderedGroups` to them, so the merge logic exists once.
3. **Group all `Ordered` containers.**
   - Add an OTE option such as `ext.GroupAllOrderedContainers()` to `BuildExtensionTestSpecsFromOpenShiftGinkgoSuite`. With it, OTE sets `OrderedGroup` for every spec where `OrderedContainer()` is ok, not only where `MarkedOrderedGroup` is set. No fork change is needed.
   - First check the ~20 files that use `g.Ordered` today, for tests that rely on per-It `BeforeAll`, `[Serial]`/`[Early]`/`[Late]` on single `It`s, or per-It timeouts.
   - Enable the option **per binary**, starting with origin. `k8s-tests-ext` runs vendored upstream e2e tests that use `Ordered` and should only flip after its own review.
4. **Deprecate `g.OrderedGroup()`.**
   - Change it to `// Deprecated: use Ordered.` with `func OrderedGroup() []any { return []any{Ordered} }`. Existing code keeps compiling, and staticcheck (SA1019) flags every call.
   - Migrating is a search and replace: `g.OrderedGroup()` becomes `g.Ordered`.
   - Nesting it then becomes legal, because Ginkgo allows nested `Ordered`. That is a relaxation, so it is compatible.
   - Drop the placement check in the OTE adapter, and remove the decorator once no binary uses it.

The `orderedGroup` field in `list` output keeps its name and meaning through all of these steps.

---

## Appendix: changes needed on the current branches

The existing branches implement an earlier draft. To match this design:

- **Fork:**
  - Replace `orderedGroupType`, the `Node.MarkedOrderedGroup` field, the `NewNode` case, the `PushNode` check and `InvalidOrderedGroupDecoration` with the `OrderedGroup()` function in `decorator_dsl_patch.go`.
  - Rename `TestSpec.OrderedGroup()` to `TestSpec.OrderedContainer()`, return info for all Ordered containers, and add `OrderedContainerInfo.MarkedOrderedGroup`.
- **OTE:**
  - Remove `partitionIntoUnits`, `syntheticGroupSpec`, `runBeforeSpawnForGroup`, `RunGroupParallel`, `SpawnProcessToRunTests`, `newTestResultsFromOutput`, the `runChildProcess` refactor and the "no group-aware runner" fallback. Keep them on a branch for next step 2.
  - Add the single-group branch in `Run`, the placement check, `FormatUint` for the ID, report matching by location, and the `name → spec` map in `RunGroup`.
  - Fix the stale "code location" comment on `OrderedGroup.ID`.
- **origin:**
  - Merge `RunOrderedGroupInNewProcess` into `RunTestInNewProcess`, and `runOneOrderedGroup` into `RunOneTest`, using `units()`.
  - Add the up-front "started" line for groups, and the conflicting-tag and partial-group warnings.
  - Drop the `members` copy from `Retry()` until group retries land.
