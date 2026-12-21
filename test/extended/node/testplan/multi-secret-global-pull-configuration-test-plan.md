**Plan Status:** In Review
**Feature:** [OCPSTRAT-3353](https://redhat.atlassian.net/browse/OCPSTRAT-3353) — Multi-Secret Global Pull Configuration: TP 5.2
**Implementation Epic:** [OCPNODE-4708](https://redhat.atlassian.net/browse/OCPNODE-4708)
**Testing Epic:** [OCPNODE-4927](https://redhat.atlassian.net/browse/OCPNODE-4927)
**Component:** Node
**Target release:** OCP 5.2 (Tech Preview)

# Test Plan: Multi-Secret Global Pull Configuration

**Test Plan Identifier:** `OCPSTRAT-3353-multi-secret-global-pull-test-plan`

---

## Table of Contents

1. [Test Plan Identifier](#1-test-plan-identifier)
2. [Introduction](#2-introduction)
3. [References](#3-references)
4. [Test Items](#4-test-items)
5. [Features to Be Tested](#5-features-to-be-tested)
6. [Features Not to Be Tested](#6-features-not-to-be-tested)
7. [Approach](#7-approach)
8. [Item Pass/Fail Criteria](#8-item-passfail-criteria)
9. [Suspension Criteria and Resumption Requirements](#9-suspension-criteria-and-resumption-requirements)
10. [Test Deliverables](#10-test-deliverables)
11. [Testing Tasks](#11-testing-tasks)
12. [Environmental Needs](#12-environmental-needs)
13. [Responsibilities](#13-responsibilities)
14. [Staffing and Training Needs](#14-staffing-and-training-needs)
15. [Schedule](#15-schedule)
16. [Risks and Contingencies](#16-risks-and-contingencies)
17. [Approvals](#17-approvals)
18. [Detailed Test Cases](#18-detailed-test-cases)

*OCP extensions (not part of IEEE 829):*

- [EXT-1. Feature Gates](#ext-1-feature-gates)
- [EXT-2. Existing Automated Coverage](#ext-2-existing-automated-coverage)
- [EXT-3. OCP Version Applicability Matrix](#ext-3-ocp-version-applicability-matrix)
- [EXT-4. Requirements Traceability](#ext-4-requirements-traceability)
- [EXT-5. Criteria Assessment and Ticket Gaps](#ext-5-criteria-assessment-and-ticket-gaps)
- [EXT-6. Appendix: Deferred and Blocked Scenarios](#ext-6-appendix-deferred-and-blocked-scenarios)
- [EXT-7. Abbreviations](#ext-7-abbreviations)

---

## 1. Test Plan Identifier

`OCPSTRAT-3353-multi-secret-global-pull-test-plan`, version 1.3, 2026-12-23.

This is a single plan covering all downstream repositories that carry feature code. The feature spans `openshift/api`, `openshift/kubernetes`, and `openshift/machine-config-operator`; per-repository test placement is given in [§7.2](#72-ci-placement-matrix) rather than in separate plans, because the three repositories deliver one user-visible behaviour and splitting the plan would fragment the traceability.

---

## 2. Introduction

### 2.1 Purpose

OpenShift stores all cluster-wide registry credentials in one Secret, `openshift-config/pull-secret`. Adding a registry today means downloading that Secret, base64-decoding it, splicing in a new entry by hand, and replacing the whole payload. A mistake can delete the installer-provided Red Hat credentials and break image pulls, builds, and image imports cluster-wide, and the workflow is hostile to GitOps.

This feature introduces a cluster-scoped CRD, `GlobalPullCredential` (`config.openshift.io/v1alpha1`), where each instance declares exactly one registry hostname with base64-encoded username and password. A controller inside MCO's `machine-config-controller` watches every instance plus the baseline `pull-secret`, merges the credentials, and writes the result to a controller-owned Secret `openshift-config/pull-secret-merged`. The baseline is never modified and always wins on hostname overlap. Consumers prefer the merged Secret while the `MultiSecretGlobalPullConfig` feature gate is enabled and fall back to `pull-secret` otherwise.

This plan defines what is tested, at which cost tier, where the test code lives, and the criteria for declaring the feature validated for Tech Preview.

### 2.2 Scope

**In scope:** admission-time validation of `GlobalPullCredential`; cross-instance hostname uniqueness; the merge algorithm and its precedence rules; the controller-owned merged Secret and its ownership semantics; status reporting; propagation of merged credentials to node runtime configuration and to the build path; feature-gate on/off behaviour; the documented migration procedure; credential isolation and RBAC; controller resilience.

**Out of scope:** see [§6](#6-features-not-to-be-tested).

### 2.3 Objectives

1. A credential declared through a `GlobalPullCredential` reaches the node and is usable for a real image pull, with no namespace-level `imagePullSecrets`.
2. The baseline `pull-secret` is never written by the controller, under any scenario.
3. Invalid and conflicting input is rejected before it reaches the controller, and a single bad instance cannot degrade the cluster's effective pull configuration.
4. The merged output is deterministic, and unchanged input causes no node churn.
5. With the gate off, the feature is inert and the pre-feature behaviour is bit-for-bit preserved.

---

## 3. References

| Artifact | Link | State at generation |
|---|---|---|
| Feature | [OCPSTRAT-3353](https://redhat.atlassian.net/browse/OCPSTRAT-3353) | In Progress |
| Implementation epic | [OCPNODE-4708](https://redhat.atlassian.net/browse/OCPNODE-4708) | In Progress |
| Testing epic | [OCPNODE-4927](https://redhat.atlassian.net/browse/OCPNODE-4927) | In Progress |
| GA follow-on | [OCPSTRAT-3944](https://redhat.atlassian.net/browse/OCPSTRAT-3944) | New |
| Related — HyperShift pull-secret propagation | [OCPSTRAT-3560](https://redhat.atlassian.net/browse/OCPSTRAT-3560) | New |
| Enhancement proposal | [openshift/enhancements#2116](https://github.com/openshift/enhancements/pull/2116) | Open, `lgtm`, status `provisional` |
| CRD + feature gate | [openshift/api#3126](https://github.com/openshift/api/pull/3126) | Open, `approved` + `do-not-merge/hold` |
| Generated clients | [openshift/client-go#412](https://github.com/openshift/client-go/pull/412) | Open |
| MCO merge controller + consumers | [openshift/machine-config-operator#6651](https://github.com/openshift/machine-config-operator/pull/6651) | Open, WIP |
| Hostname-uniqueness admission plugin | [openshift/kubernetes#2933](https://github.com/openshift/kubernetes/pull/2933) | Open, WIP |

**Implementation stories (OCPNODE-4708):** 4709 spike (In Progress), 4710 admission plugin (In Progress), 4711 cluster-image-registry-operator consumer (**To Do, no PR**), 4712 discovery + merge controller (Closed), 4713 node propagation (Closed), 4714 malformed payload handling (Closed), 4715 etcd encryption (**To Do, no PR**), 4716 automated tests (In Progress), 4717 reload/rollout across topologies (To Do), 4847 CRD + gate (In Progress), 4848 client-go (In Progress), 4925 MCO implementation (In Progress), 4938 must-gather redaction (**To Do, no PR**).

**Testing stories (OCPNODE-4927):** 4928 CI integration (To Do), 4929 test plan (In Progress), 4930 manual lifecycle validation (To Do), 4931 e2e automation (To Do).

---

## 4. Test Items

| Group | Item | Source |
|---|---|---|
| API | `GlobalPullCredential` CRD, `config.openshift.io/v1alpha1`, cluster-scoped, `+kubebuilder:subresource:status`, compatibility level 4 | api#3126 `config/v1alpha1/types_global_pull_credential.go` |
| API | Schema and CEL validation on `spec.hostname`, `spec.auth.username`, `spec.auth.password`, and the status condition list | api#3126 (same file) |
| API | `MultiSecretGlobalPullConfig` feature gate | api#3126 `features/features.go` |
| Admission | `config.openshift.io/ValidateGlobalPullCredential` — cross-instance hostname uniqueness | kubernetes#2933 `openshift-kube-apiserver/admission/customresourcevalidation/globalpullcredential/` |
| Controller | Merge loop registered in `machine-config-controller` | MCO#6651 `cmd/machine-config-controller/start.go`, `pkg/controller/global-pull-secret/global_pull_secret_controller.go` |
| Controller | Merge algorithm — precedence, canonical JSON, extra-field preservation | MCO#6651 `pkg/controller/global-pull-secret/merge.go` |
| Output | Secret `openshift-config/pull-secret-merged`, type `kubernetes.io/dockerconfigjson`, label `machineconfiguration.openshift.io/managed-by: global-pull-credential-controller`, server-side apply with field manager `global-pull-credential-controller` and `Force: true` | MCO#6651 `applyMergedSecret` |
| Consumer | Template controller → `/var/lib/kubelet/config.json` | MCO#6651 `pkg/controller/template/template_controller.go` |
| Consumer | Build system context | MCO#6651 `pkg/controller/common/sys_context.go` |
| Consumer | `global-pull-secret-copy` for build base images | MCO#6651 `pkg/operator/sync.go` |
| RBAC | Read on `globalpullcredentials`, write on `globalpullcredentials/status`, patch on Secrets | MCO#6651 `manifests/machineconfigcontroller/clusterrole.yaml` |
| Consumer *(not implemented)* | `cluster-image-registry-operator` → ImageStreams and internal registry | OCPNODE-4711 |

**Not a test item:** [openshift/client-go#412](https://github.com/openshift/client-go/pull/412) contains only generated applyconfigurations, clientsets, informers, and listers. No hand-written logic, so no scenarios are derived from it; it is exercised transitively by the MCO controller tests.

---

## 5. Features to Be Tested

Drawn from the feature's functional requirements, the enhancement proposal's workflow and reconcile algorithm, and the delivered code.

1. **Credential declaration and merge** — a valid instance results in its hostname appearing in `pull-secret-merged` with auth value `base64("username:password")`, and `Applied=True`/`Merged` on the instance.
2. **Multi-registry independence** — several instances for distinct hostnames coexist; changing or deleting one does not disturb the others. This is the feature's headline user outcome.
3. **Lifecycle** — create, credential rotation, hostname change, delete, and delete-all (merged Secret becomes a copy of the baseline rather than being deleted).
4. **Precedence** — the baseline `pull-secret` always wins a hostname contest; the losing instance reports `Applied=False`/`BaselinePrecedence` and the baseline credential continues to be served.
5. **Uniqueness and race determinism** — a duplicate hostname is rejected at admission; duplicates that race past the non-atomic list-then-admit check are resolved by lexicographically-first instance name, loser reports `DuplicateHostname`.
6. **Schema validation** — hostname shape and port range, scheme rejection, length bounds, base64 validity, UTF-8 username, decoded username free of colons, single `Applied` condition.
7. **Node propagation** — merged content reaches `/var/lib/kubelet/config.json` through a template-controller re-render, applied as a non-reboot, non-draining update.
8. **Functional pull** — a pod in an ordinary namespace, using a ServiceAccount with no `imagePullSecrets`, pulls from a private registry declared only through a `GlobalPullCredential`.
9. **Build-path consumption** — the build system context and `global-pull-secret-copy` reflect merged content while gated.
10. **Determinism and quiescence** — equivalent input produces byte-identical output; unchanged input produces no Secret write and no node re-render.
11. **Ownership and self-healing** — direct edits to or deletion of `pull-secret-merged` are reverted by server-side apply with `Force: true`.
12. **Coexistence with manual edits** — administrators may still edit `pull-secret`; those entries are picked up and merged.
13. **Failure isolation** — merge or apply failure leaves last-known-good merged content in place and the baseline untouched, and is reported through status and logs.
14. **Feature-gate semantics** — gate off means the CRD is not served, the controller does not start, and consumers read `pull-secret`.
15. **Security** — only cluster-admins may manage or read instances by default; credential material does not leak into status messages or controller logs; the merged output stays parseable under hostile input; the controller's RBAC remains least-privilege.
16. **Resilience** — controller restart retains last-known-good and re-reads the baseline fresh.

---

## 6. Features Not to Be Tested

| Excluded | Reason |
|---|---|
| Path-scoped auth keys (`registry.example.com/team-a`) and wildcard keys (`*.example.com`) | Explicit `v1alpha1` non-goal in the EP; such credentials remain in `pull-secret`. |
| Namespace-scoped `imagePullSecrets` and pod-level credential injection | EP non-goal; the feature targets cluster-wide scope only. |
| External secret managers (HashiCorp Vault, CyberArk) | EP non-goal and explicit *Out of Scope* item on the feature. |
| Automated migration off the manual `pull-secret` edit workflow | EP non-goal; migration is a documented manual procedure, which **is** tested (TC-FUNC-005). |
| Web Console UI | EP non-goal for this release ("status contract only"). The feature ticket lists a UI need — see [EXT-5](#ext-5-criteria-assessment-and-ticket-gaps). |
| HyperShift / Hosted Control Planes | The EP explicitly defers HCP to a follow-up enhancement and does not define where the controller runs. Tracked by [OCPSTRAT-3560](https://redhat.atlassian.net/browse/OCPSTRAT-3560). The feature ticket marks HCP applicable — see [EXT-5](#ext-5-criteria-assessment-and-ticket-gaps). |
| MicroShift | EP: out of scope for MVP. |
| Replacing HyperShift's `kube-system/additional-pull-secret` model | EP non-goal. |
| Deprecating `openshift-config/pull-secret` | EP non-goal for this release. |
| Multi-architecture validation (ARM, ppc64le, s390x) | The reconcile path is control-plane-only and contains no architecture-dependent logic; the merged Secret is consumed identically on every architecture. Tested on x86_64 only. |
| Disconnected / restricted-network as a dedicated scenario | Merging is hostname-keyed and performs no network I/O; a mirror registry such as `mirror.example.com:5000` is an ordinary hostname and is covered by the host:port fixtures in TC-FUNC-002 and TC-NEG-005. |
| Managed services (ROSA, OSD, ARO) | Downstream validation scope for TP. The feature ticket marks managed applicable — see [EXT-5](#ext-5-criteria-assessment-and-ticket-gaps). |
| Scale and latency thresholds | No quantitative target exists in the feature ticket. The EP states an expected scale of "tens of instances per cluster" with no API-throughput impact, which is not a testable threshold. See [EXT-5](#ext-5-criteria-assessment-and-ticket-gaps). |

**Untestable acceptance criteria** are listed in [EXT-5](#ext-5-criteria-assessment-and-ticket-gaps) and deliberately produce no scenarios.

---

## 7. Approach

### 7.1 Testing strategy

The feature is an API plus a control-plane controller plus three consumer preference switches. That shape determines the tier split:

| Property under test | Cheapest sufficient tier | Why |
|---|---|---|
| Schema and CEL rules | `integration` (envtest) | Needs a real API server to evaluate CEL, but no cluster. |
| Cross-instance uniqueness | `unit` | The plugin takes a dynamic client; a fake satisfies it. |
| Merge algorithm | `unit` | `MergeCredentials` is a pure function over `([]byte, []CredentialEntry)`. |
| Controller reconcile and status | `unit` | Fake clientsets and listers cover every branch. |
| Consumer preference switches | `unit` | A fake lister plus a fake feature-gate handler covers gate-on, gate-off, and NotFound. |
| Merged Secret ownership, node file content, gate payload behaviour, real pulls | `e2e-serial` | Requires a served CRD, a running controller, and node filesystem state. |

Everything that can be settled below the cluster line is settled there. Twenty-five cases involve a live cluster (22 `e2e-serial` and 3 `e2e-periodic`, three of them blocked on unstarted stories), and every one of them mutates cluster-global pull configuration, so **no scenario is `e2e-parallel`** — the suite runs serially. No scenario is assigned to the `payload` tier; payload job composition is a TRT/QSE release-level decision.

**Automation conventions for the e2e suite.** Place it in MCO `test/e2e-techpreview/globalpullcredential_test.go`, following the existing `kubeletcfg_tlscurves_test.go` pattern in that directory: `package e2e_techpreview`, a helper that reads the `cluster` FeatureGate and calls `t.Skip` when `MultiSecretGlobalPullConfig` is absent, `framework.NewClientSet("")`, `helpers.GetRandomNode` for node selection, and the node's current-MachineConfig annotation for rollout waits.

Four rules keep the suite honest and non-flaky:

- **Wait on the causal chain, not a sleep.** Wait for the instance's `Applied` condition with a matching `observedGeneration`, then for `pull-secret-merged` content, then for the node's current-MC annotation to advance, then for `/var/lib/kubelet/config.json`. When a case is slow, extend the wait — never weaken the assertion. No-op cases invert the chain (TC-OPS-003): wait for the reconcile to settle, then assert **stability over a defined interval** — never wait for a change the case proves does not happen. Deletion cases (TC-FUNC-004) have no `Applied` condition to observe once the instance is gone — start one step later: wait for the instance to be absent (`Get` returns NotFound), then continue the chain through merged content, node annotation, and node file.
- **Baseline guard in every case.** Snapshot `pull-secret`'s `.dockerconfigjson` at setup and assert at teardown that it is unchanged. Cases that deliberately edit the baseline (TC-FUNC-005, TC-OPS-002) assert the content reflects only the test's own edit, restore the snapshot on teardown including on failure, and delete the instances they created so cases stay independent.
- **Never hand-write the output.** Cases create, update, and delete `GlobalPullCredential` instances. A test that writes `pull-secret-merged` itself proves nothing. Two fault-injection cases are deliberate exceptions: TC-OPS-001 edits or deletes the merged Secret to prove self-healing, and TC-NEG-006 corrupts it to prove fail-closed rendering; both must leave the Secret back in controller-owned state.
- **Credential hygiene.** Use synthetic base64 values for content assertions. Hostname-key and `auths`-membership checks confirm presence, but rotation and merge cases (TC-FUNC-001, TC-FUNC-003, TC-SEC-004) must additionally compare the **encoded** `auth` value against the expected `base64("user:pass")` computed in-process — a membership check alone cannot detect a failed rotation. Leakage checks (TC-OPS-004) must scan for the combined encoded `auth` value **and for the separately encoded `spec.auth.username` and `spec.auth.password` values**, as well as decoded material — a log line containing only one of those exposes a usable credential and passes any check limited to the combined form or to decoded payloads. Nothing credential-derived, decoded or encoded, reaches test output or artifacts; never attach `oc get globalpullcredential -o yaml` to artifacts, because it contains credential material. TC-PROP-002 is the only case needing a real registry and uses throwaway credentials rotated per run.

### 7.2 CI placement matrix

CI jobs run in parallel; this is placement, not sequence.

| Repository | Pre-merge (PR CI) | Post-merge / periodic |
|---|---|---|
| `openshift/api` | envtest suite — `config/v1alpha1/tests/globalpullcredentials.config.openshift.io/MultiSecretGlobalPullConfig.yaml` (TC-NEG-001 schema matrix) | none |
| `openshift/kubernetes` | unit — `openshift-kube-apiserver/admission/customresourcevalidation/globalpullcredential/validate_globalpullcredential_test.go` (TC-NEG-002 admission half) | none |
| `openshift/machine-config-operator` | unit — `pkg/controller/global-pull-secret/{merge,global_pull_secret_controller}_test.go`, `pkg/controller/template/template_controller_test.go`, **new** `pkg/controller/common/sys_context_test.go`, `pkg/operator/sync_test.go` | `e2e-gcp-op-techpreview` → `test/e2e-techpreview/globalpullcredential_test.go` (all `e2e-serial` cases) |
| `openshift/client-go` | none — generated code only | none |
| `openshift/origin` | this plan | none — see note below |

> **Why no origin e2e.** Verified against the current checkout: `vendor/github.com/openshift/api/config/v1alpha1/` contains no `GlobalPullCredential` type, and `vendor/github.com/openshift/api/features/features.go` has no `MultiSecretGlobalPullConfig` entry. Origin cannot compile a test against either until a vendor bump lands, so the suite lives in MCO for Tech Preview — the same placement precedent as the kubelet TLS-curves and OS-image-stream TP suites already in `test/e2e-techpreview/`. **Consequence:** nothing from this feature feeds Component Readiness during TP. An origin vendor bump plus an origin-side suite is a GA graduation prerequisite (TC-DEFER-004).

**Component Readiness.** New cases must be registered in [`openshift-eng/ci-test-mapping`](https://github.com/openshift-eng/ci-test-mapping) to appear in regression monitoring. No story under OCPNODE-4927 covers this; see [§11](#11-testing-tasks) task T8.

**CI job availability.** `e2e-gcp-op-techpreview` is the job that runs this suite. It is currently **disabled** on MCO `main` — removed via [openshift/release#67617](https://github.com/openshift/release/pull/67617), which must be reverted before the automated e2e cases produce signal. A companion `openshift/release` change is therefore a prerequisite for T5.

### 7.3 Test approach by category

- **Functional** — merge semantics, precedence, and the full instance lifecycle. Unit-first; e2e only confirms the same semantics hold against a served CRD and a live controller.
- **Propagation** — the chain from merged Secret to node file to a real pull. This is the part no unit test can reach and where the feature's user-visible value lives.
- **Negative** — invalid input, conflicting input, and hostile-but-legal input (manual edits, deleted baseline, mismatched hostname forms). The schema matrix stays at envtest; e2e spot-checks that the served CRD enforces the same rules.
- **Operational / Day-2** — restart, quiescence, self-healing, and observability.
- **Security** — RBAC boundary (manage and read), credential non-leakage, merged-output integrity under hostile input, and least-privilege controller RBAC.
- **Feature gate and upgrade** — gate-off inertness and the regression-free upgrade path.
- **Topology** — SNO, which uses the same control-plane path.
- **Regression** — the existing pull-secret e2e in MCO runs with the gate off and is the legacy-path guard; the three unit suites run on every PR in their repositories.

---

## 8. Item Pass/Fail Criteria

The feature is validated for OCP 5.2 Tech Preview when all of the following hold.

1. **No P0 failures.** Every P0 case passes on a clean run with the baseline guard active.
2. **Existing automated suites stay green** in component CI on every relevant PR: 25 envtest cases, 13 admission-plugin unit cases, 21 MCO unit cases.
3. **The core promise works end to end** (TC-FUNC-001, TC-PROP-001, TC-PROP-002): a credential declared only through a `GlobalPullCredential` lets a pod in an ordinary namespace, with a ServiceAccount carrying no `imagePullSecrets`, pull a private image — and the node was neither drained nor rebooted to get there.
4. **The baseline is inviolate** (TC-FUNC-004, TC-OPS-001): across every case, `pull-secret` changes only when a test edits it directly. The controller is never the writer.
5. **Precedence and determinism are exact** (TC-FUNC-005, TC-NEG-002): baseline wins every overlap; duplicate races resolve to the lexicographically first name with the loser reporting `DuplicateHostname`; equivalent inputs produce byte-identical merged output.
6. **Multi-registry independence holds** (TC-FUNC-002): instances for distinct hostnames do not interfere on create, update, or delete.
7. **Quiescence holds** (TC-OPS-003): unchanged input bumps neither `pull-secret-merged`'s resourceVersion nor any node's current-MachineConfig annotation. Spurious node churn on a cluster-wide Secret is a release-blocking defect, not a cosmetic one.
8. **Failure is isolated** (TC-NEG-003, TC-NEG-004, TC-NEG-006): a single invalid or conflicting instance never removes a working credential from the effective configuration, and merge failure retains last-known-good.
9. **Gate-off is inert** (TC-GATE-001, TC-UPGRD-001): on a default-feature-set cluster the CRD is not served, the controller does not start, consumers read `pull-secret`, and upgrading such a cluster to a payload carrying the feature changes nothing observable.
10. **Security boundary holds** (TC-SEC-001, TC-OPS-004): non-admins cannot manage instances under default RBAC, and no status message or controller log line contains credential material.
11. **Topology** (TC-DEPLOY-001): the core flow passes on SNO as well as multi-node.
12. **Known limitations are documented, not silently accepted.** Any case blocked by an unmerged dependency or an unavailable facility ([EXT-6](#ext-6-appendix-deferred-and-blocked-scenarios)) is recorded as a TP limitation with its blocking story. This explicitly includes the build path: TC-PROP-003's `global-pull-secret-copy` assertion requires a run with MachineOSBuilder present — without such a run, R2.2 is **unvalidated**, not passed vacuously. The unresolved items in [EXT-5](#ext-5-criteria-assessment-and-ticket-gaps) are either closed or explicitly accepted by the feature owner.

### Failure handling

| Condition | Action |
|---|---|
| Any P0 fails | Stop. File a blocker. Root-cause before continuing — later results are unreliable. |
| 1–2 P1 fail with a workaround | Validated with documented limitations; file high-priority bugs. |
| 3+ P1 fail, or any P1 without a workaround | Not validated. Escalate to the feature owner. |
| P2 fails | Continue; file a normal bug and note it in the report. |
| A previously passing case fails | Treat as a regression and escalate one priority level. |
| Flake traced to propagation timing | Extend the wait chain in [§7.1](#71-testing-strategy); never weaken the assertion. If it persists, file a bug against propagation timing. |

---

## 9. Suspension Criteria and Resumption Requirements

**Suspend when:**

- No CI payload yet contains api#3126 + client-go#412 + MCO#6651 together. Until all three are in one payload, no cluster serves the CRD and every e2e case is unrunnable. Unit and envtest work is *not* blocked and proceeds against the PR branches.
- The cluster's feature set does not enable `MultiSecretGlobalPullConfig`, for any case that needs the CRD.
- `machine-config-controller` is unhealthy for reasons unrelated to this feature — propagation results cannot be attributed.
- MCO#6651 still carries `replace` directives pinning unmerged `openshift/api` and `openshift/client-go`. Results obtained under those directives are provisional, because a re-vendor can change behaviour beneath the tests.
- The `e2e-gcp-op-techpreview` job is unavailable on MCO `main`, for the automated e2e cases specifically.

**Resume when:** the blocking condition clears — a payload (or nightly) carries all three merged PRs with a `TechPreviewNoUpgrade` or `DevPreviewNoUpgrade` feature set, `machine-config-controller` is healthy, the `replace` directives are dropped and the suites re-run, and the techpreview job is enabled.

---

## 10. Test Deliverables

| Deliverable | Location |
|---|---|
| This test plan | `openshift/origin` `test/extended/node/testplan/multi-secret-global-pull-configuration-test-plan.md` |
| CRD validation suite | `openshift/api` `config/v1alpha1/tests/globalpullcredentials.config.openshift.io/MultiSecretGlobalPullConfig.yaml` |
| Admission plugin unit suite | `openshift/kubernetes` `openshift-kube-apiserver/admission/customresourcevalidation/globalpullcredential/validate_globalpullcredential_test.go` |
| Controller and merge unit suites | `openshift/machine-config-operator` `pkg/controller/global-pull-secret/` |
| Consumer unit suites | MCO `pkg/controller/template/template_controller_test.go`, **new** `pkg/controller/common/sys_context_test.go`, `pkg/operator/sync_test.go` |
| E2e suite | MCO `test/e2e-techpreview/globalpullcredential_test.go` |
| `ci-test-mapping` entries | `openshift-eng/ci-test-mapping` |
| Execution report | Pass/fail per case ID, environment details, defects filed |
| Documentation verification | Review that *Optimizing Images → Updating the global pull secret* describes the CRD workflow and the migration ordering from TC-FUNC-005 |

---

## 11. Testing Tasks

| # | Task | Depends on | Owner |
|---|---|---|---|
| T1 | Close the unit gaps: `sys_context_test.go` (new file), `reconcileGlobalPullSecretCopy` merged path, controller update/delete lifecycle, quiescence, IRI merger composition (TC-PROP-004), hostile-input output integrity (TC-SEC-004), RBAC manifest guard (TC-SEC-005) | Nothing — runnable now against the PR branches | Node team |
| T2 | Resolve the three design divergences and four ticket gaps in [EXT-5](#ext-5-criteria-assessment-and-ticket-gaps) with the feature owner | — | Feature owner |
| T3 | Decide the intended behaviour for TC-NEG-003 (one invalid instance currently blocks the merge for all) and file a bug if the current behaviour is unintended | T2 | Node team |
| T4 | Author `test/e2e-techpreview/globalpullcredential_test.go` | Payload carrying all three PRs | Node team (OCPNODE-4931) |
| T5 | Confirm `e2e-gcp-op-techpreview` is enabled on MCO `main`; open an `openshift/release` change if not | T4 | Release engineering (OCPNODE-4928) |
| T6 | Provision a private test registry for TC-PROP-002, or schedule it as a manual case | — | Node team |
| T7 | Execute manual cases: SNO (TC-DEPLOY-001), downgrade cleanup (TC-UPGRD-002) | Payload | Node team (OCPNODE-4930) |
| T8 | Register cases in `ci-test-mapping` | T5 | Release engineering |
| T9 | Link this plan on OCPSTRAT-3353 and OCPNODE-4927, and commit it to `test/extended/node/testplan/` | — | Node team (OCPNODE-4929) |
| T10 | Re-run all suites after MCO#6651 drops its `replace` directives | api#3126 + client-go#412 merged | Node team |

---

## 12. Environmental Needs

### 12.1 Cluster configurations

| Item | Requirement |
|---|---|
| OCP version | 5.2 payload carrying api#3126, client-go#412, and MCO#6651 |
| Feature set | `TechPreviewNoUpgrade` or `DevPreviewNoUpgrade` for the main suite; a **separate** default-feature-set cluster for TC-GATE-001 and TC-UPGRD-001 |
| Primary topology | Multi-node standalone — 3 control plane, ≥2 workers |
| Secondary topology | SNO (TC-DEPLOY-001) |
| Architecture | x86_64 |
| Preconditions | `machine-config-controller` healthy; cluster-admin access; an unprivileged user or SubjectAccessReview capability for TC-SEC-001 |

**Two clusters are required.** `TechPreviewNoUpgrade` is irreversible — the FeatureSet API rejects unsetting it — so gate-on and gate-off states cannot be exercised on one cluster.

### 12.2 Feature-gate configuration

```bash
oc patch featuregate cluster --type merge \
  -p '{"spec":{"featureSet":"TechPreviewNoUpgrade"}}'
```

Verify the gate is active before running the suite. The `featureGates` status array is version-keyed — select the entry matching the cluster's desired version instead of assuming index 0. Empty output means the gate is not enabled; do not proceed:

```bash
oc get featuregate cluster -o json | \
  jq --arg v "$(oc get clusterversion version -o jsonpath='{.status.desired.version}')" \
    '.status.featureGates[] | select(.version==$v) | .enabled[] | select(.name=="MultiSecretGlobalPullConfig")'
oc get crd globalpullcredentials.config.openshift.io
```

### 12.3 Test data

| Item | Value |
|---|---|
| Synthetic credentials | `username: dXNlcg==`, `password: cGFzcw==` — content assertions only, never logged decoded |
| Distinct hostnames | `registry-a.example.com`, `registry-b.example.com:5000` — no real registry needed |
| Overlap hostname | A hostname already present in the cluster's `pull-secret` (TC-FUNC-005) |
| Form-mismatch pair | A baseline hostname and the same host with an explicit port, e.g. `quay.io` and `quay.io:443` (TC-NEG-005) |
| Invalid fixtures | Uppercase hostname, `http://` scheme, port `65536`, six-digit port, `foo..bar`, hostname >259 chars, malformed base64, username decoding to `us:er`, non-UTF-8 username |
| Hostile password fixture | Base64 of bytes containing double quotes, backslashes, control characters, and multi-byte UTF-8 (TC-SEC-004) |
| Private registry | TC-PROP-002 only: authenticated registry with a private repository, credentials rotated per run, fresh tag or digest per run, dedicated ServiceAccount with no `imagePullSecrets`, pod in a non-`openshift-*` namespace |

---

## 13. Responsibilities

| Role | Responsibility |
|---|---|
| Node team engineers | Own this plan; own the CRD, admission plugin, merge logic, and controller correctness; implement the unit gap closures and the e2e suite |
| MCO team | Own propagation of merged content to nodes and the consumer preference changes; own `e2e-gcp-op-techpreview` job health |
| API reviewers | CRD schema, CEL rules, and feature-gate lifecycle |
| Feature owner (OCPSTRAT-3353) | Resolve [EXT-5](#ext-5-criteria-assessment-and-ticket-gaps); own the TP sign-off decision |
| Release engineering | Techpreview job enablement and `ci-test-mapping` registration |

The EP fixes the ownership boundary explicitly: the Node team owns the CRD, admission plugin, merge logic, and controller correctness; the MCO team owns node propagation and consumer coordination. Defects should be routed on that line.

---

## 14. Staffing and Training Needs

No additional staffing identified. Three areas need familiarity before execution:

1. **MCO techpreview e2e conventions** — an engineer new to the suite should read `test/e2e-techpreview/kubeletcfg_tlscurves_test.go` first; it is the gate-skip and rollout-wait pattern this suite follows.
2. **Credential hygiene** — the rules in [§7.1](#71-testing-strategy) are not optional. `GlobalPullCredential` objects contain credential material in spec, so the usual habit of attaching `-o yaml` to a failure report would leak secrets into CI artifacts.
3. **MachineConfig rollout semantics** — distinguishing a non-reboot update from a drain-and-reboot update is central to TC-PROP-001, and asserting it correctly requires knowing the current-MC annotation and boot-id checks.

---

## 15. Schedule

Only externally imposed dates are listed; no test milestones are invented.

| Milestone | Date | Source |
|---|---|---|
| Code-merge target | 2026-11-13 | OCPSTRAT-3353 status summary (2026-11-03) |
| Target release | OCP 5.2, Tech Preview | OCPSTRAT-3353 target version `openshift-5.2` |
| Unit gap closures (T1) | Runnable immediately | Not blocked on any merge |
| E2e implementation (T4) | TBD — blocked | Needs a payload with all three PRs |
| GA | TBD | [OCPSTRAT-3944](https://redhat.atlassian.net/browse/OCPSTRAT-3944) |

**Current state.** As of 2026-12-23 all five implementation PRs ([§3](#3-references)) remain open, and three stories (4711, 4715, 4938) have not started — the blockers tracked in [§9](#9-suspension-criteria-and-resumption-requirements) and [EXT-6](#ext-6-appendix-deferred-and-blocked-scenarios) follow from that.

---

## 16. Risks and Contingencies

| Risk | Impact | Likelihood | Contingency |
|---|---|---|---|
| No payload yet carries all three PRs | Every e2e case is unrunnable; only unit and envtest signal exists | Certain today | Proceed with T1 unit gaps now; gate e2e on the payload ([§9](#9-suspension-criteria-and-resumption-requirements)) |
| MCO#6651 pins unmerged api and client-go via `replace` directives | Results are provisional; a re-vendor can change behaviour under the tests | High | Re-run all suites after the directives drop (T10) |
| One invalid instance blocks the merge for every instance | A single bad object stalls all credential updates cluster-wide; `pull-secret-merged` silently keeps stale content | Medium | TC-NEG-003 pins the behaviour; CEL makes it hard to reach, but a skewed or pre-validation object could. Resolve via T3 |
| Malformed `pull-secret-merged` fails the render closed | Template controller returns an error rather than falling back, so MCO degrades and node renders stop | Low | Deliberate fail-closed design — TC-NEG-006 verifies the blast radius is a visible degraded operator, not silent bad credentials |
| `cluster-image-registry-operator` consumer not started (OCPNODE-4711) | ImageStream import and internal-registry pull-through never see merged credentials — two of the four propagation targets the feature requires | Certain today | Documented TP limitation; TC-INTOP-001 is blocked. Raise OCPNODE-4711 priority or descope R2.3/R2.4 on the ticket |
| etcd encryption not started (OCPNODE-4715) | Credentials stored unencrypted at rest, against an explicit security requirement | Certain today | TC-SEC-002 blocked; document as a TP limitation and gate GA on it |
| must-gather redaction not started (OCPNODE-4938) | Support bundles carry credential material — the same exposure `pull-secret` has today, now across more objects | Certain today | TC-SEC-003 blocked; document the exposure for TP |
| Admission plugin not yet in a payload | On-cluster duplicate rejection cannot be exercised | High | TC-NEG-002 splits into a controller-determinism half that runs today and an admission half gated on the payload |
| Origin cannot host the e2e until a vendor bump | No Component Readiness signal during TP | Certain today | Keep the suite in MCO; schedule the vendor bump as a GA prerequisite (TC-DEFER-004) |
| Propagation-timing flakes on node content assertions | False failures erode trust in the suite | Medium | Wait on the causal chain ([§7.1](#71-testing-strategy)); extend waits, never weaken assertions |
| No private registry available in CI | TC-PROP-002 — the only case proving the actual user outcome — cannot run automatically | Medium | Run it on a configured environment or manually and record the result for sign-off; the other propagation cases need no real registry |
| Feature set is irreversible | Gate transition cannot be exercised in place | Certain | Two clusters ([§12.1](#121-cluster-configurations)); CRD-removal semantics stay design-verified |
| Hostname form mismatch between baseline and instance | An admin writes `quay.io:443` against a baseline `quay.io`; both entries land in the merged output and which one the runtime honours is unspecified | Medium | TC-NEG-005 pins current behaviour and feeds a documentation note |

---

## 17. Approvals

| Role | Name | Status | Date |
|---|---|---|---|
| Feature owner (OCPSTRAT-3353) | TBD | Pending | — |
| Node team lead | TBD | Pending | — |
| MCO team reviewer | TBD | Pending | — |
| API approver | TBD | Pending | — |

Plan status progresses Draft → In Review → Approved → Final. This revision is **In Review**.

---

## 18. Detailed Test Cases

Thirty cases. Each exists because it covers a requirement, a code path, or an edge case that no other case reaches; cases that would merely restate existing unit coverage were not written. Security cases (TC-SEC-*) are a standing delivery requirement for Node-team features.

Steps are intentionally omitted at this revision — the objective, tier, and target file identify the work precisely enough to schedule it. Ask for step-by-step expansion of any category when implementation starts.

**Legend.** Coverage: `[COVERED]` an existing automated test already validates this; `[PARTIAL]` related coverage exists but not this exact scenario; `[NOT COVERED]` nothing covers it today. Every case applies to OCP 5.2+ with the gate enabled unless stated; all on-cluster cases `Skip` rather than fail when the gate is off.

### 18.1 Functional — merge semantics and lifecycle

| ID | Title | Objective | Tier | Target file | Priority | Coverage | Implementation |
|---|---|---|---|---|---|---|---|
| TC-FUNC-001 | Declare a credential | A valid instance yields its hostname in `pull-secret-merged` with auth `base64("user:pass")`; the instance reports `Applied=True`/`Merged` with matching `observedGeneration`; the Secret has type `kubernetes.io/dockerconfigjson` and the `managed-by` label; baseline entries — including the `cloud.openshift.com` telemetry entry — survive byte-for-byte | `e2e-serial` | MCO `test/e2e-techpreview/globalpullcredential_test.go` | P0 | `[PARTIAL]` — unit-covered by `TestController_Sync_MergesCredentialAndUpdatesStatus`; never verified against a served CRD | To be automated |
| TC-FUNC-002 | Multi-registry independence | Two or three instances for distinct hostnames all merge and all report `Applied=True`; updating or deleting one leaves the others' entries untouched. This is the feature's headline outcome and the only case that proves instances are genuinely independent | `e2e-serial` | same | P0 | `[NOT COVERED]` | To be automated |
| TC-FUNC-003 | Rotate and re-target | Rotating username and password updates the auth value in the merged Secret and on the node; separately, changing `spec.hostname` removes the old entry and adds the new one; `observedGeneration` advances each time | `unit` + `e2e-serial` | MCO `pkg/controller/global-pull-secret/global_pull_secret_controller_test.go`, e2e suite | P1 | `[NOT COVERED]` — existing controller tests cover add, conflict, and duplicate only | To be automated |
| TC-FUNC-004 | Delete and delete-all | Deleting an instance removes its hostname from the merged Secret and the node file; deleting the last instance leaves `pull-secret-merged` **present** as a copy of the baseline rather than deleting it | `unit` + `e2e-serial` | same as TC-FUNC-003 | P0 | `[PARTIAL]` — `TestMergeCredentials_NoEntries_ReturnsBaselineCopy` covers the merge function, not the delete path through the controller | To be automated |
| TC-FUNC-005 | Baseline precedence and migration | An instance whose hostname exists in the baseline is stored but not merged, reporting `Applied=False`/`BaselinePrecedence`, and the baseline credential continues to be served. Then the documented migration: create the instance first (no node re-render), remove the entry from `pull-secret` second — the merged output switches to the instance's credential with **at most one** re-render, and the hostname is never left without a credential | `e2e-serial` | e2e suite | P0 | `[PARTIAL]` — precedence is unit-covered by `TestController_Sync_BaselineWinsAndUpdatesStatus`; the migration ordering is not covered anywhere | To be automated |

### 18.2 Propagation — the chain to a working pull

| ID | Title | Objective | Tier | Target file | Priority | Coverage | Implementation |
|---|---|---|---|---|---|---|---|
| TC-PROP-001 | Node update without reboot | After TC-FUNC-001, on one worker and one control-plane node the current-MachineConfig annotation advances and `/var/lib/kubelet/config.json` contains the credential — while the node is neither cordoned nor drained, boot id is unchanged, and no pods are evicted. The non-disruptive property is the requirement here, not just the file content | `e2e-serial` | e2e suite | P0 | `[NOT COVERED]` | To be automated |
| TC-PROP-002 | Functional private pull | A pod in an ordinary non-`openshift-*` namespace, using a dedicated ServiceAccount with **no** `imagePullSecrets` and confirmed not to be using `default-dockercfg-*`, pulls a private image whose credential exists only as a `GlobalPullCredential`. This is the only case that proves the feature's actual user outcome rather than its intermediate artifacts | `e2e-serial` | e2e suite | P0 | `[NOT COVERED]` | To be automated — needs a private registry ([§12.3](#123-test-data)); manual fallback acceptable |
| TC-PROP-003 | Build-path consumption | While gated, the build system context and `openshift-machine-config-operator/global-pull-secret-copy` both reflect merged content; both tolerate a missing merged Secret by falling back to the baseline, and surface non-NotFound errors rather than silently falling back. The `global-pull-secret-copy` half requires the operator's build machinery (MachineOSBuilder) to be running; skip that assertion on clusters where it is not | `unit` + `e2e-serial` | **new** MCO `pkg/controller/common/sys_context_test.go`; MCO `pkg/operator/sync_test.go`; e2e suite | P1 | `[NOT COVERED]` — verified against MCO#6651: no `sys_context_test.go` exists, and `reconcileGlobalPullSecretCopy`'s merged branch has no test | To be automated |
| TC-PROP-004 | IRI merger composition | The template controller layers the internal-registry credential merger (`iriMerger.Merge`, `template_controller.go`) on top of whatever `getClusterPullSecret` returns — which is `pull-secret-merged` content while gated. The composition must hold: the rendered node config carries the instance-declared registry *and* the internal-registry credential, with baseline and telemetry entries intact. No test covers this render seam today | `unit` | MCO `pkg/controller/common/iri_secret_merger_test.go` | P2 | `[NOT COVERED]` | To be automated |

### 18.3 Negative and edge cases

| ID | Title | Objective | Tier | Target file | Priority | Coverage | Implementation |
|---|---|---|---|---|---|---|---|
| TC-NEG-001 | Invalid input rejected | The full invalid matrix — uppercase hostname, scheme, port 65536, six-digit port, `foo..bar`, >259 chars, malformed base64, username decoding to `us:er`, non-UTF-8 username, missing or empty required fields, more than one status condition — is rejected at admission and never stored. A representative subset is re-checked on-cluster to confirm the payload-served CRD enforces the same rules as envtest | `integration` + `e2e-serial` | api#3126 `MultiSecretGlobalPullConfig.yaml`; e2e suite for the subset | P1 | `[COVERED]` at envtest (25 cases); `[NOT COVERED]` on-cluster | Implemented in [api#3126](https://github.com/openshift/api/pull/3126); on-cluster subset to be automated |
| TC-NEG-002 | Duplicate hostname | **(a)** Controller determinism: two instances claiming one hostname — the lexicographically first name merges and reports `Applied=True`, the loser reports `Applied=False`/`DuplicateHostname` naming the winner, and deleting the winner promotes the loser on the next reconcile. **(b)** Admission: once the plugin is in the payload, the second create is rejected outright and the existing instance is untouched. (a) proves the race path the non-atomic list-then-admit check leaves open, so it remains valuable after (b) lands | `unit` + `e2e-serial` | kubernetes#2933 plugin test; MCO merge and controller tests; e2e suite | P0 | `[COVERED]` at unit for both halves; `[NOT COVERED]` on-cluster | (a) to be automated; (b) blocked until the plugin reaches a payload |
| TC-NEG-003 | One bad instance must not block the rest | With several valid instances and one whose decoded username contains a colon, the valid instances must still merge. **Current behaviour differs:** `credentialEntries` returns an error on the first bad instance and `sync` then marks *every* instance `ReconcileError` and skips the merge entirely, so `pull-secret-merged` silently retains stale content and no valid credential can be added until the bad object is removed. The CRD's CEL rule makes this hard to reach, but a version-skewed or pre-validation object would. This case pins the intended blast radius and should be resolved by T3 before TP sign-off | `unit` | MCO `pkg/controller/global-pull-secret/global_pull_secret_controller_test.go` | P1 | `[PARTIAL]` — `TestController_Sync_DecodedUsernameWithColon_Fails` asserts the *current* all-fail behaviour; no test asserts isolation | To be automated after T3 decides intended behaviour |
| TC-NEG-004 | Baseline absent | If `openshift-config/pull-secret` does not exist, the controller logs and returns without error, writing nothing and setting no status — so `pull-secret-merged` keeps its previous content indefinitely and instances show stale conditions. Verify this is the intended contract and that nothing crashes or writes a partial result | `unit` | same as TC-NEG-003 | P2 | `[PARTIAL]` — `TestController_Sync_PullSecretMissing_NoMergedSecretCreated` covers the no-write half; the stale-status consequence is unasserted | To be automated |
| TC-NEG-005 | Hostname form mismatch | Baseline precedence is an exact string match on the `auths` key. An instance for `quay.io:443` against a baseline entry for `quay.io` is therefore **not** treated as an overlap: it reports `Applied=True` and both keys land in the merged output. Pin this behaviour and confirm which entry the container runtime honours, so documentation can warn administrators | `unit` + `e2e-serial` | MCO `pkg/controller/global-pull-secret/merge_test.go`; e2e suite | P2 | `[NOT COVERED]` | To be automated |
| TC-NEG-006 | Malformed merged Secret fails closed | If `pull-secret-merged` has the wrong type or an empty `.dockerconfigjson`, the template controller returns an error instead of falling back to the baseline, and MCO reports a degraded status. The merge controller's own watch reverts the corruption on its next reconcile (TC-OPS-001), so the case corrupts the Secret and immediately polls for the template-controller error and degraded MCO status; the deterministic assertions are that nodes never receive the malformed content, never silently fall back to baseline content, and that the Secret returns to controller-owned state — the blast radius is a visible degraded operator, not silent bad credentials | `unit` + `e2e-serial` | MCO `pkg/controller/template/template_controller_test.go`; e2e suite | P1 | `[PARTIAL]` — `TestGetClusterPullSecretRejectsMalformedMergedSecret` and `...RejectsMissingMergedData` cover the function; the cluster-level degraded consequence is unverified | To be automated |

### 18.4 Operational and Day-2

| ID | Title | Objective | Tier | Target file | Priority | Coverage | Implementation |
|---|---|---|---|---|---|---|---|
| TC-OPS-001 | Merged Secret self-heals | Editing `pull-secret-merged` directly is reverted on the next reconcile — server-side apply with `Force: true` reclaims controller-owned fields — and deleting it entirely recreates it with identical content, because the controller watches it by name | `e2e-serial` | e2e suite | P2 | `[NOT COVERED]` | To be automated |
| TC-OPS-002 | Manual baseline edits coexist | Adding a registry to `pull-secret` by hand is picked up on the next reconcile and appears in the merged output alongside instance-declared credentials. There is no mutual exclusivity between the two mechanisms | `e2e-serial` | e2e suite | P1 | `[NOT COVERED]` | To be automated |
| TC-OPS-003 | Quiescence — no spurious churn | With instances and baseline unchanged, a triggered reconcile leaves `pull-secret-merged`'s resourceVersion unchanged and advances no node's current-MachineConfig annotation; after waiting for the reconcile to settle, assert stability over a defined interval rather than waiting for a change ([§7.1](#71-testing-strategy)). Worth isolating because the EP specifies diff-before-write as reconcile step 7, while `applyMergedSecret` issues an unconditional server-side apply on every sync — the no-op property depends entirely on the API server treating an identical apply as a no-op, which no test currently asserts | `unit` + `e2e-serial` | MCO controller test; e2e suite | P1 | `[NOT COVERED]` | To be automated |
| TC-OPS-004 | No credential leakage | `Applied` condition messages and `machine-config-controller` logs contain hostnames and instance names but never usernames, passwords, decoded auth payloads, the merged `.dockerconfigjson`, **or any encoded credential form** — the combined `base64("username:password")` auth value or the separately encoded `spec.auth.username` / `spec.auth.password` fields; a log line containing only one of those exposes a usable credential. The scan computes all expected encodings in-process and never prints them ([§7.1](#71-testing-strategy)) | `unit` + `e2e-serial` | MCO controller test; e2e suite | P2 | `[NOT COVERED]` | To be automated |
| TC-OPS-005 | Controller restart | Restarting `machine-config-controller` leaves `pull-secret-merged` at last-known-good throughout; after restart the baseline is re-read fresh with no stale entries, and pending instance changes reconcile. This is the EP's primary argument for the never-write-the-baseline design, so it deserves direct proof | `e2e-serial` | e2e suite | P2 | `[NOT COVERED]` | To be automated |

### 18.5 Security

| ID | Title | Objective | Tier | Target file | Priority | Coverage | Implementation |
|---|---|---|---|---|---|---|---|
| TC-SEC-001 | Admin-only by default, read included | A user without cluster-admin can neither create, update, or delete **nor read** (`get`/`list`/`watch`) `GlobalPullCredential` under default RBAC with no custom ClusterRole. Read — including `watch`, which streams added and modified objects with their credential-bearing spec even when `get` and `list` are denied — is the confidentiality boundary. Verify with a `SubjectAccessReview` naming an unprivileged user across all six verbs — a `SelfSubjectAccessReview` would evaluate the suite's own admin identity and pass vacuously | `e2e-serial` | e2e suite | P1 | `[NOT COVERED]` | To be automated |
| TC-SEC-002 | Encrypted at rest | With etcd encryption enabled, `GlobalPullCredential` objects are stored encrypted — the feature's explicit security requirement | `e2e-serial` | TBD — requires the `StaticEncryptionProvider` change | P1 | `[NOT COVERED]` | **Blocked** — OCPNODE-4715 not started |
| TC-SEC-003 | must-gather redaction | Credential material in `GlobalPullCredential` objects is redacted from support bundles | `e2e-serial` | TBD | P2 | `[NOT COVERED]` | **Blocked** — OCPNODE-4938 not started |
| TC-SEC-004 | Merged-output integrity under hostile input | An instance whose password decodes to JSON-hostile bytes (double quotes, backslashes, control characters, multi-byte UTF-8) still produces a valid, parseable merged document; the credential lands under exactly its own hostname key, every baseline entry stays byte-identical, and no additional keys appear. Prevents a misconfigured or compromised instance from corrupting the credential file every node consumes | `unit` | MCO `pkg/controller/global-pull-secret/merge_test.go` | P2 | `[NOT COVERED]` | To be automated |
| TC-SEC-005 | Least-privilege RBAC regression guard | Assert the `machine-config-controller` ClusterRole grants exactly the feature's needs — read on `globalpullcredentials`, get/list/watch/update on `globalpullcredentials/status`, patch on Secrets — and nothing broader: no wildcard verbs, no additional CRD permissions. Guards against silent RBAC creep as the feature evolves | `unit` | MCO `manifests/machineconfigcontroller/clusterrole.yaml` + manifest unit test | P2 | `[NOT COVERED]` | To be automated |

### 18.6 Feature gate, upgrade, and topology

| ID | Title | Objective | Tier | Target file | Priority | Coverage | Implementation |
|---|---|---|---|---|---|---|---|
| TC-GATE-001 | Gate-off inertness | On a default-feature-set cluster: the CRD is not served, the merge controller does not start, no `pull-secret-merged` is created, and all consumers render from `pull-secret`. On a `TechPreviewNoUpgrade` cluster: the CRD is served, the controller runs, and `pull-secret-merged` exists even with zero instances. Requires two clusters ([§12.1](#121-cluster-configurations)) | `e2e-serial` | e2e suite | P0 | `[PARTIAL]` — `TestController_Run_FeatureGateDisabled_DoesNotStart` and the consumer gate-off unit tests cover the code paths; payload-level CRD gating is unverified | To be automated |
| TC-UPGRD-001 | Regression-free upgrade | Upgrading a default-feature-set cluster to a payload carrying the feature changes nothing **feature-caused**: the CRD is not installed, `pull-secret` is untouched, and no merged Secret appears. Node rollouts are compared against the upgrade's own rendered updates, which legitimately change node configuration and reboot nodes on their own — the assertion is that the feature adds no additional MachineConfig beyond them | `e2e-periodic` | Upgrade job | P1 | `[NOT COVERED]` | Manual / periodic |
| TC-UPGRD-002 | Downgrade cleanup | After downgrade, consumers revert to `pull-secret`; orphaned instances and `pull-secret-merged` remain in etcd, and the documented cleanup (delete all instances, delete the merged Secret) restores pre-feature state. Both `TechPreviewNoUpgrade` and `DevPreviewNoUpgrade` prevent CVO upgrades, so this can only be exercised on a custom-built payload or verified as a documented manual procedure on a disposable cluster | `e2e-periodic` | Manual | P3 | `[NOT COVERED]` | Manual |
| TC-DEPLOY-001 | Single Node OpenShift | The core flow — TC-FUNC-001, TC-PROP-001, TC-FUNC-004 — passes on SNO, which uses the same control-plane reconcile path with the control-plane and worker roles collapsed onto one node | `e2e-periodic` | e2e suite, SNO profile | P2 | `[NOT COVERED]` | Manual / periodic |

### 18.7 Interoperability

| ID | Title | Objective | Tier | Target file | Priority | Coverage | Implementation |
|---|---|---|---|---|---|---|---|
| TC-INTOP-001 | Registry operator consumption | `cluster-image-registry-operator` prefers `pull-secret-merged` for `installation-pull-secrets`, so ImageStream imports and internal-registry pull-through resolve credentials declared through instances. Covers feature requirements R2.3 and R2.4 | `e2e-serial` | TBD — `openshift/cluster-image-registry-operator` | P1 | `[NOT COVERED]` | **Blocked** — OCPNODE-4711 not started, no PR |

### 18.8 Coverage summary

| | Count |
|---|---|
| Total cases | 30 |
| P0 | 8 |
| P1 | 11 |
| P2 | 10 |
| P3 | 1 |
| `[COVERED]` | 2 |
| `[PARTIAL]` | 7 |
| `[NOT COVERED]` | 21 |
| Blocked on unstarted stories | 3 (TC-SEC-002, TC-SEC-003, TC-INTOP-001) |

By tier (several cases span two tiers): `unit` 13, `integration` 1, `e2e-serial` 22, `e2e-periodic` 3. None at `e2e-parallel` — every on-cluster case mutates cluster-global pull configuration.

---

## EXT-1. Feature Gates

> *OCP extension — not part of IEEE 829.*

| Gate | Phase | Default | Enabled in | Min version | Enable command |
|---|---|---|---|---|---|
| `MultiSecretGlobalPullConfig` | alpha (Tech Preview) | **disabled** | `DevPreviewNoUpgrade`, `TechPreviewNoUpgrade` | OCP 5.2 | `oc patch featuregate cluster --type merge -p '{"spec":{"featureSet":"TechPreviewNoUpgrade"}}'` |

Registration, verified in api#3126 `features/features.go`:

```go
FeatureGateMultiSecretGlobalPullConfig = newFeatureGate("MultiSecretGlobalPullConfig").
    reportProblemsToJiraComponent("node").
    productScope(ocpSpecific).
    enhancementPR("https://github.com/openshift/enhancements/pull/2116").
    enable(inDevPreviewNoUpgrade(), inTechPreviewNoUpgrade()).
    mustRegister()
```

The gate appears in both `SelfManagedHA` and `Hypershift` payload manifests across the 4.x and 5.10 streams — in the disabled list under `Default` and `OKD`, in the enabled list under `DevPreviewNoUpgrade` and `TechPreviewNoUpgrade`. The CRD ships only in payloads whose feature set enables the gate, so gate-off means the API is not served at all rather than served-but-ignored.

The gate is checked in three independent places: controller registration in `cmd/machine-config-controller/start.go`, the controller's own `Run`, and each consumer before preferring the merged Secret. TC-GATE-001 exercises all three.

---

## EXT-2. Existing Automated Coverage

> *OCP extension — not part of IEEE 829.* Recorded so the planned cases build on this rather than duplicating it. All of it ships with the feature PRs and runs pre-merge in component CI.

| Suite | Location | Cases | What it establishes |
|---|---|---|---|
| CRD validation | api#3126 `config/v1alpha1/tests/globalpullcredentials.config.openshift.io/MultiSecretGlobalPullConfig.yaml` | 25 | The full schema and CEL matrix: required and empty fields, lowercase DNS-label hostnames, port range and digit count, the 259-character boundary, scheme rejection, multi-byte UTF-8 usernames, decoded-username colon rejection, base64 validity, and the single-`Applied`-condition status rule |
| Admission plugin | kubernetes#2933 `.../globalpullcredential/validate_globalpullcredential_test.go` | 13 | Unclaimed create allowed; duplicate create rejected naming the conflicting instance; partial match (`quay.io` vs `quay.io:5000`) allowed; rotation with unchanged hostname allowed even under a stored duplicate; hostname change to claimed rejected; status subresource skipped; unrelated resources skipped; list failure fails closed with an internal error; operation gating and initialization |
| Merge algorithm | MCO#6651 `pkg/controller/global-pull-secret/merge_test.go` | 8 | No instances yields a baseline copy; a new hostname merges; baseline wins; duplicate first-name-wins; password may contain a colon; non-`auths` top-level fields preserved; deterministic canonical output; invalid baseline JSON errors without partial output |
| Controller | MCO#6651 `pkg/controller/global-pull-secret/global_pull_secret_controller_test.go` | 7 | No write without a baseline; merged copy created via server-side apply with the right field manager and `Force: true`, baseline untouched; credential merge plus status; baseline-precedence status; decoded-username colon produces `ReconcileError`; duplicate winner and loser statuses; gate-off no-start |
| Consumers | MCO#6651 `pkg/controller/template/template_controller_test.go` | 6 | Gate off reads the baseline; gate on reads the merged Secret; missing merged Secret falls back; malformed merged Secret is rejected rather than silently falling back; a direct watch on `pull-secret-merged` enqueues re-renders |

**Total: 59 automated cases already passing.** The schema and merge-algorithm layers are thoroughly covered; the gaps this plan targets are on-cluster behaviour, propagation, the consumer paths in `sys_context.go` and `sync.go`, and the lifecycle and isolation edges listed in [§18](#18-detailed-test-cases).

---

## EXT-3. OCP Version Applicability Matrix

> *OCP extension — not part of IEEE 829.*

| OCP version | Gate | CRD served | Cases that run | Cases that skip |
|---|---|---|---|---|
| ≤ 5.1 | Not registered | No | None — the type does not exist | All |
| 5.2, default feature set | Disabled | No | TC-GATE-001 gate-off half, TC-UPGRD-001; the legacy pull-secret regression suite | All instance-dependent cases |
| 5.2, `TechPreviewNoUpgrade` / `DevPreviewNoUpgrade` | Enabled | Yes | All | None |

Unit and envtest tiers are version-independent and run on every PR. On-cluster cases must `Skip`, not fail, when the gate is off.

---

## EXT-4. Requirements Traceability

> *OCP extension — not part of IEEE 829.* Each acceptance criterion in OCPSTRAT-3353 against the cases that cover it.

| # | Requirement | Cases | Status |
|---|---|---|---|
| R1 | Secret discovery and automatic merge | TC-FUNC-001, TC-FUNC-002 | ⚠️ **Divergent** — the ticket specifies discovery by labelling Secrets with `config.openshift.io/global-pull-secret=true`; the delivered design uses the `GlobalPullCredential` CRD. See [EXT-5](#ext-5-criteria-assessment-and-ticket-gaps) D1 |
| R2.1 | Propagation → Nodes (CRI-O) | TC-PROP-001, TC-PROP-002 | ✅ Covered |
| R2.2 | Propagation → Builds | TC-PROP-003 | ⚠️ **Partial** — the unit half is runnable everywhere, but the `global-pull-secret-copy` e2e assertion requires a run with MachineOSBuilder present; without such a run the build path stays unvalidated and must be recorded as a TP limitation ([§8](#8-item-passfail-criteria) criterion 12) |
| R2.3 | Propagation → ImageStreams | TC-INTOP-001 | ❌ **Blocked** — OCPNODE-4711 not started |
| R2.4 | Propagation → Internal registry | TC-INTOP-001 | ❌ **Blocked** — same |
| R3 | Credential resolution and deduplication | TC-FUNC-005, TC-NEG-002, TC-NEG-005 | ⚠️ **Divergent** on the tie-break rule — see [EXT-5](#ext-5-criteria-assessment-and-ticket-gaps) D2 |
| R4.1 | RBAC restricted to cluster-admins | TC-SEC-001, TC-SEC-005 | ✅ Covered |
| R4.2 | Compatible with etcd encryption | TC-SEC-002 | ❌ **Blocked** — OCPNODE-4715 not started |
| R5 | Malformed configurations ignored gracefully without breaking the core pull secret | TC-NEG-001, TC-NEG-003, TC-NEG-004, TC-NEG-006, TC-FUNC-004, TC-SEC-004 | ⚠️ **Partial** — malformed *input* is well covered, but TC-NEG-003 shows one bad instance currently blocks the merge for all, which is arguably a breach of this requirement |
| Use case | Main success scenario — add an enterprise private registry | TC-FUNC-001 → TC-PROP-001 → TC-PROP-002 | ✅ Covered end to end |

---

## EXT-5. Criteria Assessment and Ticket Gaps

> *OCP extension — not part of IEEE 829.*

### Untestable criteria — no scenarios generated

| Criterion | Source | Why no scenario |
|---|---|---|
| "CI - MUST be running successfully with tests automated" | OCPNODE-4708 / 4927 epic template | A process gate, not observable behaviour. Addressed by [§7.2](#72-ci-placement-matrix) and task T5 |
| "Release Technical Enablement - Provide necessary release enablement details and documents" | same | A documentation deliverable; see [§10](#10-test-deliverables) |
| Done-checklist items — Polarion links, errata, downstream docs | same | Release-process checkboxes |

### Design divergences — the ticket does not describe what shipped

| # | OCPSTRAT-3353 says | The code does | Recommended action |
|---|---|---|---|
| D1 | Discovery by labelling Secrets in `openshift-config` with `config.openshift.io/global-pull-secret=true` | A cluster-scoped `GlobalPullCredential` CRD, one hostname per instance, with CEL validation and an admission plugin. The EP records the labelled-Secret design as **explicitly rejected** during API review — no admission-time validation, a fragile baseline-persistence problem, and history loss when a contributing Secret is deleted | Rewrite R1 around the CRD. The shipped design is strictly better; the ticket still documents the rejected one, so anyone reading the feature record gets the wrong mental model |
| D2 | Duplicate endpoints resolved by "last applied label order or specific timestamp" | Baseline always wins; among instances the **lexicographically first name** wins | Rewrite R3. Note a third variant exists: api#3126's PR description claims earliest `creationTimestamp`. The EP and the code agree with each other and should be treated as authoritative; the other two should be corrected |
| D3 | Propagation to four consumers: Nodes, Builds, ImageStreams, Internal Registry | Nodes and Builds only; the other two depend on OCPNODE-4711, which has not started | Either descope R2.3 and R2.4 from TP on the ticket, or raise OCPNODE-4711. As written, the propagation requirement cannot be satisfied at TP |

### Open questions on the ticket — already answered by the implementation

| Question | Answer | Evidence |
|---|---|---|
| How should conflicts be prioritised when two secrets provide different credentials for the same registry? | Baseline wins unconditionally; between instances the lexicographically first name wins and the loser reports `Applied=False`/`DuplicateHostname`. The admission plugin rejects duplicates up front; the controller rule exists because list-then-admit cannot be atomic | TC-FUNC-005, TC-NEG-002 |
| Should deleting a modular secret trigger a rolling reboot, or can the configuration reload without node restarts? | **No reboot and no drain.** The template controller re-renders on merged-Secret changes and the MCD applies it as a non-disruptive update | TC-PROP-001, TC-FUNC-004 |

Both should be recorded on the ticket and the questions closed.

### Missing sections on the feature ticket

> ⚠️ **Non-Functional Requirements** — absent. The *Reliability & Performance* bullet is qualitative with no quantitative target. No propagation-latency budget, no supported instance count, no merge-throughput figure. The EP offers only "tens of instances per cluster" as an expectation. Consequence: this plan defines no performance threshold and generates no NFR scenario. If a TP target exists, add it and TC-NFR cases can be derived.

> ⚠️ **Success Criteria** — absent. No adoption or outcome metric, so no `TC-SUCC-*` cases. This matters more than usual: [OCPSTRAT-3944](https://redhat.atlassian.net/browse/OCPSTRAT-3944) (GA) is already open as a clone, and there is currently no stated signal that would justify promoting TP to GA.

> ⚠️ **Testing and Validation Requirements** — absent. Coverage here is derived from the functional requirements, the EP, and the code instead.

> ⚠️ **Epic descriptions unfilled** — OCPNODE-4708 and OCPNODE-4927 both still contain the raw template (`h1. Epic Goal * ...`, `h2. Scenarios # ...`). All usable scope came from the feature ticket and the EP.

**Not applicable:** no Quality Status table exists on the feature, so no estimated-versus-generated test-count reconciliation was performed.

---

## EXT-6. Appendix: Deferred and Blocked Scenarios

> *OCP extension — not part of IEEE 829.* A prioritised backlog, distinct from [§6](#6-features-not-to-be-tested), which lists permanent exclusions. Everything here is in scope for the feature but not deliverable in TP.

| ID | Scenario | Traces to | Effort | Value | Why deferred | Status |
|---|---|---|---|---|---|---|
| TC-INTOP-001 | ImageStream import and internal-registry pull-through | R2.3, R2.4 | Medium | **High** — two of four required propagation targets | OCPNODE-4711 not started, no PR | Blocked |
| TC-SEC-002 | Encrypted at rest under etcd encryption | R4.2 | Low | **High** — explicit security requirement; credentials currently unencrypted | OCPNODE-4715 not started, no PR | Blocked |
| TC-SEC-003 | must-gather redaction | — | Low | Medium | OCPNODE-4938 not started, no PR | Blocked |
| TC-DEFER-001 | HCP / HyperShift credential sync between management and guest clusters | Deployment considerations (HCP marked applicable) | High | **High** | EP explicitly defers HCP; tracked by [OCPSTRAT-3560](https://redhat.atlassian.net/browse/OCPSTRAT-3560) | Not started |
| TC-DEFER-002 | Managed-service validation (ROSA, OSD, ARO) | Deployment considerations (managed marked applicable) | Medium | Medium | Downstream validation scope for TP | Not started |
| TC-DEFER-003 | Web Console shows aggregated merged pull status | Deployment considerations (UI need) | High | Medium | EP non-goal for this release | Not started |
| TC-DEFER-004 | Origin-side e2e after an `openshift/api` vendor bump | [§7.2](#72-ci-placement-matrix) | Medium | **High** — the only route to Component Readiness signal | Origin's vendored API carries neither the type nor the gate (verified) | Not started — **GA prerequisite** |
| TC-DEFER-005 | Compact three-node topology | Deployment considerations ("all" topologies) | Low | Medium | SNO and multi-node chosen as the extremes; compact exercises the same path | Not started |
| TC-DEFER-006 | CVO does not contend with the controller-owned merged Secret | Deployment considerations (CVO compatibility) | Low | Medium | `pull-secret-merged` is controller-owned rather than CVO-managed, so contention is unlikely but untested | Not started |
| TC-DEFER-007 | Propagation latency and instance-count scale budget | — | Medium | Unknown | No quantitative NFR target exists ([EXT-5](#ext-5-criteria-assessment-and-ticket-gaps)) | Blocked on requirements |

---

## EXT-7. Abbreviations

| Abbreviation | Full form |
|---|---|
| CEL | Common Expression Language — CRD validation rules |
| CIRO | Cluster Image Registry Operator |
| CR | Custom Resource |
| CRD | Custom Resource Definition |
| CRI-O | Container Runtime Interface for OCP |
| CVO | Cluster Version Operator |
| DEPLOY | Deployment / topology test case |
| EP | Enhancement Proposal |
| FUNC | Functional test case |
| GA | General Availability |
| HCP | Hosted Control Planes (HyperShift) |
| IEEE 829 | IEEE Standard for Software Test Documentation |
| INTOP | Interoperability test case |
| MC | MachineConfig |
| MCD | Machine Config Daemon |
| MCO | Machine Config Operator |
| NEG | Negative test case |
| NFR | Non-Functional Requirement |
| OCP | OpenShift Container Platform |
| OPS | Operational / Day-2 test case |
| PROP | Propagation test case |
| RBAC | Role-Based Access Control |
| SA | ServiceAccount |
| SNO | Single Node OpenShift |
| SSA | Server-Side Apply |
| TC | Test Case |
| TP | Tech Preview |
| TRT | Technical Release Team |
| UPGRD | Upgrade / rollback test case |

---

## Document History

| Version | Date | Author | Changes |
|---|---|---|---|
| 1.3 | 2026-12-23 | Node team | Review pass: deletion variant added to the wait chain (§7.1 — TC-FUNC-004 has no `Applied` condition to observe); leakage checks extended to the separately encoded `spec.auth.username`/`spec.auth.password` fields in addition to the combined auth value (§7.1, TC-OPS-004); gate-verification command now selects the payload's `featureGates` version entry instead of index 0 and treats empty output as gate-off (§12.2); R2.2 downgraded to Partial with §8 criterion 12 requiring a MachineOSBuilder-enabled run for build-path validation or an explicit TP limitation (EXT-4, §8); plan status moved to In Review |
| 1.2 | 2026-12-23 | Node team | Review pass: fault-injection exception added to the never-hand-write rule (TC-OPS-001, TC-NEG-006) and TC-NEG-006's observation window made deterministic against the controller's watch; credential hygiene now requires encoded-`auth` comparison for rotation/merge cases and encoded-value scanning in leakage checks (TC-OPS-004); TC-SEC-001 extended to the `watch` verb; TC-UPGRD-001 scoped to feature-caused changes so normal upgrade rollouts cannot false-fail it; no-op wait inversion documented (§7.1, TC-OPS-003); TC-PROP-003 gained a MachineOSBuilder availability note; `e2e-gcp-op-techpreview` stated disabled on MCO main (openshift/release#67617); baseline-guard wording fixed and instance teardown hygiene added; §1 version aligned with history |
| 1.1 | 2026-12-23 | Node team | Review pass: added TC-PROP-004 (IRI merger composition — untested render seam in `template_controller.go`); added security cases per the team's standing security-testing mandate — TC-SEC-001 extended to read-confidentiality (spec carries credential material), new TC-SEC-004 (merged-output integrity under hostile input) and TC-SEC-005 (least-privilege RBAC regression guard); corrected counts — admission plugin 13 not 14 (total existing 59), case count 30 with corrected priority/tier arithmetic (P2 10, `e2e-serial` 22, cluster cases 25), §7.1 tier totals reconciled with §18.8; TC-UPGRD-002 downgrade path corrected (both `NoUpgrade` feature sets prevent CVO upgrades) |
| 1.0 | 2026-12-23 | Node team | Initial IEEE 829 plan generated from OCPSTRAT-3353, OCPNODE-4708 / 4927 and their stories, and the five implementation PRs (enhancements#2116, api#3126, client-go#412, machine-config-operator#6651, kubernetes#2933). 26 test cases across functional, propagation, negative, operational, security, gate/upgrade, topology, and interoperability. 60 existing automated cases inventoried. Three design divergences and four ticket gaps raised against the feature |

---

*End of Test Plan*

<!--
plan_version: 1
generated_at: 2026-12-23T00:00:00Z
jira_key: OCPSTRAT-3353
jira_status: In Progress
jira_project: OCPSTRAT
jira_issuetype: Feature
component: Node
target_release: openshift-5.2
implementation_epic: OCPNODE-4708
testing_epic: OCPNODE-4927
format: IEEE 829 (adapted) + OCP extensions
prs_analyzed:
  - url: https://github.com/openshift/enhancements/pull/2116
    state: open
    base_branch: master
    classification: docs-only
  - url: https://github.com/openshift/api/pull/3126
    state: open
    base_branch: master
    classification: mixed
  - url: https://github.com/openshift/client-go/pull/412
    state: open
    base_branch: master
    classification: generated-only
  - url: https://github.com/openshift/machine-config-operator/pull/6651
    state: open
    base_branch: main
    classification: mixed
  - url: https://github.com/openshift/kubernetes/pull/2933
    state: open
    base_branch: master
    classification: mixed
scenario_count: 30
scenarios_by_priority:
  p0: 8
  p1: 11
  p2: 10
  p3: 1
scenarios_by_tier:
  unit: 13
  integration: 1
  e2e-serial: 22
  e2e-parallel: 0
  e2e-periodic: 3
existing_automated_cases: 59
coverage:
  covered: 2
  partial: 7
  gap: 21
blocked_on_unstarted_stories: 3
deferred_scenarios: 7
core_component: true
feature_gate: MultiSecretGlobalPullConfig
feature_gate_phase: alpha
feature_gate_enabled_in: [DevPreviewNoUpgrade, TechPreviewNoUpgrade]
design_divergences: 3
action_required_markers: 4
-->
