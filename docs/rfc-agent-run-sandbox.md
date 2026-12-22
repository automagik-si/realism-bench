# RFC: Sandbox the agent during `realism-bench run`

Status: implemented on Linux by the pull request that adds this file. Items marked **owner decision** are proposals only.

## Problem

`realism-bench run` starts a coding-agent CLI that can run any shell command as the user. Before this change it inherited the full environment, the real home directory and the network, so an agent could read:

- `~/.realism-bench`: finished sibling runs, other runs in `.staging`, judge reports, and `config.json` with the cloud submit token;
- the judge rubrics, in a checkout's `tasks/` folder and embedded in the `realism-bench` binary itself;
- its run ID, from which the "hidden" evaluation seed was derived with a public formula.

The block on `submit` and `judge` inside a run only looks at environment variables, which the agent can unset.

The agent also inherited the operator's personal harness setup. In real runs labelled with one Claude model, every subagent ran on a different one, because the lead picked personal agent definitions that pin `model:`. Such a result does not measure the model on its label.

## Threat model

The adversary is the benchmarked agent: a process running as the user that looks around for an advantage, on purpose or by accident. It may run any program, write any file it is allowed to write and use the network.

Out of scope: kernel or bubblewrap exploits, a user who cheats on their own machine (they can edit `eval.json`), and agents that attack other machines. This is a wrapper around one process launch, not a container platform.

## Design

The harness command is wrapped in [bubblewrap](https://github.com/containers/bubblewrap) (`internal/sandbox`). Mounts are applied in this order, so later entries win:

1. `/` read-only; new `/proc`, `/dev`, PID and IPC namespaces; GPU nodes (`/dev/dri`, `/dev/nvidia*`, `/dev/kfd`, `/dev/dxg`) passed through.
2. Private `/tmp`, `/var/tmp` and `/run`. Only DNS and driver paths under `/run` come back, so the user's D-Bus, systemd, tmux and container-engine sockets are gone. Those sockets would otherwise start processes outside the sandbox.
3. An empty, private, disk-backed home directory (under `<store>/.sandbox/`, removed after the run). This is an allowlist: a checkout, an SSH key or another harness's logs anywhere under the home directory are hidden without having to be known.
4. Read-only: `PATH` directories under the home directory, and what the harness, node, npm, bun, git, python3, ffmpeg and Chrome need: the program's `bin` directory with the `lib`, `lib64` and `libexec` beside it, its `node_modules`, or just the file. A whole tool home such as `~/.cargo` or `~/go` is never mounted, because it also holds credentials and downloaded sources.
5. Writable: the harness's own state and login directory (table below), and any `--sandbox-bind`.
6. Masks over anything the steps above left visible: the run store, the `tasks/` checkout in use, old session logs, harness daemon sockets, and every other `realism-bench` binary found.
7. Writable: this run's `workspace/`, at its usual path. Its parent run directory is not mounted.

Mounts and masks use real paths. A symlink on the way, such as a state directory or settings file kept in a dotfiles checkout, is recreated as a symlink, so the masks hold through it too.

The sandbox shares the network namespace. The model API, `npm ci` and the loopback server used by `shot` and `check` need it.

### Per harness: login and logs

| Harness | Writable state | Empty during the run, then merged back | Old transcripts and daemons hidden |
|---|---|---|---|
| claude | `~/.claude` (and `CLAUDE_CONFIG_DIR`); a private copy of `~/.claude.json`, and a reduced one of `$CLAUDE_CONFIG_DIR/.claude.json` | `projects/` (also holds auto-memory) | prompt and file history, pasted text, tasks, daemon |
| codex | `~/.codex` (and `CODEX_HOME`) | `sessions/` | history, archives, logs, SQLite state, app-server sockets |
| agy, gemini | `~/.gemini`, `~/.config/antigravity` | `antigravity*/brain/` | conversations, history, logs, daemon |
| alex | `~/.alex`, `~/.alex-harness`, `~/.config/alex` (and `ALEX_HOME`) | `sessions/`, `ALEX_SESSIONS_DIR` | daemon, live-preview and trajectory state |
| omp | `~/.omp` | `agent/sessions/` of the profile in use | other profiles' sessions, history, logs |
| qwen | `~/.qwen`, `QWEN_HOME`, the resolved runtime directory | `projects/` | temporary, debug and history files |
| dsh | `~/.dsh`, `~/.dsh-tui` (and `DSH_HOME`) | `sessions/` | attachments |
| custom | that of any known harness named in `--cmd` | as above | as above |
| manual | **not sandboxed**: realism-bench does not launch the agent, and a warning says so | | |

The state directory is shared, not copied, because harnesses rotate login tokens: a refresh written to a copy would log the user out.

**Session logs.** Old logs of the same harness matter: they hold the source of earlier runs, and if the harness was also used as judge they hold the rubric. The agent therefore sees an empty log directory. New logs are copied into the real directory as soon as the agent exits, before telemetry reads them. Existing files are never overwritten and symlinks are ignored. If realism-bench is killed mid-run the logs stay in `<store>/.sandbox/`.

### Per harness: personal configuration

A run should measure the harness and the model, not the operator's setup. Personal agents, skills, plugins, hooks, commands, MCP servers, global instruction files and rules are replaced by empty files or directories. Shared locations such as `~/.agents` are hidden with the rest of the home directory. Where the harness has its own switch that does not break older versions, it is set as well.

| Harness | Own switch used | Settings file that mixes login and preferences |
|---|---|---|
| claude | `CLAUDE_CODE_SAFE_MODE=1` | `settings.json` keeps `env` and the login helpers. `model`, hooks, permissions and the rest are dropped. `~/.claude.json` loses MCP servers and project history. |
| codex | none that covers both `exec` and the TUI | `config.toml` keeps the endpoint and login keys and `[model_providers.*]`. |
| agy, gemini | none | `~/.gemini/settings.json` keeps only the login type; the agy settings are emptied. |
| alex | none that leaves project files alone | `config.json` loses the default model, effort, harness, profile, roles and MCP servers. |
| omp | none that leaves project files alone | the default profile's `config.yml` (model roles) is emptied; `models.yml` stays, as it defines endpoints. |
| qwen | `QWEN_CODE_SAFE_MODE=1` | `settings.json` keeps providers, login, `env`, model and runtime directory. |

`ANTHROPIC_MODEL`, `ANTHROPIC_SMALL_FAST_MODEL`, `CLAUDE_CODE_SUBAGENT_MODEL`, `PI_*_MODEL` and the alex skill and task directories are also dropped, from the environment and from the `env` block of a settings file. A settings file that cannot be parsed stops the run. For codex this is strict: only plain table headers and single-line values are accepted, because no TOML parser is among the dependencies and a misread table could carry personal settings through. A multi-line string or array has to be rewritten first.

Not isolated:

- **Model aliases.** `ANTHROPIC_DEFAULT_*_MODEL` stays, because gateways need it to route `opus` or `haiku`.
- **A lead model's own choice.** Harnesses let the lead name a model per subagent. No configuration is involved, so a sandbox cannot prevent it.
- **Named profiles.** `--profile` for omp and dsh is part of what is being benchmarked, so that profile's own settings stay, including model roles.
- **Safe mode is broad.** It also ignores agents, skills and instruction files the agent writes into its own workspace. claude and qwen lose that ability; the other harnesses keep it.
- **Login helpers** in the home directory (`apiKeyHelper`) need `--sandbox-bind`.
- **Machine-wide policy** such as `/etc/claude-code` still applies, and so do settings an account applies on the server.
- **Backups and unknown files** in the state directory stay readable, though harnesses do not load them.

**Detecting mixed models (owner decision).** The session logs that telemetry already parses name the model of every message, for the lead and its subagents. An optional `models_served` map (model to output tokens) in the usage block would show when a run was partly another model's work, and could flag it on the leaderboard. It is cheap, but it changes telemetry and the schema, so it is not added here.

Everything else the agent writes under its home directory or `/tmp` is discarded.

A harness that needs something else (a wrapper script, an MCP server, a hook that lives elsewhere in the home directory) reports it as missing. Add it with `--sandbox-bind ~/path` (read-only) or `~/path:rw`, comma-separated, or with `REALISM_BENCH_SANDBOX_BIND`. A bind never brings back anything the sandbox hides on purpose: the run store, the `tasks/` checkout in use, old session logs and personal configuration. Limits:

- Binding a path inside a hidden harness directory, such as `~/.claude/agents/a.md`, is refused. There is no way to expose one file of it.
- Binding a directory that contains such a path works, and that part of it stays empty.
- If a hidden directory holds symlinks into a directory you bind, their targets are readable there, although the harness does not load them.

## Decisions

### Default: on, and no silent fallback

`--sandbox auto|on|off`, or `REALISM_BENCH_SANDBOX`.

| | bwrap works | bwrap missing or blocked | macOS and others |
|---|---|---|---|
| `auto` (default) | sandboxed | **refuses to start**, says why and how to opt out | runs unsandboxed with a warning |
| `on` | sandboxed | refuses | refuses |
| `off` | unsandboxed, with a warning | same | same |

On Linux the fix is one package install, so refusing is cheap and a mixed leaderboard is not. On macOS there is no bubblewrap, and refusing would lock out every Mac user, so `auto` warns on every run instead. A macOS equivalent (`sandbox-exec`) is not attempted here.

The check launches bwrap rather than looking for the file, because some distributions install it but block unprivileged user namespaces. The full mount plan is also tried with `true` before the agent starts, so a sandbox failure is never recorded as an agent failure.

### Rubrics

`shot` and `check` run agent-controlled build scripts, so running them outside the sandbox on the agent's behalf would be an escape. They run inside, with a copy of the CLI made for the run in which every embedded rubric and checklist question is overwritten with spaces. Neither command uses them. If a rubric cannot be found in the binary to blank (for example because the binary was compressed), the run stops instead of exposing it.

A build without rubrics was rejected: it is a second artifact to publish and keep in step.

### Evaluation seed

The evaluator now draws a random seed when it first evaluates a run, which is after the agent has exited.

- `eval.json` already has `eval_seed`; it is written as before. No schema field, scoring rule, threshold or protocol version changes, and nothing in the server recomputes the seed.
- Re-evaluating a run reuses the seed recorded in its `eval.json`, so old runs keep the seed they were scored with. An `eval.json` with no recorded seed uses the old formula.
- Lost property: the seed can no longer be recomputed from the run ID, so someone who deletes `eval.json` gets a new one. This gives a cheating user nothing they lacked, because `eval.json` is not signed.
- `check` keeps its fixed local seed.

### Environment

In every mode the agent's environment loses `REALISM_VLLM_METRICS` and all `REALISM_BENCH_*` and `LMARK_*` variables, which can hold submit tokens and OAuth secrets, except the Chrome selection ones and those the runner sets. Any variable whose value contains the configured cloud token is dropped too. Other variables stay, because harnesses log in with them.

### Recording that a run was sandboxed (**owner decision**)

`meta.json` has no suitable field, so nothing is recorded; the mode is only printed. Proposal: an optional `sandbox` string in `RunMeta`, `"bwrap"` or `"none"`, absent for older runs, shown on the run page and usable as a leaderboard filter. It would be self-reported, like the rest of `meta.json`.

## What an agent can still read

- **The rubrics, from the internet.** This repository and its npm package are public and the agent has network access. The sandbox removes the local copies only. Closing this needs rubrics that are not published, or an egress filter (**owner decision**).
- Services on the machine's loopback interface and abstract Unix sockets, because the network is shared. A running `realism-bench view` or `serve` shows other runs, so do not leave one up during a run. An X11 server that accepts local clients is reachable as well.
- Its harness's login token. The state directory is writable, so an agent could leave a file there that affects a later session outside the sandbox. Existing settings, hooks and instruction files are masked and cannot be changed, but one that did not exist before can be created.
- Harness state this RFC does not list. Session formats change between versions, and an unlisted cache may hold old transcripts.
- World-readable files outside the home directory. A second checkout in, say, `/opt` is not detected; only the `tasks/` directory in use is masked.
- Environment variables other than those removed above.
- The run ID, which is part of the workspace path. It no longer reveals the seed.

`judge` also launches an agent and is not sandboxed; it needs the rubric and the run.
