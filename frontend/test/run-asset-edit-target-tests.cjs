const {mkdtempSync, rmSync, writeFileSync} = require('fs');
const {tmpdir} = require('os');
const {join} = require('path');
const {spawnSync} = require('child_process');

const outDir = mkdtempSync(join(tmpdir(), 'atelier-asset-edit-target-'));

try {
  writeFileSync(join(outDir, 'package.json'), '{"type":"commonjs"}\n');
  const tsc = require.resolve('typescript/bin/tsc');
  const compile = spawnSync(process.execPath, [
    tsc,
    '--target', 'ES2020',
    '--module', 'CommonJS',
    '--moduleResolution', 'Node',
    '--strict',
    '--skipLibCheck',
    '--outDir', outDir,
    '--rootDir', '.',
    'src/mediaIntake.ts',
    'src/assets/assetEditTarget.ts',
    'test/assetEditTarget.assert.ts',
  ], {stdio: 'inherit'});
  if (compile.status !== 0) {
    throw new Error(`asset edit target compile failed with exit ${compile.status || 1}`);
  }

  require(join(outDir, 'test/assetEditTarget.assert.js'));
  console.log('asset edit target tests passed');
} finally {
  rmSync(outDir, {recursive: true, force: true});
}
