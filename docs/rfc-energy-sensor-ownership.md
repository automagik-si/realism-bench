# RFC: Energy Sensor Ownership

- **Status:** Implemented for new runs. Published runs keep their data.
- **Date:** 2026-12-22
- **Scope:** which power sensor `realism-bench run` may read automatically. The run JSON schema and the frozen scoring in [`rfc-v2.2-outcome-first-scoring.md`](rfc-v2.2-outcome-first-scoring.md) do not change.

## 1. Problem

Without `--power-cmd` or `--watts`, the runner used the first sensor it found on its own machine (`nvidia-smi`, then RAPL, then `hwmon`) for every run that counted as local. "Local" is a statement about the route to the model: it covers `--local`, any recipe that names GPUs, and loopback, LAN and Tailscale addresses. It does not say that the model runs on the machine whose sensors are read.

112 published runs name a discrete NVIDIA GPU but recorded the client's integrated AMD GPU, at a median of 13.6 Wh per scene. The 15 published runs that metered the real card with `--power-cmd` have a median of 70.2 Wh. The models differ, so the ratio is not a correction factor, but the first number measures the wrong chip.

The other two sensors had the same fault. A client with its own NVIDIA card would have recorded that card, and all of its cards summed. A client with readable RAPL would have recorded CPU package power for a GPU run.

## 2. Decision

Only NVIDIA cards are read automatically, and only when they match the run's hardware name (the recipe's `hardware_gpus`) in model, memory size and quantity. Otherwise the run has no energy, and the operator is told why and how to fix it, before the agent starts and again when it ends. The first matching row applies:

| # | Situation | Energy recorded |
| --- | --- | --- |
| 1 | `--power-cmd` (or `REALISM_BENCH_POWER_CMD`) | That command |
| 2 | `--watts` | That figure |
| 3 | The run does not count as local | None, no message |
| 4 | Nothing names the hardware | None |
| 5 | The harness configuration shows that the endpoint is, or may be, on another machine | None, even if the card matches |
| 6 | An item of the name lacks a card model or one memory size | None |
| 7 | Every named card is here in exactly the named quantity, no card counts twice, and each reports power | `nvidia-smi`, those cards only |
| 8 | Anything else, including every CPU, integrated GPU and non-NVIDIA card | None |

- **A missing reading is better than a guess.** The two possible mistakes are not equal. A missing reading is visible, costs points and is fixed with one flag. A wrong reading looks like a measurement, earns points and cannot be repaired later. So there are few rules, and anything they do not match exactly is unmeasured.
- **A loopback URL proves nothing,** because a remote GPU can sit behind an SSH tunnel. An endpoint can only rule a sensor out (row 5). `--local` does not select a sensor either.
- **Unnamed hardware is unmeasured (row 4),** even if the client has an NVIDIA card: assuming it is the right one is the guess that caused the fault. For the same reason `hardware.gpu`, which the runner detects on the client, is not used as the name.
- **Names must match on the variant.** Case, "NVIDIA", "GeForce", "Workstation Edition", "Generation" and the memory type are ignored. Every other word counts, so Ti, Max-Q, Laptop and Server are different cards.
- **Memory is compared with what the card reports,** because most names in `nvidia-smi` omit it and some models are sold in two sizes. The reported size may be up to 8% below the stated one (ECC takes up to 1/16) or 2% above it.
- **RAPL and `hwmon` are no longer read.** They measure a CPU package or an integrated GPU, and matching those to free-form names accepted family names and fragments. No published run names such hardware. Operators who infer on a CPU or integrated GPU can pass `--power-cmd` with a command that reads the same sensor.
- **Endpoints:** for `omp`, `<provider>/<model>` selects that provider's URL. omp matches any other model name loosely, so then every URL in `models.yml` must be this machine. A URL that cannot be parsed, such as one with an unresolved variable, counts as another machine. For `qwen`, no resolvable base URL counts as another machine.
- **Parallel suites:** the parent process decides once for all scenes. When it refuses, the scenes do not sample on their own.

## 3. Consequences for Cost Efficiency

Section 3.5 of the scoring contract already covers a missing reading, so no scoring change is needed:

- A local run with no energy and no bill has `cost_basis = "missing"` and `E = 0`. It is not imputed, and it does not become a zero cost or an `electricity` cost. The runner writes `cost_source = "electricity"` only from a positive reading, and server averages skip missing costs.
- `E = 0` is a real loss, up to 800 points per scene. A configuration also needs a verified cost on all five scenes to be eligible for awards. Operators who run a remote rig should pass `--power-cmd`.
- **This change affects new runs only.** Scores are derived from stored readings, so published runs keep their current points until their data is corrected. That is a separate decision.

## 4. Known limits

1. **Same card on both ends of a tunnel.** If the client has the same model, memory and number of cards as the remote rig, and the endpoint is loopback or unknown, the client's cards are read. Nothing the runner sees tells the two apart.
2. **Attaching a recipe later.** `submit --recipe` and the recipe patch endpoint can change the named hardware after a run, and do not check an existing reading against the new name.
3. **Everything but NVIDIA needs a flag.** AMD, Intel and Apple GPUs and CPU inference are unmeasured without `--power-cmd` or `--watts`.
4. **Loosely written names are unmeasured,** such as a name without its memory size or with items joined by anything but a comma or a spaced plus sign.
5. **Shared load.** A matching card is measured whole, including other work on it. Suites launched in separate terminal panes sample separately, so each scene counts the shared card in full. `--parallel` meters once and splits the total.
6. **`REALISM_BENCH_POWER_CMD` beats `--watts`.** An operator who exports it must unset it to use `--watts` for one run. This is older behaviour.
7. **Repeated warnings in some parallel suites.** If the recipe declares a `local/` model but no hardware, and the command line does not mark the run as local, the parent leaves the decision to the scenes. Each one refuses, so nothing is recorded, but the warning is in each scene's log instead of once at the top.
8. **The reason is not stored.** The schema has no field for it, so only the operator sees why a run is unmeasured.
9. **The website's optional hourly hardware estimate** adds nothing for missing electricity, so it reads slightly low for unmeasured local rows. It is marked "est." and does not affect scores.
