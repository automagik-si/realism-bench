// Checks a folder with the five npm packages before any of them is published, and prints their version.
// usage: node scripts/check-npm-tarballs.js <folder with the .tgz files and their SHA256SUMS>
//
// SHA256SUMS must name exactly the five files, each once, with the right sum. In each package, the name, the
// version and the pinned programs must be the expected ones.
"use strict";

const { createHash } = require("crypto");
const { execFileSync } = require("child_process");
const fs = require("fs");
const path = require("path");

const MAIN = "realism-bench";
const PROGRAMS = ["linux-x64", "linux-arm64", "darwin-arm64", "darwin-x64"].map((platform) => `${MAIN}-${platform}`);

const folder = process.argv[2];
const stop = (why) => {
  console.error(`${why}\nNothing was published.`);
  process.exit(1);
};
const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);

const sums = new Map();
for (const line of fs.readFileSync(path.join(folder, "SHA256SUMS"), "utf8").split("\n").filter(Boolean)) {
  const [, sum, file] = /^([0-9a-f]{64})  (\S+)$/.exec(line) || stop(`SHA256SUMS has a line that is not a sum and a name: ${line}`);
  if (sums.has(file)) stop(`SHA256SUMS names ${file} twice`);
  sums.set(file, sum);
}

const mains = [...sums.keys()].filter((file) => /^realism-bench-\d+\.\d+\.\d+\.tgz$/.test(file));
if (mains.length !== 1) stop(`SHA256SUMS must name one main package, it names ${mains.length}`);
const version = mains[0].slice(`${MAIN}-`.length, -".tgz".length);

const expected = [...PROGRAMS, MAIN].map((name) => `${name}-${version}.tgz`).sort();
const listed = [...sums.keys()].sort();
if (!same(listed, expected)) stop(`SHA256SUMS must name ${expected.join(", ")}, it names ${listed.join(", ")}`);
const present = fs.readdirSync(folder).filter((file) => file.endsWith(".tgz")).sort();
if (!same(present, expected)) stop(`the folder must hold the same five packages, it holds ${present.join(", ")}`);

for (const name of [...PROGRAMS, MAIN]) {
  const file = path.join(folder, `${name}-${version}.tgz`);
  const sum = createHash("sha256").update(fs.readFileSync(file)).digest("hex");
  if (sum !== sums.get(path.basename(file))) stop(`${path.basename(file)} is not the file that SHA256SUMS names`);
  const inside = JSON.parse(execFileSync("tar", ["-xOzf", file, "package/package.json"], { encoding: "utf8" }));
  if (inside.name !== name || inside.version !== version) {
    stop(`${path.basename(file)} holds ${inside.name}@${inside.version}`);
  }
  if (name === MAIN) {
    const pins = Object.entries(inside.optionalDependencies || {}).sort();
    if (!same(pins, PROGRAMS.map((program) => [program, version]).sort())) {
      stop(`${MAIN}@${version} asks for other programs: ${JSON.stringify(inside.optionalDependencies)}`);
    }
  }
}
console.log(version);
