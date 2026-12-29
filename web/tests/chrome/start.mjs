// Starts the Chrome of the checks in this folder.
import { spawn } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

/**
 * Chrome leaves its temporary folders behind, so they go into the profile folder, which the caller removes.
 * (On a Mac it does not ask TMPDIR.) If that path is too long for its lock socket, it gets the relative one,
 * as in internal/eval/chrome.go.
 */
export function startChrome(name, flags) {
  const bin = process.env.CHROME ?? "google-chrome";
  const profile = mkdtempSync(join(resolve(tmpdir()), `${name}-chrome-`));
  const long = Buffer.byteLength(`${profile}/org.chromium.Chromium.XXXXXX/SingletonSocket`) > 103;
  const chrome = spawn(bin.includes("/") ? resolve(bin) : bin, [`--user-data-dir=${profile}`, ...flags], {
    cwd: long ? profile : undefined,
    env: { ...process.env, TMPDIR: long ? "." : profile },
    stdio: ["ignore", "ignore", "pipe"],
  });
  chrome.on("error", (e) => {
    rmSync(profile, { recursive: true, force: true });
    throw e;
  });
  return { chrome, profile };
}
