# Coming from Version 2.0.0

What you will notice in 2.6.0. Your runs, their scenes and the five tasks are the same.

## Linux: the agent runs in a sandbox

2.0.0 started the agent with your full access. Now `realism-bench run` uses [bubblewrap](https://github.com/containers/bubblewrap) and **stops if it does not work**.

| The agent could | Now |
| --- | --- |
| read your home folder: SSH keys, `~/.gitconfig`, other projects | hidden, except programs on your `PATH` and the login and state folder of its harness |
| use your ssh agent, D-Bus session and the files in `/tmp` | hidden |
| read your other runs and your submit token | hidden |
| use your personal agents, skills, hooks and MCP servers | switched off. Claude Code and Qwen also ignore those that the agent writes into its own folder |
| leave files in your home folder | thrown away after the run, except in the state folder of its harness |

**Still open:** the internet, services on your machine such as a local model server, and an X11 server that accepts local programs. `--harness manual` is never sandboxed. More in the [design](rfc-agent-run-sandbox.md#what-an-agent-can-still-read).

**If something is missing:** `--sandbox-bind ~/path` shows the agent one path, `~/path:rw` lets it write there. `--sandbox=off` runs without the sandbox.

### Install bubblewrap

`sudo apt install bubblewrap` is enough on Ubuntu 26.04. Ubuntu 24.04 blocks it until you also load its own profile for it:

```bash
sudo apt install bubblewrap apparmor-profiles
sudo install -m 644 /usr/share/apparmor/extra-profiles/bwrap-userns-restrict /etc/apparmor.d/
sudo apparmor_parser -r /etc/apparmor.d/bwrap-userns-restrict
```

## macOS: no sandbox

The agent still has your full access, and `run` warns about it each time.

## On every system

- **Environment:** the agent no longer gets variables that start with `REALISM_BENCH_` or `LMARK_` (except those that choose Chrome), nor any that holds your submit token. In the sandbox it also loses those that choose a personal model, such as `ANTHROPIC_MODEL`.
- **During a run** the agent can only use `realism-bench shot` and `check`.
- **Upload:** a run that fails its checks is no longer uploaded automatically. `submit` refuses model names that look like a path, a host or a login, and also uploads small copies of the film.
- **Energy with `--local`:** measured by itself only if the recipe names exactly the NVIDIA cards of this machine. Otherwise use `--power-cmd` or `--watts`.
- **Evaluating an old run again** replaces its pictures and films. With `--no-video` its film is removed. Copy the run first if you want to keep them.
- **`judge`** has a default judge now, `gemini-4-neon-medium` through `agy`.
- **Scores of Suite 2.0** use scoring v2.3, so they differ from those of 2.0.0. `?scoring=v2.2` gives the v2.2 scores.
- **`serve`** shows and accepts only runs that passed, and failed ones that were published with `submit --failure`. `view` still shows all of yours.

## Going back

`npx realism-bench@2.0.0`. It can list runs that 2.6.0 made, but it does not know reports of several judges.
