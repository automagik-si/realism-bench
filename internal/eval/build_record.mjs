// Runs `vite build` in the current folder, as the command does, and writes down what Vite put into the bundle.
// node build_record.mjs <file for the record>
import fs from 'node:fs';
import { createRequire, syncBuiltinESMExports } from 'node:module';
import { basename, join } from 'node:path';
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
    if (bundling && (typeof path === 'string' || path instanceof URL)) {
      const file = path instanceof URL ? fileURLToPath(path) : path;
      // Node loads the code of Vite with readFileSync, and Vite looks up the settings of packages with it.
      const ofVite = name === 'readFileSync' && (basename(file) === 'package.json' || new Error().stack.split('\n')[2]?.includes('node:internal/modules/'));
      if (!ofVite) files.add(file);
    }
    return read.call(this, path, ...rest);
  };
}
syncBuiltinESMExports();

const recorder = () => ({
  name: 'realism-bench',
  enforce: 'pre',
  config({ plugins: own, worker, build }) {
    const options = [build?.rolldownOptions, build?.rollupOptions, worker?.rolldownOptions, worker?.rollupOptions];
    for (const p of [own, worker?.plugins?.(), options.map((o) => o?.plugins)].flat(9)) {
      if (p && p.name !== 'realism-bench') plugins.add(String(p.name));
    }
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
  const record = { modules, files: [...files], public_dirs: [...publicDirs], plugins: [...plugins] };
  fs.writeFileSync(process.argv[2], JSON.stringify(record));
} catch (err) {
  console.error('error during build:\n' + (err?.message ?? err));
  process.exit(1);
}
