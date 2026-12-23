# Test Plan: Podman / CRI-O Shared Library Consolidation

**Test Plan ID**: TP-NODE-PODMAN-CRIO-BUMP-002  
**Version**: 1.0 (Draft)  
**Date**: 2026-11-26  
**Owner**: Node Team  
**Tracking**: OCPNODE-4640

---

## Table of Contents

- [1. Introduction](#1-introduction)
- [2. Test Items](#2-test-items)
- [3. Features to be Tested](#3-features-to-be-tested)
- [4. Features Not to be Tested](#4-features-not-to-be-tested)
- [5. Test Approach](#5-test-approach)
- [6. Pass/Fail Criteria](#6-passfail-criteria)
- [7. Suspension and Resumption Criteria](#7-suspension-and-resumption-criteria)
- [8. Test Deliverables](#8-test-deliverables)
- [9. Environmental Needs](#9-environmental-needs)
- [10. Risks and Contingencies](#10-risks-and-contingencies)

---

## 1. Introduction

### 1.1 Purpose

This document defines the test plan for validating CRI-O vendor bumps with consolidated RHEL/Container-tools-driven Podman version  and the corresponding CRI-O container-libs (image, storage, common)  across all affected OpenShift Container Platform releases (OCP 4.12 through 4.22 and 5.0). The consolidation effort began in the OCP 5.0 development cycle; the primary effort of this epic was manual validation that OpenShift continues to work with the consolidated RHEL container-tools packages and CRI-O on each affected release before those packages shipped.

### 1.2 Background

RHEL/Container-tools is consolidating the number of Podman versions it supports across streams to reduce long-term CVE maintenance overhead. Because CRI-O and Podman share the same underlying container-libs code (storage, image, common), this forces a matching CRI-O library bump on each affected OpenShift release. OpenShift's early-boot sequence (MCO, nmstate) directly invokes Podman, and historically 2-3 boot-breaking bugs have resulted from CRI-O and Podman drifting onto mismatched library versions. Each affected branch must therefore be validated before its corresponding CRI-O vendor bump ships.

### 1.3 Scope

This plan covers the CRI-O vendor bumps with consolidated Podman/container-libs validation across the affected OCP releases. CRI-O retains its OpenShift runtime versioning (e.g. 1.36.x on 5.0); the target versions below refer to the Podman/container-libs and CRI-O binary version.

| OCP | Current Podman/Container-libs | Target Podman/Container-libs | Risk Tier |
|-----|-------------------------------|--------------------|-----------|
| 5.0 | n/a (new release) | 5.8.z (full container-libs replace) | P0 - Highest |
| 4.12  | 4.2.0 | 4.9.4  |P3 - Sanity only |
| 4.13, 4.14, 4.15  | 4.4.1 | 5.8.z  |P3 - Sanity only |
| 4.16  | 4.9.z | 5.8.z  |P3 - Sanity only |
| 4.17, 4.18 | 5.2.z |5.8.z  |P1 - Higher |
| 4.19, 4.20, 4.21 | 5.8.z | 5.8.z | P2 - Medium |
| 4.22 | 5.8.z | 5.8.z (no bump)  |P3 - Sanity only |

**Risk Tier Rationale:**
- **P0 (5.0)**: Not a simple version bump - full downstream container-libs replacement plus forced dependency downgrades, and it carries the original sync=filesystem risk this initiative started from. Highest complexity and blast radius.
- **P1 (4.17, 4.18)**: Combines the library bump with a move off an unsupported RHEL stream (9.5 → 9.6).
- **P2 (4.19, 4.20, 4.21)**: Podman 5.4 → 5.8, no RHEL-support-status change. 
- **P3 (4.12 - 4.16, 4.22)**: No version bump expected on 4.22; confirm Podman 4.2 -> 4.9.4 for 4.12 and 5.8 for 4.13 - 4.16

**Primary Risk**: Storage-format incompatibility between pre-bump and post-bump container-libs versions could corrupt `/var/lib/containers/storage`, causing image-pull failures or requiring a storage wipe after upgrade. This is the single failure class the whole test plan is built to catch.

### 1.4 Objectives

- Confirm each affected OCP branch builds and ships CRI-O correctly with its proposed container-libs set
- Confirm existing container storage remains readable/writable after the library bump (no forced wipe in the happy path)
- Identify storage, image-pull, and pod-lifecycle regressions before payload inclusion
- Validate the upgrade path (pre- to post-consolidation) does not break running workloads or cached images
- Produce a reusable test-criteria artifact for future consolidation cycles

### 1.5 Audience

| Audience | Use |
|---|---|
| OCP Node Team | Primary test execution and automation |
| QE / Test Engineering | Test coverage review and automation validation |
| Feature Owner | Validation status tracking against per-branch criteria |
| Container-tools Team | Library version requirements and coordination |

### 1.6 High-Level Milestones

| Milestone | Description |
|---|---|
| M0 | Library pins and requirements agreed with Container-tools | 
| M1 | Pathfinder branch vendor-bump PR created and CI green | 
| M2 | Pathfinder cluster validation completed | 
| M3 | P1 branches (4.17, 4.18) validation complete | 
| M4 | P2 branches (4.19, 4.20, 4.21) validation complete | 
| M5 | P3 sanity branches (4.12-4.16, 4.22) validation complete | 
| M6 | Stakeholder sign-off received | 

---

## 2. Test Items

### 2.1 Components Under Test

| Component | Description | Test Focus |
|---|---|---|
| CRI-O Runtime | Container runtime binary/RPM built from each affected release branch | Verification of functionality with updated libraries |
| Shared Libraries | go.podman.io/storage, image, common (and pinned transitive deps) | Library compatibility and version validation |
| Container Storage | /var/lib/containers/storage on each node | Storage format compatibility pre-bump to post-bump |
| Node Configuration | CRI-O configuration files via MCO | Configuration validity after update |
| Upgrade Path | Cluster upgrade onto a payload containing the bumped CRI-O | Workload continuity during upgrade |
| Node OS | rhel-coreos-10 (RHEL 10) and rhel-coreos (RHEL 9) | Validation on both OS bases |

---

## 3. Features to be Tested

### 3.1 Build & Packaging
- CRI-O builds cleanly with updated go.mod/vendor tree
- RPM/container packaging succeeds for each affected release branch
- No unintended config-schema breaks in default OpenShift CRI-O configuration

### 3.2 Container Storage Compatibility (Critical)
- Existing overlay layers remain accessible after CRI-O restarts with new libraries
- Image layers created before the bump remain usable after the bump
- New images pull and unpack correctly post-bump
- Mixed workload scenarios with pre-bump cached images and newly-pulled images function correctly
- crio check/repair operates safely without false "wipe required" warnings
- Storage metadata (layer IDs, mounts) maintains consistency across reboots

### 3.3 Image Operations
- Image pull from Quay, registry.redhat.io, and mirrored registries
- Multi-layer image handling (minimum 5 layers required)
- Digest-pinned image operations
- Image list/remove via CRI
- Garbage collection under disk pressure
- Signature/policy behavior remains unchanged

### 3.4 Pod/Container Lifecycle
- Pod create, start, ready, exec, logs, delete operations
- Privileged pods and special networking modes (hostNetwork, hostPID)
- Liveness-probe-driven restarts without storage corruption
- Pod create/delete operations under light load

### 3.5 Node & Cluster Operations
- Fresh installation with bumped CRI-O
- Upgrade from the current z-stream onto the bumped payload
- Node drain, reboot, and CRI-O service restart
- MachineConfig/ContainerRuntimeConfig application
- CRI-O metrics endpoint availability (localhost:9537/metrics)

### 3.6 Podman ↔ CRI-O Interoperability

#### 3.6.1 Cross-tool Image Operations
- Image pulled by Podman runs via CRI-O without re-download
- Image pulled by CRI-O inspectable and runnable via Podman
- Same image tag pulled by both tools results in no duplicate layers or corruption

#### 3.6.2 Shared Storage Integrity
- Concurrent storage access by both tools without lock contention errors
- Cross-tool metadata compatibility (storage written by one tool readable by the other)
- Interrupted pull recovery without orphaned or corrupted layers

#### 3.6.3 Cross-tool Visibility
- Consistent image listing between podman images and crictl images
- Defined behavior for Podman visibility into CRI-O/kubelet-managed containers

#### 3.6.4 Concurrency and Locking
- Simultaneous image pulls by both tools without storage corruption
- Safe reference counting when one tool removes an image in use by the other

#### 3.6.5 Garbage Collection Interplay
- Manual Podman cleanup (podman system prune/rm) behavior with CRI-O-managed resources
- CRI-O image garbage collection under disk pressure maintains isolation from Podman-cached images

#### 3.6.6 Version Compatibility (Critical)
- Pre-bump Podman + Pre-bump CRI-O container-libs (baseline per branch)
- Post-bump Podman + Post-bump CRI-O container-libs (target state per branch)
- Pre-bump storage data readable by post-bump container-libs (upgrade scenario)
- Podman and CRI-O container-libs versions must match exactly (hard requirement, not advisory)

#### 3.6.7 Failure Recovery
- Node recovery after mixed podman/crio activity
- crio wipe/crio check --repair behavior after version bump

### 3.7 Regression / CI Gates
- Required Prow jobs on the openshift/cri-o PR for each target branch
- Release-informing/payload jobs after CRI-O promotion

---

## 4. Features Not to be Tested

| Area | Rationale |
|---|---|
| Full Podman CLI conformance suite | Owned by Container-tools team |
| Non-OpenShift standalone CRI-O deployments | Out of Node team scope |
| Exhaustive CVE residual-risk analysis | Covered by separate security process |
| Performance SLOs / large-scale testing (1000+ pods/node) | Optional follow-up if regression detected |
| Go mod replace vendoring mechanism | Covered by openshift/enhancements#2076 |

---

## 5. Test Approach

### 5.1 Testing Levels

| Level | Description | Execution Trigger |
|---|---|---|
| L1 - Unit/Integration | CRI-O make test/integration | Every pull request |
| L2 - Prow e2e | Branch-configured e2e jobs | Every pull request |
| L3 - Cluster Smoke | Candidate build on real cluster | Per branch before promote |
| L4 - Upgrade Validation | Upgrade with existing storage data | Required for P0/P1; recommended for P2 |
| L5 - Soak (Optional) | Extended runtime testing (1-2 hours) | P0/P1 streams if capacity permits |

### 5.2 Testing Types

- **Functional**: Core CRI-O operations validation with updated libraries
- **Interoperability**: Podman ↔ CRI-O shared storage compatibility
- **Upgrade/Migration**: Storage data compatibility validation (pre- to post-consolidation)
- **Regression**: Verification that existing functionality remains intact
- **Security**: Signature/policy behavior verification, CVE prevention

### 5.3 Test Strategy

#### 5.3.1 Overall Approach
1. Obtain exact library pin requirements per branch from Container-tools team
2. Create the vendor-bump pull request on the correct openshift/cri-o release branch
3. Validate all required CI jobs pass (investigate failures, avoid blind overrides)
4. Execute manual cluster validation including storage upgrade scenario
5. Promote per branch upon meeting all pass criteria
6. Document all evidence in JIRA tracking system

#### 5.3.2 Storage Upgrade Scenario (Mandatory for P0/P1, recommended for P2)

This scenario validates storage written by pre-bump libraries remains readable by post-bump libraries.

| Step | Action | Expected Result |
|---|---|---|
| S1 | Install cluster with pre-bump CRI-O (current GA) | Cluster operational with all operators healthy |
| S2 | Deploy workloads and pull multiple container images | Images cached to /var/lib/containers/storage |
| S3 | Record crictl images output and sample storage paths | Baseline captured for comparison |
| S4 | Upgrade node/cluster to the bumped CRI-O | Nodes transition to Ready state |
| S5 | Verify existing pods continue running or restart cleanly | No ImagePullBackOff errors observed |
| S6 | Delete and recreate pods using cached images | No re-download required, pods start successfully |
| S7 | Pull new image and create pod | Operation succeeds without errors |
| S8 | Reboot worker node | Node and pods recover successfully |
| S9 | Verify no storage wipe was required | Storage remains intact, no manual intervention needed |

For OCP 5.0, since it is a new major version rather than an in-place z-stream bump, run S1-S9 as two variants: (a) fresh install directly on the new combo, and (b) upgrade into 5.0 from a 4.x z-stream.

**Critical Failure Signature:**
```
error creating read-write layer with ID "...": Stat
/var/lib/containers/storage/overlay/...: no such file or directory
```

This error indicates storage corruption and constitutes a blocker for the affected branch until root-caused.

---

### 5.3 Test Case Result

[Manual test execution ](https://docs.google.com/document/d/1mkweTGgAW0ndtR3pAoy96P9wDAL2WZLQzME29K5Tt2g/edit?tab=t.6scj40x73g63)has successfully concluded across all supported topologies (MultiNode, MicroShift, HyperShift, SNO) and all OCP versions (4.12–4.22 and 5.0). Podman and CRI-O functionality validated pre and post-bump per risk-tier classification with no blockers remaining. [](https://)


## 6. Pass/Fail Criteria

### 6.1 Pass Criteria (Ready for Promotion)

An affected branch is ready for promotion when:
- All required CI jobs pass (or failures triaged as infrastructure issues with bugs filed)
- Smoke checklist completed with zero Sev1/Sev2 defects attributable to the library bump
- For P0/P1: storage upgrade scenario (S1-S9) passes on at least one representative cluster
- No unresolved storage-layer/ImagePullBackOff defects matching historical failure patterns
- Technical advisor provides approval for the library pin set
- All evidence documented in the corresponding validation JIRA story
- Automated test suite passes on candidate builds

### 6.2 Fail Criteria (Do Not Promote)

Promotion is blocked if:
- CRI-O fails to start or exhibits crash-loop behavior
- Nodes report NotReady status due to runtime errors
- Existing cached images become unusable without storage wipe
- Systematic ImagePullBackOff or layer Stat errors occur
- Required CI jobs persistently fail for bump-related causes

### 6.3 Severity Classification

| Severity | Definition | Example | Required Action |
|---|---|---|---|
| Blocker | Critical functionality failure | Storage corruption, forced wipe, mass ImagePullBackOff | Stop promotion, escalate immediately |
| Sev1 | Major functionality impairment | Pod creation failures, CRI-O crashes under load | Fix before promotion |
| Sev2 | Minor functionality issue | Edge case configuration issues | Fix or document, apply judgment |
| Sev3 | Cosmetic or logging issue | Minor logging inconsistencies | May promote with tracked bug |

### 6.4 Coordination with Container-tools

Before declaring a branch done, confirm:
- Podman target version matches the agreed per-branch specification
- Library pin set approved by Container-tools team
- Any known one-time repair or migration flags documented

---

## 7. Suspension and Resumption Criteria

### 7.1 Suspension Criteria

Testing will be suspended when:
- Container-tools team modifies the target Podman version mid-flight for a branch
- Blocker defect discovered on a pathfinder branch likely affecting the whole tier
- CI/payload infrastructure unable to produce installable candidates for 5+ business days

### 7.2 Resumption Criteria

Testing will resume when:
- New version requirements agreed and pull requests updated
- Blocker defect resolved and validation re-executed
- Infrastructure issues resolved and stable builds available

---

## 8. Test Deliverables

| Deliverable | Description |
|---|---|
| Test Plan | This document |
| Test Results Table | [Pass/fail status](https://docs.google.com/document/d/1mkweTGgAW0ndtR3pAoy96P9wDAL2WZLQzME29K5Tt2g/edit?tab=t.6scj40x73g63) per test case with execution evidence |
| CI Evidence | Links to passing Prow jobs and payload validation |
| Defect Reports | OCPBUGS tickets for issues discovered, linked to OCPNODE-4640 |
| Automated Test Suite | Ginkgo test implementation in openshift/origin (PR #31722) |
| Test Execution Report | Summary with environment details, test results, and recommendations |
| Sign-off Documentation | Formal approval from stakeholders |

---

## 9. Environmental Needs

### 9.1 Cluster Configurations

| Requirement | Specification |
|---|---|
| OCP Versions | 4.12 through 4.22 and 5.0 (per affected-branch matrix) |
| Cluster Topology | 3 control plane + 2+ worker nodes |
| Architecture | x86_64 (primary), aarch64 (optional) |
| Cloud Provider | AWS or GCP |

### 9.2 Topology Requirements

| Topology | Priority | Rationale | Automation Coverage |
|---|---|---|---|
| SNO (Single Node OpenShift) | Highest | Most storage-sensitive configuration, no HA fallback | Fully automated |
| Standard Multi-Node | Required | Baseline configuration coverage | Fully automated |
| MicroShift | Required | Edge deployment storage footprint validation | Manual (skipped in automated suite) |
| HyperShift | Required | Hosted control-plane architecture validation | Partial (IDMS tests skipped, no MCP) |

### 9.3 Node OS Base

Both rhel-coreos (RHEL 9-based) and rhel-coreos-10 (RHEL 10-based) require independent validation. RHEL 9 results do not transfer to RHEL 10 due to kernel/glibc differences affecting Syncfs() and overlay driver behavior.

| Node Base Image | Priority | Notes |
|---|---|---|
| rhel-coreos (RHEL 9-based) | Required | Current base OS |
| rhel-coreos-10 (RHEL 10-based) | Required | New for OCP 5.0 |

### 9.4 Test Data Requirements

Test scenarios require:
- Multi-layer container images
- Images from Quay and registry.redhat.io registries
- Digest-pinned images for reproducibility
- IDMS (ImageDigestMirrorSet) configurations for mirror testing (IDMS defaults to pull-from-mirror = "digest-only"; tag pulls bypass mirrors; tests must use digest pulls @sha256:..., clear both crictl and podman caches, and verify fallback from unreachable mirror to source registry via CRI-O logs and `podman pull --log-level=debug`)

### 9.5 Test Coverage

**Total Test Cases**: 21 (11 automated + 10 manual)  
**Automated Implementation**: openshift/origin PR #31722 (test/extended/node/node_e2e/podman_crio_bump.go)

| TC ID | Test Case Description | Automation Status |
|---|---|---|
| TC-01 | Confirm pre-bump setup operates normally - validates baseline Podman and CRI-O share storage without conflict before any version changes | Manual |
| TC-02 | Confirm post-bump setup operates normally - validates new Podman/container-libs 5.8.z works correctly with updated CRI-O on fresh install | Manual |
| TC-03 | Confirm old data works after upgrade (S1-S9) - validates pre-bump cached images remain usable after upgrading to post-bump versions without storage wipe | Manual |
| TC-04 | Test version mismatch scenarios - validates behavior when only Podman or only CRI-O is updated to understand skew-window risks | Manual |
| TC-05 | Confirm node recovers cleanly after mixed activity - validates both tools' data intact after routine reboot with no manual intervention required | Automated (PR #31722) |
| TC-06 | Confirm CRI-O doesn't wrongly repair healthy storage - validates internal_repair logic recognizes healthy post-bump storage without destructive actions | Automated (PR #31722) |
| TC-07 | Podman pulls, CRI-O runs it - validates CRI-O recognizes and uses images pulled by Podman without re-downloading from registry | Automated (PR #31722) |
| TC-08 | CRI-O pulls, Podman inspects/runs it - validates Podman can see, inspect, and run images that CRI-O pulled with matching digest | Automated (PR #31722) |
| TC-09 | Same image pulled by both tools - validates no duplicate layers or wasted disk space when both tools pull identical image back-to-back | Automated (PR #31722) |
| TC-10 | Concurrent read by both tools - validates no lock errors, hangs, or corrupted metadata when both tools read shared storage simultaneously | Automated (PR #31722) |
| TC-11 | Cross-tool metadata consistency - validates digest, size, and layer information reported by both tools match exactly for same image | Automated (PR #31722) |
| TC-12 | Interrupted-pull recovery - validates crash mid-pull by one tool doesn't leave corrupted partial data that breaks the other tool | Automated (PR #31722) |
| TC-13 | Consistent image listing - validates both tools agree on what images exist with same name, digest, and size after either pulls an image | Manual |
| TC-14 | Podman visibility into CRI-O containers - documents what `podman ps` shows for kubelet-managed containers (requires `--external` flag) | Manual |
| TC-15 | Simultaneous pull race condition - validates both tools pulling same image simultaneously doesn't corrupt storage with proper lock handling | Automated (PR #31722) |
| TC-16 | Concurrent removal vs active use - validates removing an image doesn't break a container still using it via cross-tool reference counting | Automated (PR #31722)  |
| TC-17 | Impact of `podman system prune` - documents whether manual Podman cleanup commands damage CRI-O-managed images on live OpenShift nodes | Manual |
| TC-18 | CRI-O garbage collection under disk pressure - validates CRI-O GC removes only unused images without touching running pods or Podman-cached images | Manual |
| TC-19 | Config drop-in persistence - validates CRI-O configuration drop-ins and ContainerRuntimeConfig overrides survive vendor bump and remain applied | Manual |
| TC-20 | Multi-layer image handling - validates images with 5+ layers pull, extract, and mount correctly with matching layer counts and no overlay errors | Automated (PR #31722) |
| TC-21 | IDMS/ICSP mirror pull with fallback - validates image pulls through configured mirrors with automatic fallback to source registry survive vendor bump | Manual |

**Automated Test Execution:**
```bash
./openshift-tests run-test "<test-name>"
```

**Cluster Type Detection:**
Automated tests detect cluster topology: MNO (HighlyAvailable), SNO (SingleReplica), HyperShift (External), MicroShift (via configmap check).

**CI Integration Plan:**
- Trigger: PRs affecting CRI-O, container-libs, or Podman/CRI-O compatibility tests
- Initial classification: Informing
- Promotion path: Release-blocking when automation stable

---

## 10. Risks and Contingencies

| Risk | Impact | Probability | Mitigation | Contingency |
|---|---|---|---|---|
| Storage format incompatibility (pre-bump to post-bump) | High - forces storage wipe, breaks upgrade path | Medium | Mandatory storage upgrade scenario (S1-S9), monitor for failure signature | Stop all promotions, engage Container-tools for root cause analysis |
| OCP 5.0 complexity (full container-libs replace + dependency downgrades) | High - increased failure surface | Medium | Full test coverage, extended validation timeline | Allocate additional validation resources, execute soak testing |
| P1 branches combine library bump with RHEL base change (9.5 to 9.6) | High - two changes at once increase regression risk | Medium | Independent per-branch validation, pathfinder-first sequencing | Isolate RHEL vs library cause, coordinate with Container-tools |
| Version skew (RHEL ships new Podman before CRI-O update) | Medium - temporary incompatibility window | Medium | Test mismatch scenarios, document safe combinations | Coordinate release timing with Container-tools team |
| RHEL 10 behavioral differences | Medium - kernel/glibc changes affect storage operations | Medium | Independent RHEL 9 and RHEL 10 validation | OS-specific debugging and issue resolution |
| CI infrastructure instability | Medium - validation timeline delays | Low | Separate infra issue tracking, no blind failure overrides | Suspend testing per criteria, escalate to Test Platform team |
| Automated test suite merge delays | Medium - reduced automation coverage | Low | Manual testing as fallback, prioritize PR review | Execute manual validation, merge automation for future iterations |

---

## Document History

| Version | Date | Author | Changes |
|---|---|---|---|
| 1.0 (Draft) | 2026-11-26 | Node QA Team | Initial draft |

---

## Appendix A: Validation Checklist

| Validation Item | 
|---|
| Library versions confirmed with Container-tools team | 
| CRI-O vendor-bump PR created and merged | 
| All required CI jobs passing | 
| Fresh install successful (cluster operators healthy) | 
| Verify Podman version matches the target for the branch under test | 
| Verify CRI-O version matches the expected runtime version for the branch | 
| Verify shared libs are the expected go.podman.io/{storage,image,common} set | 
| Sample deployment reaches Ready state | 
| CRI-O running without crashes | 
| Storage upgrade scenario (S1-S9) passed | 
| Podman/CRI-O interoperability tests passed | 
| Privileged pod validation | 
| Node reboot successful | 
| CRI-O metrics endpoint available | 
| No storage wipe required | 
| Automated test suite passing | 
| RHEL 9 and RHEL 10 validation completed | 
| Evidence documented in JIRA | 
| Stakeholder sign-off received | 

---

## Glossary

**CRI-O**: Container Runtime Interface for OpenShift - the runtime that executes containers on worker nodes

**Podman**: Container management tool sharing storage libraries with CRI-O

**Container-libs**: Shared Go libraries (storage, image, common) used by both Podman and CRI-O

**Storage consolidation**: Library version synchronization between Podman and CRI-O to prevent incompatibilities

**MCO**: Machine Config Operator - manages node configuration in OpenShift

**SNO**: Single Node OpenShift - single-node deployment topology

**MicroShift**: Lightweight OpenShift variant for edge computing

**HyperShift**: OpenShift architecture with externally-hosted control plane

**IDMS**: ImageDigestMirrorSet - configuration for container image mirroring

---

**References**:
- Parent Epic: [OCPNODE-4640](https://redhat.atlassian.net/browse/OCPNODE-4640)
- Enhancement Documentation: [openshift/enhancements#2076](https://github.com/openshift/enhancements/pull/2076)
- OCP/RHEL Version Mapping: [https://access.redhat.com/articles/6907891](https://access.redhat.com/articles/6907891)
- Automated Test Implementation: [openshift/origin#31722](https://github.com/openshift/origin/pull/31722)
