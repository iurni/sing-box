#!/usr/bin/env node
// Build the pinned upstream SFW UI against this fork's source, never an official downloaded core.
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { copyFileSync, existsSync, mkdirSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

const CLIENT = 'clients/desktop';
const DASHBOARD = `${CLIENT}/dashboard`;
const GENERATED_ICON_PATHS = `${DASHBOARD}/src/components/iconPaths.ts`;
const PRODUCT = 'sing-box Baidu';
const PACKAGE_DIRECTORY = 'dist/baidu-windows-packages';
const STATE = 'baidu-windows-state.json';
export const CHECKS = ['pinned-sfw-source', 'fork-update-source', 'isolated-installation',
  'source-built-baidu-daemon', 'amd64-pe', 'matching-authenticode-signatures', 'installer-product'];

function run(root, command, args, capture = false) {
  // .cmd package shims need a shell on Windows; no untrusted arguments reach this path.
  const result = spawnSync(command, args, { cwd: root, encoding: 'utf8',
    stdio: capture ? 'pipe' : 'inherit', shell: process.platform === 'win32' && command === 'pnpm',
    maxBuffer: 32 * 1024 * 1024 });
  if (result.error) throw result.error;
  if (result.status !== 0) throw new Error(`${command} failed (${result.status}): ${result.stderr || ''}`);
  return (result.stdout || '').trim();
}
function git(root, ...args) { return run(root, 'git', args, true); }
function hash(buffer) { return createHash('sha256').update(buffer).digest('hex'); }
function statePath(root) { return join(git(root, 'rev-parse', '--absolute-git-dir'), STATE); }
function json(path) { return JSON.parse(readFileSync(path, 'utf8')); }
function output(name, value) {
  assert.match(value, /^[A-Za-z0-9.+-]+$/);
  if (process.env.GITHUB_OUTPUT) writeFileSync(process.env.GITHUB_OUTPUT, `${name}=${value}\n`, { flag: 'a' });
}

// Every patch has an exact expected match count. A changed stable client stops
// maintenance for review instead of silently emitting a stock or unsafe client.
export function planWindowsPatches(root, version) {
  assert.match(version, /^\d+\.\d+\.\d+-baidu\.[1-9][0-9]*$/);
  const files = new Map();
  function replace(file, original, replacement, count = 1) {
    const path = join(root, file);
    const before = files.has(file) ? files.get(file).after : readFileSync(path, 'utf8');
    const matches = before.split(original).length - 1;
    assert.equal(matches, count, `Windows client patch drift: ${file}: ${original}`);
    const after = before.split(original).join(replacement);
    files.set(file, { before: files.has(file) ? files.get(file).before : before, after });
  }
  function replaceBlock(file, original, replacement) {
    const source = files.get(file)?.after ?? readFileSync(join(root, file), 'utf8');
    const newline = source.includes('\r\n') ? '\r\n' : '\n';
    replace(file, original.replaceAll('\n', newline), replacement.replaceAll('\n', newline));
  }
  const c = file => `${CLIENT}/${file}`;
  replace(c('electron-builder.yml'), 'productName: sing-box', `productName: ${PRODUCT}`);
  replace(c('electron-builder.yml'), 'appId: io.nekohasekai.sfw', 'appId: io.github.iurni.sfw.baidu');
  replace(c('electron-builder.yml'), 'name: sing-box profile', 'name: sing-box Baidu profile');
  replace(c('electron-builder.yml'), 'description: sing-box profile', 'description: sing-box Baidu profile');
  // electron-builder also uses the package name to remove per-user app data.
  replace(c('package.json'), '"name": "sing-box",', '"name": "sing-box-baidu",');
  replace(c('build/installer.nsh'), 'Software\\SagerNet\\sing-box', 'Software\\iurni\\sing-box-baidu');
  replace(c('build/installer.nsh'), 'Software\\Classes\\*\\shell\\Taildrop', 'Software\\Classes\\*\\shell\\TaildropBaidu');
  replace(c('build/installer.nsh'), '$APPDATA\\sing-box-daemon', '$APPDATA\\sing-box-baidu-daemon', 3);
  replace(c('build/installer.nsh'), '$APPDATA\\sing-box"', '$APPDATA\\sing-box-baidu"', 4);
  replace(c('build/installer.nsh'), '$APPDATA\\sing-box-installer\\', '$APPDATA\\sing-box-baidu-installer\\');
  replace(c('build/installer.nsh'), '-Name sing-box-daemon', '-Name sing-box-baidu-daemon', 3);
  const installer = c('build/installer.nsh');
  const migration = c('build/installer-data.ps1');
  replaceBlock(installer, '  Var dataMigrationPrepared', '  Var dataMigrationPrepared\n  Var restartServiceOnMigrationFailure');
  replace(installer, 'if (Get-Service -Name sing-box-baidu-daemon -ErrorAction SilentlyContinue) { Stop-Service -Name sing-box-baidu-daemon -Force -ErrorAction Stop; (Get-Service -Name sing-box-baidu-daemon).WaitForStatus([System.ServiceProcess.ServiceControllerStatus]::Stopped, [TimeSpan]::FromSeconds(10)) }',
    'try { $$service = Get-Service -Name sing-box-baidu-daemon -ErrorAction SilentlyContinue; if (!$$service) { exit 0 }; $$wasRunning = $$service.Status -eq [System.ServiceProcess.ServiceControllerStatus]::Running; if ($$service.Status -ne [System.ServiceProcess.ServiceControllerStatus]::Stopped) { Stop-Service -InputObject $$service -ErrorAction Stop; $$service.WaitForStatus([System.ServiceProcess.ServiceControllerStatus]::Stopped, [TimeSpan]::FromSeconds(10)) }; if ($$wasRunning) { exit 10 } } catch { Write-Error $$_; exit 1 }');
  replaceBlock(installer, `  \${if} $1 != 0
    Abort "$(stopServiceFailed)"
  \${endif}`, `  StrCpy $restartServiceOnMigrationFailure 0
  \${if} $1 == 10
    StrCpy $restartServiceOnMigrationFailure 1
  \${elseif} $1 != 0
    Abort "$(stopServiceFailed)"
  \${endif}`);
  replace(migration, '"sing-box-installer"', '"sing-box-baidu-installer"');
  replace(migration, '"AppData\\Roaming\\sing-box"', '"AppData\\Roaming\\sing-box-baidu"');
  // All earlier Baidu builds used the fork's profile directory, including
  // installs without a layout record. Never import the official legacy profile.
  replaceBlock(migration, `            LegacyDataPath = Join-Path $profilePath "AppData\\Roaming\\sing-box-for-desktop"\n`, '');
  const migrationSource = files.get(migration).after;
  const legacyResolver = migrationSource.match(/function Resolve-LegacyApplicationDataProfile\([^]*?(?=function Get-ApplicationDataCopy)/);
  assert(legacyResolver, 'Windows client patch drift: legacy profile resolver');
  replace(migration, legacyResolver[0], '');
  replaceBlock(migration, `    if ($MigrateLegacyData) {
        $profile = Resolve-LegacyApplicationDataProfile $profiles
        if ($null -eq $profile) {
            return $null
        }
        $source = $profile.LegacyDataPath
    } elseif ([string]::IsNullOrWhiteSpace($PreviousDirectory)) {`,
  '    if ($MigrateLegacyData -or [string]::IsNullOrWhiteSpace($PreviousDirectory)) {');
  // A failed Prepare is immediately rolled back. Record a destination only
  // after checking it's safe to clear, so rollback cannot erase existing data.
  replaceBlock(migration, 'function Copy-VerifiedDirectoryTree', `function Assert-EmptyMigrationTarget([string]$Path) {
    Assert-NormalDirectoryTree $Path
    if (-not (Test-DirectoryEmpty $Path)) {
        throw "The migration target is not empty: $Path"
    }
}

function Copy-VerifiedDirectoryTree`);
  replaceBlock(migration, `    if ($State.DaemonChanged) {
        Remove-NormalDirectoryTree $State.DaemonDataDirectory`,
  `    if ($State.DaemonCopyStarted) {
        Remove-NormalDirectoryTree $State.DaemonDataDirectory`);
  replaceBlock(migration, `        DaemonChanged = $daemonChanged
        ApplicationCopies = @()`, `        DaemonChanged = $daemonChanged
        DaemonCopyStarted = $false
        ApplicationCopies = @()`);
  replaceBlock(migration, `            $state.ApplicationCopies = @($copy)`,
    `            Assert-EmptyMigrationTarget $copy.Target
            $state.ApplicationCopies = @($copy)`);
  replaceBlock(migration, `        Copy-VerifiedDirectoryTree $PreviousDaemonDataDirectory $DaemonDataDirectory`,
    `        Assert-EmptyMigrationTarget $DaemonDataDirectory
        $state.DaemonCopyStarted = $true
        Write-TransitionState $state
        Copy-VerifiedDirectoryTree $PreviousDaemonDataDirectory $DaemonDataDirectory`);
  replaceBlock(migration, `    if ($State.DaemonChanged) {
        Remove-NormalDirectoryTree $State.PreviousDaemonDataDirectory`,
  `    if ($State.DaemonCopyStarted) {
        Remove-NormalDirectoryTree $State.PreviousDaemonDataDirectory`);
  replaceBlock(installer, `      StrCpy $2 $1
      !insertmacro executeDataTransition "Rollback"
      StrCpy $1 $2`, `      StrCpy $2 $1
      DetailPrint "$0"
      !insertmacro executeDataTransition "Rollback"
      \${if} $1 != 0
        DetailPrint "$0"
      \${endif}
      \${if} $restartServiceOnMigrationFailure == 1
        nsExec::ExecToLog '"$SYSDIR\\sc.exe" start sing-box-baidu-daemon'
        Pop $1
      \${endif}
      StrCpy $1 $2`);
  // A no-op upgrade has no transition to commit. Initializing the journal
  // every time needlessly creates a protected ProgramData directory.
  replaceBlock(installer, `  \${if} $dataMigrationPrepared == 1
    DetailPrint "$(completingDataMigration)"
  \${endif}
  !insertmacro executeDataTransition "Commit"
  \${if} $1 != 0
    MessageBox MB_OK|MB_ICONEXCLAMATION "$(dataMigrationCleanupFailed)"
  \${endif}`, `  \${if} $dataMigrationPrepared == 1
    DetailPrint "$(completingDataMigration)"
    !insertmacro executeDataTransition "Commit"
    \${if} $1 != 0
      DetailPrint "$0"
      MessageBox MB_OK|MB_ICONEXCLAMATION "$(dataMigrationCleanupFailed)"
    \${endif}
  \${endif}`);
  const preflight = c('build/installer-preflight.ps1');
  replaceBlock(installer, `        Abort "$(removeServiceFailed)"
      \${endif}
    \${endif}
    !insertmacro unregisterTaildropVerb`, `        Abort "$(removeServiceFailed)"
      \${endif}
    \${else}
      # A missing daemon cannot release its service. Report the incomplete install.
      nsExec::ExecToLog '"$SYSDIR\\sc.exe" query sing-box-baidu-daemon'
      Pop $1
      \${if} $1 != 1060
        \${if} $1 == 0
          StrCpy $1 2
        \${endif}
        StrCpy $3 "$0"
        SetErrorLevel 2
        Abort "$(removeServiceFailed)"
      \${endif}
    \${endif}
    !insertmacro unregisterTaildropVerb`);
  replace(preflight, '"sing-box-daemon"', '"sing-box-baidu-daemon"', 2);
  replaceBlock(preflight, `    if ($DeleteDataDirectories) {
        Remove-WorkingDirectoryTree $workingDirectory
        if (Test-Path -LiteralPath $workingDirectory) {
            Exit-Installer 31
        }
        if (-not [string]::IsNullOrWhiteSpace($ApplicationDataDirectory)) {`, `    if ($DeleteDataDirectories) {
        $hasApplicationData = -not [string]::IsNullOrWhiteSpace($ApplicationDataDirectory) -and
            (Test-Path -LiteralPath $ApplicationDataDirectory)
        if ($hasApplicationData) {`);
  replaceBlock(preflight, `            if ($directoryID -ne $InstallationID) {`,
    '            if ([string]::IsNullOrWhiteSpace($InstallationID) -or $directoryID -ne $InstallationID) {');
  replaceBlock(preflight, `            Remove-WorkingDirectoryTree $ApplicationDataDirectory`, `        }
        Remove-WorkingDirectoryTree $workingDirectory
        if (Test-Path -LiteralPath $workingDirectory) {
            Exit-Installer 31
        }
        if ($hasApplicationData) {
            Remove-WorkingDirectoryTree $ApplicationDataDirectory`);
  replace(c('src/main/installationLayout.ts'), 'SOFTWARE\\SagerNet\\sing-box', 'SOFTWARE\\iurni\\sing-box-baidu');
  replace(c('src/main/installationLayout.ts'), '"sing-box-daemon"', '"sing-box-baidu-daemon"');
  replace(c('src/main/applicationPaths.ts'), 'join(app.getPath("appData"), "sing-box")', 'join(app.getPath("appData"), "sing-box-baidu")');
  replace(c('src/main/applicationPaths.ts'), 'C:\\\\ProgramData\\\\sing-box-daemon', 'C:\\\\ProgramData\\\\sing-box-baidu-daemon', 2);
  replace(c('src/main/index.ts'), '"io.nekohasekai.sfw"', '"io.github.iurni.sfw.baidu"');
  // Do not take over the official client's protocol association on first start.
  replace(c('src/main/index.ts'), 'app.setAsDefaultProtocolClient("sing-box")', 'app.setAsDefaultProtocolClient("sing-box-baidu")');
  replace(c('src/main/index.ts'), 'sing-box:', 'sing-box-baidu:', 3);
  replace(c('src/main/updates.ts'), 'https://api.github.com/repos/SagerNet/sing-box/releases', 'https://api.github.com/repos/iurni/sing-box/releases');
  replace(c('src/main/updates.ts'), 'const APP_IS_PRERELEASE = prerelease(__APP_VERSION__) !== null;',
    'const APP_IS_PRERELEASE = !/^\\d+\\.\\d+\\.\\d+-baidu\\.\\d+$/.test(__APP_VERSION__) && prerelease(__APP_VERSION__) !== null;');
  replace(c('src/main/worker.ts'), 'sing-box-worker.', 'sing-box-baidu-worker.', 2);
  replace(c('src/main/worker.ts'), 'http://sing-box-worker', 'http://sing-box-baidu-worker');
  replace(c('src/main/daemon.ts'), 'Administrators\\\\sing-box"', 'Administrators\\\\sing-box-baidu"');
  replaceBlock(c('src/main/database.ts'), `    CREATE TABLE IF NOT EXISTS remote_servers (
      id TEXT PRIMARY KEY,
      name TEXT NOT NULL,
      url TEXT NOT NULL,
      secret TEXT NOT NULL,
      item_order INTEGER NOT NULL
    );\`,`, `    CREATE TABLE IF NOT EXISTS remote_servers (
      id TEXT PRIMARY KEY,
      name TEXT NOT NULL,
      url TEXT NOT NULL,
      secret TEXT NOT NULL,
      item_order INTEGER NOT NULL
    );
    CREATE TABLE IF NOT EXISTS profile_age_keys (
      profile_id TEXT PRIMARY KEY,
      secret_key TEXT NOT NULL
    );\`,`);
  replaceBlock(c('src/shared/ipc.ts'), `export interface ProfileMetadata {
  id: string;
  name: string;
  type: ProfileType;
  remoteUrl?: string;
  autoUpdate: boolean;
  autoUpdateIntervalMinutes: number;
  lastUpdated?: number;
}`, `export interface ProfileMetadata {
  id: string;
  name: string;
  type: ProfileType;
  remoteUrl?: string;
  ageSecretKey?: string;
  autoUpdate: boolean;
  autoUpdateIntervalMinutes: number;
  lastUpdated?: number;
}`);
  replaceBlock(c('src/shared/ipc.ts'), `export interface ProfileCreate {
  name: string;
  type: ProfileType;
  content?: string;
  remoteUrl?: string;
  autoUpdate?: boolean;
  autoUpdateIntervalMinutes?: number;
}

export interface ProfileMetadataPatch {
  name?: string;
  remoteUrl?: string;
  autoUpdate?: boolean;
  autoUpdateIntervalMinutes?: number;
}`, `export interface ProfileCreate {
  name: string;
  type: ProfileType;
  content?: string;
  remoteUrl?: string;
  ageSecretKey?: string;
  autoUpdate?: boolean;
  autoUpdateIntervalMinutes?: number;
}

export interface ProfileMetadataPatch {
  name?: string;
  remoteUrl?: string;
  ageSecretKey?: string;
  autoUpdate?: boolean;
  autoUpdateIntervalMinutes?: number;
}`);
  const profilesFile = c('src/main/profiles.ts');
  replaceBlock(profilesFile, `import { copyFile, mkdir, readFile, rename, unlink, writeFile } from "node:fs/promises";`,
    `import { spawn } from "node:child_process";
import { copyFile, mkdir, readFile, rename, unlink, writeFile } from "node:fs/promises";`);
  replaceBlock(profilesFile, `import { Preference, settingsDatabase } from "./database";`,
    `import { Preference, settingsDatabase } from "./database";
import { daemonBinaryPath } from "./repair";`);
  replaceBlock(profilesFile, `const MAXIMUM_REMOTE_PROFILE_BYTES = 16 * 1024 * 1024;`,
    `const MAXIMUM_REMOTE_PROFILE_BYTES = 16 * 1024 * 1024;
const MAXIMUM_AGE_PLAINTEXT_BYTES = 64 * 1024 * 1024;
const AGE_DECRYPT_TIMEOUT_MILLISECONDS = 15_000;`);
  replaceBlock(profilesFile, `function profileFromRow(row: ProfileRow): ProfileMetadata {
  const profile: ProfileMetadata = {
    id: row.id,
    name: row.name,
    type: row.type as ProfileType,
    autoUpdate: row.auto_update !== 0,
    autoUpdateIntervalMinutes: row.auto_update_interval_minutes,
  };
  if (row.remote_url !== null) {
    profile.remoteUrl = row.remote_url;
  }
  if (row.last_updated !== null) {
    profile.lastUpdated = row.last_updated;
  }
  return profile;
}

function listProfiles(): ProfileMetadata[] {
  const rows = settingsDatabase()
    .prepare("SELECT * FROM profiles ORDER BY item_order ASC")
    .all() as unknown as ProfileRow[];
  return rows.map(profileFromRow);
}

function selectedProfileId(): string | null {
  return selectedProfilePreference.get();
}

function writeSelectedProfileId(id: string | null): void {
  selectedProfilePreference.set(id);
}

function findProfile(id: string): ProfileMetadata {
  const row = settingsDatabase()
    .prepare("SELECT * FROM profiles WHERE id = ?")
    .get(id) as ProfileRow | undefined;
  if (row === undefined) {
    throw new Error(\`profile not found: \${id}\`);
  }
  return profileFromRow(row);
}`, `interface ProfileAgeKeyRow {
  profile_id: string;
  secret_key: string;
}

function normalizeAgeSecretKey(value: string | undefined): string | undefined {
  const trimmed = value?.trim() ?? "";
  return trimmed === "" ? undefined : trimmed;
}

function loadProfileAgeKeys(): Map<string, string> {
  const rows = settingsDatabase()
    .prepare("SELECT profile_id, secret_key FROM profile_age_keys")
    .all() as unknown as ProfileAgeKeyRow[];
  const result = new Map<string, string>();
  for (const row of rows) {
    const normalized = normalizeAgeSecretKey(row.secret_key);
    if (normalized !== undefined) {
      result.set(row.profile_id, normalized);
    }
  }
  return result;
}

function loadProfileAgeKey(id: string): string | undefined {
  const row = settingsDatabase()
    .prepare("SELECT secret_key FROM profile_age_keys WHERE profile_id = ?")
    .get(id) as Pick<ProfileAgeKeyRow, "secret_key"> | undefined;
  return row === undefined ? undefined : normalizeAgeSecretKey(row.secret_key);
}

function writeProfileAgeKey(
  store: ReturnType<typeof settingsDatabase>,
  id: string,
  ageSecretKey: string | undefined,
): void {
  const normalized = normalizeAgeSecretKey(ageSecretKey);
  if (normalized === undefined) {
    store.prepare("DELETE FROM profile_age_keys WHERE profile_id = ?").run(id);
  } else {
    store
      .prepare(
        \`INSERT INTO profile_age_keys (profile_id, secret_key) VALUES (?, ?)
         ON CONFLICT(profile_id) DO UPDATE SET secret_key = excluded.secret_key\`,
      )
      .run(id, normalized);
  }
}

function profileFromRow(
  row: ProfileRow,
  ageSecretKey?: string,
): ProfileMetadata {
  const profile: ProfileMetadata = {
    id: row.id,
    name: row.name,
    type: row.type as ProfileType,
    autoUpdate: row.auto_update !== 0,
    autoUpdateIntervalMinutes: row.auto_update_interval_minutes,
  };
  if (row.remote_url !== null) {
    profile.remoteUrl = row.remote_url;
  }
  if (ageSecretKey !== undefined) {
    profile.ageSecretKey = ageSecretKey;
  }
  if (row.last_updated !== null) {
    profile.lastUpdated = row.last_updated;
  }
  return profile;
}

function listProfiles(): ProfileMetadata[] {
  const rows = settingsDatabase()
    .prepare("SELECT * FROM profiles ORDER BY item_order ASC")
    .all() as unknown as ProfileRow[];
  const ageKeys = loadProfileAgeKeys();
  return rows.map((row) => profileFromRow(row, ageKeys.get(row.id)));
}

function selectedProfileId(): string | null {
  return selectedProfilePreference.get();
}

function writeSelectedProfileId(id: string | null): void {
  selectedProfilePreference.set(id);
}

function findProfile(id: string): ProfileMetadata {
  const row = settingsDatabase()
    .prepare("SELECT * FROM profiles WHERE id = ?")
    .get(id) as ProfileRow | undefined;
  if (row === undefined) {
    throw new Error(\`profile not found: \${id}\`);
  }
  return profileFromRow(row, loadProfileAgeKey(id));
}`);
  replaceBlock(profilesFile, `async function readLimitedResponse(
  response: Response,
  maximumBytes: number,
): Promise<string> {
  const declaredLength = Number(response.headers.get("content-length"));
  if (Number.isFinite(declaredLength) && declaredLength > maximumBytes) {
    throw new Error(\`response exceeds \${maximumBytes} bytes\`);
  }
  if (response.body === null) {
    return "";
  }
  const reader = response.body.getReader();
  const chunks: Buffer[] = [];
  let totalLength = 0;
  for (;;) {
    const result = await reader.read();
    if (result.done) {
      break;
    }
    totalLength += result.value.byteLength;
    if (totalLength > maximumBytes) {
      await reader.cancel();
      throw new Error(\`response exceeds \${maximumBytes} bytes\`);
    }
    chunks.push(Buffer.from(result.value));
  }
  return Buffer.concat(chunks, totalLength).toString("utf-8");
}

// Mirrors libbox's HTTPClient (experimental/libbox/http.go): SetURL turns
// URL userinfo into a basic Authorization header, and Execute accepts only
// HTTP 200, reporting other statuses as "HTTP <Status>: <body>".
async function fetchRemoteContent(remoteUrl: string): Promise<string> {
  const requestUrl = new URL(remoteUrl);
  const headers = new Headers({ "User-Agent": userAgent() });
  if (requestUrl.username !== "" || requestUrl.password !== "") {
    const credentials = \`\${decodeURIComponent(requestUrl.username)}:\${decodeURIComponent(requestUrl.password)}\`;
    headers.set(
      "Authorization",
      \`Basic \${Buffer.from(credentials).toString("base64")}\`,
    );
    requestUrl.username = "";
    requestUrl.password = "";
  }
  const response = await fetch(requestUrl, {
    headers,
    signal: AbortSignal.timeout(REMOTE_REQUEST_TIMEOUT_MILLISECONDS),
  });
  if (response.status !== 200) {
    const status =
      response.statusText === ""
        ? String(response.status)
        : \`\${response.status} \${response.statusText}\`;
    let body: string;
    try {
      body = await readLimitedResponse(response, MAXIMUM_REMOTE_ERROR_BYTES);
    } catch (error) {
      throw new Error(
        \`HTTP \${status}: \${error instanceof Error ? error.message : String(error)}\`,
      );
    }
    throw new Error(\`HTTP \${status}: \${body}\`);
  }
  return await readLimitedResponse(response, MAXIMUM_REMOTE_PROFILE_BYTES);
}`, `async function readLimitedResponseBytes(
  response: Response,
  maximumBytes: number,
): Promise<Buffer> {
  const declaredLength = Number(response.headers.get("content-length"));
  if (Number.isFinite(declaredLength) && declaredLength > maximumBytes) {
    throw new Error(\`response exceeds \${maximumBytes} bytes\`);
  }
  if (response.body === null) {
    return Buffer.alloc(0);
  }
  const reader = response.body.getReader();
  const chunks: Buffer[] = [];
  let totalLength = 0;
  for (;;) {
    const result = await reader.read();
    if (result.done) {
      break;
    }
    totalLength += result.value.byteLength;
    if (totalLength > maximumBytes) {
      await reader.cancel();
      throw new Error(\`response exceeds \${maximumBytes} bytes\`);
    }
    chunks.push(Buffer.from(result.value));
  }
  return Buffer.concat(chunks, totalLength);
}

async function readLimitedResponse(
  response: Response,
  maximumBytes: number,
): Promise<string> {
  return (await readLimitedResponseBytes(response, maximumBytes)).toString("utf-8");
}

const AGE_BINARY_HEADER = Buffer.from("age-encryption.org/v1\\n");
const AGE_ARMOR_HEADER = "-----BEGIN AGE ENCRYPTED FILE-----";

function isAgeEncryptedBytes(bytes: Buffer): boolean {
  if (
    bytes.length >= AGE_BINARY_HEADER.length &&
    bytes.subarray(0, AGE_BINARY_HEADER.length).equals(AGE_BINARY_HEADER)
  ) {
    return true;
  }
  let offset = 0;
  if (
    bytes.length >= 3 &&
    bytes[0] === 0xef &&
    bytes[1] === 0xbb &&
    bytes[2] === 0xbf
  ) {
    offset = 3;
  }
  while (
    offset < bytes.length &&
    (bytes[offset] === 0x20 ||
      bytes[offset] === 0x09 ||
      bytes[offset] === 0x0d ||
      bytes[offset] === 0x0a)
  ) {
    offset += 1;
  }
  const headerEnd = offset + AGE_ARMOR_HEADER.length;
  if (headerEnd >= bytes.length) {
    return false;
  }
  if (bytes.subarray(offset, headerEnd).toString("ascii") !== AGE_ARMOR_HEADER) {
    return false;
  }
  return bytes[headerEnd] === 0x0a || bytes[headerEnd] === 0x0d;
}

function decryptAgeContent(bytes: Buffer, secretKey: string): Promise<string> {
  return new Promise((resolvePromise, rejectPromise) => {
    const child = spawn(daemonBinaryPath(), ["decrypt-age"], {
      stdio: "pipe",
      windowsHide: true,
    });
    const stdoutChunks: Buffer[] = [];
    let stdoutLength = 0;
    let stderrText = "";
    let settled = false;
    const finishError = (error: Error) => {
      if (settled) {
        return;
      }
      settled = true;
      clearTimeout(timer);
      child.kill();
      rejectPromise(error);
    };
    const timer = setTimeout(
      () => finishError(new Error("age decryption timed out")),
      AGE_DECRYPT_TIMEOUT_MILLISECONDS,
    );
    const { stdin, stdout, stderr } = child;
    if (stdin === null || stdout === null || stderr === null) {
      finishError(new Error("age decryption pipes unavailable"));
      return;
    }
    child.once("error", (error) => finishError(error));
    stdin.on("error", () => {});
    stdout.on("data", (chunk: Buffer) => {
      stdoutLength += chunk.byteLength;
      if (stdoutLength > MAXIMUM_AGE_PLAINTEXT_BYTES) {
        finishError(
          new Error(\`decrypted age content exceeds \${MAXIMUM_AGE_PLAINTEXT_BYTES} bytes\`),
        );
        return;
      }
      stdoutChunks.push(chunk);
    });
    stderr.setEncoding("utf-8");
    stderr.on("data", (chunk: string) => {
      if (stderrText.length < MAXIMUM_REMOTE_ERROR_BYTES) {
        stderrText = (stderrText + chunk).slice(0, MAXIMUM_REMOTE_ERROR_BYTES);
      }
    });
    child.once("close", (code) => {
      if (settled) {
        return;
      }
      settled = true;
      clearTimeout(timer);
      if (code !== 0) {
        const message = stderrText.trim();
        rejectPromise(
          new Error(message === "" ? \`age decryption failed (exit \${code ?? 1})\` : message),
        );
        return;
      }
      resolvePromise(Buffer.concat(stdoutChunks, stdoutLength).toString("utf-8"));
    });
    stdin.end(
      JSON.stringify({
        secret_key: secretKey,
        data_base64: bytes.toString("base64"),
      }),
    );
  });
}

// Mirrors libbox's HTTPClient (experimental/libbox/http.go): SetURL turns
// URL userinfo into a basic Authorization header, and Execute accepts only
// HTTP 200, reporting other statuses as "HTTP <Status>: <body>".
async function fetchRemoteContent(
  remoteUrl: string,
  ageSecretKey?: string,
): Promise<string> {
  const requestUrl = new URL(remoteUrl);
  requestUrl.hash = "";
  const headers = new Headers({ "User-Agent": userAgent() });
  if (requestUrl.username !== "" || requestUrl.password !== "") {
    const credentials = \`\${decodeURIComponent(requestUrl.username)}:\${decodeURIComponent(requestUrl.password)}\`;
    headers.set(
      "Authorization",
      \`Basic \${Buffer.from(credentials).toString("base64")}\`,
    );
    requestUrl.username = "";
    requestUrl.password = "";
  }
  const response = await fetch(requestUrl, {
    headers,
    signal: AbortSignal.timeout(REMOTE_REQUEST_TIMEOUT_MILLISECONDS),
  });
  if (response.status !== 200) {
    const status =
      response.statusText === ""
        ? String(response.status)
        : \`\${response.status} \${response.statusText}\`;
    let body: string;
    try {
      body = await readLimitedResponse(response, MAXIMUM_REMOTE_ERROR_BYTES);
    } catch (error) {
      throw new Error(
        \`HTTP \${status}: \${error instanceof Error ? error.message : String(error)}\`,
      );
    }
    throw new Error(\`HTTP \${status}: \${body}\`);
  }
  const rawBytes = await readLimitedResponseBytes(
    response,
    MAXIMUM_REMOTE_PROFILE_BYTES,
  );
  const normalizedKey = normalizeAgeSecretKey(ageSecretKey);
  if (normalizedKey !== undefined || isAgeEncryptedBytes(rawBytes)) {
    return await decryptAgeContent(rawBytes, normalizedKey ?? "");
  }
  return rawBytes.toString("utf-8");
}`);
  replaceBlock(profilesFile, `        profile.lastUpdated ?? null,
        nextOrder,
      );
    writeSelectedProfileId(profile.id);
  })();`, `        profile.lastUpdated ?? null,
        nextOrder,
      );
    if (profile.type === "remote") {
      writeProfileAgeKey(store, profile.id, profile.ageSecretKey);
    }
    writeSelectedProfileId(profile.id);
  })();`);
  replaceBlock(profilesFile, `    const remoteContent = await fetchRemoteContent(profile.remoteUrl);`,
    `    const remoteContent = await fetchRemoteContent(
      profile.remoteUrl,
      profile.ageSecretKey,
    );`);
  replaceBlock(profilesFile, `      profile.remoteUrl = init.remoteUrl;
      content = await fetchRemoteContent(init.remoteUrl);`, `      profile.remoteUrl = init.remoteUrl;
      const ageSecretKey = normalizeAgeSecretKey(init.ageSecretKey);
      if (ageSecretKey !== undefined) {
        profile.ageSecretKey = ageSecretKey;
      }
      content = await fetchRemoteContent(init.remoteUrl, ageSecretKey);`);
  replaceBlock(profilesFile, `      let remoteContent: string | null = null;
      if (
        patch.remoteUrl !== undefined &&
        profile.type === "remote" &&
        patch.remoteUrl !== profile.remoteUrl
      ) {
        remoteContent = await fetchRemoteContent(patch.remoteUrl);
        await checkConfig(remoteContent);
        await atomicWriteFile(contentPath(id), remoteContent);
      }
      const store = settingsDatabase();
      store.transaction(() => {
        if (patch.name !== undefined) {
          store
            .prepare("UPDATE profiles SET name = ? WHERE id = ?")
            .run(patch.name, id);
        }
        if (patch.remoteUrl !== undefined && profile.type === "remote") {
          store
            .prepare(
              "UPDATE profiles SET remote_url = ?, last_updated = ? WHERE id = ?",
            )
            .run(
              patch.remoteUrl,
              remoteContent === null
                ? (profile.lastUpdated ?? null)
                : Date.now(),
              id,
            );
        }`, `      let remoteContent: string | null = null;
      const nextRemoteUrl = patch.remoteUrl ?? profile.remoteUrl;
      const nextAgeSecretKey =
        patch.ageSecretKey !== undefined
          ? normalizeAgeSecretKey(patch.ageSecretKey)
          : profile.ageSecretKey;
      const remoteUrlChanged =
        patch.remoteUrl !== undefined && patch.remoteUrl !== profile.remoteUrl;
      const ageSecretKeyChanged =
        patch.ageSecretKey !== undefined &&
        nextAgeSecretKey !== profile.ageSecretKey;
      if (
        profile.type === "remote" &&
        nextRemoteUrl !== undefined &&
        (remoteUrlChanged || ageSecretKeyChanged)
      ) {
        remoteContent = await fetchRemoteContent(
          nextRemoteUrl,
          nextAgeSecretKey,
        );
        await checkConfig(remoteContent);
        await atomicWriteFile(contentPath(id), remoteContent);
      }
      const store = settingsDatabase();
      store.transaction(() => {
        if (patch.name !== undefined) {
          store
            .prepare("UPDATE profiles SET name = ? WHERE id = ?")
            .run(patch.name, id);
        }
        if (
          profile.type === "remote" &&
          (patch.remoteUrl !== undefined || remoteContent !== null)
        ) {
          store
            .prepare(
              "UPDATE profiles SET remote_url = ?, last_updated = ? WHERE id = ?",
            )
            .run(
              nextRemoteUrl ?? null,
              remoteContent === null
                ? (profile.lastUpdated ?? null)
                : Date.now(),
              id,
            );
        }
        if (profile.type === "remote" && patch.ageSecretKey !== undefined) {
          writeProfileAgeKey(store, id, nextAgeSecretKey);
        }`);
  replaceBlock(profilesFile, `      store.transaction(() => {
        store.prepare("DELETE FROM profiles WHERE id = ?").run(id);`, `      store.transaction(() => {
        store.prepare("DELETE FROM profile_age_keys WHERE profile_id = ?").run(id);
        store.prepare("DELETE FROM profiles WHERE id = ?").run(id);`);

  const d = file => `${DASHBOARD}/${file}`;
  replaceBlock(d('src/app/desktop.ts'), `export interface DesktopProfile {
  id: string;
  name: string;
  type: DesktopProfileType;
  remoteUrl?: string;
  autoUpdate: boolean;
  autoUpdateIntervalMinutes: number;
  lastUpdated?: number;
}`, `export interface DesktopProfile {
  id: string;
  name: string;
  type: DesktopProfileType;
  remoteUrl?: string;
  ageSecretKey?: string;
  autoUpdate: boolean;
  autoUpdateIntervalMinutes: number;
  lastUpdated?: number;
}`);
  replaceBlock(d('src/app/desktop.ts'), `export interface DesktopProfileCreate {
  name: string;
  type: DesktopProfileType;
  content?: string;
  remoteUrl?: string;
  autoUpdate?: boolean;
  autoUpdateIntervalMinutes?: number;
}

export interface DesktopProfilePatch {
  name?: string;
  remoteUrl?: string;
  autoUpdate?: boolean;
  autoUpdateIntervalMinutes?: number;
}`, `export interface DesktopProfileCreate {
  name: string;
  type: DesktopProfileType;
  content?: string;
  remoteUrl?: string;
  ageSecretKey?: string;
  autoUpdate?: boolean;
  autoUpdateIntervalMinutes?: number;
}

export interface DesktopProfilePatch {
  name?: string;
  remoteUrl?: string;
  ageSecretKey?: string;
  autoUpdate?: boolean;
  autoUpdateIntervalMinutes?: number;
}`);
  replaceBlock(d('src/app/translations.ts'),
    `  "Auto Update": { "zh-Hans": "自动更新", "zh-Hant": "自動更新", "fa": "به‌روزرسانی خودکار", "ru": "Автообновление" },`,
    `  "Age Secret Key": { "zh-Hans": "Age 私钥", "zh-Hant": "Age 私鑰", "fa": "کلید خصوصی Age", "ru": "Секретный ключ Age" },
  "Optional (AGE-SECRET-KEY-...)": { "zh-Hans": "可选（AGE-SECRET-KEY-...）", "zh-Hant": "可選（AGE-SECRET-KEY-...）", "fa": "اختیاری (AGE-SECRET-KEY-...)", "ru": "Необязательно (AGE-SECRET-KEY-...)" },
  "Auto Update": { "zh-Hans": "自动更新", "zh-Hant": "自動更新", "fa": "به‌روزرسانی خودکار", "ru": "Автообновление" },`);
  const profileViews = d('src/views/ProfileViews.tsx');
  replaceBlock(profileViews, `  QRCode,
  Select,`, `  QRCode,
  SecretInput,
  Select,`);
  replaceBlock(profileViews, `  const [remoteUrl, setRemoteUrl] = useState(props.initial?.remoteUrl ?? "");
  const [autoUpdate, setAutoUpdate] = useState(true);`, `  const [remoteUrl, setRemoteUrl] = useState(props.initial?.remoteUrl ?? "");
  const [ageSecretKey, setAgeSecretKey] = useState("");
  const [autoUpdate, setAutoUpdate] = useState(true);`);
  replaceBlock(profileViews, `        remoteUrl: type === "remote" ? remoteUrl.trim() : undefined,
        autoUpdate: type === "remote" ? autoUpdate : false,`, `        remoteUrl: type === "remote" ? remoteUrl.trim() : undefined,
        ageSecretKey: type === "remote" ? ageSecretKey.trim() || undefined : undefined,
        autoUpdate: type === "remote" ? autoUpdate : false,`);
  replaceBlock(profileViews, `          <Field label={t("URL")}>
            <input
              className="input"
              value={remoteUrl}
              onChange={(event) => setRemoteUrl(event.target.value)}
              placeholder="https://"
            />
          </Field>
          <Toggle label={t("Auto Update")} value={autoUpdate} onChange={setAutoUpdate} />`, `          <Field label={t("URL")}>
            <input
              className="input"
              value={remoteUrl}
              onChange={(event) => setRemoteUrl(event.target.value)}
              placeholder="https://"
            />
          </Field>
          <Field label={t("Age Secret Key")}>
            <SecretInput
              value={ageSecretKey}
              onChange={setAgeSecretKey}
              placeholder={t("Optional (AGE-SECRET-KEY-...)")}
            />
          </Field>
          <Toggle label={t("Auto Update")} value={autoUpdate} onChange={setAutoUpdate} />`);
  replaceBlock(profileViews, `  const [remoteUrl, setRemoteUrl] = useState(profile.remoteUrl ?? "");
  const [autoUpdate, setAutoUpdate] = useState(profile.autoUpdate);`, `  const [remoteUrl, setRemoteUrl] = useState(profile.remoteUrl ?? "");
  const [ageSecretKey, setAgeSecretKey] = useState(profile.ageSecretKey ?? "");
  const [autoUpdate, setAutoUpdate] = useState(profile.autoUpdate);`);
  replaceBlock(profileViews, `    (profile.type === "remote" &&
      (remoteUrl.trim() !== (profile.remoteUrl ?? "") ||
        autoUpdate !== profile.autoUpdate ||`, `    (profile.type === "remote" &&
      (remoteUrl.trim() !== (profile.remoteUrl ?? "") ||
        ageSecretKey.trim() !== (profile.ageSecretKey ?? "") ||
        autoUpdate !== profile.autoUpdate ||`);
  replaceBlock(profileViews, `        remoteUrl: profile.type === "remote" ? remoteUrl.trim() : undefined,
        autoUpdate,`, `        remoteUrl: profile.type === "remote" ? remoteUrl.trim() : undefined,
        ageSecretKey: profile.type === "remote" ? ageSecretKey.trim() : undefined,
        autoUpdate,`);
  replaceBlock(profileViews, `          <Field label={t("URL")}>
            <input
              className="input"
              value={remoteUrl}
              onChange={(event) => setRemoteUrl(event.target.value)}
            />
          </Field>
          <Toggle label={t("Auto Update")} value={autoUpdate} onChange={setAutoUpdate} />`, `          <Field label={t("URL")}>
            <input
              className="input"
              value={remoteUrl}
              onChange={(event) => setRemoteUrl(event.target.value)}
            />
          </Field>
          <Field label={t("Age Secret Key")}>
            <SecretInput
              value={ageSecretKey}
              onChange={setAgeSecretKey}
              placeholder={t("Optional (AGE-SECRET-KEY-...)")}
            />
          </Field>
          <Toggle label={t("Auto Update")} value={autoUpdate} onChange={setAutoUpdate} />`);

  replace('experimental/boxdd/main.go', 'const serviceName = "sing-box-daemon"', 'const serviceName = "sing-box-baidu-daemon"');
  replace('experimental/boxdd/cmd_service_windows.go', '"sing-box Service"', '"sing-box Baidu Service"');
  replace('experimental/boxdd/cmd_service_windows.go', '"Privileged service for sing-box"', '"Privileged service for sing-box Baidu"');
  replace('experimental/boxdd/cmd_service_windows.go', 'C:\\ProgramData\\sing-box-daemon', 'C:\\ProgramData\\sing-box-baidu-daemon');
  replace('experimental/boxdd/server_windows.go', 'Administrators\\sing-box`', 'Administrators\\sing-box-baidu`');
  replace('experimental/boxdd/peer_windows.go', 'applicationExecutableName = "sing-box.exe"', `applicationExecutableName = "${PRODUCT}.exe"`);
  replace('experimental/boxdd/peer_windows.go', 'sing-box-worker.', 'sing-box-baidu-worker.');
  replace('experimental/boxdd/update_windows.go', 'updateProductName      = "sing-box"', `updateProductName      = "${PRODUCT}"`);
  const metadataPath = c('version.json');
  const metadataBefore = readFileSync(join(root, metadataPath), 'utf8');
  const metadata = JSON.parse(metadataBefore);
  assert.match(metadata.go_version, /^go[1-9][0-9]*\.[0-9]+\.[0-9]+$/);
  files.set(metadataPath, { before: metadataBefore, after: JSON.stringify({ ...metadata, version }, null, 2) + '\n' });
  return files;
}

export function validateCustomOutbounds(bytes) {
  for (const name of ['baidu', 'mieru']) {
    assert(bytes.includes(Buffer.from(`github.com/sagernet/sing-box/protocol/${name}.NewOutbound`)),
      `Packaged daemon is missing the ${name} outbound.`);
  }
}

function prepare(root, version) {
  assert(!existsSync(statePath(root)), 'Windows preparation already ran; use a fresh checkout.');
  const head = git(root, 'rev-parse', 'HEAD');
  const tree = git(root, 'rev-parse', 'HEAD^{tree}');
  const gitlink = git(root, 'ls-tree', 'HEAD', CLIENT).split(/\s+/)[2];
  const appSource = git(join(root, CLIENT), 'rev-parse', 'HEAD');
  assert.match(gitlink, /^[a-f0-9]{40}$/);
  assert.equal(appSource, gitlink, 'SFW source must use the upstream stable gitlink.');
  assert.equal(git(join(root, CLIENT), 'status', '--porcelain'), '', 'SFW preparation requires pristine client sources.');
  const dashboardSource = git(join(root, CLIENT), 'ls-tree', 'HEAD', 'dashboard').split(/\s+/)[2];
  assert.equal(git(join(root, DASHBOARD), 'rev-parse', 'HEAD'), dashboardSource,
    'The dashboard source must use the stable desktop gitlink.');
  assert(readFileSync(join(root, 'include/registry.go'), 'utf8').includes('baidu.RegisterOutbound'));
  const patches = planWindowsPatches(root, version);
  const packageMetadata = json(join(root, CLIENT, 'package.json'));
  assert.match(packageMetadata.engines.node, /^[0-9]+\.[0-9]+\.[0-9]+$/);
  assert.match(packageMetadata.packageManager, /^pnpm@[0-9]+\.[0-9]+\.[0-9]+$/);
  const clientMetadata = json(join(root, CLIENT, 'version.json'));
  const upstreamTag = readFileSync(join(root, '.github/baidu-upstream-version'), 'utf8').trim();
  assert.equal(version.split('-')[0], upstreamTag.slice(1));
  // Local annotated tag lets the upstream daemon builder emit exactly the GUI
  // version. It is never pushed and does not change HEAD or the source tree ID.
  const localTag = `v${version}`;
  if (git(root, 'tag', '--list', localTag)) assert.equal(git(root, 'rev-list', '-n', '1', localTag), head);
  else run(root, 'git', ['-c', 'user.name=Baidu CI', '-c', 'user.email=baidu-ci@users.noreply.github.com',
    'tag', '-a', localTag, '-m', 'Local client build version', head]);
  assert.equal(git(root, 'describe', '--tags'), localTag, 'Client and core version tag mismatch.');
  for (const [file, change] of patches) writeFileSync(join(root, file), change.after);
  const state = { schema: 1, head, tree, upstreamTag, appSource, dashboardSource, version, product: PRODUCT,
    generated: [],
    patches: [...patches].map(([file, change]) => ({ file, before: hash(change.before), after: hash(change.after) })) };
  writeFileSync(statePath(root), JSON.stringify(state, null, 2) + '\n');
  output('go_version', clientMetadata.go_version.slice(2));
  output('node_version', packageMetadata.engines.node);
  output('pnpm_version', packageMetadata.packageManager.slice(5));
  output('rust_version', '1.88.0');
  console.log(`Prepared pinned SFW ${appSource.slice(0, 12)} for ${version}; certificate secrets are required.`);
}

export function validateChangedSourceScope(root, state) {
  const rootPaths = state.patches.map(patch => patch.file).filter(file => !file.startsWith(`${CLIENT}/`));
  const dashboardPaths = state.patches.map(patch => patch.file)
    .filter(file => file.startsWith(`${DASHBOARD}/`)).map(file => file.slice(DASHBOARD.length + 1));
  const clientPaths = state.patches.map(patch => patch.file)
    .filter(file => file.startsWith(`${CLIENT}/`) && !file.startsWith(`${DASHBOARD}/`))
    .map(file => file.slice(CLIENT.length + 1));
  // A submodule with only untracked build/cache output is reported dirty by
  // --ignore-submodules=none even when its own tracked diff is empty. This gate
  // binds tracked source changes; check the read-only theme vendor separately.
  const changed = directory => git(directory, 'diff', '--ignore-submodules=untracked', '--name-only', 'HEAD', '--')
    .split(/\r?\n/).filter(Boolean).sort();
  if (state.dashboardSource) {
    const clientDirectory = join(root, CLIENT);
    const headDashboardSource = git(clientDirectory, 'ls-tree', 'HEAD', 'dashboard').split(/\s+/)[2];
    assert.equal(headDashboardSource, state.dashboardSource, 'The SFW HEAD dashboard gitlink changed.');
    const stagedDashboard = git(clientDirectory, 'ls-files', '--stage', '--', 'dashboard').split(/\s+/);
    assert.deepEqual(stagedDashboard, ['160000', state.dashboardSource, '0', 'dashboard'],
      'The SFW index dashboard gitlink changed or is conflicted.');
    assert.equal(git(join(root, DASHBOARD), 'rev-parse', 'HEAD'), state.dashboardSource,
      'The pinned dashboard source changed during packaging.');
    const vendorPath = 'vendor/iterm2-color-schemes';
    const vendorSource = git(join(root, DASHBOARD), 'ls-tree', 'HEAD', vendorPath).split(/\s+/)[2];
    assert.equal(git(join(root, DASHBOARD, vendorPath), 'rev-parse', 'HEAD'), vendorSource,
      'The pinned dashboard theme vendor changed during packaging.');
    assert.equal(git(join(root, DASHBOARD, vendorPath), 'status', '--porcelain', '--untracked-files=all'), '',
      'The dashboard theme vendor must remain pristine during packaging.');
    const generated = state.generated || [];
    for (const output of generated) {
      assert.equal(output.file, GENERATED_ICON_PATHS, 'Unexpected declared dashboard generator output.');
      assert.equal(hash(readFileSync(join(root, output.file))), output.sha256,
        'A declared dashboard generator output changed after generation.');
    }
    const expectedDashboard = [...new Set([
      ...dashboardPaths,
      ...generated.filter(output => output.changed).map(output => output.file.slice(DASHBOARD.length + 1)),
    ])].sort();
    assert.deepEqual(changed(join(root, DASHBOARD)), expectedDashboard,
      'Dashboard tracked changes do not exactly match its declared overlay and generated icon file.');
  }
  assert.deepEqual(changed(root), [...rootPaths, CLIENT].sort(),
    'Root tracked working changes do not exactly match the declared Windows overlay.');
  assertClientOverlayPaths(changed(join(root, CLIENT)), clientPaths, Boolean(state.dashboardSource));
}

export function assertClientOverlayPaths(actual, expected, dashboardChecked) {
  // The parent gitlink's dirty marker is not evidence of a source-content diff:
  // HEAD/index pointers and the nested sources were independently checked above.
  const scoped = dashboardChecked ? actual.filter(file => file !== 'dashboard') : actual;
  assert.deepEqual(scoped.sort(), [...expected].sort(),
    'SFW tracked working changes do not exactly match the declared Windows overlay.');
}

function validateState(root) {
  const state = json(statePath(root));
  assert.equal(state.schema, 1);
  assert.equal(git(root, 'rev-parse', 'HEAD'), state.head);
  assert.equal(git(root, 'rev-parse', 'HEAD^{tree}'), state.tree);
  assert.equal(git(join(root, CLIENT), 'rev-parse', 'HEAD'), state.appSource);
  for (const patch of state.patches) assert.equal(hash(readFileSync(join(root, patch.file))), patch.after, `Modified client patch: ${patch.file}`);
  validateChangedSourceScope(root, state);
  return state;
}

function build(root) {
  assert.equal(process.platform, 'win32', 'SFW installer must be built on a Windows runner.');
  const state = validateState(root);
  assert(existsSync(join(root, CLIENT, 'signing.local.json')), 'Run the Windows signing helper with persistent certificate secrets first.');
  process.env.CSC_IDENTITY_AUTO_DISCOVERY = 'false';
  run(root, 'pnpm', ['-C', CLIENT, 'install', '--frozen-lockfile']);
  // Upstream generation rewrites iconPaths.ts, which is a tracked generated
  // dashboard file. Generate it before packaging and bind that exact output
  // digest; the package command reruns the generator and must reproduce it.
  run(root, 'pnpm', ['-C', DASHBOARD, 'install', '--frozen-lockfile']);
  run(root, 'pnpm', ['-C', DASHBOARD, 'generate']);
  const declaredDashboardPaths = new Set(
    state.patches.map(patch => patch.file)
      .filter(file => file.startsWith(`${DASHBOARD}/`))
      .map(file => file.slice(DASHBOARD.length + 1)),
  );
  const dashboardChanges = git(join(root, DASHBOARD), 'diff', '--ignore-submodules=untracked', '--name-only', 'HEAD', '--')
    .split(/\r?\n/).filter(Boolean);
  const unexpectedDashboardChanges = dashboardChanges.filter(
    file => file !== 'src/components/iconPaths.ts' && !declaredDashboardPaths.has(file),
  );
  assert.deepEqual(unexpectedDashboardChanges, [],
    `Unexpected dashboard generator changes: ${unexpectedDashboardChanges.join(', ')}`);
  state.generated = [{ file: GENERATED_ICON_PATHS, sha256: hash(readFileSync(join(root, GENERATED_ICON_PATHS))),
    command: ['pnpm', '-C', DASHBOARD, 'generate'], changed: dashboardChanges.includes('src/components/iconPaths.ts') }];
  writeFileSync(statePath(root), JSON.stringify(state, null, 2) + '\n');
  validateState(root);
  run(root, 'pnpm', ['-C', CLIENT, 'package:win', '--', 'x64']);
  // Upstream's package command builds cmd/internal/build_boxdd from repository
  // root; its afterPack signs both daemon and Rust module, retaining peer checks.
}

export function portableExecutableMachine(bytes) {
  assert(bytes.length >= 64 && bytes[0] === 0x4d && bytes[1] === 0x5a, 'Not a PE executable.');
  const offset = bytes.readUInt32LE(0x3c);
  assert(offset >= 64 && offset + 6 <= bytes.length && bytes.subarray(offset, offset + 4).equals(Buffer.from('PE\0\0')));
  return bytes.readUInt16LE(offset + 4);
}

export function executableContentDigest(bytes) {
  portableExecutableMachine(bytes);
  const header = bytes.readUInt32LE(0x3c);
  const optional = header + 24;
  const magic = bytes.readUInt16LE(optional);
  assert(magic === 0x20b || magic === 0x10b, 'Unsupported PE optional header.');
  const securityDirectory = optional + (magic === 0x20b ? 112 : 96) + 4 * 8;
  assert(securityDirectory + 8 <= bytes.length);
  const certificateOffset = bytes.readUInt32LE(securityDirectory);
  const certificateSize = bytes.readUInt32LE(securityDirectory + 4);
  assert((certificateOffset === 0 && certificateSize === 0) ||
    (certificateOffset > securityDirectory + 8 && certificateOffset + certificateSize === bytes.length),
  'Unexpected Authenticode overlay.');
  const payload = Buffer.from(bytes.subarray(0, certificateOffset || bytes.length));
  // SignTool changes only these header fields and appends an aligned certificate.
  payload.fill(0, optional + 64, optional + 68);
  payload.fill(0, securityDirectory, securityDirectory + 8);
  const padding = Buffer.alloc((8 - payload.length % 8) % 8);
  return hash(Buffer.concat([payload, padding]));
}

function verify(root) {
  assert.equal(process.platform, 'win32');
  const state = validateState(root);
  const unpacked = join(root, CLIENT, 'release/win-unpacked');
  const app = join(unpacked, `${PRODUCT}.exe`);
  const daemon = join(unpacked, 'resources/daemon/sing-box-daemon.exe');
  const sharingModule = join(unpacked, 'resources/native/windows_share.node');
  const filenames = readdirSync(join(root, CLIENT, 'release')).filter(name => /^SFW-.*-x64\.exe$/.test(name));
  assert.deepEqual(filenames, [`SFW-${state.version}-x64.exe`]);
  const installer = join(root, CLIENT, 'release', filenames[0]);
  assert.equal(run(root, daemon, ['version'], true).split(/\r?\n/)[0], `sing-box-daemon version ${state.version}`,
    'Packaged daemon cannot run or its core version differs from the GUI.');
  for (const executable of [app, daemon, sharingModule]) assert.equal(portableExecutableMachine(readFileSync(executable)), 0x8664);
  validateCustomOutbounds(readFileSync(daemon));
  assert.equal(executableContentDigest(readFileSync(daemon)),
    executableContentDigest(readFileSync(join(root, CLIENT, 'bin/windows/x64/sing-box-daemon.exe'))),
    'Packaged daemon content differs from the daemon built from this fork.');
  // Paths only; credentials stay in runner secret environment and ignored files.
  const signatureMetadataPath = join(dirname(statePath(root)), 'baidu-windows-signatures.json');
  run(root, 'pwsh', ['-NoProfile', '-File', 'tools/baidu-windows-signing.ps1', '-Verify',
    '-ApplicationPath', app, '-DaemonPath', daemon, '-ModulePath', sharingModule,
    '-InstallerPath', installer, '-MetadataPath', signatureMetadataPath]);
  const signatures = json(signatureMetadataPath);
  assert.equal(signatures.product, PRODUCT);
  assert.match(signatures.signerSHA256, /^[a-f0-9]{64}$/);
  verifyWithDaemonTrustPolicy(root, { app, daemon, sharingModule, installer });
  const artifact = { filename: filenames[0], sha256: hash(readFileSync(installer)) };
  const destination = join(root, PACKAGE_DIRECTORY);
  mkdirSync(destination, { recursive: true });
  copyFileSync(installer, join(destination, artifact.filename));
  const receipt = { schema: 1, success: true, head: state.head, tree: state.tree,
    upstreamTag: state.upstreamTag, appSource: state.appSource, dashboardSource: state.dashboardSource,
    generated: state.generated, version: state.version,
    target: 'windows/amd64-gui', checks: CHECKS, signerSHA256: signatures.signerSHA256,
    coreContainsBaidu: true, coreContainsMieru: true, applicationMachine: 'amd64', daemonSHA256: hash(readFileSync(daemon)),
    patches: state.patches, artifacts: [artifact] };
  writeFileSync(join(destination, 'WINDOWS-VALIDATION.json'), JSON.stringify(receipt, null, 2) + '\n');
  console.log(`Verified ${artifact.filename}: AMD64 GUI, custom Baidu daemon, matching self-signed identity.`);
}

function verifyWithDaemonTrustPolicy(root, paths) {
  const fixture = join(root, 'experimental/boxdd/baidu_packaging_ci_test.go');
  assert(!existsSync(fixture), 'Temporary package verification fixture already exists.');
  const environmentNames = ['BAIDU_CI_APPLICATION', 'BAIDU_CI_DAEMON', 'BAIDU_CI_MODULE', 'BAIDU_CI_INSTALLER', 'GOTOOLCHAIN'];
  const previous = new Map(environmentNames.map(name => [name, process.env[name]]));
  // These test entry points run the actual unmodified upstream certificate
  // verifier and layout/update validation. No service is installed or started.
  const source = `//go:build windows
package main
import (
  "crypto/sha256"
  "fmt"
  "os"
  "strings"
  "testing"
  "golang.org/x/sys/windows"
)
func TestBaiduPackagedSignatures(t *testing.T) {
  for _, name := range []string{"BAIDU_CI_APPLICATION", "BAIDU_CI_DAEMON", "BAIDU_CI_MODULE", "BAIDU_CI_INSTALLER"} {
    path := os.Getenv(name)
    handle, err := openLockedExecutable(path)
    if err != nil { t.Fatal(err) }
    signer, err := authenticodeSigner(path, handle)
    windows.CloseHandle(handle)
    if err != nil { t.Fatalf("%s: %v", name, err) }
    if fmt.Sprintf("%x", sha256.Sum256(signer)) != strings.ToLower(os.Getenv("BAIDU_WINDOWS_CERT_SHA256")) {
      t.Fatalf("%s signer differs from the persistent fork identity", name)
    }
  }
  _, application, err := installedApplicationPath(os.Getenv("BAIDU_CI_DAEMON"))
  if err != nil || !strings.EqualFold(application, os.Getenv("BAIDU_CI_APPLICATION")) {
    t.Fatalf("packaged GUI / daemon layout does not match: %s, %v", application, err)
  }
  identity, err := windowsExecutableIdentity(os.Getenv("BAIDU_CI_INSTALLER"))
  if err != nil { t.Fatal(err) }
  if identity.productName != updateProductName { t.Fatal("installer product identity does not match the daemon updater") }
  if err := validateNSISExecutable(os.Getenv("BAIDU_CI_INSTALLER")); err != nil { t.Fatal(err) }
}
`;
  try {
    writeFileSync(fixture, source, { flag: 'wx' });
    process.env.BAIDU_CI_APPLICATION = paths.app;
    process.env.BAIDU_CI_DAEMON = paths.daemon;
    process.env.BAIDU_CI_MODULE = paths.sharingModule;
    process.env.BAIDU_CI_INSTALLER = paths.installer;
    process.env.GOTOOLCHAIN = json(join(root, CLIENT, 'version.json')).go_version;
    const tags = `${readFileSync(join(root, 'release/DEFAULT_BUILD_TAGS_WINDOWS'), 'utf8').trim()},with_external_windivert,with_external_usbip_drivers`;
    const flags = readFileSync(join(root, 'release/LDFLAGS'), 'utf8').trim();
    run(root, 'go', ['test', '-count=1', '-timeout=5m', '-run', '^TestBaiduPackagedSignatures$', '-tags', tags,
      '-ldflags', flags, './experimental/boxdd']);
  } finally {
    rmSync(fixture, { force: true });
    for (const [name, value] of previous) {
      if (value === undefined) delete process.env[name];
      else process.env[name] = value;
    }
  }
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  try {
    const root = process.cwd();
    const [mode, ...args] = process.argv.slice(2);
    if (mode === 'prepare') {
      assert.deepEqual(args.slice(0, 1), ['--version']);
      assert.equal(args.length, 2);
      prepare(root, args[1]);
    } else {
      assert.equal(args.length, 0);
      if (mode === 'build') build(root);
      else if (mode === 'verify') verify(root);
      else throw new Error('Usage: baidu-windows-client.mjs prepare --version <version> | build | verify');
    }
  } catch (error) {
    console.error(error.message);
    process.exitCode = 1;
  }
}
