# Coming from Version 2.0.0

What you will notice in 2.6.0. Your runs, their scenes and the five tasks are the same.

Install it with `npm install realism-bench@2.6.0`, or start it with `npx realism-bench@2.6.0`, and look at `--version`. It needs **Node 20.19, 22.12 or newer**, as the scenes always did, and refuses to start with an older one. It also refuses if npm left the program of another version in place, or none, and tells you the command that repairs it. Do not name the program packages, such as `realism-bench-linux-x64`, in your project: npm chooses the right one for each system.

The npm packages now name the license of the project, **Apache 2.0**. Those of 2.0.0 said MIT.

## Linux: the agent runs in a sandbox

2.0.0 started the agent with your full access. Now `realism-bench run` uses [bubblewrap](https://github.com/containers/bubblewrap) and **stops if it does not work**.

| The agent could | Now |
| --- | --- |
| read your home folder: SSH keys, `~/.gitconfig`, other projects | hidden, except the folders on your `PATH` with everything in them, the libraries of the tools there, and the login, settings and state that its harness needs |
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

- **Environment:** the agent no longer gets variables that start with `REALISM_BENCH_` or `LMARK_` (except those that choose Chrome), nor any with the submit token that `login` saved. In the sandbox it also loses those that choose a personal model, such as `ANTHROPIC_MODEL`.
- **During a run** the `realism-bench` command offers the agent only `shot` and `check`, help and the version. This keeps an agent from starting runs by mistake; it is not a lock.
- **Upload:** a run that fails its checks is no longer uploaded automatically. `submit` refuses model names that look like a path, a host or a login, and also uploads small copies of the film.
- **Energy with `--local`:** measured by itself only if the model runs on this machine and it has as many NVIDIA cards of each kind as the recipe names. Otherwise use `--power-cmd` or `--watts`.
- **Evaluating an old run again** replaces its result, pictures and films, **also if the evaluation fails**, for example because the scene does not build. With `--no-video` its film is removed. Copy the run first if you want to keep them.
- **`judge --headless`** has a default judge now, `gemini-4-neon-medium` through `agy`.
- **Scores of Suite 2.0** use scoring v2.3, so they differ from those of 2.0.0. `?scoring=v2.2` gives the v2.2 scores.
- **`serve`** shows and accepts only runs that passed, and failed ones that were published with `submit --failure`. `view` still shows all of yours.

## Going back

Once: `npx realism-bench@2.0.0`. In a project: `npm install --save-exact realism-bench@2.0.0`. Then look at `--version`, because 2.0.0 starts whatever program it finds. If it is not 2.0.0:

- Your project may name a program package itself, such as `realism-bench-linux-x64`. Remove it with `npm uninstall realism-bench-linux-x64` and install 2.0.0 again with `--include=optional`.
- `REALISM_BENCH_BINARY_PATH` may be set. It chooses the program in every version, also without a check: `unset` it.

The agent has your full access again, and films that 2.6.0 replaced do not come back. 2.0.0 can list runs that 2.6.0 made, but it does not know reports of several judges.
