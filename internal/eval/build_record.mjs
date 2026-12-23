// Runs `vite build` in the current folder, as the command does, and writes down what Vite put into the bundle.
// node build_record.mjs <file for the record>
import fs from 'node:fs';
import { createRequire, syncBuiltinESMExports } from 'node:module';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const modules = {}; // the importers of every module, by its id
const files = new Set(); // what Vite reads itself: styles that a style imports, and assets
const publicDirs = new Set();
const plugins = new Set(); // that the scene brings along
let bundling = false;

// Vite reads such a file only with these. A small asset ends as text in a module, so no hook sees it.
for (const [from, name] of [[fs, 'readFile'], [fs.promises, 'readFile'], [fs, 'readFileSync']]) {
  const read = from[name];
  from[name] = function (path, ...rest) {
    if (bundling && (typeof path === 'string' || path instanceof URL) && !looksUp(new Error().stack)) {
      files.add(path instanceof URL ? fileURLToPath(path) : path);
    }
    return read.call(this, path, ...rest);
  };
}
syncBuiltinESMExports();

// The reads that put nothing into the bundle: Node loads the code of Vite, and Vite looks for the settings of
// packages and of PostCSS. The reader decides, not the name of the file, because an asset can have any name.
const lookups = new Set(['loadPackageData', 'hasWorkspacePackageJSON', 'hasWorkspaceDenoJSON', 'search']);
function looksUp(stack) {
  const [, reader, place] = /^\s*at (?:async )?(\S+) (?:\[as \S+\] )?\((.*)\)$/.exec(stack.split('\n')[2]) ?? [];
  return !!place && (place.startsWith('node:internal/modules/') || lookups.has(reader.split('.').pop()));
}

async function flatten(list) {
  while (list.some((p) => Array.isArray(p) || p?.then)) list = (await Promise.all(list)).flat();
  return list;
}

const recorder = () => ({
  name: 'realism-bench',
  enforce: 'pre',
  async config(settings) {
    const builds = [settings, ...Object.values(settings.environments ?? {})].map((s) => s?.build);
    const options = [...builds, settings.worker].flatMap((b) => [b?.rolldownOptions, b?.rollupOptions]);
    const outputs = options.flatMap((o) => o?.output);
    const own = [settings.plugins, settings.worker?.plugins?.(), ...[...options, ...outputs].map((o) => o?.plugins)];
    for (const p of await flatten(own)) if (p && p.name !== 'realism-bench') plugins.add(String(p.name));
  },
  configResolved(config) {
    if (config.publicDir) publicDirs.add(config.publicDir);
  },
  buildStart() {
    bundling = true;
  },
  generateBundle() {
    for (const id of this.getModuleIds()) {
      const { importers = [], dynamicImporters = [] } = this.getModuleInfo(id) ?? {};
      modules[id] = [...new Set([...(modules[id] ?? []), ...importers, ...dynamicImporters])];
    }
  },
});

try {
  const { createBuilder } = await import(pathToFileURL(createRequire(join(process.cwd(), 'package.json')).resolve('vite')));
  const builder = await createBuilder({ plugins: [recorder()], worker: { plugins: () => [recorder()] } }, null);
  await builder.buildApp();
} catch (err) {
  console.error('error during build:\n' + (err?.message ?? err));
  process.exit(1);
}
bundling = false;
try {
  const record = { modules, files: [...files], public_dirs: [...publicDirs], plugins: [...plugins] };
  fs.writeFileSync(process.argv[2], JSON.stringify(record));
} catch (err) {
  console.error('the record could not be written: ' + err.message); // the build itself did not fail
}
