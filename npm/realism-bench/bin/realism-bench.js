#!/usr/bin/env node
"use strict";

const { spawn } = require("child_process");
const fs = require("fs");
const path = require("path");
const { version, engines } = require("../package.json");

// Older versions of Node cannot build the scenes, and a failed build would count as a failed run.
const [major, minor] = process.versions.node.split(".").map(Number);
if (!(major > 22 || (major === 22 && minor >= 12) || (major === 20 && minor >= 19))) {
  console.error(`realism-bench: this is Node ${process.versions.node}, but the scenes need Node ${engines.node}.`);
  process.exit(1);
}

const PLATFORM_PACKAGES = {
  "linux-x64": "realism-bench-linux-x64",
  "linux-arm64": "realism-bench-linux-arm64",
  "darwin-arm64": "realism-bench-darwin-arm64",
  "darwin-x64": "realism-bench-darwin-x64",
};

function resolveBinary() {
  if (process.env.REALISM_BENCH_BINARY_PATH) {
    return process.env.REALISM_BENCH_BINARY_PATH;
  }

  const key = `${process.platform}-${process.arch}`;
  const pkg = PLATFORM_PACKAGES[key];
  if (!pkg) {
    console.error(
      `realism-bench: unsupported platform ${key}.\n` +
        `Supported platforms: ${Object.keys(PLATFORM_PACKAGES).join(", ")}.\n` +
        `You can still build from source with Go: go build -o bin/realism-bench ./cmd/realism-bench`
    );
    process.exit(1);
  }

  // With --include=dev: in a project that has this package for development, npm would otherwise remove it
  // under NODE_ENV=production, and a script of the project could then start an older version from elsewhere.
  // With the path of this file: the command realism-bench belongs to one copy of a project, maybe to another.
  const again =
    `npm install --include=dev --include=optional --save-exact realism-bench@${version}\n` +
    `Then look at the version, and always start it like this: node "${__filename}" --version\n` +
    `Or install it away from every project, also if you used npx:\n` +
    `npm install --include=optional --prefix ~/realism-bench-${version} realism-bench@${version}\n` +
    `~/realism-bench-${version}/node_modules/.bin/realism-bench --version`;
  let manifest;
  try {
    manifest = require.resolve(`${pkg}/package.json`);
  } catch (err) {
    console.error(
      `realism-bench: the package "${pkg}" with the program for ${key} is not installed.\n` +
        `Install again with optional packages: ${again}\n` +
        `Details: ${err.message}`
    );
    process.exit(1);
  }

  // npm can leave the program of another version in place, for example one that has no sandbox, and there
  // can be several copies. So the version and the program come from this one folder.
  const folder = path.dirname(manifest);
  const found = JSON.parse(fs.readFileSync(manifest, "utf8")).version;
  if (found !== version) {
    console.error(
      `realism-bench: this is version ${version}, but its program in ${folder} is version ${found}.\n` +
        `Nothing was started. Install again: ${again}`
    );
    process.exit(1);
  }
  const program = path.join(folder, "bin", "realism-bench");
  if (!fs.existsSync(program)) {
    console.error(
      `realism-bench: the program is missing in ${folder}.\n` +
        `Nothing was started. Remove that folder and install again: ${again}`
    );
    process.exit(1);
  }
  return program;
}

const binPath = resolveBinary();
const env = { ...process.env };

if (!env.REALISM_BENCH_TASKS_DIR) {
  const bundledTasks = path.join(__dirname, "..", "tasks");
  if (fs.existsSync(bundledTasks)) {
    env.REALISM_BENCH_TASKS_DIR = bundledTasks;
  }
}

// The program uses npm only to build scenes, and they need their development packages (Vite) and its optional
// ones. Without them a scene does not build, which would count as a failed run. This value takes the place of
// the one in your npm settings, so it names every kind and leaves out nothing that you include. The agent's own npm commands get it too.
for (const name of Object.keys(env)) {
  if (name.toLowerCase() === "npm_config_include") delete env[name];
}
env.npm_config_include = "prod\n\ndev\n\noptional\n\npeer";

const child = spawn(binPath, process.argv.slice(2), {
  stdio: "inherit",
  env,
});

process.on("SIGINT", () => {});
process.on("SIGTERM", () => {
  if (!child.killed) {
    child.kill("SIGTERM");
  }
});

child.on("error", (err) => {
  console.error(`realism-bench: failed to launch ${binPath}: ${err.message}`);
  process.exit(1);
});

child.on("exit", (code, signal) => {
  if (signal) {
    const sigNum = { SIGHUP: 1, SIGINT: 2, SIGQUIT: 3, SIGTERM: 15 }[signal] || 1;
    process.exit(128 + sigNum);
  }
  process.exit(code ?? 0);
});
