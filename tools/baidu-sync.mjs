#!/usr/bin/env node
// Prepare and publish a normal merge of an official stable release. Never force-push.
import { appendFileSync, existsSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { createHash, randomBytes } from 'node:crypto';
import { spawnSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';

export const VERSION_FILE = '.github/baidu-upstream-version';
export const BASELINE_FILE = '.github/baidu-stable-baseline.json';
export const OFFICIAL_REPOSITORY = 'SagerNet/sing-box';
export const OFFICIAL_URL = 'https://github.com/SagerNet/sing-box.git';
export const TARGET_BRANCH = 'codex/baidu';

export function stableParts(tag) {
  const match = /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.exec(tag);
  if (!match) throw new Error(`Not an exact stable release tag: ${tag}`);
  return match.slice(1).map(Number);
}

export function compareTags(left, right) {
  const a = stableParts(left), b = stableParts(right);
  for (let i = 0; i < 3; i++) if (a[i] !== b[i]) return Math.sign(a[i] - b[i]);
  return 0;
}

export function latestStableTag(releases) {
  const stable = releases.flat(Infinity).filter(release =>
    !release.draft && !release.prerelease && /^v\d+\.\d+\.\d+$/.test(release.tag_name));
  const tags = stable.map(release => release.tag_name).sort(compareTags);
  if (!tags.length) throw new Error('Official GitHub releases contain no stable vX.Y.Z release.');
  return tags.at(-1);
}

export function parseReleasePages(jsonLines) {
  // gh --paginate --jq writes one compact JSON array per page. --slurp cannot
  // be combined with --jq, and unfiltered release/asset metadata is enormous.
  return jsonLines.trim().split(/\r?\n/).filter(Boolean).flatMap(line => {
    const page = JSON.parse(line);
    if (!Array.isArray(page)) throw new Error('Expected a compact release metadata page array.');
    return page;
  });
}

// The REST releases endpoint returns every asset on every page and frequently
// times out on large releases. GraphQL retrieves only the three fields needed
// for choosing a version, while still examining every page.
export const RELEASE_QUERY = `query($endCursor: String) {
  repository(owner: "SagerNet", name: "sing-box") {
    releases(first: 100, after: $endCursor) {
      nodes { tagName isDraft isPrerelease }
      pageInfo { hasNextPage endCursor }
    }
  }
}`;
export const RELEASE_JQ = '[.data.repository.releases.nodes[] | {tag_name:.tagName,draft:.isDraft,prerelease:.isPrerelease}]';

function transientReleaseError(result) {
  const message = `${result.stderr || ''} ${result.stdout || ''} ${result.error?.message || ''}`;
  return /\bHTTP (?:429|5\d\d)\b|\b(?:ETIMEDOUT|ECONNRESET|ECONNREFUSED|EAI_AGAIN|ENETUNREACH|EHOSTUNREACH)\b|\b(?:connection reset|connection timed out|timeout awaiting|TLS handshake timeout|unexpected EOF)\b/i.test(message) ||
    ['ETIMEDOUT', 'ECONNRESET', 'ECONNREFUSED', 'EAI_AGAIN', 'ENETUNREACH', 'EHOSTUNREACH'].includes(result.error?.code);
}

export function fetchReleaseMetadata({ cwd = process.cwd(), run = spawnSync,
  wait = ms => Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, ms) } = {}) {
  const args = ['api', 'graphql', '--paginate', '-f', `query=${RELEASE_QUERY}`, '--jq', RELEASE_JQ];
  for (let attempt = 0; attempt < 3; attempt++) {
    const result = run('gh', args, { cwd, encoding: 'utf8', maxBuffer: 32 * 1024 * 1024, timeout: 60000, env: process.env });
    if (!result.error && result.status === 0) return parseReleasePages(result.stdout || '');
    if (!transientReleaseError(result) || attempt === 2) {
      throw new Error(`GitHub release query failed (${result.status ?? result.error?.code ?? 'unknown'}).\n${result.stderr || ''}${result.error?.message || ''}`);
    }
    // Retry the complete paginated query, discarding any partial page output.
    wait(1000 * (2 ** attempt));
  }
}

function command(program, args, cwd, options = {}) {
  const result = spawnSync(program, args, {
    cwd, encoding: 'utf8', maxBuffer: 32 * 1024 * 1024,
    stdio: options.inherit ? 'inherit' : 'pipe', env: process.env,
  });
  if (result.error) throw result.error;
  if (result.status !== 0) {
    if (options.allowFailure) return null;
    throw new Error(`${program} ${args.join(' ')} failed (${result.status}).\n${result.stderr || ''}${result.stdout || ''}`);
  }
  return (result.stdout || '').trim();
}

function output(values) {
  for (const [key, value] of Object.entries(values)) {
    if (/\r|\n/.test(String(value))) throw new Error('Multiline workflow output is forbidden.');
    if (process.env.GITHUB_OUTPUT) appendFileSync(process.env.GITHUB_OUTPUT, `${key}=${value}\n`);
  }
  console.log(JSON.stringify(values));
}

function paths(cwd) {
  const gitDir = command('git', ['rev-parse', '--absolute-git-dir'], cwd);
  return { state: join(gitDir, 'baidu-sync-state.json'), receipt: join(gitDir, 'baidu-validation.json') };
}

function assertClean(cwd) {
  if (command('git', ['status', '--porcelain'], cwd)) throw new Error('Checkout is dirty; commit or stash changes before preparing a sync.');
}

function fetchRelease(cwd, upstream, tag) {
  stableParts(tag);
  command('git', ['fetch', '--no-tags', upstream, `refs/tags/${tag}`], cwd, { inherit: true });
  return command('git', ['rev-parse', 'FETCH_HEAD^{commit}'], cwd);
}

// Fingerprint every committed fork difference against the recorded stable tag.
// The baseline is intentionally excluded to avoid a self-referential digest.
function baselineDigest(cwd, upstreamCommit, tree = 'HEAD') {
  const diff = command('git', ['diff', '--raw', '--no-abbrev', '--no-renames', '-z', upstreamCommit, tree,
    '--', '.', `:(exclude)${BASELINE_FILE}`], cwd);
  return createHash('sha256').update(diff).digest('hex');
}

export function recordBaseline({ cwd = process.cwd(), upstream = OFFICIAL_URL } = {}) {
  cwd = resolve(cwd);
  const tag = readFileSync(join(cwd, VERSION_FILE), 'utf8').trim();
  const commit = fetchRelease(cwd, upstream, tag);
  const fingerprint = baselineDigest(cwd, commit);
  writeFileSync(join(cwd, BASELINE_FILE), `${JSON.stringify({ schema: 1, tag, upstreamCommit: commit, fingerprint }, null, 2)}\n`);
}

function assertBaseline(cwd, tag, commit) {
  if (!existsSync(join(cwd, BASELINE_FILE)))
    throw new Error('Stable baseline is missing; review the full upstream diff and record it before syncing.');
  const baseline = JSON.parse(readFileSync(join(cwd, BASELINE_FILE), 'utf8'));
  if (baseline.schema !== 1 || baseline.tag !== tag || baseline.upstreamCommit !== commit ||
      baseline.fingerprint !== baselineDigest(cwd, commit))
    throw new Error('Stable baseline mismatch: fork changes or upstream tree changed; review the full diff, then run node tools/baidu-sync.mjs --record-baseline and commit the result.');
}

// Check ordinary builds too: an intentional fork edit must update its reviewed
// baseline before it can leave a future scheduled sync broken.
export function checkBaseline({ cwd = process.cwd(), upstream = OFFICIAL_URL } = {}) {
  cwd = resolve(cwd);
  assertClean(cwd);
  const tag = readFileSync(join(cwd, VERSION_FILE), 'utf8').trim();
  const commit = fetchRelease(cwd, upstream, tag);
  assertBaseline(cwd, tag, commit);
  return { tag, commit };
}

// Give merge-tree an artificial first parent based on the recorded tag, so its
// merge base cannot be skewed by a later testing merge in the real history.
function expectedStableMerge(cwd, base, previousCommit, releaseCommit) {
  const tree = command('git', ['rev-parse', `${base}^{tree}`], cwd);
  const synthetic = command('git', ['-c', 'commit.gpgsign=false', 'commit-tree', tree,
    '-p', previousCommit, '-m', 'Temporary stable merge validation'], cwd);
  const result = command('git', ['merge-tree', '--write-tree', synthetic, releaseCommit], cwd,
    { allowFailure: true });
  if (!result || !/^[0-9a-f]{40,64}$/.test(result))
    throw new Error('Stable merge has conflicts; review manually before syncing.');
  return result;
}

export function prepare({ cwd = process.cwd(), tag, upstream = OFFICIAL_URL, dryRun = false } = {}) {
  cwd = resolve(cwd);
  assertClean(cwd);
  const branch = command('git', ['branch', '--show-current'], cwd);
  if (branch !== TARGET_BRANCH) throw new Error(`Prepare must start on the ${TARGET_BRANCH} branch.`);
  const filePaths = paths(cwd);
  if (existsSync(filePaths.state)) throw new Error('A prepared candidate already exists; inspect it before starting another sync.');
  const previous = readFileSync(join(cwd, VERSION_FILE), 'utf8').trim();
  stableParts(previous);
  if (tag && upstream === OFFICIAL_URL) {
    stableParts(tag);
    const json = command('gh', ['api', `repos/${OFFICIAL_REPOSITORY}/releases/tags/${tag}`,
      '--jq', '{tag_name,draft,prerelease}'], cwd);
    const release = JSON.parse(json);
    if (release.tag_name !== tag || release.draft || release.prerelease)
      throw new Error('Requested tag is not a published official stable release.');
  } else if (!tag) {
    tag = latestStableTag(fetchReleaseMetadata({ cwd }));
  }
  stableParts(tag);
  const base = command('git', ['rev-parse', 'HEAD'], cwd);
  const previousCommit = fetchRelease(cwd, upstream, previous);
  assertBaseline(cwd, previous, previousCommit);
  if (compareTags(tag, previous) <= 0) {
    output({ changed: false, tag, previous });
    return { changed: false, tag, previous };
  }
  if (command('git', ['merge-base', '--is-ancestor', previousCommit, base], cwd, { allowFailure: true }) === null)
    throw new Error('Recorded upstream release is not an ancestor of the custom branch; stop and review the version marker.');
  const releaseCommit = fetchRelease(cwd, upstream, tag);
  // A new stable minor version can be tagged from a different upstream branch.
  // Shared history is enough; a normal merge and the test gates handle divergence.
  if (command('git', ['merge-base', previousCommit, releaseCommit], cwd, { allowFailure: true }) === null)
    throw new Error('New stable tag has no common history with the previous release; upstream history needs manual review.');
  const expectedTree = expectedStableMerge(cwd, base, previousCommit, releaseCommit);
  if (dryRun) {
    output({ changed: true, dry_run: true, tag, previous, base, upstream_commit: releaseCommit });
    return { changed: true, tag, previous, base, releaseCommit };
  }
  const candidate = `codex/baidu-sync/${tag}-${randomBytes(6).toString('hex')}`;
  command('git', ['switch', '-c', candidate], cwd, { inherit: true });
  try {
    command('git', ['merge', '--no-ff', '--no-edit', '-m', `Merge official sing-box ${tag}`, releaseCommit], cwd, { inherit: true });
    if (command('git', ['rev-parse', 'HEAD^{tree}'], cwd) !== expectedTree)
      throw new Error('Merge differs from the independently calculated stable tree; testing history may have hidden upstream changes.');
    writeFileSync(join(cwd, VERSION_FILE), `${tag}\n`);
    command('git', ['add', '--', VERSION_FILE], cwd);
    // Build exactly this committed tree. The publication step must not create a
    // different source commit after BUILD-INFO/VALIDATION have been generated.
    command('git', ['commit', '-m', `Track upstream ${tag} for validation`], cwd, { inherit: true });
    recordBaseline({ cwd, upstream });
    command('git', ['add', '--', BASELINE_FILE], cwd);
    command('git', ['commit', '--amend', '--no-edit'], cwd, { inherit: true });
    const state = { schema: 1, branch: TARGET_BRANCH, candidate, base, previous, tag,
      releaseCommit, mergeCommit: command('git', ['rev-parse', 'HEAD'], cwd) };
    writeFileSync(filePaths.state, `${JSON.stringify(state, null, 2)}\n`, { mode: 0o600 });
    rmSync(filePaths.receipt, { force: true });
    output({ changed: true, tag, previous, candidate });
    return state;
  } catch (error) {
    command('git', ['merge', '--abort'], cwd, { allowFailure: true });
    command('git', ['restore', '--source=HEAD', '--staged', '--worktree', '--', VERSION_FILE, BASELINE_FILE], cwd, { allowFailure: true });
    command('git', ['switch', branch], cwd, { inherit: true });
    command('git', ['branch', '-D', candidate], cwd);
    throw error;
  }
}

export function publish({ cwd = process.cwd(), origin = 'origin' } = {}) {
  cwd = resolve(cwd);
  const filePaths = paths(cwd);
  if (!existsSync(filePaths.state) || !existsSync(filePaths.receipt))
    throw new Error('A prepared sync and successful validation receipt are required; no branch was pushed.');
  const state = JSON.parse(readFileSync(filePaths.state, 'utf8'));
  const receipt = JSON.parse(readFileSync(filePaths.receipt, 'utf8'));
  if (state.schema !== 1 || state.branch !== TARGET_BRANCH || receipt.schema !== 2 || receipt.success !== true)
    throw new Error('Invalid sync state or validation receipt.');
  const head = command('git', ['rev-parse', 'HEAD'], cwd);
  const tree = command('git', ['rev-parse', 'HEAD^{tree}'], cwd);
  if (command('git', ['branch', '--show-current'], cwd) !== state.candidate || head !== state.mergeCommit ||
      receipt.head !== head || receipt.tree !== tree || receipt.upstreamTag !== state.tag)
    throw new Error('Candidate changed after validation; no branch was pushed.');
  if (command('git', ['status', '--porcelain'], cwd))
    throw new Error('Candidate checkout must remain clean after validation; no branch was pushed.');
  if (receipt.targets?.join(',') !== 'linux/amd64,windows/amd64,android/arm64,windows/amd64-gui,android/arm64-v8a' ||
      receipt.checks?.join(',') !== 'sync-fixtures,pipeline-fixtures,root-go-tests,baidu-race-tests,config-smoke,e2e-loopback,windows-client-signed,android-client-signed')
    throw new Error('Validation did not include every required check and target.');
  const remoteHead = command('git', ['ls-remote', '--exit-code', origin, `refs/heads/${TARGET_BRANCH}`], cwd).split(/\s+/)[0];
  if (remoteHead !== state.base) throw new Error('Remote custom branch advanced while checks ran; stop and rerun from its latest commit.');
  // Normal fast-forward push remains safe if another push races with the preceding check.
  command('git', ['push', origin, `HEAD:refs/heads/${TARGET_BRANCH}`], cwd, { inherit: true });
  rmSync(filePaths.state);
  rmSync(filePaths.receipt);
  output({ published: true, tag: state.tag, commit: command('git', ['rev-parse', 'HEAD'], cwd) });
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  try {
    const args = process.argv.slice(2);
    if (args.includes('--check-baseline')) {
      if (args.length !== 1) throw new Error('Baseline checking accepts no extra arguments.');
      checkBaseline();
      console.log('Stable baseline matches the committed tree.');
    } else if (args.includes('--record-baseline')) {
      if (args.length !== 1) throw new Error('Baseline recording accepts no extra arguments.');
      assertClean(process.cwd());
      recordBaseline();
    } else if (args.includes('--publish')) {
      if (args.length !== 1) throw new Error('Publish accepts no extra arguments.');
      publish();
    } else {
      const options = {};
      for (let i = 0; i < args.length; i++) {
        if (args[i] === '--dry-run') options.dryRun = true;
        else if (args[i] === '--prepare') continue;
        else if (args[i] === '--tag') options.tag = args[++i];
        else throw new Error(`Unknown argument: ${args[i]}`);
      }
      prepare(options);
    }
  } catch (error) {
    console.error(error.message);
    process.exitCode = 1;
  }
}
