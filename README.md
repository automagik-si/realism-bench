# Realism Mark (`realism-bench`)

**Zero-Asset Procedural 3D Video Benchmark for AI Coding Agents.**

Live Arena & Leaderboard: **https://realism.automagik.si** · Repository: **https://github.com/automagik-si/realism-bench**

Can an AI coding agent (`harness + model + effort`) write pure procedural WebGL2/WebGPU graphics code (pinned `three@0.187.0` + custom GLSL/WGSL) that a human cannot distinguish from **real camera footage** — with zero generative images, zero external textures, zero downloaded 3D meshes, zero fonts, and verified causal physics?

The arena is built so that real camera takes can compete in it, encoded through the exact same BT.709 H.264 pipeline. On realism.automagik.si there are none yet.

> **Focused Benchmark Scope (Split with Alexandria):**
> Realism Mark is strictly the public benchmark — CLI, verification gates, blind Reality Test, pairwise Arena, and leaderboard API. GPU Rent-vs-Buy economics, `worthit` import, model catalogs, and inference recipe hosting live in **[Alexandria](https://github.com/automagik-si/alexandria)** ([we unfold initiative](https://weunfold.ai/initiatives/alexandria/)). Realism Mark supports optional `--recipe <id>` run provenance metadata linked out to Alexandria's canonical `recipes.json` so different open-weight inference stacks can compete side-by-side.

---

## Quick Start

```bash
# Without an installation: a ready program for Linux and macOS (needs Node 20.19, 22.12 or newer).
# Without @latest, npx takes an older version that is already installed.
npx realism-bench@latest --version

# Go on only if this says 2.6.0 or newer. Version 2.0.0 gives the AI agent access to all your files, and npx
# can still start it inside a project that contains it, or if REALISM_BENCH_BINARY_PATH is set.
npx realism-bench@latest

# Or build and install into ~/.local/bin/realism-bench (needs Go 1.26.9 or newer),
# from a checkout or with curl
./install.sh
curl -fsSL https://raw.githubusercontent.com/automagik-si/realism-bench/dev/install.sh | bash

# Look at the version here too: `realism-bench` alone starts the one that is installed. If you use npx,
# write `npx realism-bench@latest` for `realism-bench` in every example.
realism-bench --version

# Run all 5 scenes in Suite v1.0 (Standard) or v2.0 (Parallel Swarm Orchestration)
realism-bench run all --suite 2.0 --harness alex --model alex-swarm --effort high --headless
```

On Linux, `run` needs [bubblewrap](#agent-sandbox). **Coming from version 2.0.0, or `--version` shows it?** See [what changes and what to do](https://github.com/automagik-si/realism-bench/blob/dev/docs/upgrade-from-2.0.0.md).

Or build manually from source:

```bash
cd web && npm install && npm run build && cd ..
go build -o bin/realism-bench ./cmd/realism-bench
./bin/realism-bench
```

---

## Scene Ladder (Immutable Suites `1.0` & `2.0`)

| Tier | Scene ID | Duration / FPS | Focus |
|---|---|---|---|
| **Tier R · Reality-Anchored** | `r-rain-window` | 10s @ 30fps | Gravity-driven raindrops, red `OPEN` `'E'` reflection, optical rack focus |
| **Tier R · Reality-Anchored** | `r-glass-counter` | 10s @ 30fps | Macro brushed steel, double-refraction whiskey + melting ice, steam, wicking napkin |
| **Tier R · Reality-Anchored** | `r-wet-lot` | 10s @ 30fps | Midnight rain lot, thin-film oil puddles, volumetric headlights, exhaust |
| **Tier C · Cinema** | `dusk-regatta` | 16s @ 24fps | Chase-boat telephoto sloop crossing an arriving golden-dusk squall line |
| **Tier C · Cinema (Boss)** | `last-call` | 45s @ 24fps | Unbroken 3-act diner-to-lot oner ending on rusted bicycle + drenched pelican |

### Suite Versioning & Scoring (0 – 10,000)

- **Suite `v1.0` (Standard):** Human Visual Quality (`3,000`) + "Fooled Me" Bonus (`3,000`) + Conformance Gate (`2,500`) + Real-Time Smoothness (`1,500`).
- **Suite `v2.0` (Parallel Swarm):** Preserves the exact same locked camera rails and conformance gates. Under scoring v2.3, each scene earns Conformance Gate (`1,600`) + Rendering (`400`) + Visual Craft (`6,200`) + Human Reality Test (`400`) + Delivery Speed (`600`) + Cost Efficiency (`800`); a scene that fails the gate scores zero. Parallel subagent orchestration is recorded as telemetry and earns no points. Full contract: [`docs/rfc-v2.2-outcome-first-scoring.md`](docs/rfc-v2.2-outcome-first-scoring.md) for the points and formulas, and [`docs/rfc-v2.3-scoring-evidence.md`](docs/rfc-v2.3-scoring-evidence.md) for the evidence that v2.3 puts into them. The v2.2 scores stay available in the API with `?scoring=v2.2`.
  - **Who judges:** a fixed panel of three AI judges scores Visual Craft without being told which model made the scene. No judge scores a run of its own model family. Verified human ratings blend in when they exist. Only verified human ratings count toward the score. Side-by-side picks feed a separate Arena rating with no weight in the score.
  - **On realism.automagik.si today:** verified voting is not switched on yet, so human ratings do not change scores. A setup with incomplete evidence, for example an unknown cost, keeps its score but has no rank.

---

## CLI Commands

```bash
# Interactive wizard (pick suite/scene -> detected harness -> model/effort -> run live)
realism-bench

# Authoring tools for coding agents inside any scene workspace
realism-bench shot --t 5.0 --offrail left   # render single PNG + console/shader telemetry
realism-bench check                          # run full Zero-Asset + tile determinism + counterfactual gate

# Run non-interactively (stages pinned three@0.187.0 starter + rail.json in ~/.realism-bench/runs/)
realism-bench run r-rain-window --suite 2.0 --harness alex --model alex-swarm --effort high --yolo --headless
realism-bench run r-rain-window --suite 2.0 --harness qwen --model Qwen/Qwen4-35B-A3B --yolo --headless
realism-bench run r-rain-window --suite 2.0 --harness agy --model gemini-3-pro --effort high --yolo
realism-bench run last-call     --harness custom --cmd 'my-agent --prompt {prompt}'

# Local open-weight run with live GPU power integration (Wh / W), Prometheus /metrics tokens, and Alexandria recipe provenance
realism-bench run all --suite 2.0 --sequential --headless --harness omp --model Qwen/Qwen4-35B-A3B --local \
  --recipe qwen4-35b-a3b/rtx-4060-ti-16gb-x2/strata-swarm-6x131k-pipedmtp \
  --power-cmd "nvidia-smi --query-gpu=power.draw --format=csv,noheader,nounits"
# --power-cmd must print the watts of the machine doing the inference (use ssh for a remote rig), or pass --watts.
# Without either, energy is recorded only if the model runs on this machine and it has as many NVIDIA cards of each kind (model and memory size)
# as the recipe names, no more and no fewer; otherwise it is unmeasured.

# Re-evaluate, capture deterministic frame-by-frame BT.709 showcase.mp4 + segments + separate FPS pass
realism-bench eval <run-id>

# Open the local site: Results (/), Vote (/vote), Your model (/your-model), How it works (/about),
# and the older voting pages Compare (/compare) and Rate (/rate)
realism-bench view

# Submit evaluated run + media to Realism Mark server (host-neutral public metadata)
realism-bench login --user <handle> --cloud https://realism.automagik.si
realism-bench submit <run-id>  # also uploads the small copies for the run page, the votes and the home page

# Host the Realism Mark server (exact same binary & embedded React UI). Whoever submits a run needs this token.
# Without it, everybody who reaches the server can submit. 0.0.0.0:8080 opens the server to your network.
# To give the token to somebody, choose it yourself or read it from the variable. Keep it out of logs.
REALISM_BENCH_SUBMIT_TOKEN="$(openssl rand -hex 32)" && export REALISM_BENCH_SUBMIT_TOKEN &&
  realism-bench serve --addr 127.0.0.1:8080
# Optional: REALISM_BENCH_FILMS_URL and `realism-bench films` keep the films of the run pages in Cloudflare R2 (docs/rfc-films-r2.md)
```

`submit` and the server take a model, route or recipe name only when all of it reads as a public model name: `org/model` with the usual tags and revisions, or a link to a model on Hugging Face or GitHub. File paths, hosts, IP addresses and logins are refused, and so is every form they do not know; replace such a name with `org/model`.

### Agent sandbox

On Linux, `run` starts the agent inside [bubblewrap](https://github.com/containers/bubblewrap), so it cannot read other runs, the local judge rubrics or your submit token, and does not pick up your personal agents, skills, hooks, MCP servers or model overrides. Install it with your package manager (`apt install bubblewrap`); [Ubuntu 24.04 needs one more step](https://github.com/automagik-si/realism-bench/blob/dev/docs/upgrade-from-2.0.0.md#install-bubblewrap). If it does not work, `run` stops and tells you why; `--sandbox=off` runs without it. macOS runs are not sandboxed and print a warning. If a harness needs another path, add `--sandbox-bind ~/path` (or `~/path:rw`); personal configuration cannot be added back this way. Limits and design: [docs/rfc-agent-run-sandbox.md](docs/rfc-agent-run-sandbox.md).

---

## Public Benchmark JSON API

Realism Mark exposes stable read endpoints consumed by external boards (including Alexandria's Intelligence Score):

- `GET /api/v1/health` — Service health, supported suite versions, and upload capability
- `GET /api/v1/tasks` — Scene ladder metadata and run counts
- `GET /api/v1/leaderboard?suite=1.0|2.0[&task=<id>][&complete=1][&scoring=v2.2]` — Versioned rankings, per-scene breakdown, cost/energy, orchestration, and optional recipe provenance
- `GET /api/v1/runs[?suite=1.0|2.0][&task=<id>]` — Evaluated runs with host-neutral public metadata
- `GET /api/v1/runs/<run-id>[?scoring=v2.2]` — Full run detail, conformance gates, telemetry, and computed score summary

Without `scoring`, Suite 2.0 answers use scoring v2.3.

---

## Core Protocol Guarantees

1. **Zero-Asset Allowlist:** Only `three@0.187.0` at runtime; asset-embedding addons (`SMAAPass`, `SMAANode`, `Bayer`, `loaders/`, `objects/`) are explicitly banned; strict literal budgets on opaque strings & numeric arrays; runtime JS & CDP network hooks fail on any image/font/media decode or non-loopback network fetch.
2. **Locked Camera Rail + 4-Probe Tile Determinism:** Every scene ships a dense 1-key-per-frame `rail.json` verified against `40×40` tile MAE across forward/reverse seek order, fresh reload, hidden eval seed sensitivity, and live-vs-seek parity.
3. **Counterfactual Causality & 4-Angle Off-Rail Proof:** Scenes with a neon sign (all but `dusk-regatta`) must respond causally to `openSignE` interventions (`1 → 0`). Every scene must pass mandatory `setCamera()` captures from `left`, `right`, `high`, and `reverse` at every checkpoint.
4. **Hardware-Fair Capture, Separate Frame Rate:** `showcase.mp4` and Arena segments are captured frame-by-frame via deterministic `seek(i / fps)` into identical BT.709 H.264 (`crf 16`, muted) so slow GPUs or offline path-tracers can compete fairly on visual realism. Uncapped wall-clock FPS is measured in a separate pass on verified hardware GPU (voided on SwiftShader/llvmpipe) and shown apart from the picture. It earns up to 400 points (Rendering) in Suite 2.0.
5. **Immutable Suite Versioning & Host-Neutral Submissions:** Every run, vote, and leaderboard row is stamped with `(suite_version, task_version, protocol_version)` so future `v2.0+` scenes never mutate `v1.0` results. Private local host prefixes and raw local CLI invocations are stripped automatically before public storage or API serialization.

From Season 1 on, runs must also pass four stricter checks. The [scoring RFC](docs/rfc-v2.3-scoring-evidence.md#63-checks-of-season-1) lists them.
