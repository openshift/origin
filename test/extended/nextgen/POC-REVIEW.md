# Next Generation Test Suites — Proof of Concept (reviewer guide)

This change is a small, working proof of concept for the
[Introduce Next Generation Test Suites](https://github.com/openshift/enhancements/pull/2080)
enhancement. The goal is narrow: show that the enhancement's main idea can be
turned into real, compiling, testable code in `openshift-tests`, and point out
the one place where the enhancement's wording needed a correction once it hit
real Ginkgo.

Read this top to bottom and you will know exactly what is real, what is a stub,
and what is faked only so the demo can print something useful.

---

## 1. The idea in one paragraph

Today a test's suite is decided by matching a `[Suite:...]` string that gets
appended to the test name. The enhancement replaces that with **labels**: a test
says which suite it belongs to with a decorator, that decorator attaches a
`suite:<name>` label, and each suite is registered once with a rule that selects
"every test carrying my label". Tests move through a lifecycle —
`candidate → active → stable` (plus a pinned `minimal`) — and a scheduled agent
promotes them based on **Sippy** pass-rate and runtime data.

---

## 2. One-to-one mapping: enhancement → code

| Enhancement says | This PoC does | File |
| --- | --- | --- |
| `ote.Suites(names...)` decorator on a test | `suitelabel.Suites(names...)` returning Ginkgo labels | `pkg/test/extensions/suitelabel/suitelabel.go` |
| decorator emits a reserved `suite:<name>` label | `suitelabel.Label(name)` builds the label; it flows into the spec's label set exactly like the existing `Informing()`/`Blocking()` decorators | same |
| each suite registered with a rule selecting its members | `suitelabel.Qualifier(name)` produces the CEL `"<label>" in labels`, used in the suite's `Qualifiers` | `pkg/testsuites/standard_suites.go` |
| ordered lifecycle suites `minimal / candidate / active / stable`, shardable | five suites registered: `minimal`, `candidate-01`, `active-01`, `active-02`, `stable-01` | same |
| a scheduled agent promotes tests on Sippy thresholds | `DecidePromotion()` applies the thresholds; `WithinShardTolerance()` is the ~10% shard-balance check | `test/extended/nextgen/sippy_stub.go` |
| promotion is driven by Sippy pass rate / runtime / sample size | `SippyTestStats` + a `SippyClient` interface | same |
| "no CRDs, no API changes" | none added | — |

---

## 3. What is REAL vs STUBBED vs MOCKED-for-explanation

This is the important part for review. Three buckets:

### ✅ Real (production-shaped code that would ship)
- **`suitelabel.Suites()` / `Label()` / `Qualifier()`** — the decorator and the
  suite-selection rule. Same pattern as the framework's existing decorators.
- **The five registered suites** in `pkg/testsuites/standard_suites.go`. They are
  real `ginkgo.TestSuite` entries and are validated by the repo's own
  pre-existing `TestSuiteQualifiersValidCEL` test.
- **The label→suite selection path**. Proven with the real CEL filter in
  `pkg/testsuites/nextgen_suites_test.go`.
- **`DecidePromotion()` and `WithinShardTolerance()`** — the actual lifecycle
  rules. Pure functions, unit tested. These would run unchanged against real
  Sippy data.
- **The migrated live test** `test/extended/tbr_health/check.go` — a real product
  e2e test now declares membership through the decorator. Its body is untouched.

### 🟡 Stubbed (real interface, fake data behind it — replace to go live)
- **`stubSippyClient` in `test/extended/nextgen/sippy_stub.go`.** It implements
  the `SippyClient` interface with **hard-coded** pass rates, run counts and
  runtimes. This is the single seam between the demo and production: swap
  `newStubSippyClient()` for an HTTP client against the Sippy API
  (`sippy.dptools.openshift.org`) and nothing else changes. Every stubbed value
  is flagged with a `TODO`/comment in that file.

### 🎭 Mocked for explanation only (exists to make the demo legible, not to ship)
- **The three e2e specs in `test/extended/nextgen/lifecycle.go`.** They do **not**
  test the product and do **not** touch a cluster. Their only job is to *log* the
  mechanism and assert the decision logic against the stub data, so a reviewer can
  watch a candidate get promoted. In the real feature there is no such "narrator"
  test — promotion is done by the offline agent, not by a spec printing its own
  status.
- **The `agent action:` log line** ("rewrite decorator to ...") is illustrative.
  It describes what the promotion agent *would* do (edit the decorator / move the
  shard); the PoC does not actually rewrite source.
- **Shard numbers** (`-01`, `-02`) are chosen by hand here. Real shard assignment
  comes from Sippy runtime data via the balancing logic.

---

## 4. The one correction the PoC found (theory → practice)

The enhancement says the label is literally `suite:<name>`, e.g.
`suite:openshift/conformance/parallel/candidate-01`. Running it proved that
**Ginkgo rejects that** — labels may not contain `/` (nor `&|!,()`):

```
'suite:openshift/conformance/parallel/candidate-01' is an invalid label.
Labels cannot contain of the following characters: '&|!,()/'
```

Fix applied: the suite **name** keeps its slashes (human-facing), but the emitted
**label** encodes `/` as `.` in a single place (`suitelabel.Label`), and the
qualifier uses the same encoding so the two always match. The real upstream
`ote.Suites` will need the same sanitization — a concrete note for the
enhancement.

---

## 5. Test results

### 5a. Unit tests — the real mechanism and rules

```
### suitelabel decorator + CEL selection
=== RUN   TestSuitesEmitsLabels
=== RUN   TestSuitesEmitsLabels/no_suites
=== RUN   TestSuitesEmitsLabels/single_suite_encodes_path_separators
=== RUN   TestSuitesEmitsLabels/multiple_suites
--- PASS: TestSuitesEmitsLabels (0.00s)
=== RUN   TestQualifierSelectsLabeledSpecs
--- PASS: TestQualifierSelectsLabeledSpecs (0.00s)
ok  	github.com/openshift/origin/pkg/test/extensions/suitelabel	0.204s

### registered suites select by label (end to end)
=== RUN   TestNextGenLifecycleSuitesSelectByLabel
=== RUN   TestNextGenLifecycleSuitesSelectByLabel/openshift/conformance/parallel/minimal
=== RUN   TestNextGenLifecycleSuitesSelectByLabel/openshift/conformance/parallel/candidate-01
=== RUN   TestNextGenLifecycleSuitesSelectByLabel/openshift/conformance/parallel/active-01
=== RUN   TestNextGenLifecycleSuitesSelectByLabel/openshift/conformance/parallel/active-02
=== RUN   TestNextGenLifecycleSuitesSelectByLabel/openshift/conformance/parallel/stable-01
--- PASS: TestNextGenLifecycleSuitesSelectByLabel (0.00s)
    --- PASS: TestNextGenLifecycleSuitesSelectByLabel/openshift/conformance/parallel/minimal (0.00s)
    --- PASS: TestNextGenLifecycleSuitesSelectByLabel/openshift/conformance/parallel/candidate-01 (0.00s)
    --- PASS: TestNextGenLifecycleSuitesSelectByLabel/openshift/conformance/parallel/active-01 (0.00s)
    --- PASS: TestNextGenLifecycleSuitesSelectByLabel/openshift/conformance/parallel/active-02 (0.00s)
    --- PASS: TestNextGenLifecycleSuitesSelectByLabel/openshift/conformance/parallel/stable-01 (0.00s)
ok  	github.com/openshift/origin/pkg/testsuites	1.942s

### Sippy-fed promotion + shard-balance logic
=== RUN   TestDecidePromotion
=== RUN   TestDecidePromotion/candidate_above_active_bar_with_enough_runs_promotes_to_active
=== RUN   TestDecidePromotion/candidate_above_bar_but_too_few_runs_holds
=== RUN   TestDecidePromotion/candidate_below_active_bar_holds
=== RUN   TestDecidePromotion/active_above_stable_bar_promotes_to_stable
=== RUN   TestDecidePromotion/active_below_stable_bar_holds
=== RUN   TestDecidePromotion/minimal_is_pinned_and_never_promotes
--- PASS: TestDecidePromotion (0.00s)
    --- PASS: TestDecidePromotion/candidate_above_active_bar_with_enough_runs_promotes_to_active (0.00s)
    --- PASS: TestDecidePromotion/candidate_above_bar_but_too_few_runs_holds (0.00s)
    --- PASS: TestDecidePromotion/candidate_below_active_bar_holds (0.00s)
    --- PASS: TestDecidePromotion/active_above_stable_bar_promotes_to_stable (0.00s)
    --- PASS: TestDecidePromotion/active_below_stable_bar_holds (0.00s)
    --- PASS: TestDecidePromotion/minimal_is_pinned_and_never_promotes (0.00s)
=== RUN   TestWithinShardTolerance
=== RUN   TestWithinShardTolerance/exactly_on_mean
=== RUN   TestWithinShardTolerance/within_+10%
=== RUN   TestWithinShardTolerance/within_-10%
=== RUN   TestWithinShardTolerance/over_+10%
=== RUN   TestWithinShardTolerance/under_-10%
--- PASS: TestWithinShardTolerance (0.00s)
    --- PASS: TestWithinShardTolerance/exactly_on_mean (0.00s)
    --- PASS: TestWithinShardTolerance/within_+10% (0.00s)
    --- PASS: TestWithinShardTolerance/within_-10% (0.00s)
    --- PASS: TestWithinShardTolerance/over_+10% (0.00s)
    --- PASS: TestWithinShardTolerance/under_-10% (0.00s)
ok  	github.com/openshift/origin/test/extended/nextgen	0.325s
```

### 5b. End-to-end e2e spec log — the mechanism narrated

Captured by running the three `nextgen` Ginkgo specs. Note how each spec declares
its suite, emits the encoded label, is selected by the matching qualifier, reads
(stubbed) Sippy stats, and prints the promotion decision.

```
  STEP: resolving suite membership from the suitelabel.Suites(...) decorator @ 12/16/26 15:31:28.444
  [nextgen] test        : [sig-arch][OCPFeatureGate:NextGenTestSuites] candidate spec should report lifecycle data
  [nextgen] declared via : suitelabel.Suites("openshift/conformance/parallel/candidate-01")
  [nextgen] emits label  : "suite:openshift.conformance.parallel.candidate-01"
  [nextgen] selected by  : suite "openshift/conformance/parallel/candidate-01" qualifier -> "suite:openshift.conformance.parallel.candidate-01" in labels
  STEP: querying Sippy (stubbed) for this test's pass rate, sample size and runtime @ 12/16/26 15:31:28.444
  [nextgen] sippy stage  : candidate (shard openshift/conformance/parallel/candidate-01)
  [nextgen] sippy stats  : passRate=0.9910 runs=420 avgRuntime=32s
  STEP: applying the enhancement's promotion rules to the Sippy data @ 12/16/26 15:31:28.444
  [nextgen] DECISION     : PROMOTE candidate -> active (pass rate 99.10% >= 95.00% over 420 runs)
  [nextgen] agent action : rewrite decorator to suitelabel.Suites("openshift/conformance/parallel/active-NN")
  STEP: resolving suite membership from the suitelabel.Suites(...) decorator @ 12/16/26 15:31:28.444
  [nextgen] test        : [sig-arch][OCPFeatureGate:NextGenTestSuites] active spec (shard 02) should report lifecycle data
  [nextgen] declared via : suitelabel.Suites("openshift/conformance/parallel/active-02")
  [nextgen] emits label  : "suite:openshift.conformance.parallel.active-02"
  [nextgen] selected by  : suite "openshift/conformance/parallel/active-02" qualifier -> "suite:openshift.conformance.parallel.active-02" in labels
  STEP: querying Sippy (stubbed) for this test's pass rate, sample size and runtime @ 12/16/26 15:31:28.444
  [nextgen] sippy stage  : active (shard openshift/conformance/parallel/active-02)
  [nextgen] sippy stats  : passRate=0.9972 runs=1337 avgRuntime=1m28s
  STEP: applying the enhancement's promotion rules to the Sippy data @ 12/16/26 15:31:28.444
  [nextgen] DECISION     : PROMOTE active -> stable (pass rate 99.7200% >= 99.50% stable bar over 1337 runs)
  [nextgen] agent action : rewrite decorator to suitelabel.Suites("openshift/conformance/parallel/stable-NN")
  STEP: resolving suite membership from the suitelabel.Suites(...) decorator @ 12/16/26 15:31:28.444
  [nextgen] test        : [sig-arch][OCPFeatureGate:NextGenTestSuites] minimal spec should report lifecycle data
  [nextgen] declared via : suitelabel.Suites("openshift/conformance/parallel/minimal")
  [nextgen] emits label  : "suite:openshift.conformance.parallel.minimal"
  [nextgen] selected by  : suite "openshift/conformance/parallel/minimal" qualifier -> "suite:openshift.conformance.parallel.minimal" in labels
  STEP: querying Sippy (stubbed) for this test's pass rate, sample size and runtime @ 12/16/26 15:31:28.444
  [nextgen] sippy stage  : minimal (shard openshift/conformance/parallel/minimal)
  [nextgen] sippy stats  : passRate=0.9999 runs=9001 avgRuntime=4s
  STEP: applying the enhancement's promotion rules to the Sippy data @ 12/16/26 15:31:28.444
  [nextgen] DECISION     : HOLD at  (minimal is core GA functionality; pinned, never auto-promoted)
```

### 5c. Migration proof — a real product test now carries the label

Walking the real Ginkgo spec tree after migrating `tbr_health`:

```
spec:   [sig-devex] check registry.redhat.io is available and samples operator can import sample imagestreams run sample related validations [apigroup:config.openshift.io][apigroup:image.openshift.io]
labels: [suite:openshift.conformance.parallel.candidate-01]
```

---

## 6. Run it yourself

```bash
# real mechanism + rules (no cluster needed)
go test ./pkg/test/extensions/suitelabel/... ./pkg/testsuites/... ./test/extended/nextgen/...

# see the e2e specs narrate the lifecycle (temporary one-off harness):
#   add a TestXxx calling ginkgo.RunSpecs in the nextgen package, then
go test ./test/extended/nextgen/ -run <harness> -v -args -ginkgo.v
```

---

## 7. Files in this PoC

| File | Bucket | Purpose |
| --- | --- | --- |
| `pkg/test/extensions/suitelabel/suitelabel.go` | real | decorator + qualifier + label encoding |
| `pkg/test/extensions/suitelabel/suitelabel_test.go` | real | decorator / selection unit tests |
| `pkg/testsuites/standard_suites.go` | real | registers the five next-gen suites |
| `pkg/testsuites/nextgen_suites_test.go` | real | label→suite selection, end to end |
| `test/extended/nextgen/sippy_stub.go` | stub + real logic | `SippyClient` + stub data + promotion/shard rules |
| `test/extended/nextgen/sippy_stub_test.go` | real | unit tests for the rules |
| `test/extended/nextgen/lifecycle.go` | mocked-for-explanation | 3 narrator e2e specs |
| `test/extended/tbr_health/check.go` | real | migrated existing live e2e test |
| `test/extended/include.go` | real | registers the `nextgen` package into the binary |
