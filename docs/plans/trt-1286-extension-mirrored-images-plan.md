# TRT-1286: Extension Mirrored-Image Flag Propagation (Origin Side)

Planning subtask: [TRT-3108](https://redhat.atlassian.net/browse/TRT-3108)
Parent issue: [TRT-1286](https://redhat.atlassian.net/browse/TRT-1286)

## Scope

Plan the **openshift/origin** changes required to propagate a `--mirrored-images`
flag (pointing to a JSON file of mirrored pull specs) from the orchestrator
(`openshift-tests run` / `run-upgrade`) through to every extension binary at
test execution time. This completes the origin side of TRT-1286.

### What is already done

| Item | Status |
|------|--------|
| OTE `images` subcommand (extensions report their images) | Done (OTE PR #20) |
| `openshift-tests images` queries all extension binaries for images | Done (origin PR #29450) |
| OTE `LocationFor` helper that uses mirrored images data | Pending (OTE side, not this plan) |
| Origin passes `--mirrored-images` to extension binaries at test time | **This plan** |

### What this plan covers

The origin orchestrator must:

1. Accept a `--mirrored-images <path>` flag on the `run` and `run-upgrade` subcommands.
2. Thread the JSON file path through the test execution pipeline so it reaches
   every extension binary's `run-test` invocation.
3. Make the path available to origin's own built-in test framework so origin
   tests can also consume the mirrored images.

Origin does **not** generate the JSON file. It is supplied externally (by CI
tooling or a human operator) after running `openshift-tests images` and
`oc image mirror`.

## Current behavior and repository findings

### Image mirroring today (origin-only images)

1. `openshift-tests images --to-repository <repo>` outputs mirror-list lines
   (`pkg/cmd/openshift-tests/images/images_command.go`).
2. `openshift-tests run --from-repository <repo>` sets `KUBE_TEST_REPO=<repo>`
   in the child process environment and calls `image.InitializeImages(repo)`.
3. `image.InitializeImages` (`test/extended/util/image/image.go:115`) rewrites
   the global image map so `LocationFor()` returns the mirrored pull spec.
4. The env var `KUBE_TEST_REPO` is read by origin's own `BeforeAll` hook
   (`pkg/test/extensions/binary.go:129`) and by the upstream k8s image resolver.
5. When running external extension binaries, `TestCommandEnvironment()`
   (`pkg/cmd/openshift-tests/run/options.go:46`) exports `KUBE_TEST_REPO` into
   `CommandEnv`, which flows into `GinkgoRunSuiteOptions.AsEnv()` and finally
   into the env of each child process
   (`pkg/test/ginkgo/test_runner.go:327`).

### How extension tests are executed

1. `GinkgoRunSuiteOptions.Run()` (`pkg/test/ginkgo/cmd_runsuite.go:321`)
   extracts all test binaries, queries them for tests, filters, then runs them.
2. For each test, `commandContext.RunTestInNewProcess()`
   (`pkg/test/ginkgo/test_runner.go:314`) calls `test.binary.RunTests()`.
3. `TestBinary.RunTests()` (`pkg/test/extensions/binary.go:495`) builds the
   command `<binary> run-test -n <name> -o jsonl`, attaches `env`, and executes.
4. The `env` passed to `RunTests` comes from `os.Environ()` merged with
   `testRunnerContext.env` (which is `GinkgoRunSuiteOptions.AsEnv()`).

### Key observation

The existing `--from-repository` / `KUBE_TEST_REPO` mechanism only works for
the upstream k8s image list. It does **not** work for arbitrary images
registered by OTE extensions. The new `--mirrored-images` mechanism will carry
a complete mapping (original pull-spec -> mirrored pull-spec) for all images,
including those reported by extensions.

### JSON file format (expected)

The JSON file is a mapping of original pull specs to mirrored pull specs:

```json
{
  "registry.k8s.io/e2e-test-images/agnhost:2.55": "private.com/test/repo:e2e-1-agnhost-abc123",
  "quay.io/openshift/community-e2e-images:some-tag": "private.com/test/repo:some-tag"
}
```

This format is intentionally simple. The OTE `LocationFor` helper will
deserialize this file and perform pull-spec lookups. The exact schema
should be confirmed with the OTE-side implementation (TRT-1286 OTE work).

## Proposed approach

### Design decision: file path via environment variable

Pass the mirrored-images JSON file path as an **environment variable**
(`MIRRORED_IMAGES_FILE`) in the child process environment, following the
existing pattern used by `KUBE_TEST_REPO`, `TEST_PROVIDER`,
`EXTENSION_ARTIFACT_DIR`, etc. This avoids changes to the OTE binary CLI
interface (no new `run-test` flags needed), is backward-compatible (extensions
that don't understand the variable simply ignore it), and aligns with how
origin already communicates configuration to child processes.

### Flag placement

Add `--mirrored-images <path>` to the same flag sets that already have
`--from-repository`:

- `RunSuiteFlags.BindFlags()` in `pkg/cmd/openshift-tests/run/flags.go`
- `RunUpgradeSuiteFlags.BindFlags()` in `pkg/cmd/openshift-tests/run-upgrade/flags.go`

### Propagation path

```
CLI flag --mirrored-images <path>
  -> RunSuiteFlags / RunUpgradeSuiteFlags (new field: MirroredImages string)
  -> RunSuiteOptions / RunUpgradeSuiteOptions (new field: MirroredImages string)
  -> TestCommandEnvironment() appends MIRRORED_IMAGES_FILE=<path>
  -> GinkgoRunSuiteOptions.CommandEnv
  -> GinkgoRunSuiteOptions.AsEnv()
  -> commandContext.env
  -> RunTestInNewProcess() -> testEnv
  -> TestBinary.RunTests() command.Env
```

This is identical to the existing propagation path for `KUBE_TEST_REPO` and
`TEST_PROVIDER`.

### Origin's own consumption

Origin's own built-in tests (the `openshift:payload:origin` extension) also
need to consume mirrored images. In `InitializeOpenShiftTestsExtensionFramework()`
(`pkg/test/extensions/binary.go`), the `BeforeAll` hook already calls
`image.InitializeImages(os.Getenv("KUBE_TEST_REPO"))`. The mirrored-images
file should be loaded at the same point, making its contents available to
origin's `LocationFor()` helper.

This requires either:
- **Option A**: Origin's `LocationFor` gains awareness of the mirrored-images
  map (reading from `MIRRORED_IMAGES_FILE` env var). This would be a small
  change in `test/extended/util/image/image.go`.
- **Option B**: Origin delegates entirely to OTE's `LocationFor` helper via
  the OTE library. This requires the OTE library to expose a `LocationFor`
  function that reads from the env var.

**Recommendation**: Option A for origin's own images (backward-compatible,
self-contained), with Option B being the long-term direction once OTE's
`LocationFor` is stable and origin can depend on it. The initial
implementation should focus on Option A since it requires no OTE library
changes on the origin side, and the env var mechanism works for both.

## Implementation steps

### Step 1: Add `--mirrored-images` flag to `run` and `run-upgrade`

**Files to change:**

- `pkg/cmd/openshift-tests/run/flags.go` — Add `MirroredImages string` field
  to `RunSuiteFlags`, bind it in `BindFlags()`, and pass it through in
  `ToOptions()`.
- `pkg/cmd/openshift-tests/run/options.go` — Add `MirroredImages string` field
  to `RunSuiteOptions`, include `MIRRORED_IMAGES_FILE` in
  `TestCommandEnvironment()`.
- `pkg/cmd/openshift-tests/run-upgrade/flags.go` — Same changes for
  `RunUpgradeSuiteFlags`.
- `pkg/cmd/openshift-tests/run-upgrade/options.go` — Same changes for
  `RunUpgradeSuiteOptions`, include `MIRRORED_IMAGES_FILE` in
  `TestCommandEnvironment()`.

**Validation**: The flag value should be validated (file exists, is readable,
contains valid JSON) early in `ToOptions()` or `Run()`. An empty value is
valid and means no mirrored images are available.

### Step 2: Validate the JSON file at startup

Add a small validation function (likely in
`pkg/clioptions/imagesetup/images.go` or a new file nearby) that:

1. Checks the file exists and is readable.
2. Unmarshals it as `map[string]string`.
3. Returns the map or an error.

This validation runs once in `RunSuiteOptions.Run()` /
`RunUpgradeSuiteOptions.Run()` before any tests execute, giving a fast failure
if the file is malformed.

### Step 3: Make mirrored images available to origin's own `LocationFor`

**File to change:** `test/extended/util/image/image.go`

Extend `InitializeImages()` or add a companion function (e.g.,
`InitializeMirroredImages(path string)`) that:

1. Reads the JSON file at `path`.
2. Merges those mappings into the global `images` map, with mirrored entries
   taking precedence.

Call this in `RunSuiteOptions.Run()` and `RunUpgradeSuiteOptions.Run()` **after
`k8simage.Init("")`** (not after `image.InitializeImages`), because both run
commands call `k8simage.Init("")` which rebuilds the upstream image maps and
would discard any earlier overrides. Also call it in the `BeforeAll` hook in
`pkg/test/extensions/binary.go` via `os.Getenv("MIRRORED_IMAGES_FILE")`.

#### Upstream k8s image resolution (`k8simage.GetE2EImage`)

Many origin tests call `k8simage.GetE2EImage` directly (e.g.,
`test/extended/cli/resources.go`, `test/extended/cli/rsh.go`,
`test/extended/dns/dns.go`, and ~20 other files). These calls resolve images
through the upstream k8s `test/utils/image` package, which maintains its own
image map separate from origin's `images` map. With `--from-repository`,
the env var `KUBE_TEST_REPO` handles upstream k8s images, but
`--mirrored-images` as described above only extends origin's `images` map.

To fully cover mirrored images, the implementation must also apply mappings
to the upstream k8s image resolver. Options:

- **Option 1 (recommended)**: After loading the mirrored-images JSON, build a
  **separate override map** for the upstream images by iterating
  `k8simage.GetOriginalImageConfigs()`, matching each original pull spec
  against the JSON mapping, and constructing new `Config` entries for
  matches. Write these overrides **only into the active configs map**
  (`k8simage.GetImageConfigs()`), leaving `GetOriginalImageConfigs()`
  unchanged. This is critical because:
    - `VerifyImages` (`pkg/clioptions/imagesetup/images.go`) compares each
      original config's pull spec against the test image list — a mirrored
      spec in the original map would cause false rejections.
    - Disruption monitors (`disruptionpodnetwork`, `disruptionserviceloadbalancer`)
      pass original Agnhost pull specs to `image.LocationFor` — corrupted
      originals would change the lookup key.

  Note: The vendored `k8s.io/kubernetes/test/utils/image` package does **not**
  expose a `SetConfig()` function. When `KUBE_TEST_REPO` is not set,
  `initImageConfigs()` assigns `originalImageConfigs := configs` (a map
  variable assignment, so both point to the same underlying map), meaning
  `GetImageConfigs()` and `GetOriginalImageConfigs()` share one map. When
  `KUBE_TEST_REPO` **is** set, `GetMappedImageConfigs` creates a new map for
  active configs while originals remain separate.

  To safely apply mirrored overrides, the implementation must either:
    - (a) Copy the active configs map before writing overrides (ensuring
      originals are never aliased), then write into the copy.
    - (b) Add a small helper (or unexported setter) in the vendored package
      that writes only to the active configs map after ensuring it is a
      distinct allocation from the originals map.

  Approach (a) is preferred since it requires no vendored-code changes.

- **Option 2**: Callers of `k8simage.GetE2EImage` are gradually migrated to
  use origin's `LocationFor` instead. This is a larger refactor and not
  required for MVP.

#### Upstream manifest image replacement (`ReplaceRegistryInImageURL`)

`k8simage.ReplaceRegistryInImageURL` is used by CSI test provisioning
(e.g., `hello-populator` in `test/e2e/storage/utils/create.go`) and DRA
deploy utilities (`test/e2e/dra/utils/deploy.go`). When `KUBE_TEST_REPO`
is set, this function recomputes a repository-mapped destination from the
`KUBE_TEST_REPO` base and the original image spec — it does **not** consult
the mirrored-images JSON. With both `--from-repository` and
`--mirrored-images` set, the JSON override should take precedence for any
image present in the mapping.

The implementation should intercept `ReplaceRegistryInImageURL` calls by
checking the mirrored-images JSON for an exact match on the input image URL
before falling through to the existing `KUBE_TEST_REPO`-based rewrite.
Options:
- (a) Wrap `ReplaceRegistryInImageURL` in an origin-level helper that
  checks the mirrored-images map first.
- (b) Patch the vendored `ReplaceRegistryInImageURL` to consult a
  package-level mirrored map (set during initialization).

Option (a) is preferred to avoid vendored-code changes.

When both `KUBE_TEST_REPO` and `MIRRORED_IMAGES_FILE` are set,
`MIRRORED_IMAGES_FILE` entries take precedence for any image present in both.

### Step 4: Propagate env var to external binaries

This happens automatically via the existing `TestCommandEnvironment()` ->
`AsEnv()` -> `commandContext.env` pipeline once Step 1 is complete. No
additional code is needed in the test runner; `RunTests()` already passes
the full environment to child processes.

Verify that the env var is visible in:
- `commandContext.RunTestInNewProcess()` (`pkg/test/ginkgo/test_runner.go`)
- `TestBinary.RunTests()` (`pkg/test/extensions/binary.go`)

### Step 5: Unit tests

**New test files / additions:**

- `pkg/cmd/openshift-tests/run/flags_test.go` — Test that `--mirrored-images`
  is properly bound and propagated to options.
- `pkg/cmd/openshift-tests/run/options_test.go` — Test that
  `TestCommandEnvironment()` includes `MIRRORED_IMAGES_FILE` when set.
- `test/extended/util/image/image_test.go` — Test that mirrored image
  mappings override the default images.
- Validation function tests: valid JSON, missing file, malformed JSON, empty
  file.

### Step 6: Documentation

Update the `openshift-tests images` and `openshift-tests run` help text to
reference `--mirrored-images` and explain the workflow:

```
$ openshift-tests images --to-repository private.com/test/repo > /tmp/mirror
$ oc image mirror -f /tmp/mirror
$ # Generate mirrored-images JSON (tooling TBD, or manually from mirror output)
$ openshift-tests run <suite> --mirrored-images /tmp/mirrored-images.json
```

## Dependency: mirrored-images JSON generation

The JSON file consumed by `--mirrored-images` is not generated by origin.
Generating it is outside the scope of this plan. Possible sources:

1. **CI tooling** generates it after `oc image mirror` completes, mapping
   source -> destination from the mirror list. **Important**: The JSON keys
   must be the **original pull specs** as registered by `LocationFor` and
   `k8simage.GetE2EImage` (e.g., `registry.k8s.io/e2e-test-images/agnhost:2.55`),
   not the community-mirror URLs emitted by `images --to-repository` (which
   rewrites sources via `rewriteSourcesToCommunityMirror` by default). The CI
   tooling must map from original pull specs to the private destination,
   preserving the original keys that the test framework looks up at runtime.
2. **`openshift-tests images`** could gain a `--output-mirrored-json` flag
   that emits the mapping directly using original pull specs as keys (future
   enhancement, not required for MVP).
3. **Manual construction** for local development.

## Validation

- **Unit tests**: Cover flag binding, env propagation, JSON parsing, and
  `LocationFor` override behavior.
- **Build verification**: `make build` and `go vet ./...` must pass.
- **Integration smoke test** (manual, against a cluster): Run
  `openshift-tests run openshift/conformance/parallel --mirrored-images <file>`
  with a valid JSON file and verify that extension binaries receive
  `MIRRORED_IMAGES_FILE` in their environment (observable via debug logging
  or a test extension that logs its env).

## Risks and compatibility

| Risk | Mitigation |
|------|------------|
| OTE `LocationFor` helper not yet implemented | Origin's own `LocationFor` works independently; extension binaries that don't understand `MIRRORED_IMAGES_FILE` ignore it silently. No breakage. |
| JSON file format changes | Keep the format as simple as possible (`map[string]string`). Document the format. Add a version field if needed later. |
| `--mirrored-images` and `--from-repository` both specified | They serve different purposes: `--from-repository` rewrites k8s image paths at a repository level; `--mirrored-images` provides exact pull-spec overrides. Mirrored images should take precedence. Document the interaction. |
| `ReplaceContents` destination collision | `ReplaceContents` (`test/extended/util/image/image.go`) keys its regex patterns by destination (`to`). If two different source images map to the same mirrored destination, one pattern overwrites the other, leaving the first source image unreplaced in YAML/JSON fixtures (e.g., LDAP fixtures). This is a pre-existing limitation. Mitigate by either (a) ensuring mirrored-images JSON never maps distinct sources to the same destination, or (b) changing `ReplaceContents` to accumulate multiple patterns per destination (e.g., using `map[string][]*regexp.Regexp`). Option (b) should be evaluated during implementation. |
| Large JSON files slow startup | The file is read once at startup and kept in memory. Even with hundreds of images, this is negligible. |
| File path not accessible in CI environments | CI tooling must ensure the file is written to a path accessible to the `openshift-tests` process. This is an operational concern, not a code concern. |

## Open questions

1. **Exact JSON schema**: Should the JSON be a flat `map[string]string]` or a
   structured format with metadata (version, timestamp)? A flat map is simpler
   and sufficient for MVP. The OTE-side implementation (TRT-1286 OTE subtask
   TRT-3107) should confirm the format.

2. **Who generates the JSON file?**: The description says "do not assume origin
   generates the JSON file." CI tooling is the expected producer, but the exact
   tool and workflow are not defined. This does not block the origin
   implementation.

3. **Interaction with `KUBE_TEST_REPO`**: The k8s-tests-ext binary uses
   `KUBE_TEST_REPO` for its own image resolution (via upstream k8s image
   helpers). Should `MIRRORED_IMAGES_FILE` supersede `KUBE_TEST_REPO` for k8s
   images as well, or should they coexist? Recommendation: coexist for now,
   with `MIRRORED_IMAGES_FILE` taking precedence when both provide a mapping
   for the same image.

4. **Should `run-test` also accept `--mirrored-images`?**: The current plan
   uses only the env var for child process communication. The `run-test`
   subcommand (OTE's `cmdrun.NewRunTestCommand`) does not need a CLI flag
   because it reads the env var. If a user wants to run a single test with
   mirrored images directly, they can set the env var manually. This is
   consistent with how `KUBE_TEST_REPO` works today.
