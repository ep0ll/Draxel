package transpiler

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/moby/buildkit/client/llb"
)

const (
	// draxelToolkitCacheDir is mounted as a shared persistent BuildKit cache
	// directory for @actions/cache operations (zero external cache server).
	draxelToolkitCacheDir = "/.draxel/cache"

	// draxelToolCacheDir is mounted as a shared persistent BuildKit cache
	// directory for @actions/tool-cache (RUNNER_TOOL_CACHE).
	draxelToolCacheDir = "/.draxel/tool-cache"
)

// ToolkitCapabilities describes GitHub Actions Toolkit packages inferred
// from an action's metadata or JavaScript bundle.
type ToolkitCapabilities struct {
	UsesCore      bool
	UsesCache     bool
	UsesArtifact  bool
	UsesToolCache bool
}

// InferToolkitOps inspects an action's YAML metadata and optional JS entrypoint
// bytes to infer which @actions/toolkit operations it performs so Draxel can
// attach the corresponding BuildKit LLB mounts automatically.
func InferToolkitOps(spec *ActionSpec, scriptData []byte) ToolkitCapabilities {
	caps := ToolkitCapabilities{}
	if spec != nil && isNodeUsing(spec.Using) {
		caps.UsesCore = true
	}
	if len(scriptData) == 0 {
		return caps
	}
	src := string(scriptData)
	if strings.Contains(src, "@actions/core") || strings.Contains(src, "GITHUB_STATE") || strings.Contains(src, "GITHUB_OUTPUT") || strings.Contains(src, "GITHUB_STEP_SUMMARY") {
		caps.UsesCore = true
	}
	if strings.Contains(src, "@actions/cache") || strings.Contains(src, "ACTIONS_CACHE_URL") || strings.Contains(src, "_apis/artifactcache") || strings.Contains(src, "cacheTwirpClient") {
		caps.UsesCache = true
	}
	if strings.Contains(src, "@actions/artifact") || strings.Contains(src, "DefaultArtifactClient") || strings.Contains(src, "artifact-twirp-client") || strings.Contains(src, "ACTIONS_RESULTS_URL") {
		caps.UsesArtifact = true
	}
	if strings.Contains(src, "@actions/tool-cache") || strings.Contains(src, "RUNNER_TOOL_CACHE") {
		caps.UsesToolCache = true
	}
	return caps
}

func appendToolkitMounts(runOpts []llb.RunOption, jobID string, depStates map[string]llb.State) []llb.RunOption {
	cacheID := "draxel-toolkit-cache-" + hexDigestShort("cache:"+strings.Split(jobID, "[")[0])
	toolID := "draxel-tool-cache"
	runOpts = append(runOpts,
		llb.AddMount(draxelToolkitCacheDir, llb.Scratch(), llb.AsPersistentCacheDir(cacheID, llb.CacheMountShared)),
		llb.AddMount(draxelToolCacheDir, llb.Scratch(), llb.AsPersistentCacheDir(toolID, llb.CacheMountShared)),
	)
	if len(depStates) > 0 {
		runOpts = appendDepMounts(runOpts, depStates, nil)
	}
	return runOpts
}

func hexDigestShort(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}

// nodeToolkitShim wraps JS action execution inside BuildKit so @actions/core,
// @actions/cache, and @actions/artifact map directly onto BuildKit LLB mounts
// (persistent cache dirs, /tmp/draxel_artifacts, and /.draxel/needs/*) with
// zero external HTTP or Twirp servers.
const nodeToolkitShim = `const fs = require('fs');
const path = require('path');
const crypto = require('crypto');
const Module = require('module');

function ensureFile(f) {
  if (!f) return;
  if (!fs.existsSync(f)) {
    fs.mkdirSync(path.dirname(f), { recursive: true });
    fs.writeFileSync(f, '');
  }
}

for (const k of ['GITHUB_ENV', 'GITHUB_PATH', 'GITHUB_OUTPUT', 'GITHUB_STATE', 'GITHUB_STEP_SUMMARY']) {
  ensureFile(process.env[k]);
}

// Parse GitHub Actions key/value file format (KEY=VALUE and KEY<<delim ... delim).
function parseGHFile(filePath) {
  const out = {};
  if (!filePath || !fs.existsSync(filePath)) return out;
  const lines = fs.readFileSync(filePath, 'utf8').split(/\r?\n/);
  let delim = '', key = '', val = [];
  for (const line of lines) {
    if (delim) {
      if (line === delim) {
        out[key] = val.join('\n');
        delim = ''; key = ''; val = [];
      } else {
        val.push(line);
      }
      continue;
    }
    const hd = line.indexOf('<<');
    if (hd > 0) {
      key = line.slice(0, hd);
      delim = line.slice(hd + 2);
      val = [];
      continue;
    }
    const eq = line.indexOf('=');
    if (eq > 0) {
      out[line.slice(0, eq)] = line.slice(eq + 1);
    }
  }
  return out;
}

// Load GITHUB_ENV, GITHUB_PATH, and GITHUB_STATE (STATE_*) into process.env.
for (const [k, v] of Object.entries(parseGHFile(process.env.GITHUB_ENV))) {
  if (!(k in process.env)) process.env[k] = v;
}
if (process.env.GITHUB_PATH && fs.existsSync(process.env.GITHUB_PATH)) {
  const extra = fs.readFileSync(process.env.GITHUB_PATH, 'utf8').split(/\r?\n/).filter(Boolean);
  if (extra.length) process.env.PATH = extra.join(path.delimiter) + path.delimiter + (process.env.PATH || '');
}
for (const [k, v] of Object.entries(parseGHFile(process.env.GITHUB_STATE))) {
  process.env['STATE_' + k] = v;
}

// Expand Draxel runtime refs (needs/steps outputs, outcome, conclusion) in process.env
// when passed to JS actions (e.g. INPUT_*) where POSIX shell evaluation does not run.
const DRAXEL_TMP_ROOT = process.env.GITHUB_OUTPUT ? path.dirname(process.env.GITHUB_OUTPUT) : '/tmp';
function remapTmpPath(p) {
  if (DRAXEL_TMP_ROOT !== '/tmp' && p.startsWith('/tmp/')) {
    return path.join(DRAXEL_TMP_ROOT, p.slice('/tmp/'.length));
  }
  return p;
}
function resolveDraxelRefs(val) {
  if (typeof val !== 'string' || !val.includes('$(')) return val;
  val = val.replace(/\$\(__draxel_kv\s+(\S+)\s+(\S+)\)/g, (_, filePath, key) => {
    const kv = parseGHFile(remapTmpPath(filePath));
    return kv[key] !== undefined ? kv[key] : '';
  });
  val = val.replace(/\$\(cat\s+(\/tmp\/draxel_steps\/\S+)\s+2>\/dev\/null\s+\|\|\s+echo\s+skipped\)/g, (_, filePath) => {
    try { return fs.readFileSync(remapTmpPath(filePath), 'utf8').trim() || 'skipped'; } catch { return 'skipped'; }
  });
  return val;
}
for (const [k, v] of Object.entries(process.env)) {
  if (typeof v === 'string' && (v.includes('$(__draxel_kv ') || v.includes('$(cat /tmp/draxel_steps/'))) {
    process.env[k] = resolveDraxelRefs(v);
  }
}

// Capture legacy stdout workflow commands (::cmd:: and ##[cmd]).
const outFile = process.env.GITHUB_OUTPUT || '';
const envFile = process.env.GITHUB_ENV || '';
const pathFile = process.env.GITHUB_PATH || '';
const stateFile = process.env.GITHUB_STATE || '';
const origWrite = process.stdout.write.bind(process.stdout);
process.stdout.write = (chunk, encoding, cb) => {
  const text = typeof chunk === 'string' ? chunk : chunk.toString('utf8');
  for (const line of text.split(/\r?\n/)) {
    let m;
    if ((m = line.match(/^(?:::|##\[)set-output name=([^:,;\]]+)[^:\]]*(?:::|;\])(.*)$/)) && outFile) {
      fs.appendFileSync(outFile, m[1] + '=' + m[2] + '\n');
    } else if ((m = line.match(/^(?:::|##\[)save-state name=([^:,;\]]+)[^:\]]*(?:::|;\])(.*)$/)) && stateFile) {
      fs.appendFileSync(stateFile, m[1] + '=' + m[2] + '\n');
      process.env['STATE_' + m[1]] = m[2];
    } else if ((m = line.match(/^(?:::|##\[)set-env name=([^:,;\]]+)[^:\]]*(?:::|;\])(.*)$/)) && envFile) {
      fs.appendFileSync(envFile, m[1] + '=' + m[2] + '\n');
      process.env[m[1]] = m[2];
    } else if ((m = line.match(/^(?:::|##\[)add-path[^:\]]*(?:::|;\])(.+)$/)) && pathFile) {
      fs.appendFileSync(pathFile, m[1] + '\n');
    }
  }
  return origWrite(chunk, encoding, cb);
};

// --- BuildKit-native @actions/cache implementation ---
const CACHE_ROOT = process.env.DRAXEL_CACHE_DIR || '/.draxel/cache';
function copyRecursive(src, dst) {
  const st = fs.lstatSync(src);
  if (st.isDirectory()) {
    fs.mkdirSync(dst, { recursive: true });
    for (const entry of fs.readdirSync(src)) {
      copyRecursive(path.join(src, entry), path.join(dst, entry));
    }
  } else if (st.isSymbolicLink()) {
    fs.mkdirSync(path.dirname(dst), { recursive: true });
    if (fs.existsSync(dst)) fs.rmSync(dst, { force: true });
    fs.symlinkSync(fs.readlinkSync(src), dst);
  } else {
    fs.mkdirSync(path.dirname(dst), { recursive: true });
    fs.copyFileSync(src, dst);
    fs.chmodSync(dst, st.mode);
  }
}
function cacheIndexPath() { return path.join(CACHE_ROOT, '.index.json'); }
function readCacheIndex() {
  try { return JSON.parse(fs.readFileSync(cacheIndexPath(), 'utf8')); } catch { return {}; }
}
function writeCacheIndex(idx) {
  fs.mkdirSync(CACHE_ROOT, { recursive: true });
  fs.writeFileSync(cacheIndexPath(), JSON.stringify(idx, null, 2));
}
function keyDir(key) {
  return path.join(CACHE_ROOT, crypto.createHash('sha256').update(key).digest('hex').slice(0, 16));
}
class ValidationError extends Error { constructor(m) { super(m); this.name = 'ValidationError'; } }
class ReserveCacheError extends Error { constructor(m) { super(m); this.name = 'ReserveCacheError'; } }
class CacheWriteDeniedError extends ReserveCacheError { constructor(m) { super(m); this.name = 'CacheWriteDeniedError'; } }
class CacheReadDeniedError extends Error { constructor(m) { super(m); this.name = 'CacheReadDeniedError'; } }
class FinalizeCacheError extends Error { constructor(m) { super(m); this.name = 'FinalizeCacheError'; } }
const draxelCacheModule = {
  ValidationError, ReserveCacheError, CacheWriteDeniedError, CacheReadDeniedError, FinalizeCacheError,
  CACHE_WRITE_DENIED_PREFIX: 'cache write denied:',
  CACHE_READ_DENIED_PREFIX: 'cache read denied:',
  isFeatureAvailable: () => true,
  async saveCache(paths, key) {
    if (!paths || !paths.length) throw new ValidationError('At least one path is required');
    if (!key || key.includes(',')) throw new ValidationError('Invalid cache key');
    const dir = keyDir(key);
    fs.rmSync(dir, { recursive: true, force: true });
    fs.mkdirSync(dir, { recursive: true });
    const manifest = [];
    for (let i = 0; i < paths.length; i++) {
      const abs = path.resolve(paths[i]);
      if (!fs.existsSync(abs)) continue;
      const slot = path.join(dir, String(i));
      copyRecursive(abs, slot);
      manifest.push({ idx: i, target: abs });
    }
    fs.writeFileSync(path.join(dir, 'manifest.json'), JSON.stringify(manifest));
    const idx = readCacheIndex();
    idx[key] = Date.now();
    writeCacheIndex(idx);
    return idx[key];
  },
  async restoreCache(paths, primaryKey, restoreKeys = []) {
    if (!paths || !paths.length) throw new ValidationError('At least one path is required');
    const idx = readCacheIndex();
    let matchedKey;
    if (primaryKey && idx[primaryKey] && fs.existsSync(keyDir(primaryKey))) {
      matchedKey = primaryKey;
    } else {
      const keys = Object.keys(idx).sort((a, b) => idx[b] - idx[a]);
      for (const rk of restoreKeys) {
        const hit = keys.find(k => k.startsWith(rk) && fs.existsSync(keyDir(k)));
        if (hit) { matchedKey = hit; break; }
      }
    }
    if (!matchedKey) return undefined;
    const dir = keyDir(matchedKey);
    const manifest = JSON.parse(fs.readFileSync(path.join(dir, 'manifest.json'), 'utf8'));
    for (const item of manifest) {
      const slot = path.join(dir, String(item.idx));
      if (fs.existsSync(slot)) copyRecursive(slot, item.target);
    }
    return matchedKey;
  }
};

// --- BuildKit-native @actions/artifact implementation ---
const ART_LOCAL_ROOT = path.join(DRAXEL_TMP_ROOT, 'draxel_artifacts');
const NEEDS_ROOT = '/.draxel/needs';
function sanitizeArtName(name) { return String(name || 'artifact').replace(/[\/\[\]: ]/g, '_'); }
function dirStats(dir) {
  let size = 0;
  const hash = crypto.createHash('sha256');
  const walk = (d) => {
    for (const entry of fs.readdirSync(d).sort()) {
      const p = path.join(d, entry);
      const st = fs.lstatSync(p);
      if (st.isDirectory()) walk(p);
      else if (st.isFile()) {
        size += st.size;
        hash.update(entry);
        hash.update(fs.readFileSync(p));
      }
    }
  };
  if (fs.existsSync(dir)) walk(dir);
  return { size, digest: 'sha256:' + hash.digest('hex') };
}
function findAllArtifacts() {
  const roots = [ART_LOCAL_ROOT];
  if (fs.existsSync(NEEDS_ROOT)) {
    for (const dep of fs.readdirSync(NEEDS_ROOT)) {
      roots.push(path.join(NEEDS_ROOT, dep, 'tmp', 'draxel_artifacts'));
    }
  }
  const found = [];
  let id = 1;
  for (const r of roots) {
    if (!fs.existsSync(r)) continue;
    for (const name of fs.readdirSync(r)) {
      const full = path.join(r, name);
      if (!fs.statSync(full).isDirectory()) continue;
      const meta = dirStats(full);
      found.push({ id: id++, name, size: meta.size, digest: meta.digest, dir: full });
    }
  }
  return found;
}
class DefaultArtifactClient {
  async uploadArtifact(name, files, rootDirectory) {
    const dest = path.join(ART_LOCAL_ROOT, sanitizeArtName(name));
    fs.rmSync(dest, { recursive: true, force: true });
    fs.mkdirSync(dest, { recursive: true });
    const root = rootDirectory ? path.resolve(rootDirectory) : process.cwd();
    for (const f of files || []) {
      const abs = path.resolve(f);
      if (!fs.existsSync(abs)) continue;
      const rel = abs.startsWith(root) ? path.relative(root, abs) : path.basename(abs);
      copyRecursive(abs, path.join(dest, rel || path.basename(abs)));
    }
    const meta = dirStats(dest);
    return { id: Math.abs(parseInt(meta.digest.slice(7, 15), 16)) || 1, size: meta.size, digest: meta.digest };
  }
  async listArtifacts() {
    return { artifacts: findAllArtifacts().map(({ dir, ...rest }) => rest) };
  }
  async getArtifact(name) {
    const art = findAllArtifacts().find(a => a.name === sanitizeArtName(name) || a.name === name);
    if (!art) throw new Error('Artifact not found: ' + name);
    const { dir, ...rest } = art;
    return { artifact: rest };
  }
  async downloadArtifact(id, options = {}) {
    const all = findAllArtifacts();
    const art = all.find(a => a.id === id || a.name === sanitizeArtName(id) || a.name === id);
    if (!art) throw new Error('Artifact not found: ' + id);
    const target = options.path ? path.resolve(options.path) : (process.env.GITHUB_WORKSPACE || process.cwd());
    fs.mkdirSync(target, { recursive: true });
    copyRecursive(art.dir, target);
    const digestMismatch = options.expectedHash ? (art.digest !== options.expectedHash) : undefined;
    return { downloadPath: target, digestMismatch };
  }
  async deleteArtifact(name) {
    const dest = path.join(ART_LOCAL_ROOT, sanitizeArtName(name));
    const exists = fs.existsSync(dest);
    if (exists) fs.rmSync(dest, { recursive: true, force: true });
    return { id: exists ? 1 : 0 };
  }
}
const defaultArtClient = new DefaultArtifactClient();
const draxelArtifactModule = {
  DefaultArtifactClient,
  default: defaultArtClient,
  uploadArtifact: defaultArtClient.uploadArtifact.bind(defaultArtClient),
  downloadArtifact: defaultArtClient.downloadArtifact.bind(defaultArtClient),
  listArtifacts: defaultArtClient.listArtifacts.bind(defaultArtClient),
  getArtifact: defaultArtClient.getArtifact.bind(defaultArtClient),
  deleteArtifact: defaultArtClient.deleteArtifact.bind(defaultArtClient),
};

// Intercept @actions/cache and @actions/artifact module loads transparently.
const origLoad = Module._load;
Module._load = function (request, parent, isMain) {
  if (request === '@actions/cache') return draxelCacheModule;
  if (request === '@actions/artifact') return draxelArtifactModule;
  return origLoad.apply(this, arguments);
};

require(process.argv[1]);
`
