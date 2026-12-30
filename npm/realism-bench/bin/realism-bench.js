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

  try {
    // npm can leave the program of another version in place, for example one that has no sandbox.
    const found = require(`${pkg}/package.json`).version;
    if (found !== version) {
      console.error(
        `realism-bench: this is version ${version}, but its program "${pkg}" is version ${found}.\n` +
          `Nothing was started. Install both again: npm install --include=optional realism-bench@${version} ${pkg}@${version}`
      );
      process.exit(1);
    }
    return require.resolve(`${pkg}/bin/realism-bench`);
  } catch (err) {
    console.error(
      `realism-bench: could not locate native binary package "${pkg}" for ${key}.\n` +
        `If you installed with --no-optional, reinstall with optional dependencies enabled.\n` +
        `Details: ${err.message}`
    );
    process.exit(1);
  }
}

const binPath = resolveBinary();
const env = { ...process.env };

if (!env.REALISM_BENCH_TASKS_DIR) {
  const bundledTasks = path.join(__dirname, "..", "tasks");
  if (fs.existsSync(bundledTasks)) {
    env.REALISM_BENCH_TASKS_DIR = bundledTasks;
  }
}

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
