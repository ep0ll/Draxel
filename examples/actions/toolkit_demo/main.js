const fs = require('fs');
const path = require('path');
const cache = require('@actions/cache');
const { DefaultArtifactClient } = require('@actions/artifact');

(async () => {
  const mode = process.env['INPUT_MODE'] || 'producer';
  const client = new DefaultArtifactClient();

  if (process.env.STATE_pre_token !== 'draxel-pre-state-ok') {
    throw new Error('Expected STATE_pre_token from pre phase, got: ' + process.env.STATE_pre_token);
  }
  console.log('toolkit-state: STATE_pre_token=' + process.env.STATE_pre_token);

  if (!cache.isFeatureAvailable()) {
    throw new Error('Expected @actions/cache to be available in BuildKit');
  }

  if (mode === 'producer') {
    const cacheDir = path.join(process.env.GITHUB_WORKSPACE, '.tk-cache');
    fs.mkdirSync(cacheDir, { recursive: true });
    fs.writeFileSync(path.join(cacheDir, 'item.txt'), 'cached-by-buildkit\n');
    await cache.saveCache([cacheDir], 'tk-key-v1-abc');

    // Verify restoreKeys prefix matching after clearing directory.
    fs.rmSync(cacheDir, { recursive: true, force: true });
    const restoredKey = await cache.restoreCache([cacheDir], 'tk-key-v1-miss', ['tk-key-v1-']);
    const restored = fs.readFileSync(path.join(cacheDir, 'item.txt'), 'utf8').trim();
    console.log('toolkit-cache: restoredKey=' + restoredKey + ' content=' + restored);
    if (restoredKey !== 'tk-key-v1-abc' || restored !== 'cached-by-buildkit') {
      throw new Error('Cache restore mismatch');
    }

    const artFile = path.join(process.env.GITHUB_WORKSPACE, 'toolkit-out.txt');
    fs.writeFileSync(artFile, 'artifact-from-toolkit-js\n');
    const up = await client.uploadArtifact('tk-bundle', [artFile], process.env.GITHUB_WORKSPACE);
    console.log('toolkit-artifact-upload: size=' + up.size + ' digest=' + up.digest);
    fs.appendFileSync(process.env.GITHUB_OUTPUT, 'digest=' + up.digest + '\n');
  } else {
    const list = await client.listArtifacts();
    console.log('toolkit-artifact-list: count=' + list.artifacts.length);
    const { artifact } = await client.getArtifact('tk-bundle');
    const outDir = path.join(process.env.GITHUB_WORKSPACE, 'downloaded-tk');
    const dl = await client.downloadArtifact(artifact.id, { path: outDir, expectedHash: process.env['INPUT_EXPECTED-DIGEST'] || process.env['INPUT_EXPECTED_DIGEST'] });
    const content = fs.readFileSync(path.join(dl.downloadPath, 'toolkit-out.txt'), 'utf8').trim();
    console.log('toolkit-artifact-download: digestMismatch=' + dl.digestMismatch + ' content=' + content);
    if (dl.digestMismatch || content !== 'artifact-from-toolkit-js') {
      throw new Error('Artifact download verification failed');
    }
  }
})().catch(err => {
  console.error(err);
  process.exit(1);
});
