// Stands in for npm on this machine, so that `npm install` can be tried before anything is published: npm then
// chooses, downloads and checks the packages itself.
// usage: node scripts/npm-stand-in.js <folder with the .tgz files> <file for its address>
//
// It adds the packages of the folder to what npm has, as the latest version. All else comes from npm.
"use strict";

const { createHash } = require("crypto");
const { execFileSync } = require("child_process");
const fs = require("fs");
const http = require("http");
const path = require("path");

const NPM = "https://registry.npmjs.org";
const [folder, addressFile] = process.argv.slice(2);
const files = fs.readdirSync(folder).filter((file) => file.endsWith(".tgz"));
const own = new Map(
  files.map((file) => {
    const full = path.join(folder, file);
    const manifest = JSON.parse(execFileSync("tar", ["-xOzf", full, "package/package.json"], { encoding: "utf8" }));
    return [manifest.name, { file, manifest, content: fs.readFileSync(full) }];
  })
);
const hash = (kind, content, as) => createHash(kind).update(content).digest(as);

const server = http.createServer(async (request, response) => {
  const name = request.url.slice(1).split("?")[0];
  const here = `http://${request.headers.host}`;
  if (name.startsWith("own/")) {
    const found = [...own.values()].find(({ file }) => file === name.slice(4));
    response.writeHead(found ? 200 : 404).end(found?.content);
    return;
  }
  if (!own.has(name)) {
    response.writeHead(302, { location: NPM + request.url }).end();
    return;
  }
  try {
    const answer = await fetch(`${NPM}/${name}`);
    if (!answer.ok) throw new Error(`npm answers ${answer.status} for ${name}`);
    const known = await answer.json();
    const { file, manifest, content } = own.get(name);
    const dist = { tarball: `${here}/own/${file}`, shasum: hash("sha1", content, "hex"), integrity: `sha512-${hash("sha512", content, "base64")}` };
    known.versions[manifest.version] = { ...manifest, _id: `${name}@${manifest.version}`, dist };
    known["dist-tags"].latest = manifest.version;
    known.time = { ...known.time, [manifest.version]: new Date(0).toISOString() };
    response.writeHead(200, { "content-type": "application/json" }).end(JSON.stringify(known));
  } catch (error) {
    console.error(error.message);
    response.writeHead(502).end();
  }
});
server.listen(0, "127.0.0.1", () => fs.writeFileSync(addressFile, `http://127.0.0.1:${server.address().port}\n`));
