# Test Plan: Memory QoS Support with cgroups v2

**Test Plan ID**: `OCPSTRAT-2977-TP-001`  
**Version**: 2.0  
**Date**: December 3, 2026  
**Owner**: Node QE Team  
**Tracking**: OCPSTRAT-2977 / OCPNODE-4800

---

## Table of Contents

- [1. Test Plan Identifier](#1-test-plan-identifier)
- [2. Introduction](#2-introduction)
  - [2.1 Purpose](#21-purpose)
  - [2.2 Scope](#22-scope)
  - [2.3 Audience](#23-audience)
  - [2.4 References](#24-references)
  - [2.5 Background](#25-background)
- [3. Test Items](#3-test-items)
- [4. Features to be Tested](#4-features-to-be-tested)
- [5. Features Not to be Tested](#5-features-not-to-be-tested)
- [6. Approach](#6-approach)
  - [6.1 Testing Levels](#61-testing-levels)
  - [6.2 Testing Types](#62-testing-types)
  - [6.3 Test Automation Approach](#63-test-automation-approach)
  - [6.4 Test Data](#64-test-data)
  - [6.5 Test Environment Requirements](#65-test-environment-requirements)
- [7. Item Pass/Fail Criteria](#7-item-passfail-criteria)
- [8. Suspension Criteria and Resumption Requirements](#8-suspension-criteria-and-resumption-requirements)
- [9. Test Deliverables](#9-test-deliverables)
- [10. Testing Tasks](#10-testing-tasks)
- [11. Environmental Needs](#11-environmental-needs)
- [12. Responsibilities](#12-responsibilities)
- [13. Staffing and Training Needs](#13-staffing-and-training-needs)
- [14. Schedule](#14-schedule)
- [15. Risks and Contingencies](#15-risks-and-contingencies)
- [16. Approvals](#16-approvals)
- [Appendix A: Detailed Test Cases](#appendix-a-detailed-test-cases)
- [Appendix B: Traceability Matrix](#appendix-b-traceability-matrix)
- [Appendix C: Test Gaps and Limitations](#appendix-c-test-gaps-and-limitations)
- [Document History](#document-history)

---

## 1. Test Plan Identifier

**Test Plan ID**: `OCPSTRAT-2977-TP-001`  
**Feature**: Memory QoS Support with cgroups v2  
**Target Release**: OpenShift 5.1 (GA)  
**Feature Gate**: `MemoryQoS` (Beta, `Default: true` in upstream K8s 1.37)  
**Upstream KEP**: [KEP-2570](https://github.com/kubernetes/enhancements/issues/2570)  
**Jira Feature**: [OCPSTRAT-2977](https://redhat.atlassian.net/browse/OCPSTRAT-2977)  
**Version**: 2.0  
**Date**: December 3, 2026  
**Author**: Node QE Team  
**Status**: Draft — awaiting reviewer sign-off

---

## 2. Introduction

### 2.1 Purpose

This test plan defines the testing strategy, scope, resources, and schedule for validating the Memory Quality of Service (Memory QoS) feature in OpenShift 5.1. The feature enables nodes using cgroups v2 to provide predictable memory management and protection for containerized workloads through kernel-level memory controls.

### 2.2 Scope

This test plan covers functional, integration, behavioral, negative, and regression testing of Memory QoS on OpenShift 5.1. Testing will validate:

- Memory protection mechanisms (memory.min, memory.low)
- Memory throttling (memory.high) including actual throttling behavior under pressure
- Default behavior when no Memory QoS KubeletConfig is applied
- Configuration management via KubeletConfig/MCO
- Rollback and policy-change safety
- Multi-container pod shapes
- Observability via kubelet metrics

**Out of scope for this plan**: upgrade scenarios, in-place pod resize interaction, control-plane pool coverage, HyperShift worker configuration, in-cluster Prometheus scraping, and CNV integration. These are documented in Appendix C with explicit gap owners.

### 2.3 Audience

| Audience | Use |
|---|---|
| OCP Node QE Team | Primary test owners; execute and automate the test suite |
| QE / Test Engineering | Review test coverage, validate automation, sign off on results |
| Feature Owner (OCPSTRAT-2977) | Track pass/fail status against 5.1 validation criteria |
| Node Team Developer | Provide technical guidance on Memory QoS behavior; review test correctness |

### 2.4 References

- **Upstream KEP**: [KEP-2570: Support Memory QoS with cgroups v2](https://github.com/kubernetes/enhancements/issues/2570)
- **Jira Epic**: [OCPSTRAT-2977](https://redhat.atlassian.net/browse/OCPSTRAT-2977)
- **Related Jira**: [OCPNODE-4800](https://redhat.atlassian.net/browse/OCPNODE-4800) (OpenShift enablement, **status: Testing**)
- **Related Jira**: [OCPNODE-4801](https://redhat.atlassian.net/browse/OCPNODE-4801) (OpenShift e2e test story)
- **Related Jira**: [OCPNODE-4840](https://redhat.atlassian.net/browse/OCPNODE-4840) (Test plan story)
- **Related Jira**: [OCPNODE-4841](https://redhat.atlassian.net/browse/OCPNODE-4841) (Manual verification, throttlingFactor 0.8/0.9/0.95)
- **CNV Scoping**: [VIRTCE-261](https://redhat.atlassian.net/browse/VIRTCE-261) (open, linked 2026-11-17)
- **Upstream Implementation**: kubernetes/kubernetes#137719, #139377, #138903, #139530, #137584
- **KEP README**: https://github.com/kubernetes/enhancements/blob/master/keps/sig-node/2570-memory-qos/README.md
- **Upstream Tests**: kubernetes/kubernetes test/e2e_node/memory_qos_test.go
- **OpenShift Node Tests**: test/extended/node/ (target location)

### 2.5 Background

Memory QoS introduces kernel-level controls using Linux cgroups v2 memory controller features:
- **memory.min**: Hard memory protection (kernel never reclaims)
- **memory.low**: Soft memory protection (kernel prefers not to reclaim)
- **memory.high**: Memory throttling threshold (applied before OOM)
- **memory.max**: Hard limit (existing behavior, OOM killer invoked)

The feature maps Kubernetes pod memory requests to these cgroup knobs to provide better workload isolation and node stability under memory pressure.

**Key Goals** (from OCPSTRAT-2977):
1. Improve workload stability under memory pressure
2. Provide predictable memory performance for pods
3. Reduce noisy-neighbor memory interference
4. Align OpenShift with upstream Kubernetes improvements
5. Improve node reliability in high-density environments

---

## 3. Test Items

### 3.1 Software Under Test

| Component | Version | Description |
|-----------|---------|-------------|
| OpenShift | 5.1 | Container platform with Kubernetes 1.37 |
| Kubelet | 1.37 | Node agent with MemoryQoS feature (Beta, Default: true) |
| CRI-O | Latest in OCP 5.1 | Container runtime with cgroups v2 support |
| Machine Config Operator (MCO) | OCP 5.1 | Manages KubeletConfig application |
| RHEL CoreOS | Latest for OCP 5.1 | Node OS with cgroups v2 |

### 3.2 Test Configurations

**Node Configurations**:
- Worker nodes with cgroups v2 (OpenShift default since 4.12; cgroups v1 has been dropped)
- systemd cgroup driver (OpenShift uses systemd exclusively; cgroupfs is not supported)
- Page size is read at runtime from the node (`getconf PAGESIZE`); do not assume 4096 bytes for arm64

**Cluster Topologies**:
- Standard HA clusters (3+ control plane, 3+ worker)
- Single-node OpenShift (SNO) — limited testing (see Appendix C.1, Gap 7)
- HyperShift (external control plane) — MCP-based tests skipped; hosted worker configuration is a gap (see Appendix C.1, Gap 8)

**Platforms**:
- AWS (amd64, arm64)
- Azure (amd64)
- GCP (amd64)
- Bare metal (amd64) — listed in §3.2 but not in Phase 4 execution tasks; see Appendix C.1, Gap 10

---

## 4. Features to be Tested

### 4.1 Memory Protection

**Feature**: Map pod memory requests to cgroup v2 protection knobs

**Test Coverage**:
- E2E-01: Guaranteed pod receives memory.min = requests.memory (hard protection)
- E2E-02: Burstable pod receives memory.low = requests.memory (soft protection)
- E2E-03: BestEffort pod has no memory protection (memory.min=0, memory.low=0)
- E2E-10: memoryReservationPolicy=None disables protection
- E2E-12: Multi-container pod pod-level sum equals sum of container requests

**Acceptance Criteria** (from KEP-2570):
- Guaranteed pods: memory.min set at pod and container level
- Burstable pods: memory.low set at pod and container level (tiered protection)
- BestEffort pods: no protection set
- Protection configurable via memoryReservationPolicy field

### 4.2 Memory Throttling

**Feature**: Apply memory.high throttling based on configurable factor

**Test Coverage**:
- E2E-04: Burstable pod memory.high calculated correctly with throttlingFactor=0.9
- E2E-05: BestEffort pod memory.high based on node allocatable memory
- E2E-06: Guaranteed pod has no throttling (memory.high=max)
- E2E-07: memoryThrottlingFactor=nil disables throttling (Beta default)
- E2E-11: Pod without memory limit gets throttling based on node allocatable
- DIS-02: Container pushed past memory.high is throttled (memory.events.high increments), not OOM killed

**Acceptance Criteria** (from KEP-2570):
- Formula: `memory.high = floor[(requests + throttlingFactor × (limits - requests)) / pageSize] × pageSize`
- Guaranteed pods not throttled (no overcommit)
- Throttling optional (default nil in Beta)
- BestEffort and unlimited pods substitute node allocatable for limits
- Throttling causes gradual slowdown (memory.events.high increments), not immediate OOM

### 4.3 Configuration Management

**Feature**: Configure Memory QoS via KubeletConfig API through MCO

**Test Coverage**:
- E2E-07: memoryThrottlingFactor configuration
- E2E-10: memoryReservationPolicy configuration

**Acceptance Criteria**:
- KubeletConfig API exposes memoryThrottlingFactor (float64, >0 and ≤1.0, or nil)
- KubeletConfig API exposes memoryReservationPolicy (None, TieredReservation)
- MCO applies configuration and rolls out to nodes

> **Note — NEG-01 and NEG-02 excluded from CI**: MCO does not validate upstream kubelet configuration fields for consistency with its general policy. Invalid `memoryThrottlingFactor` or `memoryReservationPolicy` values are accepted at admission; kubelet rejects them post-rollout, leaving the node and MCP degraded. These tests are excluded from CI until MCO adds preflight validation. See Appendix C.1, Gap 11.

### 4.4 Feature Rollback and Safety

**Feature**: Safe policy changes without stale cgroup values

**Test Coverage**:
- IT-01: OpenShift rejects user-supplied MemoryQoS featureGates changes in KubeletConfig (MCO-level validation)
- DIS-01: Changing memoryReservationPolicy from TieredReservation to None clears stale values

**Acceptance Criteria** (from kubernetes/kubernetes#139377, #138903):
- MCO rejects KubeletConfig resources that set `featureGates.MemoryQoS`; this is an MCO validation, not a Kubernetes API Server admission webhook
- `memoryReservationPolicy=None` clears memory protection cgroup values without disabling the platform feature gate (the gate cannot be disabled by users)
- Policy change reconciles pod-level cgroups via periodic loop
- No stale values after policy change (note: container-level memory.low after rollback is a known upstream limitation, UP-28)

### 4.5 Observability

**Feature**: Expose metrics for protected memory

**Test Coverage**:
- E2E-08: Node-level kubelet metrics expose protected memory

**Acceptance Criteria** (from kubernetes/kubernetes#137719):
- Metric: `kubelet_memory_qos_node_memory_min_bytes` (Guaranteed pods)
- Metric: `kubelet_memory_qos_node_memory_low_bytes` (Burstable pods)
- Metrics update when pods are created/deleted
- Metrics reconciled when protection is disabled through `memoryReservationPolicy=None`

**Gap**: In-cluster Prometheus scraping of these metrics is not covered in this plan (see Appendix C.1, Gap 9).

### 4.6 Integration with Node Resources

**Feature**: Reserve memory for node components

**Test Coverage**:
- E2E-09: memory.min set for kube-reserved and/or system-reserved when enforceNodeAllocatable configured

**Acceptance Criteria** (from KEP-2570):
- kube-reserved cgroup gets memory.min when enforceNodeAllocatable includes kube-reserved
- system-reserved cgroup gets memory.min when enforceNodeAllocatable includes system-reserved
- Actual cgroup path and expected value are read from the node's running configuration, not hardcoded

### 4.7 Default Behavior

**Feature**: The feature must be a no-op until explicitly configured; default state must not break existing workloads

**Test Coverage**:
- IT-02: On a node with no Memory QoS KubeletConfig, pods receive no protection or throttling values (memory.min=0, memory.low=0, memory.high=max), regardless of QoS class

**Acceptance Criteria**:
- memoryReservationPolicy defaults to None in kubelet configuration
- memoryThrottlingFactor defaults to nil in kubelet configuration
- Existing cgroup behavior is unchanged on a cluster that has never applied a Memory QoS KubeletConfig
- This is the most critical regression guard: it protects every 5.1 cluster, not only those that opt in

---

## 5. Features Not to be Tested

### 5.1 Out-of-Scope for OpenShift 5.1

| Feature | Reason | Tracking |
|---------|--------|----------|
| **NodeMemoryReservationPolicy Alpha** | Alpha in K8s 1.38, not GA in OCP 5.1 | OCPNODE-4802 |
| **PSI-based reactive VPA** | Separate feature for VPA enhancement | OCPNODE-4820, OCPKUEUE-906 |
| **Memory QoS for VMs** | Depends on OCPSTRAT-2977; CNV scoping still open in VIRTCE-261 | VIRTSTRAT-862, VIRTCE-261 |
| **In-place resize stale throttling fix** | Upstream fix under review; workaround available (pod restart). No automated test yet, but current behavior should be manually confirmed and documented per UP-15/16/29 | Upstream PR pending |
| **Upgrade scenario (opt-in config survives upgrade)** | Requires dedicated upgrade CI job. Manual check required before GA | See Appendix C.1, Gap 3 |
| **Control-plane pool / master MCP** | Control-plane static pods are Burstable and would receive memory.low under TieredReservation; this is untested | See Appendix C.1, Gap 7 |
| **HyperShift / ROSA HCP worker configuration** | No MachineConfig API; NodePool KubeletConfig ConfigMap path is real but untested | See Appendix C.1, Gap 8 |

### 5.2 Delegated to Upstream

| Area | Reason |
|------|--------|
| **Kernel-level memory reclaim behavior** | Validated by upstream benchmarks |
| **Performance at scale (100+ pods/node)** | Covered by upstream benchmarks and separate performance testing |

**Note**: "kernel-level reclaim behavior" covers the kernel, not whether the feature meets its behavioral goals (throttle-before-OOM, noisy-neighbor protection) on RHCOS + CRI-O + OpenShift. Those require at least one behavioral test in the OpenShift suite (DIS-02). Feature owner sign-off is required before fully delegating behavioral goals 1–3 from OCPSTRAT-2977 to upstream benchmarks.

### 5.3 Manual Validation Only

| Area | Reason |
|------|--------|
| **Platform-specific kernel differences** | Spot-checked in platform CI, not dedicated tests |
| **Throttling factors 0.8 and 0.95** | OCPNODE-4841 covers these manually; E2E-04 covers 0.9 automatically |

---

## 6. Approach

### 6.1 Testing Levels

| Level | Description | Coverage | Priority |
|---|---|---|---|
| **Unit** | Covered by upstream Kubernetes (pkg/kubelet tests). Not duplicated here. | pkg/kubelet memory QoS logic | — |
| **Integration** | Tests against the MCO API and default kubelet configuration without requiring a full KubeletConfig rollout. No pod workload needed for the pure API validation case. | IT-01 (MCO rejects featureGates), IT-02 (default no-op behavior) | P0 |
| **System / E2E** | Full-stack tests: apply KubeletConfig via MCO, wait for MCP rollout, create pods, validate cgroup v2 knobs. Core of this test plan. | E2E-01 through E2E-20 | P0–P2 |
| **Negative** | Invalid configuration values — excluded from CI pending MCO preflight validation (Gap 11). Manual-only until MCO adds admission checks. | NEG-01, NEG-02 | P2 |
| **Disruptive** | Tests that intentionally cause node disruption: policy rollback triggers MCP rollout and node reboot (DIS-01); memory stress pushes usage past memory.high (DIS-02, `[Slow]`). Run in dedicated CI jobs. | DIS-01, DIS-02 | P1–P2 |

### 6.2 Testing Types

| Type | Description | Coverage | Priority |
|---|---|---|---|
| **Functional** | Validate memory protection (memory.min, memory.low) and throttling (memory.high) cgroup values match KEP-2570 formula for each QoS class | E2E-01, E2E-02, E2E-03, E2E-04, E2E-05, E2E-06, E2E-11, E2E-12 through E2E-20 | P0–P1 |
| **Configuration** | Validate MCO/KubeletConfig integration: apply, verify, cleanup. Tests memoryThrottlingFactor and memoryReservationPolicy fields round-trip through MCO | E2E-07, E2E-10 | P1 |
| **API Validation** | Validate MCO-level admission: rejects user-supplied featureGates in KubeletConfig | IT-01 | P0 |
| **Default / Regression** | Validate the feature is a no-op without KubeletConfig — the critical regression guard for every 5.1 cluster | IT-02 | P0 |
| **Observability** | Validate kubelet /metrics endpoint exposes Memory QoS metrics with correct values | E2E-08 | P1 |
| **Integration** | Validate interaction with node resources (kube-reserved memory.min) | E2E-09 | P1 |
| **Behavioral** | Validate actual throttle-before-OOM behavior: container pushed past memory.high shows memory.events.high > 0 and is not OOM killed | DIS-02 | P1 |
| **Rollback / Safety** | Validate policy change from TieredReservation to None clears stale cgroup values on the node | DIS-01 | P1 |
| **Negative** | Validate invalid memoryThrottlingFactor / memoryReservationPolicy values are rejected. Excluded from CI — see Gap 11 | NEG-01, NEG-02 | P2 |
| **Regression** | All P0–P1 automated tests run in OCP CI (Prow) nightly jobs and pre-merge checks to detect feature regression across builds | IT-01, IT-02, E2E-01 through E2E-20 | P0–P1 |

**Classification rules:**
- Does the test require a KubeletConfig rollout (MCP update)? → E2E or Disruptive
- Does the test need only the default cluster state? → Integration
- Does the test intentionally cause node reboot or memory stress? → Disruptive

### 6.3 Test Automation Approach

**Target Repository**: `openshift/origin`  
**Target Location**: `test/extended/node/memory_qos.go` (new file)  
**Framework**: Ginkgo v2 with Gomega assertions

**Test Pattern** (follows existing OpenShift node tests):
1. Create custom MCP for isolated test node
2. Apply KubeletConfig with Memory QoS settings via MCO
3. Wait for MCP rollout (15min timeout)
4. Create test pods and validate cgroup values
5. Cleanup KubeletConfig and MCP

Tests that share the same KubeletConfig (E2E-01 through E2E-06, E2E-08, E2E-11, E2E-12) should be grouped in a Ginkgo `Ordered` container with a single MCP rollout to reduce overall runtime.

**Reusable Helpers** (from `test/extended/node/node_utils.go`):
- `CreateCustomMCPForNode()` — create isolated MCP
- `ApplyKubeletConfigAndWaitForMCP()` — apply config and wait
- `CleanupKubeletConfig()` / `CleanupCustomMCP()` — cleanup
- `ExecOnNodeWithChroot()` — execute commands on node
- `getKubeletConfigFromNode()` — read kubelet config
- `SkipOnMicroShift()` / `SkipOnHyperShift()` — platform skips

**Implemented Helpers**:
- `getNodePageSize()` — read page size from the node via `getconf PAGESIZE`; do not assume 4096 bytes (arm64/IBM may use 65536)
- `readPodCgroupMemoryValue()` — read cgroup v2 integer memory knob (e.g. `memory.min`) for a pod cgroup
- `readContainerCgroupMemoryValue()` — read cgroup v2 integer memory knob for a container cgroup
- `readPodCgroupMemoryString()` — read cgroup v2 string memory knob (e.g. `memory.high` = "max") for a pod cgroup
- `readContainerMemoryEvents()` — read and parse `memory.events` key/value pairs for a container cgroup
- `calculateExpectedMemoryHigh()` — compute expected throttling value using node page size
- `ReadPodCgroupValue()` / `ReadContainerCgroupValue()` — exported variants used by other tests

### 6.4 Test Data

**Pod Configurations**:
- Guaranteed: requests.memory = limits.memory (256Mi), requests.cpu = limits.cpu (100m)
- Burstable: requests.memory < limits.memory (128Mi request, 512Mi limit)
- BestEffort: no requests or limits
- No limit: requests.memory set (128Mi), limits.memory unset
- Multi-container Burstable: 2 containers — container-1 requests 64Mi, container-2 requests 96Mi, limits.memory 256Mi each (pod-level sum = 160Mi request)
- Memory-stress pod (DIS-02): requests.memory=64Mi, limits.memory=512Mi; throttlingFactor=0.9; memory.high ≈ 467Mi (= 64Mi + 0.9×448Mi, page-aligned); allocate ~480Mi to exceed memory.high with ~32Mi margin below OOM kill threshold

**Configuration Values**:
- memoryThrottlingFactor: nil, 0.9, 1.0 (boundary), -0.1 (invalid), 1.5 (invalid)
- memoryReservationPolicy: None, TieredReservation, "InvalidPolicy" (invalid)

### 6.5 Test Environment Requirements

**Cluster Requirements**:
- OpenShift 5.1 or nightly builds with K8s 1.37
- Cgroups v2 enabled (default)
- At least 3 worker nodes (1 for testing, 2 for stability)
- MachineConfig API available (not HyperShift)

**Node Requirements**:
- 4+ CPU cores, 8+ GB memory
- Ready state with stable MCP

**Access Requirements**:
- admin kubeconfig with cluster-admin privileges
- Node access via debug pods (handled by framework)

---

## 7. Item Pass/Fail Criteria

### 7.1 Pass Criteria

A test case **passes** if:
1. All assertions succeed (actual values match expected values)
2. No unexpected errors or warnings in logs
3. Cleanup completes successfully
4. Test execution time within timeout (20min per test case)

**Specific Criteria by Test Type**:

**Memory Protection Tests** (E2E-01, E2E-02, E2E-03, E2E-12):
- ✅ Cgroup values match expected (tolerance: ±1 page; page size read from node)
- ✅ Pod QoS class correct
- ✅ Protection active at both pod and container cgroup levels

**Memory Throttling Tests** (E2E-04, E2E-05, E2E-06, DIS-02):
- ✅ memory.high calculated per KEP formula (tolerance: 1 page alignment; page size read from node)
- ✅ Guaranteed pods not throttled (memory.high = "max")
- ✅ DIS-02: memory.events.high counter increments after memory allocation exceeds memory.high; pod is not OOM killed

**Default Behavior Test** (IT-02):
- ✅ memory.min = 0, memory.low = 0, memory.high = max on node with no Memory QoS KubeletConfig, for all QoS classes

**Rollback and policy tests** (IT-01, DIS-01):
- IT-01: MCO rejects KubeletConfig containing featureGates.MemoryQoS with a non-empty Failure status condition; no MCP rollout triggered
- DIS-01: After switching from TieredReservation to None, verify at kubepods root (`kubepods.slice/memory.min` = 0, `kubepods.slice/memory.low` = 0) and Burstable QoS slice (`kubepods-burstable.slice/memory.low` = 0); a freshly scheduled Burstable pod also gets no protection. Note: original pod cgroup is gone after node reboot triggered by MCP rollout.

**Configuration Tests** (E2E-07, E2E-10):
- ✅ Valid configurations applied successfully
- ✅ Kubelet config reflects applied settings
- NEG-01 and NEG-02 (invalid field validation) are excluded from CI — see Appendix C.1, Gap 11

**Metrics Tests** (E2E-08):
- ✅ Metrics present and correct values at kubelet /metrics endpoint
- ✅ Metrics update after pod creation/deletion

### 7.2 Fail Criteria

A test case **fails** if:
1. Any assertion fails (actual ≠ expected)
2. Cgroup values incorrect or missing
3. MCO rollout fails or times out
4. Invalid configuration accepted without surfacing an error (validation tests)
5. Stale cgroup values after rollback (except the documented UP-28 container-level limitation)
6. Metrics missing or incorrect
7. DIS-02: Container is OOM killed instead of throttled when usage exceeds memory.high
8. Test cleanup fails (may indicate resource leak)

### 7.3 Failure Handling

| Condition | Action |
|---|---|
| Any P0 test fails | Stop. File a blocker. Root-cause before continuing. Feature not validated. |
| 1–2 P1 tests fail with workaround | Validated with known limitations. File high-priority bugs. |
| 3+ P1 tests fail, or no workaround | Not validated. Escalate to feature owner. |
| P2 test fails | Continue. File normal bug. Note in test report. |
| Previously passing test fails | Regression — escalate one priority level. |

### 7.4 Test Suite Pass Criteria

The **test suite passes** if:
- All 26 test cases pass (IT-01, IT-02, E2E-01 through E2E-20, NEG-01, NEG-02 manual, DIS-01, DIS-02)
- No critical bugs discovered
- Smoke tests (E2E-01, E2E-02, E2E-04, IT-02) pass on all platforms

---

## 8. Suspension Criteria and Resumption Requirements

### 8.1 Suspension Criteria

Testing will be **suspended** if:

1. **Any P0 test fails** (IT-01, IT-02, E2E-01, E2E-02, E2E-04) — the environment or feature is broken; further results are unreliable.

2. **Blocker Dependencies Not Met**:
   - OCPNODE-4800 not completed (OpenShift enablement)
   - MCO does not support memoryThrottlingFactor or memoryReservationPolicy fields
   - Kubernetes 1.37 not integrated into OpenShift 5.1

3. **Critical Infrastructure Issues**:
   - MCP rollout consistently failing across all test nodes
   - CRI-O or kubelet crashes when MemoryQoS configuration applied
   - Cgroups v2 not available on test nodes

4. **Test Environment Unavailable**:
   - No OpenShift 5.1 clusters available for testing
   - Node access unavailable (debug pods failing)

### 8.2 Resumption Requirements

Testing will **resume** when:

1. **Root cause identified and fixed**: The P0 failure is diagnosed and fixed, and the affected test passes on a clean re-run.
2. **Blocker resolved**: Dependency PRs merged, infrastructure issues fixed
3. **Environment restored**: Test cluster available and stable
4. **Notification sent**: QE team notified of resolution
5. **Re-validation**: Smoke tests (E2E-01, E2E-02, E2E-04, IT-02) pass before resuming full suite

---

## 9. Test Deliverables

### 9.1 Test Plan Document

- **File**: `testplan/memory-qos-test-plan.md` (this document)
- **Location**: `test/extended/node/testplan/` (adjacent to the automated tests, per OCPNODE-4840 convention)
- **Format**: Markdown, IEEE 829 compliant
- **Maintenance**: Updated with test results and any scope changes

### 9.2 Test Implementation

- **File**: `test/extended/node/memory_qos.go`
- **Location**: `openshift/origin` repository
- **Format**: Go source code, Ginkgo v2 tests
- **Test Count**: 26 test cases

| Deliverable | Description |
|---|---|
| This test plan | `test/extended/node/testplan/memory-qos-test-plan.md` |
| Automated test suite | `test/extended/node/memory_qos.go` — Ginkgo tests for all IT-01, IT-02, E2E-01 through E2E-20, DIS-01, DIS-02 test IDs |
| Test execution report | Pass/fail results per test ID, environment details, defects filed |
| Discovery findings | Documented output for manual-only cases (NEG-01, NEG-02, UP-manual cases) |

### 9.3 Test Results

- **Format**: JUnit XML, CI dashboard, Jira test execution updates
- **Frequency**: Per CI run, per nightly build
- **Storage**: OpenShift CI artifact storage, linked from OCPNODE-4800

### 9.4 Defect Reports

- **Tool**: Red Hat Jira
- **Format**: Bug issues linked to OCPSTRAT-2977 or OCPNODE-4800
- **Required Fields**: Steps to reproduce, expected vs actual, logs, cgroup values

### 9.5 Test Coverage Report

- **Content**: Test case → requirement traceability matrix
- **Format**: Markdown table in this test plan (Appendix B)
- **Update Frequency**: When test cases added/removed or requirements change

---

## 10. Testing Tasks

### 10.1 Integration Tests
> Tests against default cluster state or MCO API — no KubeletConfig rollout required.

| Test ID | Scenario | Objective | Priority |
|---|---|---|---|
| IT-01 | MCO rejects user-supplied `featureGates.MemoryQoS` in KubeletConfig | Verify MCO-level admission blocks users from toggling the MemoryQoS feature gate; no rollout triggered | P0 |
| IT-02 | Default no-op: no protection or throttling without KubeletConfig | Verify that on a node with no Memory QoS KubeletConfig, all pods receive memory.min=0, memory.low=0, memory.high=max | P0 |

### 10.2 E2E Functional Tests
> Full stack: apply KubeletConfig via MCO, wait for MCP rollout, create pods, validate cgroup v2 knobs.

| Test ID | Scenario | Objective | Priority |
|---|---|---|---|
| E2E-01 | Guaranteed pod receives memory.min protection | Pod with requests.memory=limits.memory receives memory.min=256Mi at pod and container cgroup level | P0 |
| E2E-02 | Burstable pod receives memory.low protection | Pod with requests.memory < limits.memory receives memory.low=128Mi; memory.min=0 | P0 |
| E2E-03 | BestEffort pod has no memory protection | Pod with no requests/limits receives memory.min=0, memory.low=0 | P1 |
| E2E-04 | Burstable pod memory.high calculated correctly | memory.high = `floor[(128Mi + 0.9*(512-128)Mi) / pageSize] * pageSize` with throttlingFactor=0.9 | P0 |
| E2E-05 | BestEffort pod memory.high based on node allocatable | memory.high = `floor[(0 + 0.9 * (nodeAllocatable - 0)) / pageSize] * pageSize` = `floor[0.9 * nodeAllocatable / pageSize] * pageSize` (request=0 for BestEffort) | P1 |
| E2E-06 | Guaranteed pod has no throttling | Guaranteed pod memory.high = "max" (no overcommit) | P1 |
| E2E-07 | throttlingFactor=nil disables throttling | Burstable pod memory.high = "max"; memory.low still set | P1 |
| E2E-08 | Kubelet metrics expose protected memory | `kubelet_memory_qos_node_memory_min_bytes` and `memory_low_bytes` present and correct at /metrics | P1 |
| E2E-09 | memory.min set for kube-reserved/system-reserved | kube-reserved cgroup memory.min matches configured kube-reserved memory value | P1 |
| E2E-10 | memoryReservationPolicy=None disables protection | Pods receive memory.min=0, memory.low=0 regardless of QoS class | P1 |
| E2E-11 | Pod with memory request but no limit gets protection and throttling | memory.low=128Mi; memory.high uses nodeAllocatable in formula | P1 |
| E2E-12 | Multi-container pod pod-level memory.low = sum of container requests | Pod-level memory.low = 160Mi (64Mi + 96Mi); container-1 memory.low = 64Mi; container-2 memory.low = 96Mi | P1 |
| E2E-13 | Memory protection propagates through QoS cgroup hierarchy | Burstable pod memory.low appears at container, pod, QoS slice, and kubepods root levels; kubepods root memory.min reflects Guaranteed pod contribution | P1 |
| E2E-14 | Burstable pod memory.low contribution removed when pod is deleted | kubepods-burstable.slice/memory.low decreases after Burstable pod deletion and matches remaining pod requests | P1 |
| E2E-15 | Burstable pod with request==limit but different CPU receives memory.low | QoS class is Burstable (not Guaranteed) when CPU requests differ from limits; memory.low=requests.memory | P1 |
| E2E-16 | throttlingFactor=1.0 sets memory.high equal to memory limit | memory.high = limits.memory at the boundary factor (page-aligned) | P1 |
| E2E-17 | memory.high correct for multiple request/limit combinations | Covers low, medium, and high overcommit ratios to verify the formula holds across the range | P1 |
| E2E-18 | Throttling applies independently of memoryReservationPolicy | With memoryReservationPolicy=None, memory.high is still set correctly; throttling is not gated on reservation policy | P1 |
| E2E-19 | All cgroup controls at pod and container level for Burstable pod | memory.low, memory.high, and memory.max are all set at both pod cgroup and container cgroup level | P1 |
| E2E-20 | memory.events file has expected counter keys | The memory.events file for a container cgroup contains the standard keys: anon, file, kernel, kernel_stack, pagetables, sec, slab, shmem, sock, zswap, zswapped, file_mapped, file_dirty, file_writeback, swapcached, anon_thp, file_thp, shmem_thp, inactive_anon, active_anon, inactive_file, active_file, unevictable, slab_reclaimable, slab_unreclaimable, pgfault, pgmajfault, pgrefill, pgscan, pgsteal, pgactivate, pgdeactivate, pglazyfree, pglazyfreed, zswpin, zswpout, thp_fault_alloc, thp_collapse_alloc, workingset_refault_anon, workingset_refault_file, workingset_activate_anon, workingset_activate_file, workingset_restore_anon, workingset_restore_file, workingset_nodereclaim, high, max, oom, oom_kill | P2 |

### 10.3 Negative / Error Handling Tests
> ⚠️ Excluded from CI — MCO does not validate upstream kubelet fields; invalid values degrade the node. Manual only until Gap 11 is resolved.

| Test ID | Scenario | Objective | Priority |
|---|---|---|---|
| NEG-01 | Invalid memoryThrottlingFactor (e.g. -0.1 or 1.5) | Confirm current behavior: MCO accepts at admission; kubelet rejects post-rollout leaving node/MCP degraded. Document exact error. | P2 |
| NEG-02 | Invalid memoryReservationPolicy (e.g. "InvalidPolicy") | Same as NEG-01. Document error message and recovery path. | P2 |

### 10.4 E2E Disruptive Tests
> ⚠️ Node-level operations. Dedicated CI jobs only.

| Test ID | Scenario | Objective | Priority |
|---|---|---|---|
| DIS-01 | Policy change from TieredReservation to None clears stale cgroup values | After MCP rollout + node reboot, kubepods root and burstable slice memory.low = 0; new pod gets no protection | P1 |
| DIS-02 | Container pushed past memory.high is throttled, not OOM killed | memory.events.high > 0 after allocating ~480Mi into a pod with limits=512Mi and memory.high ≈ 467Mi; pod remains Running with no OOM kill | P1 |

### Execution Order

| Phase | Test IDs | Type | Gate |
|---|---|---|---|
| 1 | IT-01, IT-02 | Integration | Default behavior and MCO API admission confirmed |
| 2 | E2E-01, E2E-02, E2E-03 | E2E | Core memory protection validated (Ordered container) |
| 3 | E2E-04, E2E-05, E2E-06 | E2E | Memory throttling validated |
| 4 | E2E-07, E2E-08, E2E-09, E2E-10, E2E-11, E2E-12 | E2E | Full functional coverage |
| 5 | NEG-01, NEG-02 | Negative | Error handling (manual only — excluded from CI) |
| 6 | DIS-01 | Disruptive | Policy rollback with MCP rollout and node reboot |
| 7 | DIS-02 | Disruptive | Memory stress / throttle-before-OOM behavior `[Slow]` |

**Phases 1–3 are P0 blockers.** Do not proceed to later phases if these fail.

### 10.5 Test Implementation Tasks

| Task ID | Task Description | Estimated Effort | Dependencies | Owner |
|---------|------------------|------------------|--------------|-------|
| TASK-01 | Create `memory_qos.go` test file skeleton | 2 hours | None | QE Engineer |
| TASK-02 | Implement new test helpers (cgroup readers, page-size reader, metric validators, memory stressor) | 10 hours | TASK-01 | QE Engineer |
| TASK-03 | Implement IT-01, IT-02 (integration tests) | 4 hours | TASK-02 | QE Engineer |
| TASK-04 | Implement E2E-01 through E2E-06, E2E-08, E2E-11, E2E-12 (grouped in Ordered container) | 20 hours | TASK-02 | QE Engineer |
| TASK-05 | Implement E2E-07, E2E-09, E2E-10 (configuration tests) | 8 hours | TASK-02 | QE Engineer |
| TASK-06 | Implement DIS-01 (policy rollback) | 4 hours | TASK-02 | QE Engineer |
| TASK-07 | Implement DIS-02 (behavioral throttling under pressure) | 8 hours | TASK-02 | QE Engineer |
| TASK-08 | Code review and refinement | 4 hours | TASK-03–07 | QE Team |
| TASK-09 | Local validation on test cluster | 8 hours | TASK-08 | QE Engineer |
| TASK-10 | PR submission to openshift/origin | 2 hours | TASK-09 | QE Engineer |

**Total Effort**: ~70 hours (~2 weeks for 1 engineer)

### 10.6 Test Execution Tasks

| Task ID | Task Description | Estimated Duration | Dependencies | Owner |
|---------|------------------|--------------------|--------------|-------|
| EXEC-01 | Execute Phase 1–3 (IT-01, IT-02, E2E-01 through E2E-06) | 2 hours | OCPNODE-4800 complete | CI System |
| EXEC-02 | Execute Phase 4 (E2E-07 through E2E-12) | 2 hours | EXEC-01 pass | CI System |
| EXEC-03 | Execute Phase 6–7 (DIS-01, DIS-02) | 1.5 hours | EXEC-02 pass | CI System |
| EXEC-04 | Execute full suite on AWS amd64 | 4 hours | EXEC-03 pass | CI System |
| EXEC-05 | Execute full suite on AWS arm64 (validate arm64 page size handling) | 4 hours | EXEC-04 pass | CI System |
| EXEC-06 | Execute full suite on Azure, GCP | 4 hours each | EXEC-04 pass | CI System |
| EXEC-07 | Execute NEG-01, NEG-02 manually | 2 hours | EXEC-04 pass | QE Engineer |
| EXEC-08 | Analyze results and file bugs | 4 hours | EXEC-06, EXEC-07 complete | QE Engineer |

**Total Execution Time**: ~25 hours across platforms (parallelizable)

### 10.7 Test Maintenance Tasks

| Task ID | Task Description | Frequency | Owner |
|---------|------------------|-----------|-------|
| MAINT-01 | Review test failures in CI | Daily | QE Engineer |
| MAINT-02 | Update test plan with new requirements | As needed | QE Engineer |
| MAINT-03 | Update tests for API changes | Per upstream rebase | QE Engineer |
| MAINT-04 | Add tests for new Memory QoS features | Per feature addition | QE Engineer |

---

## 11. Environmental Needs

### 11.1 Hardware

**Test Cluster Nodes**:
- **Control Plane**: 3 nodes, 4 vCPU, 16 GB RAM each (standard OCP requirements)
- **Worker Nodes**: Minimum 3 nodes, requirements:
  - 4+ vCPU per node
  - 8+ GB RAM per node
  - 50+ GB storage per node
- **Platform**: Any supported IaaS (AWS, Azure, GCP) or bare metal

### 11.2 Software

**Required Software**:
- OpenShift 5.1 (with Kubernetes 1.37)
- RHEL CoreOS (latest for OCP 5.1)
- CRI-O (version shipped with OCP 5.1)
- Machine Config Operator (OCP 5.1)

**Development Tools**:
- Go 1.26+ (for test development; matches origin's go.mod)
- `oc` CLI (OCP 5.1)
- `git` (for repository access)

### 11.3 Test Tools and Frameworks

**Test Framework**:
- Ginkgo v2 (BDD testing framework)
- Gomega (assertion library)
- OpenShift test utilities (`test/extended/util`)

**CI Integration**:
- OpenShift CI infrastructure
- Prow (CI orchestration)
- JUnit XML reporting

### 11.4 Network and Access

**Network Requirements**:
- Internet access for image pulls (registry.k8s.io, quay.io)
- Internal cluster networking (pod-to-pod, pod-to-service)
- Node access via debug pods

**Access Requirements**:
- `cluster-admin` kubeconfig
- GitHub access to openshift/origin repository
- Jira access for issue tracking
- OpenShift CI access for job monitoring

---

## 12. Responsibilities

### 12.1 Test Development

| Role | Responsibility | Contact |
|------|----------------|---------|
| **QE Engineer (Primary)** | Implement test cases, write test code, local validation | TBD |
| **QE Lead** | Review test plan, approve test implementation | TBD |
| **Node Team Developer** | Provide technical guidance on Memory QoS behavior | TBD |

### 12.2 Test Execution

| Role | Responsibility | Contact |
|------|----------------|---------|
| **CI System** | Execute tests on every PR and nightly build | OpenShift CI |
| **QE Engineer** | Monitor CI results, triage failures | TBD |
| **QE Engineer** | Execute manual validation tests (NEG-01, NEG-02) | TBD |

### 12.3 Defect Management

| Role | Responsibility | Contact |
|------|----------------|---------|
| **QE Engineer** | File bugs, verify fixes | TBD |
| **Node Team Developer** | Fix bugs, provide patches | TBD |
| **Product Manager** | Prioritize bugs, defer non-critical issues | TBD |

### 12.4 Sign-off and Approval

| Role | Responsibility | Contact |
|------|----------------|---------|
| **QE Lead** | Sign off on test completion | TBD |
| **Node Team Lead** | Sign off on feature readiness | TBD |
| **Product Manager** | Approve GA release | TBD |

---

## 13. Staffing and Training Needs

### 13.1 Staffing Requirements

**Test Development**: 1 QE Engineer, ~2 weeks (70 hours)  
**Test Execution**: CI automation + 0.5 QE Engineer for monitoring  
**Test Maintenance**: 0.25 QE Engineer ongoing

**Total**: ~1.5 QE Engineer FTE for initial implementation and first release cycle

### 13.2 Skills Required

**QE Engineer**:
- ✅ Go programming (Ginkgo test framework)
- ✅ Kubernetes concepts (pods, QoS, cgroups)
- ✅ Linux cgroups v2 (memory controller)
- ✅ OpenShift architecture (MCO, MachineConfig, KubeletConfig)
- ✅ Git and GitHub workflow
- ⚠️ KEP-2570 specifics (training needed)
- ⚠️ OpenShift node test patterns (reference existing tests)

### 13.3 Training Required

| Topic | Duration | Format | Audience |
|-------|----------|--------|----------|
| **KEP-2570 Deep Dive** | 2 hours | Technical presentation | QE Team |
| **OpenShift Node Testing Patterns** | 1 hour | Code walkthrough | QE Engineer |
| **Cgroups v2 Memory Controller** | 1 hour | Documentation + hands-on | QE Engineer |
| **MCO KubeletConfig Workflow** | 1 hour | Demo + practice | QE Engineer |

**Training Resources**:
- KEP-2570 README: https://github.com/kubernetes/enhancements/blob/master/keps/sig-node/2570-memory-qos/README.md
- Upstream tests: kubernetes/kubernetes test/e2e_node/memory_qos_test.go
- Existing OpenShift tests: test/extended/node/node_sizing.go, system_compressible.go
- Linux cgroups v2 docs: https://docs.kernel.org/admin-guide/cgroup-v2.html

---

## 14. Schedule

### 14.1 Test Development Schedule

| Phase | Start Date | End Date | Duration | Status |
|-------|------------|----------|----------|--------|
| **Planning / test plan revision** | 2026-10-28 | 2026-12-03 | 5 weeks | Complete |
| **Implementation** | 2026-11-20 | 2026-12-03 | 2 weeks | In progress |
| **Review** | 2026-12-04 | 2026-12-05 | 2 days | Pending |
| **Merge** | 2026-12-06 | 2026-12-06 | 1 day | Pending |

**Assumption**: OCPNODE-4800 (OpenShift enablement) is in Testing as of November 2026.

### 14.2 Test Execution Schedule

| Phase | Start Date | End Date | Duration | Deliverable |
|-------|------------|----------|----------|-------------|
| **Smoke Tests** | 2026-12-07 | 2026-12-07 | 1 day | Critical path validated |
| **Full Suite** | 2026-12-08 | 2026-12-11 | 4 days | All tests pass |
| **Platform Coverage** | 2026-12-12 | 2026-12-18 | 1 week | AWS/Azure/GCP/arm64 validated |
| **Regression** | 2026-12-19 | 2026-12-20 | 2 days | Default behavior confirmed |
| **Sign-off** | 2026-12-21 | 2026-12-22 | 2 days | QE approval |

**OpenShift 5.1 Target**: December 2026 (GA)

### 14.3 Milestones

| Milestone | Date | Criteria |
|-----------|------|----------|
| **Test Plan Approved** | 2026-12-05 | Stakeholder sign-off |
| **Test Code Merged** | 2026-12-06 | PR merged to openshift/origin |
| **Smoke Tests Pass** | 2026-12-07 | E2E-01, E2E-02, E2E-04, IT-02 pass |
| **Full Suite Pass** | 2026-12-11 | All 18 tests pass |
| **Platform Validation** | 2026-12-18 | Tests pass on AWS/Azure/GCP/arm64 |
| **QE Sign-off** | 2026-12-22 | QE approves GA readiness |

---

## 15. Risks and Contingencies

### 15.1 Technical Risks

| Risk | Probability | Impact | Mitigation | Contingency |
|------|-------------|--------|------------|-------------|
| **OCPNODE-4800 delayed** | Low (status: Testing) | High | Track epic closely, coordinate with node team | Defer tests to 5.2 if not ready |
| **MCO doesn't support new KubeletConfig fields** | Low | High | Verify API schema early | Implement manual kubelet config tests |
| **In-place resize bug affects tests** | Medium | Low | Avoid in-place resize in IT/E2E/DIS test cases | Document known limitation; add UP-15/16/29 as manual checks |
| **DIS-02 behavioral test is flaky under CI load** | Medium | Medium | Use stress tool with deterministic allocation; set sufficient memory.high headroom | Lower throttlingFactor or increase limits if flaky |
| **Default behavior test (IT-02) passes vacuously** | Low | High | Explicitly verify no KubeletConfig is applied before reading cgroup values | Fail fast if any MCP with Memory QoS config exists on node |
| **arm64 page size assumption breaks formula tests** | Low | Medium | Use `getNodePageSize()` helper; never hardcode 4096 | Add explicit page-size assertion in test setup |

### 15.2 Schedule Risks

| Risk | Probability | Impact | Mitigation | Contingency |
|------|-------------|--------|------------|-------------|
| **Test implementation takes longer** | Medium | Medium | Start early, weekly progress checks | Request additional QE resource |
| **OpenShift 5.1 rebase delayed** | Low | High | Monitor rebase schedule | Adjust test timeline |
| **CI infrastructure issues** | Medium | Low | Use backup clusters | Manual execution on dev cluster |
| **Test failures due to bugs** | High | Medium | Expected; file bugs promptly | Prioritize P1 bugs with node team |

### 15.3 Resource Risks

| Risk | Probability | Impact | Mitigation | Contingency |
|------|-------------|--------|------------|-------------|
| **QE Engineer unavailable** | Low | High | Cross-train team member | Assign backup engineer |
| **Test cluster unavailable** | Low | Medium | Use multiple clusters | Request priority cluster access |
| **Expertise gap on Memory QoS** | Medium | Medium | Training sessions, pair programming | Engage node team for guidance |

### 15.4 Contingency Triggers

**Trigger for escalation**:
- Critical test failures persisting > 3 days
- Blocker bugs discovered < 2 weeks before GA
- Test implementation > 50% over estimate

**Escalation Path**:
1. QE Engineer → QE Lead
2. QE Lead → Node Team Lead + Product Manager
3. Weekly stakeholder sync if issues unresolved

---

## 16. Approvals

### 16.1 Test Plan Approval

| Role | Name | Signature | Date |
|------|------|-----------|------|
| **QE Lead** | TBD | _Pending_ | TBD |
| **Node Team Lead** | TBD | _Pending_ | TBD |
| **Product Manager** | TBD | _Pending_ | TBD |

### 16.2 Test Completion Approval

| Role | Name | Signature | Date |
|------|------|-----------|------|
| **QE Engineer** | TBD | _Pending_ | TBD |
| **QE Lead** | TBD | _Pending_ | TBD |

### 16.3 GA Release Approval

| Role | Name | Signature | Date |
|------|------|-----------|------|
| **QE Lead** | TBD | _Pending_ | TBD |
| **Node Team Lead** | TBD | _Pending_ | TBD |
| **Product Manager** | TBD | _Pending_ | TBD |

---

## Appendix A: Detailed Test Cases

### Test Case Summary

| Test ID | Priority | Category | Test Scenario |
|---------|----------|----------|---------------|
| IT-01 | P0 | Integration | MCO rejects user-supplied `featureGates.MemoryQoS` in KubeletConfig |
| IT-02 | P0 | Integration | Default no-op: no protection or throttling without KubeletConfig |
| E2E-01 | P0 | E2E | Guaranteed pod gets memory.min = requests.memory |
| E2E-02 | P0 | E2E | Burstable pod gets memory.low = requests.memory |
| E2E-03 | P1 | E2E | BestEffort pod has no memory protection |
| E2E-04 | P0 | E2E | Burstable pod gets correct memory.high with throttlingFactor=0.9 |
| E2E-05 | P1 | E2E | BestEffort pod gets memory.high based on node allocatable |
| E2E-06 | P1 | E2E | Guaranteed pod has no memory.high (throttling disabled) |
| E2E-07 | P1 | E2E | memoryThrottlingFactor=nil disables throttling (memory.high=max) |
| E2E-08 | P1 | E2E | Kubelet metrics expose protected memory |
| E2E-09 | P1 | E2E | memory.min set for kube-reserved/system-reserved |
| E2E-10 | P1 | E2E | memoryReservationPolicy=None disables protection |
| E2E-11 | P1 | E2E | Pod with memory request but no limit gets protection and throttling |
| E2E-12 | P1 | E2E | Multi-container pod-level sum equals sum of container requests |
| NEG-01 | P2 | Negative | Invalid memoryThrottlingFactor — excluded from CI (Gap 11) |
| NEG-02 | P2 | Negative | Invalid memoryReservationPolicy — excluded from CI (Gap 11) |
| E2E-13 | P1 | E2E | Memory protection propagates through QoS cgroup hierarchy (UP-05, UP-26) |
| E2E-14 | P1 | E2E | Burstable pod memory.low contribution removed when pod is deleted (UP-27) |
| E2E-15 | P1 | E2E | Burstable pod with request==limit but different CPU receives memory.low (UP-25) |
| E2E-16 | P1 | E2E | throttlingFactor=1.0 sets memory.high equal to memory limit (UP-10) |
| E2E-17 | P1 | E2E | memory.high correct for multiple request/limit combinations (UP-18) |
| E2E-18 | P1 | E2E | Throttling applies independently of memoryReservationPolicy (UP-20) |
| E2E-19 | P1 | E2E | All cgroup controls at pod and container level for Burstable pod (UP-06) |
| E2E-20 | P2 | E2E | memory.events file has expected counter keys (UP-13) |
| DIS-01 | P1 | Disruptive | Policy change from TieredReservation to None clears stale values |
| DIS-02 | P1 | Disruptive | Container pushed past memory.high is throttled (not OOM killed) `[Slow]` |

### Detailed Test Cases

| Test ID | Priority | Test Scenario | Preconditions | Test Steps / Input | Expected Result | Automation Approach | Jira / PR Traceability |
|---------|----------|---------------|---------------|--------------------|-----------------|--------------------|----------------------|
| **IT-01** | **P0** | MCO rejects user-supplied `featureGates.MemoryQoS` in KubeletConfig | - OpenShift 5.1 cluster<br>- MCO running and healthy | 1. Create a KubeletConfig resource containing `featureGates.MemoryQoS: false`<br>2. Apply the KubeletConfig<br>3. Poll the KubeletConfig resource status for a Failure condition<br>4. Verify no MCP rollout is triggered<br>5. Verify existing MemoryQoS-related cgroup values are unchanged<br>6. Delete the KubeletConfig | - KubeletConfig status contains a Failure condition indicating featureGates is not allowed<br>- No MCP rollout triggered<br>- Existing configuration unchanged | MCO-level validation. This tests that MCO disallows featureGates in KubeletConfig — there is no Kubernetes API-level admission block. The MemoryQoS gate cannot be disabled by users; rollback is via policy (E2E-10/DIS-01). | OCPSTRAT-2977, OCPNODE-4800 |
| **IT-02** | **P0** | Default no-op: no protection or throttling without KubeletConfig | - Worker node with no Memory QoS KubeletConfig applied<br>- Confirm no existing Memory QoS MachineConfig on the pool | 1. Verify no Memory QoS KubeletConfig is applied to the worker pool (read kubelet config from node; confirm memoryReservationPolicy=None, memoryThrottlingFactor=nil)<br>2. Create Guaranteed pod (256Mi)<br>3. Create Burstable pod (128Mi request, 512Mi limit)<br>4. Create BestEffort pod<br>5. For each pod, read memory.min, memory.low, memory.high<br>6. Delete pods | - All pods: memory.min = 0, memory.low = 0, memory.high = max<br>- Kubelet config confirms memoryReservationPolicy=None and memoryThrottlingFactor=nil | Does not need a custom MCP or config rollout. Fail fast if any existing Memory QoS config is found on the node — that would invalidate the precondition. This test must run before any Memory QoS KubeletConfig is applied by other tests in the suite. | OCPSTRAT-2977, OCPNODE-4801 |
| **E2E-01** | **P0** | Guaranteed pod receives memory.min protection equal to memory request | - Cluster with cgroups v2<br>- memoryReservationPolicy=TieredReservation<br>- Worker node available | 1. Create custom MCP for test node via `CreateCustomMCPForNode()`<br>2. Apply KubeletConfig: `memoryReservationPolicy=TieredReservation, memoryThrottlingFactor=0.9`<br>3. Wait for MCP rollout via `CreateOrUpdateKubeletConfig()` + `WaitForMCPUpdating()` + `WaitForMCP()`<br>4. Read page size from node via `getNodePageSize()`<br>5. Create Guaranteed pod: `requests.memory=256Mi, limits.memory=256Mi, requests.cpu=100m, limits.cpu=100m`<br>6. Wait for pod Running and get pod UID<br>7. Read pod cgroup `memory.min` via `readPodCgroupMemoryValue()`<br>8. Read container cgroup `memory.min` via `readContainerCgroupMemoryValue()`<br>9. Delete pod and cleanup | - Pod cgroup `memory.min` = 256Mi (page-aligned)<br>- Container cgroup `memory.min` = 256Mi<br>- Pod cgroup `memory.low` = 0 or not set<br>- Container cgroup `memory.high` = "max" (Guaranteed pods not throttled)<br>- Pod has QoSClass=Guaranteed | Group in `Ordered` container with E2E-02–E2E-06, E2E-08, E2E-11, E2E-12. Use `getNodePageSize()` for tolerance. Guaranteed QoS requires cpu requests=limits in addition to memory requests=limits. | OCPSTRAT-2977, OCPNODE-4800, OCPNODE-4801, k/k#137719 |
| **E2E-02** | **P0** | Burstable pod receives memory.low protection equal to memory request | - Cluster with cgroups v2<br>- memoryReservationPolicy=TieredReservation | 1. (Reuse MCP from E2E-01 Ordered container)<br>2. Create Burstable pod: `requests.memory=128Mi, limits.memory=512Mi`<br>3. Read pod/container `memory.low` via `readPodCgroupMemoryValue()` / `readContainerCgroupMemoryValue()`<br>4. Read pod/container `memory.min`<br>5. Cleanup | - Pod cgroup `memory.low` = 128Mi (page-aligned)<br>- Container `memory.low` = 128Mi<br>- Pod cgroup `memory.min` = 0<br>- Pod QoSClass=Burstable | Reuse MCP from Ordered container. | OCPSTRAT-2977, k/k#137719 |
| **E2E-03** | **P1** | BestEffort pod has no memory protection | - Cluster with cgroups v2<br>- memoryReservationPolicy=TieredReservation | 1. (Reuse MCP from Ordered container)<br>2. Create BestEffort pod: no requests/limits<br>3. Read memory.min/memory.low<br>4. Cleanup | - memory.min = 0<br>- memory.low = 0<br>- QoSClass=BestEffort | Reuse helpers | OCPSTRAT-2977 |
| **E2E-04** | **P0** | Burstable pod memory.high calculated correctly | - memoryReservationPolicy=TieredReservation<br>- throttlingFactor=0.9 | 1. (Reuse MCP from Ordered container)<br>2. Create pod: requests=128Mi, limits=512Mi<br>3. Read memory.high<br>4. Calculate expected via `calculateExpectedMemoryHigh(128Mi, 512Mi, pageSize, 0.9)`<br>5. Verify match | - memory.high = `floor[(128Mi + 0.9*(512-128)Mi) / pageSize] * pageSize`<br>- Tolerance: ±1 page | `calculateExpectedMemoryHigh()` uses node page size | OCPSTRAT-2977, k/k#137719 |
| **E2E-05** | **P1** | BestEffort pod memory.high based on node allocatable | - memoryReservationPolicy=TieredReservation<br>- throttlingFactor=0.9 | 1. (Reuse MCP from Ordered container)<br>2. Get node allocatable from API<br>3. Create BestEffort pod<br>4. Read memory.high<br>5. Verify: `floor[0.9 * nodeAllocatable / pageSize] * pageSize` | - memory.high = calculated per formula | Get node allocatable from API; use node page size | OCPSTRAT-2977 |
| **E2E-06** | **P1** | Guaranteed pod no throttling | - memoryReservationPolicy=TieredReservation<br>- throttlingFactor=0.9 | 1. (Reuse MCP from Ordered container)<br>2. Create Guaranteed pod<br>3. Read memory.high<br>4. Verify "max" | - memory.high = "max"<br>- No throttling | Read cgroup value | OCPSTRAT-2977 |
| **E2E-07** | **P1** | throttlingFactor=nil disables throttling | - memoryReservationPolicy=TieredReservation | 1. Apply config: throttlingFactor=nil<br>2. Wait for MCP rollout<br>3. Create Burstable pod: requests=128Mi, limits=512Mi<br>4. Read memory.high<br>5. Verify memory.high="max"<br>6. Verify memory.low still set | - memory.high = "max"<br>- memory.low = 128Mi<br>- Protection and throttling are independent | Beta default behavior (throttlingFactor defaults to nil) | OCPSTRAT-2977, k/k#139530 |
| **E2E-08** | **P1** | Kubelet metrics expose protected memory | - memoryReservationPolicy=TieredReservation<br>- Kubelet metrics endpoint accessible | 1. (Reuse MCP from Ordered container with E2E-01)<br>2. Query kubelet `/metrics` on the target test node and record baseline values for `kubelet_memory_qos_node_memory_min_bytes` and `kubelet_memory_qos_node_memory_low_bytes`<br>3. Create Guaranteed pod (requests=limits=256Mi, cpu=100m) **pinned to the target test node** via `nodeName` field<br>4. Create Burstable pod (requests=128Mi, limits=512Mi) **pinned to the same target test node**<br>5. Query kubelet `/metrics` on the target node again<br>6. Verify `min_bytes` increased from baseline by at least 256Mi and `low_bytes` increased by at least 128Mi<br>7. Delete both pods<br>8. Query metrics again and verify both values decreased from post-creation values | - `kubelet_memory_qos_node_memory_min_bytes` increases by ≥ 268435456 after Guaranteed pod creation<br>- `kubelet_memory_qos_node_memory_low_bytes` increases by ≥ 134217728 after Burstable pod creation<br>- Both values decrease (or return near baseline) after pod deletion | Query kubelet metrics. Parse Prometheus format. Pin pods to the queried node so the metric reflects the pods under test. Measure delta from pre-pod baseline to avoid pre-existing pod usage satisfying checks. Note: in-cluster Prometheus scraping is a gap (Appendix C.1, Gap 9). | OCPSTRAT-2977, k/k#137719 |
| **E2E-09** | **P1** | memory.min for kube-reserved/system-reserved | - memoryReservationPolicy=TieredReservation<br>- enforceNodeAllocatable configured for kube-reserved or system-reserved | 1. Apply KubeletConfig with kubeReserved and enforceNodeAllocatable=["kube-reserved"]<br>2. Read kubelet config from node to get actual reserved value and cgroup path<br>3. Read `memory.min` from the kube-reserved cgroup path returned by the config (do not hardcode path or value)<br>4. Verify memory.min matches reserved value | - kube-reserved cgroup memory.min = configured kube-reserved memory value<br>- cgroup path derived from node config | Do not hardcode 1Gi or kubereserved.slice path; derive from actual kubelet config | OCPSTRAT-2977 |
| **E2E-10** | **P1** | reservationPolicy=None disables protection | - Prior pod with TieredReservation and protection values set | 1. Apply config: memoryReservationPolicy=None<br>2. Wait for MCP rollout<br>3. Create Guaranteed pod<br>4. Read memory.min and memory.low<br>5. Verify both are 0 | - memory.min = 0<br>- memory.low = 0<br>- Throttling behavior is independent of this policy | Test policy control. Throttling (memory.high) is controlled by memoryThrottlingFactor, not memoryReservationPolicy. | OCPSTRAT-2977, k/k#137719, k/k#137584 |
| **E2E-11** | **P1** | Pod with memory request but no limit gets protection and throttling | - memoryReservationPolicy=TieredReservation<br>- throttlingFactor=0.9 | 1. (Reuse MCP from Ordered container)<br>2. Get node allocatable from API<br>3. Create Burstable pod: requests=128Mi, no memory limit<br>4. Read memory.low and memory.high<br>5. Verify: memory.low = 128Mi; memory.high = `floor[(128Mi + 0.9 * (effectiveLimit - 128Mi)) / pageSize] * pageSize` where effectiveLimit ≤ nodeAllocatable | - memory.low = 128Mi<br>- memory.high = calculated with nodeAllocatable as the effective limit | Edge case: no limit → nodeAllocatable (minus eviction reservation) substituted as effectiveLimit. The formula retains the request term: `request + factor * (effectiveLimit - request)`. | OCPSTRAT-2977 |
| **E2E-12** | **P1** | Multi-container pod pod-level memory.low = sum of container requests | - memoryReservationPolicy=TieredReservation<br>- Burstable multi-container pod | 1. (Reuse MCP from Ordered container with E2E-01)<br>2. Create Burstable pod with 2 containers: container-1 requests=64Mi limits=256Mi; container-2 requests=96Mi limits=256Mi<br>3. Read pod-level memory.low<br>4. Read each container-level memory.low<br>5. Cleanup | - Pod-level memory.low = 160Mi (sum of 64Mi+96Mi container requests, page-aligned)<br>- container-1 memory.low = 64Mi; container-2 memory.low = 96Mi<br>- Total pod-level sum = sum of individual container requests | Addresses UP-04 and UP-05 from upstream case inventory. Different container requests verify per-container tracking, not shared equal values. | OCPSTRAT-2977, k/k#137719 |
| **NEG-01** | **P2** | Invalid memoryThrottlingFactor — excluded from CI | - OpenShift cluster<br>- Admin access<br>- Custom MCP targeting a worker node | 1. Create custom MCP and KubeletConfig with `memoryThrottlingFactor: -0.1`<br>2. Apply and wait up to 2 minutes<br>3. Run: `oc get kubeletconfig <name> -o jsonpath='{.status.conditions}'`<br>4. Run: `oc get mcp <name> -o jsonpath='{.status.conditions}'`<br>5. Check node kubelet logs: `oc debug node/<name> -- chroot /host journalctl -u kubelet --since "5 min ago"`<br>6. Document the exact error message and MCP/node state<br>7. Delete the KubeletConfig and wait for MCP recovery | - KubeletConfig status shows Failure condition at admission, OR<br>- MCP enters Degraded state with error referencing invalid throttlingFactor<br>- Kubelet log contains validation error<br>- Node may require manual recovery if MCP is left degraded<br>- Document exact error message for Gap 11 tracking | **Manual only — excluded from CI.** MCO currently passes invalid values through; kubelet rejects them post-rollout, leaving MCP degraded. See Appendix C.1, Gap 11. Test once per OCP release to track when MCO adds preflight validation. | OCPSTRAT-2977, k/k#137584 |
| **NEG-02** | **P2** | Invalid memoryReservationPolicy — excluded from CI | - OpenShift cluster<br>- Admin access<br>- Custom MCP targeting a worker node | 1. Create custom MCP and KubeletConfig with `memoryReservationPolicy: "InvalidPolicy"`<br>2. Apply and wait up to 2 minutes<br>3. Run: `oc get kubeletconfig <name> -o jsonpath='{.status.conditions}'`<br>4. Run: `oc get mcp <name> -o jsonpath='{.status.conditions}'`<br>5. Check node kubelet logs: `oc debug node/<name> -- chroot /host journalctl -u kubelet --since "5 min ago"`<br>6. Document the exact error message and MCP/node state<br>7. Delete the KubeletConfig and wait for MCP recovery | - KubeletConfig status shows Failure condition at admission, OR<br>- MCP enters Degraded state with error referencing invalid memoryReservationPolicy<br>- Kubelet log contains validation error<br>- Node may require manual recovery if MCP is left degraded<br>- Document exact error message for Gap 11 tracking | **Manual only — excluded from CI.** Same rationale as NEG-01. See Appendix C.1, Gap 11. | OCPSTRAT-2977, k/k#137584 |
| **DIS-01** | **P1** | Policy change from TieredReservation to None clears stale values | - Cluster configured with TieredReservation, running pods have protection values | 1. Configure TieredReservation<br>2. Create Burstable pod; verify pod memory.low > 0 and `kubepods-burstable.slice/memory.low` > 0<br>3. Delete pod; change config to memoryReservationPolicy=None<br>4. Wait for MCP rollout (node drains and reboots; original pod cgroup no longer exists)<br>5. Read kubepods root cgroup: `kubepods.slice/memory.min` and `kubepods.slice/memory.low`<br>6. Read `kubepods-burstable.slice/memory.low`<br>7. Create new Burstable pod; read its memory.min and memory.low | - `kubepods.slice/memory.min` = 0<br>- `kubepods.slice/memory.low` = 0<br>- `kubepods-burstable.slice/memory.low` = 0<br>- New pod memory.min = 0, memory.low = 0 | On OCP, KubeletConfig rollout drains and reboots the node, so the original pod's cgroup is gone after rollout. Verify at kubepods root and QoS slice level instead of the stale pod cgroup. | OCPSTRAT-2977, k/k#137719, k/k#139377, k/k#138903 |
| **DIS-02** | **P1** | Container pushed past memory.high is throttled, not OOM killed `[Slow]` | - memoryReservationPolicy=TieredReservation<br>- throttlingFactor=0.9<br>- Burstable pod with known memory.high value | 1. Apply KubeletConfig: memoryReservationPolicy=TieredReservation, throttlingFactor=0.9<br>2. Wait for MCP rollout<br>3. Calculate memory.high for pod: requests=64Mi, limits=256Mi → memory.high ≈ 236.8Mi (= 64Mi + 0.9×192Mi, page-aligned)<br>4. Create pod and confirm memory.high cgroup value<br>5. Allocate 240 MiB inside the container by writing to a memory-backed emptyDir mounted at `/dev/shm`: `dd if=/dev/zero of=/dev/shm/m bs=1M count=240` (tmpfs, counted against the cgroup)<br>6. Read `memory.events` file for the container cgroup<br>7. Verify high counter is non-zero<br>8. Verify pod is still Running (not OOM killed)<br>9. Verify container restartCount = 0 (OOM kill increments restartCount; throttling does not)<br>10. Cleanup | - `memory.events high` counter > 0 (container was throttled)<br>- Pod remains in Running state (not Terminating or OOMKilled)<br>- Container restartCount = 0 (confirms throttling, not OOM kill)<br>- Validates Feature Goal 1 (throttle before OOM) | Behavioral test. Use deterministic memory allocator inside container. Mark `[Slow]` in Ginkgo labels. Run in `openshift/disruptive-longrunning` suite. | OCPSTRAT-2977, OCPNODE-4801 |

### Upstream Cases Covered (from `memory_qos_test.go`)

**Source:** `kubernetes/test/e2e_node/memory_qos_test.go`  
**Purpose:** Checklist of upstream node e2e cases so manual OpenShift validation can exercise the same behaviors (in addition to IT-01…DIS-02).  
**How to use:** Enable Memory QoS knobs on a worker (`memoryReservationPolicy=TieredReservation`, `memoryThrottlingFactor=0.9` unless noted), then mark Pass/Fail/Skip while testing.

#### Upstream case inventory

| Upstream ID | Category (Describe) | Upstream Test Case | Maps to OCP Test ID | Manual? | Result (Pass/Fail/Skip) | Notes |
|-------------|---------------------|--------------------|---------------------|---------|-------------------------|-------|
| UP-01 | memory protection [TieredReservation] | should set memory.low = requests.memory for Burstable pod containers | E2E-02 | No (automated) | | |
| UP-02 | memory protection [TieredReservation] | should set memory.min for Guaranteed pod containers | E2E-01 | No (automated) | | |
| UP-03 | memory protection [TieredReservation] | should NOT set memory.min for BestEffort pod | E2E-03 | No (automated) | | |
| UP-04 | memory protection [TieredReservation] | should set pod-level memory.low = sum(container requests) for multi-container pod | E2E-12 | No (automated) | | |
| UP-05 | memory protection [TieredReservation] | should propagate memory protection through QoS cgroup hierarchy | E2E-13 | No (automated) | | Check burstable/guaranteed QoS + kubepods parents |
| UP-06 | memory.high throttling | should realize the effective controls derived from the admitted Pod | E2E-19 | No (automated) | | All cgroup controls at pod and container level |
| UP-07 | memory.high throttling | should set memory.high for Burstable pod using formula | E2E-04 | No (automated) | | |
| UP-08 | memory.high throttling | should NOT set memory.high for Guaranteed pod | E2E-06 | No (automated) | | Expect `max` |
| UP-09 | memory.high throttling | should NOT set memory.high on pod-level cgroup | — (gap) | Yes | | Container-level only |
| UP-10 | memory.high throttling | should set memory.high = limit when memoryThrottlingFactor=1.0 | E2E-16 | No (automated) | | Factor=1.0 boundary |
| UP-11 | memory.high throttling | should set memory.high using node allocatable when no limit is set | E2E-05 / E2E-11 | No (automated) | | BestEffort / no limit |
| UP-12 | memory.high throttling | should NOT set memory.high when memoryThrottlingFactor is nil (default) | E2E-07 | No (automated) | | Beta default |
| UP-13 | memory.events observability | should have memory.events file with expected counters | E2E-20 | No (automated) | | Full counter key set verified |
| UP-14 | feature rollback | should reset memory protection to 0 when MemoryQoS is disabled | E2E-10/DIS-01 | No (automated) | | Use supported `memoryReservationPolicy=None`; feature-gate disablement is not user-configurable on OpenShift |
| UP-15 | feature rollback | should clear stale memory.high when MemoryQoS is disabled and container is resized | — (gap) | Yes | | Needs IPPR/resize; upstream bug |
| UP-16 | feature rollback | should set memory.high after updating memoryThrottlingFactor from nil to 0.9 and resizing | — (gap) | Yes | | Config change + resize |
| UP-17 | feature rollback | should not clobber other cgroup values when clearing stale memory protection at startup | — (gap) | Yes | | Startup cleanup |
| UP-18 | memory.high formula verification | should correctly compute memory.high for various request/limit combinations | E2E-17 | No (automated) | | Multiple ratios; OCPNODE-4841 covers 0.8/0.9/0.95 |
| UP-19 | memoryReservationPolicy | should NOT set memory protection when policy is None | E2E-10 | No (automated) | | |
| UP-20 | memoryReservationPolicy | should set memory.high independent of memoryReservationPolicy | E2E-18 | No (automated) | | Throttle vs reserve independent |
| UP-21 | memoryReservationPolicy | should set memory protection when policy is TieredReservation | E2E-01/E2E-02 | No (automated) | | |
| UP-22 | memoryReservationPolicy | should clear memory protection at QoS level when switching from TieredReservation to None | DIS-01 | No (automated) | | |
| UP-23 | memory.high throttling behavior | should increment memory.events high counter when usage exceeds memory.high | DIS-02 | No (automated) | | DIS-02 automates this |
| UP-24 | memory.high throttling behavior | should OOM kill container when memory usage exceeds memory.max | — (gap) | Yes | | Hard limit OOM |
| UP-25 | tiered protection edge cases | should use memory.low for Burstable pod where memory req == limit but CPU differs | E2E-15 | No (automated) | | QoS classification edge |
| UP-26 | tiered protection edge cases | should include burstable requests in kubepods root memory.min | E2E-13 | No (automated) | | Root aggregation |
| UP-27 | tiered protection edge cases | should remove burstable memory.low contribution when pod is deleted | E2E-14 | No (automated) | | Cleanup on delete |
| UP-28 | tiered protection edge cases | should persist container-level memory.low after rollback [known limitation] | DIS-01 note | Yes | | Expect limitation; document result, not failure |
| UP-29 | IPPR resize with memory protection | should update pod-level memory.low after Burstable pod resize | — (gap) | Yes | | Needs InPlacePodResize |

#### Coverage summary (upstream vs OpenShift IT/E2E/DIS)

| Coverage | Count | IDs |
|----------|-------|-----|
| Automated in OpenShift | 24 | UP-01, 02, 03, 04, 05, 06, 07, 08, 10, 11, 12, 13, 14, 18, 19, 20, 21, 22, 23, 25, 26, 27 (via E2E-13..E2E-20), IT-02 (UP default) |
| Upstream-only (manual only) | 7 | UP-09, 15, 16, 17, 24, 28, 29 |
| Total upstream cases | **29** | UP-01…UP-29 |

#### Suggested manual execution order

1. **Smoke (mapped):** UP-02, UP-01, UP-07, UP-14 (= E2E-01, E2E-02, E2E-04, DIS-01)
2. **Core protection/throttle:** UP-03, UP-08, UP-11, UP-12, UP-19, UP-21, UP-22
3. **Upstream-only extras:** UP-05, UP-06, UP-09, UP-10, UP-13, UP-18, UP-20, UP-25, UP-26, UP-27
4. **Behavior / stress:** UP-23 (covered by DIS-02), UP-24
5. **Rollback / resize (harder on OCP):** UP-15, UP-16, UP-17, UP-28, UP-29

**Note:** Upstream tests restart kubelet directly. On OpenShift, use `KubeletConfig` + MCP rollout instead. For IPPR cases (UP-15, UP-16, UP-29), confirm InPlacePodResize is available on the cluster before running.

---

## Appendix B: Traceability Matrix

### B.1 Jira Issue Traceability

| Jira Issue | Summary | Type | Status | Priority | Related Test IDs |
|------------|---------|------|--------|----------|-----------------|
| [OCPSTRAT-2977](https://redhat.atlassian.net/browse/OCPSTRAT-2977) | Memory QoS Support with cgroups v2 : GA 5.1 | Feature | In Progress | Normal | IT-01, IT-02, E2E-01 through E2E-12, DIS-01, DIS-02 |
| [OSDOCS-18587](https://redhat.atlassian.net/browse/OSDOCS-18587) | Docs for OCPSTRAT-2977 | Epic | Closed | Undefined | N/A (documentation) |
| [OCPNODE-4800](https://redhat.atlassian.net/browse/OCPNODE-4800) | Enable featuregate KEP-2570 | Epic | **Testing** | Undefined | IT-01, IT-02, E2E-01 through E2E-12, DIS-01, DIS-02 |
| [OCPNODE-4801](https://redhat.atlassian.net/browse/OCPNODE-4801) | OpenShift e2e test | Story | — | — | IT-01, IT-02, E2E-01 through E2E-12, DIS-01, DIS-02 |
| [OCPNODE-4840](https://redhat.atlassian.net/browse/OCPNODE-4840) | Test plan story | Story | — | — | This document |
| [OCPNODE-4841](https://redhat.atlassian.net/browse/OCPNODE-4841) | Manual verification (throttlingFactor 0.8/0.9/0.95, MCO) | Story | — | — | Manual; UP-18 |
| [OCPNODE-4802](https://redhat.atlassian.net/browse/OCPNODE-4802) | NodeMemoryReservationPolicy Alpha | Epic | New | Undefined | Out-of-scope (K8s 1.38) |
| [OCPNODE-4154](https://redhat.atlassian.net/browse/OCPNODE-4154) | Alpha v3 Graduation | Epic | Closed | Undefined | E2E-01, E2E-02, E2E-08, DIS-01 (Alpha v3 features) |
| [OCPNODE-4820](https://redhat.atlassian.net/browse/OCPNODE-4820) | VPA PSI detection | Story | Closed | Normal | Out-of-scope (separate feature) |
| [VIRTSTRAT-862](https://redhat.atlassian.net/browse/VIRTSTRAT-862) | Memory QoS for VMs | Feature | New | Major | Out-of-scope (depends on this) |
| [VIRTCE-261](https://redhat.atlassian.net/browse/VIRTCE-261) | CNV impact scoping | — | **Open** | — | Out-of-scope; CNV coverage depends on resolution |

### B.2 Requirement Coverage Matrix

| Requirement / Acceptance Criterion | Source | Test IDs | Coverage Status |
|------------------------------------|--------|----------|-----------------|
| Map Guaranteed pod requests to memory.min | KEP-2570, OCPSTRAT-2977 | E2E-01 | ✅ Automated |
| Map Burstable pod requests to memory.low | KEP-2570 Tiered Protection | E2E-02 | ✅ Automated |
| BestEffort pods have no protection | KEP-2570 | E2E-03 | ✅ Automated |
| Apply memory.high throttling | KEP-2570 | E2E-04, E2E-05 | E2E-04: ✅ Automated; E2E-05: ⚠️ Partial — range check only (node allocatable variance prevents exact formula assertion) |
| Guaranteed pods not throttled | KEP-2570 | E2E-06 | ✅ Automated |
| Feature/policy rollback behavior | KEP-2570 Rollback | E2E-10, DIS-01 | ✅ Automated; IT-01 covers MCO API validation; container-level UP-28 limitation documented in DIS-01 |
| throttlingFactor=nil disables throttling | KEP-2570 Beta Default | E2E-07 | ✅ Automated |
| Node-level protected memory metrics (kubelet endpoint) | KEP-2570 Monitoring | E2E-08 | ⚠️ Pending — test plan written, automation not yet implemented |
| In-cluster Prometheus scraping of metrics | KEP-2570 Monitoring | — | ⚠️ Gap (Appendix C.1, Gap 9) |
| Reserve memory for node resources | KEP-2570 Node Reservation | E2E-09 | ⚠️ Pending — test plan written, automation not yet implemented |
| memoryReservationPolicy controls protection | KEP-2570 Alpha v3 | E2E-10, DIS-01 | ✅ Automated |
| Validate configuration parameters | KEP-2570 Validation | NEG-01, NEG-02 | ⚠️ Manual only (Gap 11) |
| Handle pods without memory limits | KEP-2570 Formula | E2E-11 | ⚠️ Partial — range check only (effectiveLimit = capacity - reservations differs per node) |
| Default no-op behavior (no KubeletConfig) | OCPSTRAT-2977 goal 1–3 regression guard | IT-02 | ✅ Automated |
| Throttle before OOM (behavioral goal) | OCPSTRAT-2977 goal 1 | DIS-02 | ✅ Automated |
| Multi-container pod-level protection sum | KEP-2570, UP-04 | E2E-12 | ✅ Automated |
| Noisy-neighbor isolation (behavioral goal) | OCPSTRAT-2977 goal 3 | — | ⚠️ Gap — delegated to upstream benchmarks pending feature-owner sign-off (Appendix C.1, Gap 2) |
| Node reliability at high density | OCPSTRAT-2977 goal 5 | — | ⚠️ Gap — delegated to upstream benchmarks pending feature-owner sign-off (Appendix C.1, Gap 2) |
| Upgrade scenario (opt-in config survives upgrade) | Regression | — | ⚠️ Gap (Appendix C.1, Gap 3) |
| pod-level memory.high not set (container-level only) | UP-09 | — | ⚠️ Manual only (UP-09) |
| throttlingFactor=1.0 boundary produces memory.high=limit | UP-10 | — | ⚠️ Manual only (UP-10) |
| memory.events full counter file | UP-13 | — | ⚠️ Manual only (UP-13 beyond DIS-02 scope) |
| In-place resize + memory.high stale value | UP-15/16 | — | ⚠️ Out-of-scope; upstream bug pending |

### B.3 Implementation PR Coverage

| PR | Implementation Area | Related Test IDs | Coverage Status |
|----|---------------------|-----------------|-----------------|
| k/k#137719 | Tiered protection, metrics, rollback, E2E | E2E-01, E2E-02, E2E-08, DIS-01, E2E-12 | ✅ Covered |
| k/k#139377 | Reset memory.high on rollback | — | ⚠️ Not covered — DIS-01 validates memory.min/low reset at kubepods root and QoS slices, not memory.high reset per-pod. See Appendix C.1, Gap 12. |
| k/k#138903 | Clear QoS-level memory.low on rollback | DIS-01 | ✅ Covered |
| k/k#139530 | Beta graduation, throttlingFactor=nil default | E2E-07, IT-02 | ✅ Covered |
| k/k#137584 | memoryReservationPolicy field, validation | E2E-10, NEG-01, NEG-02 | ✅ Covered |

---

## Appendix C: Test Gaps and Limitations

### C.1 Known Gaps

**Gap 1 — In-place pod resize interaction** (Medium Impact):
- **Gap**: Stale memory.high after in-place resize (upstream fix under review)
- **Workaround**: Pod restart clears stale value
- **Test Coverage**: Not included in IT/E2E/DIS test cases. Manual check required per UP-15, UP-16, UP-29 before GA. Add an automated test once upstream fix lands.
- **Owner**: Node Team (upstream PR tracking)

**Gap 2 — Behavioral goals 2 and 3 (noisy-neighbor, high-density)** (High Impact):
- **Gap**: OCPSTRAT-2977 goals include "less noisy-neighbor interference" and "node reliability at high density". No test validates these on RHCOS + CRI-O + OpenShift. §5.2 delegates to upstream benchmarks, but upstream benchmarks test the kernel, not the full OpenShift stack.
- **Decision required**: Feature owner must explicitly sign off that upstream benchmarks are sufficient for these goals. If not, add noisy-neighbor and density tests before GA.
- **Owner**: Feature owner (OCPSTRAT-2977)

**Gap 3 — Upgrade scenario** (High Impact):
- **Gap**: No test verifies that (a) a cluster without Memory QoS config does not get unexpected cgroup values after upgrade, or (b) a KubeletConfig with Memory QoS fields survives upgrade and is re-applied.
- **Mitigation**: Manual check required before GA. Add to dedicated upgrade CI job.
- **Owner**: QE Lead + Upgrade team

**Gap 4 — Control-plane pool / master MCP** (Medium Impact):
- **Gap**: All automated tests use a custom worker MCP. Control-plane static pods (mostly Burstable) would receive memory.low under TieredReservation. The master pool is untested.
- **Owner**: Node Team

**Gap 5 — CRI-O restart and container restart** (Medium Impact, OCPNODE-4840):
- **Gap**: No test checks that memory protection and throttling values are correctly restored after a container restart or a CRI-O restart.
- **Owner**: QE Engineer + CRI-O team

**Gap 6 — Swap interaction** (Low Impact):
- **Gap**: Origin has LimitedSwap tests (node_swap.go, node_swap_cnv.go). Behavior of memory.high with swap enabled is untested.
- **Owner**: QE Engineer

**Gap 7 — SNO and control-plane nodes** (Medium Impact):
- **Gap**: SNO is listed as "limited testing" in §3.2 with no test cases. On SNO, the single node runs both control-plane and worker workloads; Memory QoS behavior on the single pool needs at least smoke-level validation.
- **Owner**: QE Engineer

**Gap 8 — HyperShift / ROSA HCP worker configuration** (Medium Impact):
- **Gap**: HyperShift is skipped because there is no MachineConfig API. However, hosted control plane workers still run this kubelet version and can be configured via the NodePool KubeletConfig ConfigMap. This is a real customer path with no coverage.
- **Owner**: HyperShift QE team

**Gap 9 — In-cluster Prometheus scraping of Memory QoS metrics** (Low Impact):
- **Gap**: E2E-08 reads the kubelet /metrics endpoint directly. Nothing checks that these metrics are scraped by in-cluster Prometheus or appear in the OpenShift monitoring stack.
- **Owner**: Monitoring QE team

**Gap 10 — Bare metal execution** (Low Impact):
- **Gap**: Bare metal is listed in §3.2 but is not in the execution tasks (§10.6 covers AWS amd64/arm64, Azure, GCP only).
- **Owner**: QE Lead (add to execution tasks when bare metal CI is available)

**Gap 11 — Invalid field validation for memoryThrottlingFactor and memoryReservationPolicy (NEG-01, NEG-02)** (Medium Impact):
- **Gap**: MCO does not validate upstream kubelet configuration fields for consistency with its general policy. Invalid values for `memoryThrottlingFactor` (e.g. negative or > 1.0) and `memoryReservationPolicy` (e.g. unknown string) are accepted at admission time. Kubelet rejects them after the config is rolled out, leaving the node and MCP in a degraded state. NEG-01 and NEG-02 cannot test for a degraded MCO as the expected signal, so they are excluded from CI.
- **Resolution path**: MCO should add preflight validation on these fields before they are tested in CI. Tracked via the openshift/api type definition at `machineconfiguration/v1/types.go`.
- **Owner**: MCO team

**Gap 12 — memory.high not reset on policy rollback (k/k#139377)** (Medium Impact):
- **Gap**: kubernetes/kubernetes#139377 resets `memory.high` on rollback when `memoryReservationPolicy` changes to `None`. DIS-01 verifies that `memory.min` and `memory.low` are cleared at the kubepods root and QoS-slice level. It does not separately verify that `memory.high` is also reset to `max`. On OCP, the node reboots during MCP rollout so stale per-pod cgroups are gone anyway, but the cgroup subtree values should still be confirmed.
- **Resolution**: Add an assertion to DIS-01 (or a separate DIS-03) that reads `memory.high` for the burstable QoS slice after rollback and verifies it is `max`.
- **Owner**: QE Engineer

**Gap 13 — Init containers and restartable sidecar containers** (Low Impact):
- **Gap**: Init containers and restartable sidecars (KEP-753) contribute to pod-level memory requests in upstream code but are not tested in any IT/E2E/DIS case. The memory.low formula for pods with init containers uses `max(initContainer.requests, sum(regularContainers.requests))`, which differs from the standard multi-container sum.
- **Resolution**: Add E2E test with an init container to verify pod-level memory.low uses the correct max-vs-sum formula.
- **Owner**: QE Engineer

**Gap 14 — E2E-09 applicability on default OCP clusters** (Low Impact):
- **Gap**: E2E-09 requires `enforceNodeAllocatable` to include `kube-reserved` or `system-reserved`, and a matching `kubeReserved` memory value in the KubeletConfig. OCP default clusters typically configure `kubeReserved` but `enforceNodeAllocatable` may not include both entries on all platforms. If the precondition is not met the test skips, leaving this requirement path untested on certain platforms.
- **Resolution**: Document the platforms and configurations where E2E-09 is expected to skip. Add a CI note to flag if E2E-09 never runs in nightly jobs.
- **Owner**: QE Engineer + Platform team

**Gap 15 — Hard-limit OOM kill (UP-24)** (Low Impact):
- **Gap**: UP-24 tests that a container OOM-killed when usage exceeds `memory.max` (the hard limit set via `limits.memory`). This is existing Kubernetes behavior and not specific to Memory QoS, but it completes the memory lifecycle (throttle at `memory.high`, kill at `memory.max`). No OCP test covers this.
- **Resolution**: Add a behavioral test (DIS-03 or E2E-21) that allocates past `limits.memory` and verifies the container restartCount increments (OOM kill). Mark `[Slow][Disruptive]`.
- **Owner**: QE Engineer

### C.2 Manual Validation Required

1. **Throttling factors 0.8 and 0.95**: Covered by OCPNODE-4841 manual verification
2. **Platform-specific kernels**: Spot-checked in platform CI
3. **Upgrade scenarios**: Manual check before GA (Gap 3)
4. **In-place resize behavior**: Manual check per UP-15, UP-16, UP-29 before GA (Gap 1)
5. **Noisy-neighbor isolation**: Pending feature-owner sign-off on upstream benchmark delegation (Gap 2)

---

## Document History

| Version | Date | Author | Changes |
|---------|------|--------|---------|
| 1.0 | 2026-10-28 | QE Team | Initial IEEE 829 compliant test plan |
| 1.1 | 2026-11-11 | QE Team | Added Appendix A upstream case inventory (UP-01…UP-29) with OCP TC mapping and manual checklist |
| 1.2 | 2026-11-19 | QE Team | Revised based on reviewer gap analysis: added TC-16 (default no-op), TC-17 (behavioral throttling), TC-18 (multi-container); fixed TC-07 (MCO validation, not feature-gate disablement), TC-14 (removed unsupported MemoryQoS=false scenario), TC-10 (removed hardcoded values); corrected §3.2 (removed cgroupfs and kernel 5.9+), §6.2 (removed SkipIfCgroupsV1, added readNodePageSize and pushMemoryPastHigh helpers), §11.2 (Go 1.26), §14 (updated schedule); updated OCPNODE-4800 status to Testing; added VIRTCE-261 reference; corrected Appendix B to distinguish automated vs. manual coverage; expanded Appendix C with 10 documented gaps; added feature-owner sign-off requirement for behavioral goals 2 and 3 |
| 1.3 | 2026-11-25 | QE Team | Excluded TC-13 and TC-14 from CI: MCO does not validate upstream kubelet fields; invalid values leave node/MCP degraded post-rollout (see Appendix C.1, Gap 11). Updated TC-12 verification approach: after MCP rollout the node reboots and original pod cgroup is gone; now verifies at kubepods root (`kubepods.slice/memory.min`, `kubepods.slice/memory.low`) and Burstable QoS slice (`kubepods-burstable.slice/memory.low`), plus a freshly scheduled pod. |
| 2.0 | 2026-12-03 | QE Team | Restructured to match repo test plan convention (see `testplan/kerberos-test-plan.md`): added Table of Contents, §2.3 Audience table, §6.1 Testing Levels table with Priority/Status columns, §6.2 Testing Types table with Priority/Status columns; recategorized test IDs from TC-xx to IT-xx/E2E-xx/NEG-xx/DIS-xx (IT=Integration, E2E=Functional, NEG=Negative, DIS=Disruptive); added Execution Order table in §10 with phase gating and "Phases 1–3 are P0 blockers" note; renamed §10 Testing Tasks with sub-sections 10.1–10.4 by type, plus 10.5–10.7 for implementation/execution/maintenance tasks; updated all cross-references and traceability matrix to new test IDs. All IEEE 829 sections preserved. Previous version archived as `testplan/OCPSTRAT-2977-test-plan-v1.3.md`. |
| 2.1 | 2026-12-18 | QE Team | Addressed review feedback: removed §2.6 "Current Implementation Status" (snapshot information not suitable for a living test plan); removed "Status" columns from §6.1, §6.2, §10.1–10.4 tables (status belongs in Jira, not the plan); updated DIS-02 test data to reflect actual implementation (limits=512Mi, dd=480Mi, memory.high≈467Mi); added E2E-13 through E2E-20 to §10.2, Appendix A, and coverage summary (automates UP-05, 06, 10, 13, 18, 20, 25, 26, 27 — previously manual-only); updated B.3 to reference Gap 12 for k/k#139377; added Gaps 12–15 to Appendix C (memory.high rollback, init containers, E2E-09 applicability, UP-24 hard-limit OOM). |

---

*End of Test Plan*
