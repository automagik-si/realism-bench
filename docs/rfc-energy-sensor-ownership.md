# RFC: Energy Sensor Ownership

- **Status:** Proposed
- **Date:** 2026-12-22
- **Scope:** which power sensor `realism-bench run` may read automatically. The run JSON schema and the frozen scoring in [`rfc-v2.2-outcome-first-scoring.md`](rfc-v2.2-outcome-first-scoring.md) do not change.

## 1. Problem

Without `--power-cmd` or `--watts`, the runner used the first sensor it found on its own machine (`nvidia-smi`, then RAPL, then `hwmon`) for every run that counted as local. "Local" is a statement about the route to the model: it covers `--local`, any recipe that names GPUs, and loopback, LAN and Tailscale addresses. It does not say that the model runs on the machine whose sensors are read.

112 published runs name a discrete NVIDIA GPU but recorded the client's integrated AMD GPU, at a median of 13.6 Wh per scene. The 15 published runs that metered the real card with `--power-cmd` have a median of 70.2 Wh. The models differ, so the ratio is not a correction factor, but the first number measures the wrong chip.

The other two sensors had the same fault. A client with its own NVIDIA card would have recorded that card, and all of its cards summed. A client with readable RAPL would have recorded CPU package power for a GPU run.

## 2. Decision

A sensor is read automatically only when the run names its inference hardware (the recipe's `hardware_gpus`) and that name matches the sensor's own device. Otherwise the run has no energy, and the operator is told why and how to fix it, before the agent starts and again when it ends. The first matching row applies:

| # | Situation | Energy recorded |
| --- | --- | --- |
| 1 | `--power-cmd` (or `REALISM_BENCH_POWER_CMD`) | That command |
| 2 | `--watts` | That figure |
| 3 | The run does not count as local | None, no message |
| 4 | Nothing names the hardware, or the name has no model number | None |
| 5 | The harness configuration shows the endpoint on another machine | None, even if the card model matches |
| 6 | Every named NVIDIA card is here, in the named quantity, and reports power | `nvidia-smi`, those cards only |
| 7 | Named cards are here in a different quantity, or one reports no power | None |
| 8 | The name is this machine's CPU, or the integrated GPU its CPU model string states | RAPL, else `hwmon` for the integrated GPU |
| 9 | Anything else: the name is proof of a mismatch | None |

- **A loopback URL proves nothing,** because a remote GPU can sit behind an SSH tunnel. An endpoint can only rule a sensor out (row 5). `--local` does not select a sensor either.
- **Unnamed hardware is unmeasured (row 4).** The two possible mistakes are not equal. A missing reading is visible, costs points and is fixed with one flag. A wrong reading looks like a measurement, earns points and cannot be repaired later. An NVIDIA card in the client is not a hint either: it is the same guess that caused the fault. For the same reason `hardware.gpu`, which the runner detects on the client, is not used as the name.
- **Names must match on the variant.** Vendor, memory type and "Workstation Edition" are ignored. Ti, Max-Q, Laptop, Server and a different stated memory size are different cards.
- **Parallel suites:** the parent process decides once for all scenes. When it refuses, the scenes do not sample on their own.

## 3. Consequences for Cost Efficiency

Section 3.5 of the scoring contract already covers a missing reading, so no scoring change is needed:

- A local run with no energy and no bill has `cost_basis = "missing"` and `E = 0`. It is not imputed, and it does not become a zero cost or an `electricity` cost. The runner writes `cost_source = "electricity"` only from a positive reading, and server averages skip missing costs.
- `E = 0` is a real loss, up to 800 points per scene. A configuration also needs a verified cost on all five scenes to be eligible for awards. Operators who run a remote rig should pass `--power-cmd`.
- **This change affects new runs only.** Scores are derived from stored readings, so published runs keep their current points until their data is corrected. That is a separate decision.

## 4. Known limits

1. **Same card model on both ends of a tunnel.** If the client has the same model and number of cards as the remote rig, and the endpoint is loopback or unknown, the client's cards are read. Nothing the runner sees tells the two apart.
2. **Attaching a recipe later.** `submit --recipe` and the recipe patch endpoint can change the named hardware after a run, and do not check an existing reading against the new name.
3. **Discrete AMD and Intel GPUs and macOS** are always unmeasured, because the runner has no sensor there that names its device.
4. **Shared load.** A matching sensor measures the whole device, including other work on it. Suites launched in separate terminal panes sample separately, so each scene counts the shared card in full. `--parallel` meters once and splits the total.
5. **Long RAPL runs.** The counter can wrap more than once in a long run, and only one wrap is corrected, so the result can be too low. This is older behaviour.
6. **The reason is not stored.** The schema has no field for it, so only the operator sees why a run is unmeasured.
7. **The website's optional hourly hardware estimate** adds nothing for missing electricity, so it reads slightly low for unmeasured local rows. It is marked "est." and does not affect scores.
