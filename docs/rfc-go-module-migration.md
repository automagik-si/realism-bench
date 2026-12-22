# RFC: Go Module Identity Migration (`automagik.si/lmark` -> `realism-bench`)

- **Status:** Accepted & Shipped (Option A — `github.com/automagik-si/realism-bench/v2`)
- **Date:** 2026-12-21
- **Owner:** Felipe
- **Author:** Realism Bench Lead (`t9v0`)
- **Base Commit:** `dev @ f5d2a287455603d6e7e7168b2c07c29fba3a7f89`
- **Repository:** `https://github.com/automagik-si/realism-bench` (public, default branch `dev`)

## 1. Motivation & Context

All operational surfaces of the benchmark have migrated from the legacy `lmark` identity to **Realism Mark / `realism-bench`**:

- Public repository: `github.com/automagik-si/realism-bench`
- Production site: `https://realism.automagik.si` (`scoring_version: v2.2`)
- Primary CLI & npm package: `realism-bench` (`cmd/realism-bench`, `npm/realism-bench`)
- Runtime data directory: `~/.realism-bench/` (zero `lmark` path references in `config.json`)
- Canonical local checkout & Herdr Space: `/home/namastex/workspace/repos/realism-bench`

The Go module declaration in `go.mod` (`module automagik.si/lmark`) and internal Go imports are the remaining legacy build-identity artifact. As noted in the migration continuity handoff (`HANDOFF-2026-12-21-realism-bench-migration.md`), the module path must not be renamed ad hoc without a dedicated RFC that locks:

1. The canonical target module path (accounting for Go Semantic Import Versioning and vanity-domain resolution).
2. A strict mechanical scope boundary with zero behavioral or compatibility regressions.
3. Objective verification, independent cross-family review, and rollback criteria.

## 2. Current Codebase & Ecosystem Audit

Verified directly against `dev @ f5d2a28` with Go `1.26.9`:

| Dimension | Verified State |
| --- | --- |
| `go.mod` declaration | `module automagik.si/lmark` (`go 1.26.9`) |
| Total Go packages (`go list ./...`) | **23 packages**: 3 `cmd/*` (`cmd/realism-bench`, `cmd/lmark`, `cmd/voice-gate`), 18 `internal/*`, 2 root asset-embed packages (`tasks`, `web`) |
| Exact `automagik.si/lmark` occurrences | **52 files, 131 lines**: `go.mod` (1 line) + **51 `.go` files** (130 import lines: 4 under `cmd/`, 47 under `internal/`, including 22 `*_test.go` files) |
| Exported non-`internal` packages | Only `cmd/*` (`main`), `tasks` (`tasks/embed.go`), and `web` (`web/embed.go`). No external Go library API is published or supported. |
| Reflection / BuildInfo / `-ldflags` coupling | **Zero** occurrences of `debug.ReadBuildInfo`, `reflect.Type.PkgPath`, `runtime.Caller` path checks, or module-qualified `-ldflags -X`. `scripts/build-npm.sh` injects `-X main.Version=...`, which is module-path-independent. |
| `go.sum` / build scripts / `install.sh` / `README.md` | **Zero** references to `automagik.si/lmark`. |
| Existing git semver tags | `v1.1.0`, **`v2.0.0`** (`38d1c08`), `archive/v0-legacy` — all historical tags declare `module automagik.si/lmark` and remain immutable. |
| Vanity domain probe (`automagik.si`) | Live check (`curl -4 https://automagik.si/realism-bench?go-get=1` and `/lmark?go-get=1`) returns HTTP 200 marketing HTML with **no `<meta name="go-import" ...>`** tag. Neither path is resolvable by remote `go install` / `go get` today. |
| Sibling Automagik Go repos | `workit` uses `module github.com/automagik-si/workit`. Zero sibling `go.mod` files depend on `automagik.si/lmark`. |
| External non-module reference | `automagik-si/alexandria` (`web/calculator/server/economics.go`, copied at `aa836b7` without a `go.mod`) contains one stale import `"automagik.si/lmark/internal/recipe"`. Documented as a separate cross-repo follow-up; out of scope for this repo. |

## 3. Target Module Path Options (Decided: Option A)

Because `github.com/automagik-si/realism-bench` already carries a **`v2.0.0` git tag** and live releases track `v2.x` (`v2.2`), Go's Semantic Import Versioning (SIV) rules directly affect remote `go install` / `go get` behavior.

### Option A (Recommended): `github.com/automagik-si/realism-bench/v2`

- **Form:** Root-module major version suffix in root `go.mod` (`module github.com/automagik-si/realism-bench/v2`, no `/v2` subdirectory required).
- **Pros:**
  - Aligns with the canonical public GitHub repository (`automagik-si/realism-bench`) and sibling Go convention (`github.com/automagik-si/workit`).
  - Zero infrastructure dependency: resolves directly through GitHub and `proxy.golang.org` with no vanity server maintenance.
  - Fully SIV-compliant with existing `v2.0.0` and upcoming `v2.x.y` tags (`v2.2.0`, `v2.3.0`, ...): `go install github.com/automagik-si/realism-bench/v2/cmd/realism-bench@latest` works out of the box once the next `v2.x` tag is cut.
- **Trade-offs:**
  - Internal import lines carry `/v2/` (e.g., `"github.com/automagik-si/realism-bench/v2/internal/cli"`).
  - Historical tag `v2.0.0` (`38d1c08`) still declares `automagik.si/lmark` and will not resolve under `/v2`; only tags cut at or after this migration (e.g., `v2.2.1` or `v2.3.0`) resolve cleanly via `@latest`.

### Option B: `github.com/automagik-si/realism-bench` (No `/v2` Suffix)

- **Pros:**
  - Shortest GitHub module path; works seamlessly for local `go build ./...`, `go test ./...`, `./install.sh`, `scripts/build-npm.sh`, and `go install ...@dev` / `@<commit>`.
- **Trade-offs (Critical SIV Caveat):**
  - Violates Go SIV for `v2.x` git tags. `go install github.com/automagik-si/realism-bench/cmd/realism-bench@latest` will ignore `v2.x` tags and fall back to historical tag `v1.1.0` (which still declares `module automagik.si/lmark`, causing an immediate module-path mismatch error).
  - Acceptable **only** if we explicitly declare that tagged `go install ...@latest` distribution is unsupported and distribution remains exclusively via `./install.sh`, `npx realism-bench`, and source builds.

### Option C: `automagik.si/realism-bench` or `automagik.si/realism-bench/v2` (Vanity Import Path)

- **Pros:**
  - Preserves Automagik vanity branding independent of Git forge hosting.
- **Trade-offs:**
  - **Blocked on web/Cloudflare infra today:** `https://automagik.si/realism-bench?go-get=1` currently serves no `<meta name="go-import">` tag. Requires adding and maintaining a dedicated `?go-get=1` handler on `automagik.si` (and still requires `/v2` for SIV-compliant `v2.x` tags).
  - Introduces an external infrastructure failure mode for `go install` that `github.com/automagik-si/realism-bench/v2` does not have.

### Recommendation

Adopt **Option A (`github.com/automagik-si/realism-bench/v2`)** so the module path matches the public repo, avoids vanity-routing infrastructure coupling, and unlocks clean SIV-compliant `v2.x` Go installs immediately on the next release tag.

## 4. Scope Contract

### 4.1 In Scope (Implementation PR)

1. Update line 1 of `go.mod` from `module automagik.si/lmark` to the owner-approved module path.
2. Mechanically rewrite all 130 internal Go import paths across the 51 affected `.go` files (4 `cmd/*`, 47 `internal/*`) from `automagik.si/lmark/...` to `<target-module>/...`.
3. Run `go mod tidy` and verify **zero** dependency additions, upgrades, removals, or checksum changes in `go.mod` / `go.sum`.
4. Update this RFC's status from `Draft` to `Accepted` with the locked module path and decision date.
5. Rebuild local binaries (`bin/realism-bench`, `bin/voice-gate`) post-merge and verify identical runtime behavior and clean `git status`.

### 4.2 Explicit Non-Goals (Do Not Touch in This PR)

To keep the diff strictly mechanical, auditable, and zero-risk:

- **Compatibility binaries & npm wrappers:** Keep `cmd/lmark/main.go` and `npm/lmark/` intact (only updating the import line in `cmd/lmark/main.go`).
- **Legacy environment variables & disk fallbacks:** Keep `LMARK_HOME`, `LMARK_USER`, `LMARK_RUN_ID`, `LMARK_SUBMIT_TOKEN`, `LMARK_REPO`, `LMARK_REF`, `LMARK_INSTALL_DIR`, `LMARK_JUDGE_OUTPUT`, `LMARK_PROMPT_FILE`, `LMARK_PROMPT`, and `config.LegacyLmarkHome()` (`~/.lmark`) untouched.
- **Frozen benchmark / starter / web contracts:** Do not touch `tasks/_starter-scene/src/realism/contract.js` (`window.lmark` alias), `tasks/viewer/PROMPT.md` (Suite 1.0 frozen contract), `internal/judge/judge.go` prompt text, or `web/package-lock.json` (`lmark-web`).
- **Scoring, Voice Gate, & Production Runtime:** Zero changes to `scoring_v22`, `voicegate`, stored run bundles in `~/.realism-bench/`, or live production server `g10 / realism-amgkprod`.
- **Historical git tags & external repos:** Do not move or rewrite `v1.1.0` / `v2.0.0` tags. Do not modify `automagik-si/alexandria` in this PR (track `web/calculator/server/economics.go` as a separate cross-repo note if Alexandria ever adds a `go.mod`).

## 5. Execution & Verification Workflow

Following Realism Bench Lead operating rules (no self-coding; independent cross-family audit before merge; no public push without owner approval):

1. **Owner Sign-Off:** Felipe selects Option A (recommended), B, or C and approves this RFC (`go`).
2. **Delegated Implementation:** Spawn a scoped implementation worker on **Claude Opus 5.6 `high`** (per owner directive 2026-12-21: offload work immediately to Opus 5.6 `high`) on a dedicated branch (`chore/go-module-realism-bench` from `dev`) to perform the mechanical rewrite in `go.mod` and the 51 `.go` files.
   - *Operational notes:*
     - The new `realism-bench` Herdr Space currently has no registered bot in `.herdr/bots.json` (`am whois t9v0` -> unassigned). Before launching `am worker`, attach/register the Realism Bench Lead seat in this Space (or follow owner direction for worker launch).
     - `am models --agent claude` on `hx470` currently lists `opus` / `claude-opus-5-5`; verify `claude-opus-5-6` vs `opus` alias resolution before dispatch.
3. **Mandatory Verification Gates (Go `1.26.9`):**
   - `rg -n 'automagik\.si/lmark'` returns **0 matches** across the repository (excluding historical prose inside this RFC).
   - `git diff go.sum` is **empty**; `git diff go.mod` changes **only line 1** (`module ...`).
   - `go vet ./...` exits `0`.
   - `go test -count=1 ./...` exits `0` across all 23 packages (zero skips introduced, zero flakes).
   - `go test -race ./...` exits `0` (native `linux/amd64`).
   - Full cross-compilation parity matrix (matching `scripts/build-npm.sh`) succeeds with `CGO_ENABLED=0` for all 3 binaries (`./cmd/realism-bench`, `./cmd/lmark`, `./cmd/voice-gate`) across:
     - `linux/amd64`, `linux/arm64`, `darwin/arm64`, `darwin/amd64` (12 builds total).
   - Smoke check built `./bin/realism-bench --version` and `./bin/voice-gate --help`.
4. **Independent Cross-Family & Mandatory Sandbagging Review:**
   - **Always use Gemini 4 Neon (`gemini-4-neon`) as the mandatory cross-family sandbagging reviewer** (per owner directive 2026-12-21: Opus 5.6 `high` implementer paired with Neon sandbagging reviewer; optionally add `codex / gpt-6.3-astra` `--tier standard` if double-review is requested).
   - Reviewer verifies diff minimality (strictly mechanical import rewrite, zero logic drift, zero `go.sum` drift, zero skipped/weakened tests or hidden downgrades) and issues `# SHIP`.
5. **Merge, Rebuild & Rollout:**
   - Merge cleanly onto `dev`, re-run `go test -count=1 ./...` and `go vet ./...` on `dev`.
   - Rebuild local `/home/namastex/workspace/repos/realism-bench/bin/{realism-bench,voice-gate}` and sync `~/.local/bin/` & `~/.realism-bench/bin/` with verified SHA-256 checksums.
   - Push `origin/dev` (and optionally cut a new `v2.x` tag if Option A is chosen) **only after explicit owner approval**.
   - Production deployment to `g10 / realism-amgkprod` is **not required immediately** because HTTP/scoring/storage behavior is unchanged; it will naturally pick up the new module path on the next scheduled production release.

## 6. Risk Analysis & Rollback

- **Risk: Accidental logic or dependency drift during rewrite.**
  - *Mitigation:* Mechanical rewrite only; mandatory `git diff go.sum` emptiness check, line-1-only `go.mod` check, and independent cross-family diff review.
- **Risk: Stale external or local `go build` muscle memory.**
  - *Mitigation:* Local builds use relative paths (`./cmd/realism-bench`, `./cmd/lmark`, `./cmd/voice-gate`) and are completely unaffected.
- **Risk: Rollback needed after merge.**
  - *Mitigation:* Single atomic commit on `dev`; `git revert <commit>` restores `module automagik.si/lmark` and all 130 import lines cleanly with zero data or runtime migration to unwind.

## 7. Decision Log

- **Selected Module Path:** `github.com/automagik-si/realism-bench/v2`
- **Approved By / Date:** Felipe / 2026-12-21 (implementation & merge/push/tag `go`)
- **Implementation Branch / Commit:** `chore/housekeep-go-module-v2` @ `f110b9b2377ac932503fabf4a2ebc02433924d91` (fast-forward merged to `dev`)
- **Independent Review Verdict / Report:** **`# SHIP`** — Gemini 4 Neon High independent sandbagging audit (`review-housekeep-f110b9b-neon.md`, 0 P0/P1/blocking findings)
