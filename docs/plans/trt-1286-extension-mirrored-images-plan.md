# TRT-1286: Extension Mirrored Image Propagation - Origin Implementation Plan

**Jira Issues:**

- Original: [TRT-1286](https://redhat.atlassian.net/browse/TRT-1286) - Extension binaries should be able to provide and consume mirrored images
- Planning subtask: [TRT-3108](https://redhat.atlassian.net/browse/TRT-3108) - Plan origin-side mirrored-image flag propagation for TRT-1286

**Repository:** openshift/origin

## Scope

This plan covers the **openshift/origin** changes needed to complete TRT-1286. The
OTE-side consumer contract (`--mirrored-images` flag on `run-test`) was merged in
[OTE PR #86](https://github.com/openshift-eng/openshift-tests-extension/pull/86),
bumping the extension API to v1.2. This plan covers:

1. Generating a runtime image map (original pullspec to mirrored pullspec) from
   `openshift-tests images`.
2. Passing the map to compatible extension binaries via `--mirrored-images` at test
   execution time.
3. Vendor bump of the OTE dependency to pick up the v1.2 API.

**Out of scope:** changes to built-in Origin image resolution, Kubernetes image
helpers, CI job configuration that invokes the mirror/run workflow, and the OTE
library itself.

## Current Behavior and Repository Findings

### Image discovery (`openshift-tests images`)

- **Entry point:** `pkg/cmd/openshift-tests/images/images_command.go`
- `collectImageMappings()` (line 161) extracts all extension binaries, calls
  `externalBinaries.ListImages()`, and builds `imageMapping{source, destination}`
  pairs.
- `buildImageMirrorLines()` (line 136) renders these into `oc image mirror` format
  (`source destination` per line) and writes to stdout.
- The command currently outputs **only** the mirror list. It does not emit a
  runtime map that preserves the original pullspec before rewriting the copy source.

### Test execution (`openshift-tests run` / `run-upgrade`)

- **Run flags:** `pkg/cmd/openshift-tests/run/flags.go` - `--from-repository` sets
  `FromRepository`, propagated via `KUBE_TEST_REPO` env var.
- **Environment setup:** `RunSuiteOptions.TestCommandEnvironment()`
  (`pkg/cmd/openshift-tests/run/options.go:46`) and the equivalent in
  `pkg/cmd/openshift-tests/run-upgrade/options.go:43` build the env passed to child
  processes.
- **Suite runner:** `GinkgoRunSuiteOptions.Run()` in `pkg/test/ginkgo/cmd_runsuite.go`
  extracts binaries, fetches info, lists tests, then executes them via
  `commandContext.RunTestInNewProcess()`.
- **Test invocation:** `RunTestInNewProcess()` (`pkg/test/ginkgo/test_runner.go:314`)
  calls `test.binary.RunTests()` which invokes the external binary's `run-test`
  subcommand with env vars and test names. It does **not** currently pass
  `--mirrored-images`.

### Extension binary execution (`TestBinary.RunTests`)

- **Location:** `pkg/test/extensions/binary.go:495`
- Builds the command: `exec.Command(b.binaryPath, "run-test", "-n", name, "-o", "jsonl")`
- Passes environment variables via `command.Env = env`.
- Does **not** pass any `--mirrored-images` argument.

### API version gating

- Origin already gates environment flags by API version using
  `filterToApplicableEnvironmentFlags()` (`pkg/test/extensions/binary.go:1256`),
  comparing the binary's `info.APIVersion` against each flag's `SinceVersion`.
- The same pattern should be used to gate `--mirrored-images`: only pass it to
  binaries advertising API v1.2+.

### Vendored OTE version

- `go.mod` pins `github.com/openshift-eng/openshift-tests-extension` at
  `v0.0.0-20260812190735-a8b44e9f9fed`.
- `vendor/.../extension/types.go` shows `CurrentExtensionAPIVersion = "v1.1"`.
- The v1.2 API (with `--mirrored-images` support in `run-test`) is **not yet
  vendored**. A vendor bump is a prerequisite for this work.

## Proposed Approach

### Design overview

The implementation adds a three-stage handoff for mirrored images:

1. **Discover + Map:** `openshift-tests images` gains a new flag
   `--to-mapping-file` that writes a JSON file mapping each original pullspec to
   its mirrored pullspec in addition to the existing mirror list output. This
   file is generated from the same `collectImageMappings()` data.

2. **Store:** CI mirrors the images using the existing mirror list, then passes the
   JSON mapping file path to `openshift-tests run` / `run-upgrade` via a new flag
   (e.g. `--mirrored-images`).

3. **Propagate:** At test execution time, `TestBinary.RunTests()` checks the
   binary's API version; if >= v1.2, it appends `--mirrored-images <path>` to the
   `run-test` invocation. The extension binary's OTE framework then uses
   `images.LocationFor()` to resolve pullspecs at runtime.

### Design alternative considered: runtime derivation

An alternative approach would have `run` and `run-upgrade` derive the mapping at
runtime: since they already accept `--from-repository` and extract every extension
binary, they could call `ListImages`, build the map, and write it to a temp file
without requiring a separate CI step or a second flag.

This was considered but not adopted for three reasons:

1. **Single source of truth:** Generating the mapping alongside the mirror list
   in `images` ensures both artifacts use the exact same discovery result and
   community-mirror rewrite state. If `run` derived the mapping separately, the
   two could diverge (different binary sets, different image indices, different
   exception lists).
2. **Separation of concerns:** `images` handles all image discovery and mirror
   planning. `run` handles test execution. Adding image discovery to `run` would
   duplicate logic and blur the boundary between the two commands.
3. **Explicit over implicit:** Requiring `--mirrored-images` makes the mapping an
   explicit, inspectable input, visible in CI configuration and reproducible. A
   temp file created silently at runtime would be harder to debug when image
   resolution fails in a disconnected environment.

**Gap:** As written, `--from-repository` without `--mirrored-images` silently
gives extensions no mapping. Until CI is updated to pass the mapping file (a
follow-up change), extensions in mirrored-repository runs will fall back to
their original pullspecs. This is the same behavior as today (no extension has
mirrored-image support), so it is not a regression. The approach can be
revisited in favor of runtime derivation if the CI change proves impractical.

### JSON mapping format

The mapping file is a simple JSON object: original pullspec (string) to mirrored
pullspec (string):

```json
{
  "registry.k8s.io/e2e-test-images/agnhost:2.55": "private.registry.example.com/test/repo:e2e-agnhost-2-55",
  "quay.io/openshift/community-e2e-images:some-tag": "private.registry.example.com/test/repo:some-tag"
}
```

This format matches what OTE's `images.LocationFor()` expects (a lookup from the
original pullspec to the mirrored one). The mapping is generated from the same
`imageMapping` structs that `buildImageMirrorLines()` processes, using the
`source` field (before any community-mirror rewriting) as the key and the
`destination` field as the value.

The JSON schema is a simple `map[string]string` (confirmed by reviewer), matching
OTE v1.2's `--mirrored-images` consumer contract.

## Implementation Steps

### Step 1: Vendor bump - OTE to v1.2+

**Files:**
- `go.mod`
- `go.sum`
- `vendor/github.com/openshift-eng/openshift-tests-extension/...`

**Actions:**
1. Update the `openshift-tests-extension` dependency to the commit that includes
   PR #86 (API v1.2, `--mirrored-images` support).
2. Run `go mod tidy && go mod vendor`.
3. Verify `CurrentExtensionAPIVersion` is `"v1.2"` in the vendored code.
4. Confirm Origin's own extension registers as v1.2 (it inherits
   `CurrentExtensionAPIVersion` in `binary.go:55`).
5. Build and run unit tests to confirm no regressions.

**Dependencies:** None. This should land first or as part of the same PR.

### Step 2: Generate the runtime image map from `openshift-tests images`

**Files:**
- `pkg/cmd/openshift-tests/images/images_command.go`

**Actions:**
1. Add a new flag `--to-mapping-file` that accepts a file path. When specified,
   the command writes a JSON mapping file in addition to the mirror list on
   stdout.
2. Build the mapping from the same `collectImageMappings()` result. For each
   `imageMapping`, the key is the original pullspec (`source` before community-mirror
   rewrite) and the value is the `destination`. Origin's own static images
   (from `originMappingsFromUpstream` / `originMappingsFromCommunityMirror`) should
   also be included. For Origin static images in community-mirror mode,
   `originMappingsFromCommunityMirror()` puts the community pullspec in `source`,
   not the original upstream pullspec. The mapping must retain each image's original
   pullspec as the key (available via `image.OriginalImages()`), since extension
   binaries call `images.LocationFor(originalPullspec)` at runtime.
3. Apply `applyExceptions()` to the mapping set before writing, using the same
   `image.Exceptions.List()` as `buildImageMirrorLines()`. This ensures the runtime
   map does not reference images that the mirror list excludes (e.g. images under
   `invalid.registry.k8s.io/invalid`).
4. Handle collisions and duplicates before serialization:
   - **Destination collisions:** When different original sources claim the same
     destination (detected by `deduplicatedMirrorLines`), exclude the losing
     key(s) from the mapping, matching the mirror list's first-wins behavior.
     Otherwise one extension's image could resolve to a different image's content.
   - **Source duplicates:** When the same original pullspec maps to multiple
     destinations (different binaries report different indices, giving different
     hashed tags), select deterministically: sort candidate destinations
     lexicographically and keep the first. This avoids results that depend on
     binary completion order. Note: PR #32059 (dual-index mirroring) increases the
     likelihood of this case; the two should be coordinated during implementation.
5. Handle non-registry `--to-repository` prefixes: when `--to-repository` has a
   `file://` or `s3://` prefix, the computed destination is a disk or object-store
   path, not a pullable registry pullspec. `--to-mapping-file` should reject this
   combination with a clear error, since the resulting mapping values would not
   be usable by `--mirrored-images` at runtime (extensions expect pullable
   pullspecs in `LocationFor`).
6. Serialize as JSON and write to the specified file path.
7. Add unit tests covering the mapping generation with extension images, Origin
   static images, and edge cases (destination collisions, source duplicates,
   exceptions, exception filtering, community-mirror mode, non-registry prefix
   rejection).

**Design choice:** The mapping must preserve the **original** pullspec as the key
(the upstream image location as declared by the extension), not the
community-mirror source. The reason is that extension binaries call
`images.LocationFor(originalPullspec)` at runtime; they know the original, not
the intermediate mirror location.

**Hard requirement:** The mapping must be built **before**
`rewriteSourcesToCommunityMirror` runs on the mapping slice.
`rewriteSourcesToCommunityMirror` overwrites `m.source` in place on the shared
slice, so building the map after the rewrite would capture the community-mirror
pullspec as the key instead of the original. This is a correctness requirement,
not an implementation preference. Community-mirror mode is the default, so a
dedicated unit test must cover this path.

**Assumption:** The exact semantics of "original pullspec" may differ between k8s
image configs (index-based) and OTE extension images. This needs careful
verification during implementation; specifically, that the key used in the mapping
matches what `images.LocationFor()` will look up at runtime.

### Step 3: Accept `--mirrored-images` in `run` and `run-upgrade`

**Files:**
- `pkg/cmd/openshift-tests/run/flags.go`
- `pkg/cmd/openshift-tests/run/options.go`
- `pkg/cmd/openshift-tests/run-upgrade/flags.go`
- `pkg/cmd/openshift-tests/run-upgrade/options.go`

**Actions:**
1. Add a `--mirrored-images` flag (string, path to JSON file) to both
   `RunSuiteFlags` and `RunUpgradeSuiteFlags`.
2. Store the path in `RunSuiteOptions` / `RunUpgradeSuiteOptions`.
3. Pass the path through to `GinkgoRunSuiteOptions` (new field,
   e.g. `MirroredImagesPath`).
4. The path does not need to be in `CommandEnv` / `TestCommandEnvironment()` since
   it will be passed as a CLI argument to individual extension binaries, not as an
   environment variable.

### Step 4: Propagate `--mirrored-images` to extension binaries at test execution time

**Files:**
- `pkg/test/extensions/binary.go` - `RunTests()` method
- `pkg/test/ginkgo/test_runner.go` - `commandContext`, `RunTestInNewProcess()`
- `pkg/test/ginkgo/cmd_runsuite.go` - `GinkgoRunSuiteOptions`

**Actions:**
1. Add a `MirroredImagesPath string` field to `GinkgoRunSuiteOptions`.
2. Thread the path through `commandContext` so it is available in
   `RunTestInNewProcess()`.
3. In `RunTestInNewProcess()`, when calling `test.binary.RunTests()`, pass the
   mirrored images path as an additional parameter.
4. In `TestBinary.RunTests()`:
   - Check `b.info.APIVersion` using `semver.Compare(apiVersion, "v1.2") >= 0`.
   - If the binary supports v1.2+ **and** a mirrored images path is provided,
     append `--mirrored-images <path>` to the `run-test` command args.
   - If the binary is older (v1.1 or below) or no mapping is provided, omit the
     flag (preserving backward compatibility).
5. For the self-reference binary (`os.Args[0]`), Origin's own tests use the
   existing `KUBE_TEST_REPO` / `image.InitializeImages()` path for image
   resolution; `--mirrored-images` does not change this. However, since Origin
   registers as an OTE extension at v1.2, its `run-test` path should also accept
   the flag gracefully (OTE handles this in the framework).

**Key design decisions:**
- **CLI arg vs. env var:** Use a CLI argument (`--mirrored-images`) rather than an
  environment variable. This is consistent with TRT-1286's acceptance criteria and
  the OTE consumer contract. It also avoids the env-var pollution problems noted
  in the main binary's `KUBE_TEST_REPO_LIST` handling.
- **API version gating:** Strictly required to avoid breaking older extension
  binaries that don't recognize the flag.

### Step 5: Unit tests

**Files:**
- `pkg/cmd/openshift-tests/images/images_command_test.go` - mapping generation
- `pkg/test/extensions/binary_test.go` (new or extended) - API version gating for
  `--mirrored-images`

**Actions:**
1. Test that the JSON mapping is correctly generated from known image sets.
2. Test that `--mirrored-images` is only appended to `run-test` args when the
   binary's API version is >= v1.2.
3. Test that binaries with v1.1 or unknown API versions do not receive the flag.
4. Test round-trip: mapping written by `images` can be read back as valid JSON
   with the expected schema.

## Validation

### Automated checks

- `make build` - confirms compilation succeeds.
- `go vet ./...` - catches static analysis issues.
- `go test ./pkg/...` - unit tests including new ones.
- `make verify` - lint, generated-file checks, TLS ownership verification.

### Manual verification (requires cluster)

- Run `openshift-tests images --to-repository <repo> --to-mapping-file /tmp/map.json`
  and verify the mapping JSON is well-formed, contains entries for extension and
  Origin images, and that each key is a valid original pullspec.
- Verify `--mirrored-images` propagation with a unit test that instruments
  `TestBinary.RunTests()` to capture the actual `run-test` command arguments,
  confirming the flag reaches the extension invocation. (`--dry-run` exits before
  `RunTests()` constructs extension arguments, so it cannot confirm propagation.)
- Against a cluster with a mirrored registry, run a small test suite with
  `--mirrored-images` and verify that tests use the mirrored pullspecs.

### Integration verification (CI - out of scope for this PR)

- A follow-up CI change would run `openshift-tests images`, perform the mirror,
  generate the mapping JSON, and pass it to `openshift-tests run --mirrored-images`.

## Risks and Compatibility

1. **Vendor bump may introduce breaking changes.** The OTE v1.2 bump could change
   behavior in `run-test`, `info`, `list`, or `images` subcommands. Mitigation:
   review the OTE changelog and run the full Origin unit test suite.

2. **Backward compatibility with older binaries.** Extension binaries in the release
   payload may still be built with OTE v1.1. The API version gating
   (`semver.Compare`) ensures `--mirrored-images` is never passed to these binaries.
   Risk is low as long as the gating is correctly implemented.

3. **Mapping key mismatch.** If the original pullspec recorded in the mapping does
   not match what the extension's `images.LocationFor()` looks up at runtime, image
   resolution will silently fall back to the original (unmirrored) pullspec. This
   would not cause failures in connected environments but would defeat the purpose
   in disconnected ones. Mitigation: verify the key format against OTE's
   `LocationFor` implementation during the vendor bump.

4. **Self-reference binary (Origin as extension).** Origin registers itself as an
   extension with `CurrentExtensionAPIVersion`. After the vendor bump to v1.2, the
   self-reference will advertise v1.2, so `--mirrored-images` would be passed to
   it. Origin's own `run-test` command (from OTE's `cmdrun.NewRunTestCommand`)
   must handle this flag. Since this is handled by OTE's framework code, it should
   work automatically after the vendor bump - but it needs verification.

5. **Concurrent image mapping writes.** The `images` command is typically run once
   before `run`/`run-upgrade`. The mapping file is a static artifact, not modified
   at runtime. No concurrency concerns.

6. **File path handling.** The `--mirrored-images` path is passed through to child
   processes. It must be an absolute path or a path valid relative to the working
   directory of the child process. Since external binaries are executed with
   `exec.Command`, they inherit the parent's working directory, so relative paths
   work - but absolute paths are safer and should be recommended in documentation.

## Resolved Questions

1. **JSON schema for `--mirrored-images`:** Confirmed as a simple
   `map[string]string` JSON object. The file is a plain JSON object mapping
   original pullspec strings to mirrored pullspec strings.

2. **Origin static image handling:** Include static Origin images selected for
   the job's mirror in the extension map, keyed by their original pullspec. Do
   not change how built-in tests resolve images; they continue to use
   `image.InitializeImages()` and `KUBE_TEST_REPO`. Rationale: the mapping file
   is a complete inventory of all mirrored images. Including Origin static images
   makes the file self-contained and avoids a future breaking change if an
   extension ever needs to reference an Origin static image. No current extension
   calls `LocationFor` with an Origin static pullspec, so this is forward-looking;
   if the extra keys prove problematic, they can be excluded without breaking any
   consumer.

3. **Flag naming:** `--to-mapping-file` for the `images` subcommand output flag.
   `--mirrored-images` for the `run`/`run-upgrade` input flag and OTE's
   `run-test` flag.
