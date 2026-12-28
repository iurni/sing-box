package winclient

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"github.com/iurni/sing-box/tools/internal/executil"
)

const (
	ClientDir          = "clients/desktop"
	DashboardDir       = "clients/desktop/dashboard"
	GeneratedIconPaths = "clients/desktop/dashboard/src/components/iconPaths.ts"
	Product            = "sing-box Baidu"
	PackageDirectory   = "dist/baidu-windows-packages"
	StateFilename      = "baidu-windows-state.json"
)

var Checks = []string{
	"pinned-sfw-source",
	"fork-update-source",
	"isolated-installation",
	"source-built-baidu-daemon",
	"amd64-pe",
	"matching-authenticode-signatures",
	"installer-product",
}

type FilePatch struct {
	Before string
	After  string
}

type PatchPlan struct {
	Order []string
	Files map[string]FilePatch
}

type PatchRecord struct {
	File   string `json:"file"`
	Before string `json:"before"`
	After  string `json:"after"`
}

type GeneratedRecord struct {
	File    string   `json:"file"`
	SHA256  string   `json:"sha256"`
	Command []string `json:"command"`
	Changed bool     `json:"changed"`
}

type State struct {
	Schema          int               `json:"schema"`
	Head            string            `json:"head"`
	Tree            string            `json:"tree"`
	UpstreamTag     string            `json:"upstreamTag"`
	AppSource       string            `json:"appSource"`
	DashboardSource string            `json:"dashboardSource"`
	Version         string            `json:"version"`
	Product         string            `json:"product"`
	Generated       []GeneratedRecord `json:"generated"`
	Patches         []PatchRecord     `json:"patches"`
}

type signatureMetadata struct {
	Product      string `json:"product"`
	SignerSHA256 string `json:"signerSHA256"`
}

type artifactEntry struct {
	Filename string `json:"filename"`
	SHA256   string `json:"sha256"`
}

type validationReceipt struct {
	Schema              int               `json:"schema"`
	Success             bool              `json:"success"`
	Head                string            `json:"head"`
	Tree                string            `json:"tree"`
	UpstreamTag         string            `json:"upstreamTag"`
	AppSource           string            `json:"appSource"`
	DashboardSource     string            `json:"dashboardSource"`
	Generated           []GeneratedRecord `json:"generated"`
	Version             string            `json:"version"`
	Target              string            `json:"target"`
	Checks              []string          `json:"checks"`
	SignerSHA256        string            `json:"signerSHA256"`
	CoreContainsBaidu   bool              `json:"coreContainsBaidu"`
	CoreContainsMieru   bool              `json:"coreContainsMieru"`
	CoreContainsTsubasa bool              `json:"coreContainsTsubasa"`
	ApplicationMachine  string            `json:"applicationMachine"`
	DaemonSHA256        string            `json:"daemonSHA256"`
	Patches             []PatchRecord     `json:"patches"`
	Artifacts           []artifactEntry   `json:"artifacts"`
}

var (
	reOutputSafe    = regexp.MustCompile(`^[A-Za-z0-9.+-]+$`)
	reClientVersion = regexp.MustCompile(`^\d+\.\d+\.\d+-baidu\.[1-9][0-9]*$`)
	reGoVersion     = regexp.MustCompile(`^go[1-9][0-9]*\.[0-9]+\.[0-9]+$`)
	reGitSHA        = regexp.MustCompile(`^[a-f0-9]{40}$`)
	reNodeVersion   = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	rePnpmVersion   = regexp.MustCompile(`^pnpm@[0-9]+\.[0-9]+\.[0-9]+$`)
	reInstallerName = regexp.MustCompile(`^SFW-.*-x64\.exe$`)
	reHex64         = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func runCmd(root, command string, args []string, extraEnv map[string]string, capture bool) (string, error) {
	// .cmd package shims need a shell on Windows; no untrusted arguments reach this path.
	if runtime.GOOS == "windows" && command == "pnpm" {
		args = append([]string{"/c", "pnpm"}, args...)
		command = "cmd"
	}
	return executil.Run(root, command, args, extraEnv, !capture)
}

func gitCmd(dir string, args ...string) (string, error) {
	return executil.Git(dir, args...)
}

func statePath(root string) (string, error) {
	gitDir, err := gitCmd(root, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.FromSlash(gitDir), StateFilename), nil
}

func writeOutput(name, value string) error {
	if !reOutputSafe.MatchString(value) {
		return fmt.Errorf("unsafe output value for %s: %q", name, value)
	}
	return executil.WriteGitHubOutput(map[string]any{name: value}, false)
}

// PlanWindowsPatches computes every source overlay in memory without touching
// disk. Every patch has an exact expected match count so an upstream stable
// client change stops maintenance for review instead of silently emitting a
// stock or unsafe client.
func PlanWindowsPatches(root, version string) (*PatchPlan, error) {
	if !reClientVersion.MatchString(version) {
		return nil, fmt.Errorf("invalid client version %q", version)
	}
	plan := &PatchPlan{
		Files: make(map[string]FilePatch),
	}
	var firstErr error
	recordFile := func(file string, before, after string) {
		if _, exists := plan.Files[file]; !exists {
			plan.Order = append(plan.Order, file)
			plan.Files[file] = FilePatch{Before: before, After: after}
			return
		}
		entry := plan.Files[file]
		entry.After = after
		plan.Files[file] = entry
	}
	readCurrent := func(file string) (string, error) {
		if entry, exists := plan.Files[file]; exists {
			return entry.After, nil
		}
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			return "", err
		}
		return string(raw), nil
	}
	replaceN := func(file, original, replacement string, count int) {
		if firstErr != nil {
			return
		}
		before, err := readCurrent(file)
		if err != nil {
			firstErr = err
			return
		}
		matches := strings.Count(before, original)
		if matches != count {
			firstErr = fmt.Errorf("Windows client patch drift: %s: expected %d match(es), got %d for %s", file, count, matches, original)
			return
		}
		after := strings.ReplaceAll(before, original, replacement)
		recordFile(file, before, after)
	}
	replace := func(file, original, replacement string) {
		replaceN(file, original, replacement, 1)
	}
	replaceBlock := func(file, original, replacement string) {
		if firstErr != nil {
			return
		}
		source, err := readCurrent(file)
		if err != nil {
			firstErr = err
			return
		}
		newline := "\n"
		if strings.Contains(source, "\r\n") {
			newline = "\r\n"
		}
		replaceN(file, strings.ReplaceAll(original, "\n", newline), strings.ReplaceAll(replacement, "\n", newline), 1)
	}
	c := func(file string) string { return ClientDir + "/" + file }
	d := func(file string) string { return DashboardDir + "/" + file }

	replace(c("electron-builder.yml"), "productName: sing-box", "productName: "+Product)
	replace(c("electron-builder.yml"), "appId: io.nekohasekai.sfw", "appId: io.github.iurni.sfw.baidu")
	replace(c("electron-builder.yml"), "name: sing-box profile", "name: sing-box Baidu profile")
	replace(c("electron-builder.yml"), "description: sing-box profile", "description: sing-box Baidu profile")
	// electron-builder also uses the package name to remove per-user app data.
	replace(c("package.json"), `"name": "sing-box",`, `"name": "sing-box-baidu",`)

	installer := c("build/installer.nsh")
	migration := c("build/installer-data.ps1")
	replace(installer, `Software\SagerNet\sing-box`, `Software\iurni\sing-box-baidu`)
	replace(installer, `Software\Classes\*\shell\Taildrop`, `Software\Classes\*\shell\TaildropBaidu`)
	replace(installer, `WriteRegStr HKLM "${TAILDROP_VERB_REGISTRY_KEY}" "" "$(taildropVerb)"`, `WriteRegStr HKLM "${TAILDROP_VERB_REGISTRY_KEY}" "" "$(taildropVerb) (Baidu)"`)
	replaceN(installer, `$APPDATA\sing-box-daemon`, `$APPDATA\sing-box-baidu-daemon`, 3)
	replaceN(installer, `$APPDATA\sing-box"`, `$APPDATA\sing-box-baidu"`, 4)
	replace(installer, `$APPDATA\sing-box-installer\`, `$APPDATA\sing-box-baidu-installer\`)
	replaceN(installer, `-Name sing-box-daemon`, `-Name sing-box-baidu-daemon`, 3)
	replaceBlock(installer, "  Var dataMigrationPrepared", "  Var dataMigrationPrepared\n  Var restartServiceOnMigrationFailure")
	replace(installer,
		`if (Get-Service -Name sing-box-baidu-daemon -ErrorAction SilentlyContinue) { Stop-Service -Name sing-box-baidu-daemon -Force -ErrorAction Stop; (Get-Service -Name sing-box-baidu-daemon).WaitForStatus([System.ServiceProcess.ServiceControllerStatus]::Stopped, [TimeSpan]::FromSeconds(10)) }`,
		`try { $$service = Get-Service -Name sing-box-baidu-daemon -ErrorAction SilentlyContinue; if (!$$service) { exit 0 }; $$wasRunning = $$service.Status -eq [System.ServiceProcess.ServiceControllerStatus]::Running; if ($$service.Status -ne [System.ServiceProcess.ServiceControllerStatus]::Stopped) { Stop-Service -InputObject $$service -ErrorAction Stop; $$service.WaitForStatus([System.ServiceProcess.ServiceControllerStatus]::Stopped, [TimeSpan]::FromSeconds(10)) }; if ($$wasRunning) { exit 10 } } catch { Write-Error $$_; exit 1 }`)
	replaceBlock(installer, `  ${if} $1 != 0
    Abort "$(stopServiceFailed)"
  ${endif}`, `  StrCpy $restartServiceOnMigrationFailure 0
  ${if} $1 == 10
    StrCpy $restartServiceOnMigrationFailure 1
  ${elseif} $1 != 0
    Abort "$(stopServiceFailed)"
  ${endif}`)

	replace(migration, `"sing-box-installer"`, `"sing-box-baidu-installer"`)
	replace(migration, `"AppData\Roaming\sing-box"`, `"AppData\Roaming\sing-box-baidu"`)
	// All earlier Baidu builds used the fork's profile directory, including
	// installs without a layout record. Never import the official legacy profile.
	replaceBlock(migration, "            LegacyDataPath = Join-Path $profilePath \"AppData\\Roaming\\sing-box-for-desktop\"\n", "")
	if firstErr == nil {
		migSrc := plan.Files[migration].After
		start := strings.Index(migSrc, "function Resolve-LegacyApplicationDataProfile(")
		end := -1
		if start >= 0 {
			if rel := strings.Index(migSrc[start:], "function Get-ApplicationDataCopy"); rel >= 0 {
				end = start + rel
			}
		}
		if start < 0 || end < 0 {
			return nil, errors.New("Windows client patch drift: legacy profile resolver")
		}
		replace(migration, migSrc[start:end], "")
	}
	replaceBlock(migration, `    if ($MigrateLegacyData) {
        $profile = Resolve-LegacyApplicationDataProfile $profiles
        if ($null -eq $profile) {
            return $null
        }
        $source = $profile.LegacyDataPath
    } elseif ([string]::IsNullOrWhiteSpace($PreviousDirectory)) {`,
		`    if ($MigrateLegacyData -or [string]::IsNullOrWhiteSpace($PreviousDirectory)) {`)
	// A failed Prepare is immediately rolled back. Record a destination only
	// after checking it's safe to clear, so rollback cannot erase existing data.
	replaceBlock(migration, `function Copy-VerifiedDirectoryTree`, `function Assert-EmptyMigrationTarget([string]$Path) {
    Assert-NormalDirectoryTree $Path
    if (-not (Test-DirectoryEmpty $Path)) {
        throw "The migration target is not empty: $Path"
    }
}

function Copy-VerifiedDirectoryTree`)
	replaceBlock(migration, `    if ($State.DaemonChanged) {
        Remove-NormalDirectoryTree $State.DaemonDataDirectory`, `    if ($State.DaemonCopyStarted) {
        Remove-NormalDirectoryTree $State.DaemonDataDirectory`)
	replaceBlock(migration, `        DaemonChanged = $daemonChanged
        ApplicationCopies = @()`, `        DaemonChanged = $daemonChanged
        DaemonCopyStarted = $false
        ApplicationCopies = @()`)
	replaceBlock(migration, `            $state.ApplicationCopies = @($copy)`, `            Assert-EmptyMigrationTarget $copy.Target
            $state.ApplicationCopies = @($copy)`)
	replaceBlock(migration, `        Copy-VerifiedDirectoryTree $PreviousDaemonDataDirectory $DaemonDataDirectory`, `        Assert-EmptyMigrationTarget $DaemonDataDirectory
        $state.DaemonCopyStarted = $true
        Write-TransitionState $state
        Copy-VerifiedDirectoryTree $PreviousDaemonDataDirectory $DaemonDataDirectory`)
	replaceBlock(migration, `    if ($State.DaemonChanged) {
        Remove-NormalDirectoryTree $State.PreviousDaemonDataDirectory`, `    if ($State.DaemonCopyStarted) {
        Remove-NormalDirectoryTree $State.PreviousDaemonDataDirectory`)

	replaceBlock(installer, `      StrCpy $2 $1
      !insertmacro executeDataTransition "Rollback"
      StrCpy $1 $2`, `      StrCpy $2 $1
      DetailPrint "$0"
      !insertmacro executeDataTransition "Rollback"
      ${if} $1 != 0
        DetailPrint "$0"
      ${endif}
      ${if} $restartServiceOnMigrationFailure == 1
        nsExec::ExecToLog '"$SYSDIR\sc.exe" start sing-box-baidu-daemon'
        Pop $1
      ${endif}
      StrCpy $1 $2`)
	// A no-op upgrade has no transition to commit. Initializing the journal
	// every time needlessly creates a protected ProgramData directory.
	replaceBlock(installer, `  ${if} $dataMigrationPrepared == 1
    DetailPrint "$(completingDataMigration)"
  ${endif}
  !insertmacro executeDataTransition "Commit"
  ${if} $1 != 0
    MessageBox MB_OK|MB_ICONEXCLAMATION "$(dataMigrationCleanupFailed)"
  ${endif}`, `  ${if} $dataMigrationPrepared == 1
    DetailPrint "$(completingDataMigration)"
    !insertmacro executeDataTransition "Commit"
    ${if} $1 != 0
      DetailPrint "$0"
      MessageBox MB_OK|MB_ICONEXCLAMATION "$(dataMigrationCleanupFailed)"
    ${endif}
  ${endif}`)

	preflight := c("build/installer-preflight.ps1")
	replaceBlock(installer, `        Abort "$(removeServiceFailed)"
      ${endif}
    ${endif}
    !insertmacro unregisterTaildropVerb`, `        Abort "$(removeServiceFailed)"
      ${endif}
    ${else}
      # A missing daemon cannot release its service. Report the incomplete install.
      nsExec::ExecToLog '"$SYSDIR\sc.exe" query sing-box-baidu-daemon'
      Pop $1
      ${if} $1 != 1060
        ${if} $1 == 0
          StrCpy $1 2
        ${endif}
        StrCpy $3 "$0"
        SetErrorLevel 2
        Abort "$(removeServiceFailed)"
      ${endif}
    ${endif}
    !insertmacro unregisterTaildropVerb`)
	replaceN(preflight, `"sing-box-daemon"`, `"sing-box-baidu-daemon"`, 2)
	replaceBlock(preflight, `    if ($DeleteDataDirectories) {
        Remove-WorkingDirectoryTree $workingDirectory
        if (Test-Path -LiteralPath $workingDirectory) {
            Exit-Installer 31
        }
        if (-not [string]::IsNullOrWhiteSpace($ApplicationDataDirectory)) {`, `    if ($DeleteDataDirectories) {
        $hasApplicationData = -not [string]::IsNullOrWhiteSpace($ApplicationDataDirectory) -and
            (Test-Path -LiteralPath $ApplicationDataDirectory)
        if ($hasApplicationData) {`)
	replaceBlock(preflight, `            if ($directoryID -ne $InstallationID) {`,
		`            if ([string]::IsNullOrWhiteSpace($InstallationID) -or $directoryID -ne $InstallationID) {`)
	replaceBlock(preflight, `            Remove-WorkingDirectoryTree $ApplicationDataDirectory`, `        }
        Remove-WorkingDirectoryTree $workingDirectory
        if (Test-Path -LiteralPath $workingDirectory) {
            Exit-Installer 31
        }
        if ($hasApplicationData) {
            Remove-WorkingDirectoryTree $ApplicationDataDirectory`)

	replace(c("src/main/installationLayout.ts"), `SOFTWARE\SagerNet\sing-box`, `SOFTWARE\iurni\sing-box-baidu`)
	replace(c("src/main/installationLayout.ts"), `"sing-box-daemon"`, `"sing-box-baidu-daemon"`)
	replace(c("src/main/applicationPaths.ts"), `join(app.getPath("appData"), "sing-box")`, `join(app.getPath("appData"), "sing-box-baidu")`)
	replaceN(c("src/main/applicationPaths.ts"), `C:\\ProgramData\\sing-box-daemon`, `C:\\ProgramData\\sing-box-baidu-daemon`, 2)
	replace(c("src/main/index.ts"), `"io.nekohasekai.sfw"`, `"io.github.iurni.sfw.baidu"`)
	// Do not take over the official client's protocol association on first start,
	// while still accepting internal sing-box:taildrop notification URLs from the daemon.
	replace(c("src/main/index.ts"), `app.setAsDefaultProtocolClient("sing-box")`, `app.setAsDefaultProtocolClient("sing-box-baidu")`)
	replace(c("src/main/index.ts"), `if (parsed.protocol !== "sing-box:")`, `if (parsed.protocol !== "sing-box-baidu:" && parsed.protocol !== "sing-box:")`)
	replace(c("src/main/index.ts"), "new URL(`sing-box://${parsed.pathname}${parsed.search}${parsed.hash}`)", "new URL(`${parsed.protocol}//${parsed.pathname}${parsed.search}${parsed.hash}`)")
	replace(c("src/main/index.ts"), `argument.startsWith("sing-box://")`, `argument.startsWith("sing-box-baidu://")`)
	replace(c("src/main/updates.ts"), `https://api.github.com/repos/SagerNet/sing-box/releases`, `https://api.github.com/repos/iurni/sing-box/releases`)
	replace(c("src/main/updates.ts"), `const APP_IS_PRERELEASE = prerelease(__APP_VERSION__) !== null;`,
		`const APP_IS_PRERELEASE = !/^\d+\.\d+\.\d+-baidu\.\d+$/.test(__APP_VERSION__) && prerelease(__APP_VERSION__) !== null;`)
	replaceN(c("src/main/worker.ts"), `sing-box-worker.`, `sing-box-baidu-worker.`, 2)
	replace(c("src/main/worker.ts"), `http://sing-box-worker`, `http://sing-box-baidu-worker`)
	replace(c("src/main/daemon.ts"), `Administrators\\sing-box"`, `Administrators\\sing-box-baidu"`)

	replaceBlock(c("src/main/database.ts"), `    CREATE TABLE IF NOT EXISTS remote_servers (
      id TEXT PRIMARY KEY,
      name TEXT NOT NULL,
      url TEXT NOT NULL,
      secret TEXT NOT NULL,
      item_order INTEGER NOT NULL
    );`+"`"+`,`, `    CREATE TABLE IF NOT EXISTS remote_servers (
      id TEXT PRIMARY KEY,
      name TEXT NOT NULL,
      url TEXT NOT NULL,
      secret TEXT NOT NULL,
      item_order INTEGER NOT NULL
    );
    CREATE TABLE IF NOT EXISTS profile_age_keys (
      profile_id TEXT PRIMARY KEY,
      secret_key TEXT NOT NULL
    );`+"`"+`,`)

	replaceBlock(c("src/shared/ipc.ts"), `export interface ProfileMetadata {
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
}`)
	replaceBlock(c("src/shared/ipc.ts"), `export interface ProfileCreate {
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
}`)

	profilesFile := c("src/main/profiles.ts")
	replaceBlock(profilesFile, `import { copyFile, mkdir, readFile, rename, unlink, writeFile } from "node:fs/promises";`,
		`import { spawn } from "node:child_process";
import { copyFile, mkdir, readFile, rename, unlink, writeFile } from "node:fs/promises";`)
	replaceBlock(profilesFile, `import { Preference, settingsDatabase } from "./database";`,
		`import { Preference, settingsDatabase } from "./database";
import { daemonBinaryPath } from "./repair";`)
	replaceBlock(profilesFile, `const MAXIMUM_REMOTE_PROFILE_BYTES = 16 * 1024 * 1024;`,
		`const MAXIMUM_REMOTE_PROFILE_BYTES = 16 * 1024 * 1024;
const MAXIMUM_AGE_PLAINTEXT_BYTES = 64 * 1024 * 1024;
const AGE_DECRYPT_TIMEOUT_MILLISECONDS = 15_000;`)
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
    throw new Error(`+"`profile not found: ${id}`"+`);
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
        `+"`INSERT INTO profile_age_keys (profile_id, secret_key) VALUES (?, ?)\n         ON CONFLICT(profile_id) DO UPDATE SET secret_key = excluded.secret_key`"+`,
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
    throw new Error(`+"`profile not found: ${id}`"+`);
  }
  return profileFromRow(row, loadProfileAgeKey(id));
}`)

	replaceBlock(profilesFile, `async function readLimitedResponse(
  response: Response,
  maximumBytes: number,
): Promise<string> {
  const declaredLength = Number(response.headers.get("content-length"));
  if (Number.isFinite(declaredLength) && declaredLength > maximumBytes) {
    throw new Error(`+"`response exceeds ${maximumBytes} bytes`"+`);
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
      throw new Error(`+"`response exceeds ${maximumBytes} bytes`"+`);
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
    const credentials = `+"`${decodeURIComponent(requestUrl.username)}:${decodeURIComponent(requestUrl.password)}`"+`;
    headers.set(
      "Authorization",
      `+"`Basic ${Buffer.from(credentials).toString(\"base64\")}`"+`,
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
        : `+"`${response.status} ${response.statusText}`"+`;
    let body: string;
    try {
      body = await readLimitedResponse(response, MAXIMUM_REMOTE_ERROR_BYTES);
    } catch (error) {
      throw new Error(
        `+"`HTTP ${status}: ${error instanceof Error ? error.message : String(error)}`"+`,
      );
    }
    throw new Error(`+"`HTTP ${status}: ${body}`"+`);
  }
  return await readLimitedResponse(response, MAXIMUM_REMOTE_PROFILE_BYTES);
}`, `async function readLimitedResponseBytes(
  response: Response,
  maximumBytes: number,
): Promise<Buffer> {
  const declaredLength = Number(response.headers.get("content-length"));
  if (Number.isFinite(declaredLength) && declaredLength > maximumBytes) {
    throw new Error(`+"`response exceeds ${maximumBytes} bytes`"+`);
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
      throw new Error(`+"`response exceeds ${maximumBytes} bytes`"+`);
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

const AGE_BINARY_HEADER = Buffer.from("age-encryption.org/v1\n");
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
          new Error(`+"`decrypted age content exceeds ${MAXIMUM_AGE_PLAINTEXT_BYTES} bytes`"+`),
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
          new Error(message === "" ? `+"`age decryption failed (exit ${code ?? 1})`"+` : message),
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
    const credentials = `+"`${decodeURIComponent(requestUrl.username)}:${decodeURIComponent(requestUrl.password)}`"+`;
    headers.set(
      "Authorization",
      `+"`Basic ${Buffer.from(credentials).toString(\"base64\")}`"+`,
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
        : `+"`${response.status} ${response.statusText}`"+`;
    let body: string;
    try {
      body = await readLimitedResponse(response, MAXIMUM_REMOTE_ERROR_BYTES);
    } catch (error) {
      throw new Error(
        `+"`HTTP ${status}: ${error instanceof Error ? error.message : String(error)}`"+`,
      );
    }
    throw new Error(`+"`HTTP ${status}: ${body}`"+`);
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
}`)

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
  })();`)
	replaceBlock(profilesFile, `    const remoteContent = await fetchRemoteContent(profile.remoteUrl);`,
		`    const remoteContent = await fetchRemoteContent(
      profile.remoteUrl,
      profile.ageSecretKey,
    );`)
	replaceBlock(profilesFile, `      profile.remoteUrl = init.remoteUrl;
      content = await fetchRemoteContent(init.remoteUrl);`, `      profile.remoteUrl = init.remoteUrl;
      const ageSecretKey = normalizeAgeSecretKey(init.ageSecretKey);
      if (ageSecretKey !== undefined) {
        profile.ageSecretKey = ageSecretKey;
      }
      content = await fetchRemoteContent(init.remoteUrl, ageSecretKey);`)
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
        }`)
	replaceBlock(profilesFile, `      store.transaction(() => {
        store.prepare("DELETE FROM profiles WHERE id = ?").run(id);`, `      store.transaction(() => {
        store.prepare("DELETE FROM profile_age_keys WHERE profile_id = ?").run(id);
        store.prepare("DELETE FROM profiles WHERE id = ?").run(id);`)

	replaceBlock(d("src/app/desktop.ts"), `export interface DesktopProfile {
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
}`)
	replaceBlock(d("src/app/desktop.ts"), `export interface DesktopProfileCreate {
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
}`)
	replaceBlock(d("src/app/translations.ts"),
		`  "Auto Update": { "zh-Hans": "自动更新", "zh-Hant": "自動更新", "fa": "به‌روزرسانی خودکار", "ru": "Автообновление" },`,
		`  "Age Secret Key": { "zh-Hans": "Age 私钥", "zh-Hant": "Age 私鑰", "fa": "کلید خصوصی Age", "ru": "Секретный ключ Age" },
  "Optional (AGE-SECRET-KEY-...)": { "zh-Hans": "可选（AGE-SECRET-KEY-...）", "zh-Hant": "可選（AGE-SECRET-KEY-...）", "fa": "اختیاری (AGE-SECRET-KEY-...)", "ru": "Необязательно (AGE-SECRET-KEY-...)" },
  "Auto Update": { "zh-Hans": "自动更新", "zh-Hant": "自動更新", "fa": "به‌روزرسانی خودکار", "ru": "Автообновление" },`)

	profileViews := d("src/views/ProfileViews.tsx")
	replaceBlock(profileViews, `  QRCode,
  Select,`, `  QRCode,
  SecretInput,
  Select,`)
	replaceBlock(profileViews, `  const [remoteUrl, setRemoteUrl] = useState(props.initial?.remoteUrl ?? "");
  const [autoUpdate, setAutoUpdate] = useState(true);`, `  const [remoteUrl, setRemoteUrl] = useState(props.initial?.remoteUrl ?? "");
  const [ageSecretKey, setAgeSecretKey] = useState("");
  const [autoUpdate, setAutoUpdate] = useState(true);`)
	replaceBlock(profileViews, `        remoteUrl: type === "remote" ? remoteUrl.trim() : undefined,
        autoUpdate: type === "remote" ? autoUpdate : false,`, `        remoteUrl: type === "remote" ? remoteUrl.trim() : undefined,
        ageSecretKey: type === "remote" ? ageSecretKey.trim() || undefined : undefined,
        autoUpdate: type === "remote" ? autoUpdate : false,`)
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
          <Toggle label={t("Auto Update")} value={autoUpdate} onChange={setAutoUpdate} />`)
	replaceBlock(profileViews, `  const [remoteUrl, setRemoteUrl] = useState(profile.remoteUrl ?? "");
  const [autoUpdate, setAutoUpdate] = useState(profile.autoUpdate);`, `  const [remoteUrl, setRemoteUrl] = useState(profile.remoteUrl ?? "");
  const [ageSecretKey, setAgeSecretKey] = useState(profile.ageSecretKey ?? "");
  const [autoUpdate, setAutoUpdate] = useState(profile.autoUpdate);`)
	replaceBlock(profileViews, `    (profile.type === "remote" &&
      (remoteUrl.trim() !== (profile.remoteUrl ?? "") ||
        autoUpdate !== profile.autoUpdate ||`, `    (profile.type === "remote" &&
      (remoteUrl.trim() !== (profile.remoteUrl ?? "") ||
        ageSecretKey.trim() !== (profile.ageSecretKey ?? "") ||
        autoUpdate !== profile.autoUpdate ||`)
	replaceBlock(profileViews, `        remoteUrl: profile.type === "remote" ? remoteUrl.trim() : undefined,
        autoUpdate,`, `        remoteUrl: profile.type === "remote" ? remoteUrl.trim() : undefined,
        ageSecretKey: profile.type === "remote" ? ageSecretKey.trim() : undefined,
        autoUpdate,`)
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
          <Toggle label={t("Auto Update")} value={autoUpdate} onChange={setAutoUpdate} />`)

	replace("experimental/boxdd/main.go", `const serviceName = "sing-box-daemon"`, `const serviceName = "sing-box-baidu-daemon"`)
	replace("experimental/boxdd/cmd_service_windows.go", `"sing-box Service"`, `"sing-box Baidu Service"`)
	replace("experimental/boxdd/cmd_service_windows.go", `"Privileged service for sing-box"`, `"Privileged service for sing-box Baidu"`)
	replace("experimental/boxdd/cmd_service_windows.go", `C:\ProgramData\sing-box-daemon`, `C:\ProgramData\sing-box-baidu-daemon`)
	replace("experimental/boxdd/server_windows.go", "Administrators\\sing-box`", "Administrators\\sing-box-baidu`")
	replace("experimental/boxdd/peer_windows.go", `applicationExecutableName = "sing-box.exe"`, fmt.Sprintf(`applicationExecutableName = "%s.exe"`, Product))
	replace("experimental/boxdd/peer_windows.go", `sing-box-worker.`, `sing-box-baidu-worker.`)
	replace("experimental/boxdd/update_windows.go", `updateProductName      = "sing-box"`, fmt.Sprintf(`updateProductName      = "%s"`, Product))

	if firstErr != nil {
		return nil, firstErr
	}

	metadataPath := c("version.json")
	metadataBeforeBytes, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(metadataPath)))
	if err != nil {
		return nil, err
	}
	metadataBefore := string(metadataBeforeBytes)
	var metadataMap map[string]any
	if err := json.Unmarshal(metadataBeforeBytes, &metadataMap); err != nil {
		return nil, err
	}
	goVer, _ := metadataMap["go_version"].(string)
	if !reGoVersion.MatchString(goVer) {
		return nil, fmt.Errorf("invalid go_version in %s: %q", metadataPath, goVer)
	}
	var metadataAfterBytes []byte
	if len(metadataMap) == 2 && metadataMap["version"] != nil {
		ordered := struct {
			Version   string `json:"version"`
			GoVersion string `json:"go_version"`
		}{Version: version, GoVersion: goVer}
		metadataAfterBytes, err = json.MarshalIndent(ordered, "", "  ")
	} else {
		metadataMap["version"] = version
		metadataAfterBytes, err = json.MarshalIndent(metadataMap, "", "  ")
	}
	if err != nil {
		return nil, err
	}
	recordFile(metadataPath, metadataBefore, string(metadataAfterBytes)+"\n")
	return plan, nil
}

func ValidateCustomOutbounds(data []byte) error {
	for _, name := range []string{"baidu", "mieru", "tsubasa"} {
		if !bytes.Contains(data, []byte("github.com/sagernet/sing-box/protocol/"+name+".NewOutbound")) {
			return fmt.Errorf("Packaged daemon is missing the %s outbound.", name)
		}
	}
	for _, name := range []string{"mieru", "tsubasa"} {
		if !bytes.Contains(data, []byte("github.com/sagernet/sing-box/protocol/"+name+".NewInbound")) {
			return fmt.Errorf("Packaged daemon is missing the %s inbound.", name)
		}
	}
	return nil
}

var reRustToolchainChannel = regexp.MustCompile(`(?m)^\s*channel\s*=\s*"([^"]+)"`)

func readRustVersion(clientRoot string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(clientRoot, "rust-toolchain.toml"))
	if err != nil {
		return "", err
	}
	m := reRustToolchainChannel.FindStringSubmatch(string(raw))
	if m == nil || strings.TrimSpace(m[1]) == "" {
		return "", errors.New("rust-toolchain.toml is missing channel")
	}
	return strings.TrimSpace(m[1]), nil
}

func prepare(root, version string) error {
	sp, err := statePath(root)
	if err != nil {
		return err
	}
	if _, err := os.Stat(sp); err == nil {
		return errors.New("Windows preparation already ran; use a fresh checkout.")
	}
	head, err := gitCmd(root, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	tree, err := gitCmd(root, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return err
	}
	lsTree, err := gitCmd(root, "ls-tree", "HEAD", ClientDir)
	if err != nil {
		return err
	}
	lsFields := strings.Fields(lsTree)
	if len(lsFields) < 3 {
		return errors.New("failed to read pinned SFW gitlink")
	}
	gitlink := lsFields[2]
	if !reGitSHA.MatchString(gitlink) {
		return fmt.Errorf("invalid SFW gitlink: %q", gitlink)
	}
	clientRoot := filepath.Join(root, filepath.FromSlash(ClientDir))
	appSource, err := gitCmd(clientRoot, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if appSource != gitlink {
		return errors.New("SFW source must use the upstream stable gitlink.")
	}
	clientStatus, err := gitCmd(clientRoot, "status", "--porcelain")
	if err != nil {
		return err
	}
	if clientStatus != "" {
		return errors.New("SFW preparation requires pristine client sources.")
	}
	dashTree, err := gitCmd(clientRoot, "ls-tree", "HEAD", "dashboard")
	if err != nil {
		return err
	}
	dashFields := strings.Fields(dashTree)
	if len(dashFields) < 3 {
		return errors.New("failed to read dashboard gitlink")
	}
	dashboardSource := dashFields[2]
	dashboardHead, err := gitCmd(filepath.Join(root, filepath.FromSlash(DashboardDir)), "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if dashboardHead != dashboardSource {
		return errors.New("The dashboard source must use the stable desktop gitlink.")
	}
	registryBytes, err := os.ReadFile(filepath.Join(root, "include", "registry.go"))
	if err != nil {
		return err
	}
	if !strings.Contains(string(registryBytes), "baidu.RegisterOutbound") {
		return errors.New("include/registry.go is missing baidu.RegisterOutbound")
	}
	plan, err := PlanWindowsPatches(root, version)
	if err != nil {
		return err
	}
	var pkgMeta struct {
		Engines struct {
			Node string `json:"node"`
		} `json:"engines"`
		PackageManager string `json:"packageManager"`
	}
	if err := executil.ReadJSON(filepath.Join(clientRoot, "package.json"), &pkgMeta); err != nil {
		return err
	}
	if !reNodeVersion.MatchString(pkgMeta.Engines.Node) {
		return fmt.Errorf("unexpected desktop engines.node: %q", pkgMeta.Engines.Node)
	}
	if !rePnpmVersion.MatchString(pkgMeta.PackageManager) {
		return fmt.Errorf("unexpected desktop packageManager: %q", pkgMeta.PackageManager)
	}
	var clientMeta struct {
		GoVersion string `json:"go_version"`
	}
	if err := executil.ReadJSON(filepath.Join(clientRoot, "version.json"), &clientMeta); err != nil {
		return err
	}
	upstreamBytes, err := os.ReadFile(filepath.Join(root, ".github", "baidu-upstream-version"))
	if err != nil {
		return err
	}
	upstreamTag := strings.TrimSpace(string(upstreamBytes))
	if strings.SplitN(version, "-", 2)[0] != strings.TrimPrefix(upstreamTag, "v") {
		return fmt.Errorf("version %s does not match upstream tag %s", version, upstreamTag)
	}
	// Local annotated tag lets the upstream daemon builder emit exactly the GUI
	// version. It is never pushed and does not change HEAD or the source tree ID.
	localTag := "v" + version
	existingTag, err := gitCmd(root, "tag", "--list", localTag)
	if err != nil {
		return err
	}
	if existingTag != "" {
		tagCommit, err := gitCmd(root, "rev-list", "-n", "1", localTag)
		if err != nil {
			return err
		}
		if tagCommit != head {
			return fmt.Errorf("local tag %s points to %s instead of %s", localTag, tagCommit, head)
		}
	} else {
		if _, err := runCmd(root, "git", []string{
			"-c", "user.name=Baidu CI",
			"-c", "user.email=baidu-ci@users.noreply.github.com",
			"tag", "-a", localTag, "-m", "Local client build version", head,
		}, nil, false); err != nil {
			return err
		}
	}
	described, err := gitCmd(root, "describe", "--tags")
	if err != nil {
		return err
	}
	if described != localTag {
		return fmt.Errorf("Client and core version tag mismatch: %s != %s", described, localTag)
	}
	patches := make([]PatchRecord, 0, len(plan.Order))
	for _, file := range plan.Order {
		change := plan.Files[file]
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(file)), []byte(change.After), 0o644); err != nil {
			return err
		}
		patches = append(patches, PatchRecord{
			File:   file,
			Before: executil.SHA256Bytes([]byte(change.Before)),
			After:  executil.SHA256Bytes([]byte(change.After)),
		})
	}
	state := State{
		Schema:          1,
		Head:            head,
		Tree:            tree,
		UpstreamTag:     upstreamTag,
		AppSource:       appSource,
		DashboardSource: dashboardSource,
		Version:         version,
		Product:         Product,
		Generated:       []GeneratedRecord{},
		Patches:         patches,
	}
	if err := executil.WriteJSON(sp, state, 0o644); err != nil {
		return err
	}
	if err := writeOutput("go_version", strings.TrimPrefix(clientMeta.GoVersion, "go")); err != nil {
		return err
	}
	if err := writeOutput("node_version", pkgMeta.Engines.Node); err != nil {
		return err
	}
	if err := writeOutput("pnpm_version", strings.TrimPrefix(pkgMeta.PackageManager, "pnpm@")); err != nil {
		return err
	}
	rustVersion, err := readRustVersion(filepath.Join(root, filepath.FromSlash(ClientDir)))
	if err != nil {
		return err
	}
	if err := writeOutput("rust_version", rustVersion); err != nil {
		return err
	}
	fmt.Printf("Prepared pinned SFW %s for %s; certificate secrets are required.\n", appSource[:12], version)
	return nil
}

func nonEmptySortedLines(s string) []string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	sort.Strings(out)
	return out
}

func changedFiles(dir string) ([]string, error) {
	// A submodule with only untracked build/cache output is reported dirty by
	// --ignore-submodules=none even when its own tracked diff is empty. This gate
	// binds tracked source changes; check the read-only theme vendor separately.
	out, err := gitCmd(dir, "diff", "--ignore-submodules=untracked", "--name-only", "HEAD", "--")
	if err != nil {
		return nil, err
	}
	return nonEmptySortedLines(out), nil
}

func AssertClientOverlayPaths(actual, expected []string, dashboardChecked bool) error {
	// The parent gitlink's dirty marker is not evidence of a source-content diff:
	// HEAD/index pointers and the nested sources were independently checked above.
	scoped := make([]string, 0, len(actual))
	for _, f := range actual {
		if dashboardChecked && f == "dashboard" {
			continue
		}
		scoped = append(scoped, f)
	}
	exp := append([]string{}, expected...)
	sort.Strings(scoped)
	sort.Strings(exp)
	if len(scoped) == 0 && len(exp) == 0 {
		return nil
	}
	if !reflect.DeepEqual(scoped, exp) {
		return fmt.Errorf("SFW tracked working changes do not exactly match the declared Windows overlay: got %v, want %v", scoped, exp)
	}
	return nil
}

func ValidateChangedSourceScope(root string, state State) error {
	var rootPaths, dashboardPaths, clientPaths []string
	clientPrefix := ClientDir + "/"
	dashboardPrefix := DashboardDir + "/"
	for _, p := range state.Patches {
		switch {
		case !strings.HasPrefix(p.File, clientPrefix):
			rootPaths = append(rootPaths, p.File)
		case strings.HasPrefix(p.File, dashboardPrefix):
			dashboardPaths = append(dashboardPaths, strings.TrimPrefix(p.File, dashboardPrefix))
		default:
			clientPaths = append(clientPaths, strings.TrimPrefix(p.File, clientPrefix))
		}
	}
	clientDirectory := filepath.Join(root, filepath.FromSlash(ClientDir))
	dashboardDirectory := filepath.Join(root, filepath.FromSlash(DashboardDir))
	if state.DashboardSource != "" {
		headTree, err := gitCmd(clientDirectory, "ls-tree", "HEAD", "dashboard")
		if err != nil {
			return err
		}
		fields := strings.Fields(headTree)
		if len(fields) < 3 || fields[2] != state.DashboardSource {
			return errors.New("The SFW HEAD dashboard gitlink changed.")
		}
		stagedLine, err := gitCmd(clientDirectory, "ls-files", "--stage", "--", "dashboard")
		if err != nil {
			return err
		}
		stagedFields := strings.Fields(stagedLine)
		wantStaged := []string{"160000", state.DashboardSource, "0", "dashboard"}
		if !reflect.DeepEqual(stagedFields, wantStaged) {
			return errors.New("The SFW index dashboard gitlink changed or is conflicted.")
		}
		dashHead, err := gitCmd(dashboardDirectory, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if dashHead != state.DashboardSource {
			return errors.New("The pinned dashboard source changed during packaging.")
		}
		vendorRel := "vendor/iterm2-color-schemes"
		vendorTree, err := gitCmd(dashboardDirectory, "ls-tree", "HEAD", vendorRel)
		if err != nil {
			return err
		}
		vendorFields := strings.Fields(vendorTree)
		if len(vendorFields) < 3 {
			return errors.New("Failed to read dashboard theme vendor gitlink.")
		}
		vendorDir := filepath.Join(dashboardDirectory, filepath.FromSlash(vendorRel))
		vendorHead, err := gitCmd(vendorDir, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if vendorHead != vendorFields[2] {
			return errors.New("The pinned dashboard theme vendor changed during packaging.")
		}
		vendorStatus, err := gitCmd(vendorDir, "status", "--porcelain", "--untracked-files=all")
		if err != nil {
			return err
		}
		if vendorStatus != "" {
			return errors.New("The dashboard theme vendor must remain pristine during packaging.")
		}
		expectedDashSet := make(map[string]bool, len(dashboardPaths)+len(state.Generated))
		for _, dp := range dashboardPaths {
			expectedDashSet[dp] = true
		}
		for _, out := range state.Generated {
			if out.File != GeneratedIconPaths {
				return errors.New("Unexpected declared dashboard generator output.")
			}
			actualHash, err := executil.SHA256File(filepath.Join(root, filepath.FromSlash(out.File)))
			if err != nil {
				return err
			}
			if actualHash != out.SHA256 {
				return errors.New("A declared dashboard generator output changed after generation.")
			}
			if out.Changed {
				expectedDashSet[strings.TrimPrefix(out.File, dashboardPrefix)] = true
			}
		}
		expectedDashboard := make([]string, 0, len(expectedDashSet))
		for k := range expectedDashSet {
			expectedDashboard = append(expectedDashboard, k)
		}
		sort.Strings(expectedDashboard)
		actualDashboard, err := changedFiles(dashboardDirectory)
		if err != nil {
			return err
		}
		if !(len(actualDashboard) == 0 && len(expectedDashboard) == 0) && !reflect.DeepEqual(actualDashboard, expectedDashboard) {
			return fmt.Errorf("Dashboard tracked changes do not exactly match its declared overlay and generated icon file: got %v, want %v", actualDashboard, expectedDashboard)
		}
	}
	expectedRoot := append(append([]string{}, rootPaths...), ClientDir)
	sort.Strings(expectedRoot)
	actualRoot, err := changedFiles(root)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(actualRoot, expectedRoot) {
		return fmt.Errorf("Root tracked working changes do not exactly match the declared Windows overlay: got %v, want %v", actualRoot, expectedRoot)
	}
	actualClient, err := changedFiles(clientDirectory)
	if err != nil {
		return err
	}
	return AssertClientOverlayPaths(actualClient, clientPaths, state.DashboardSource != "")
}

func validateState(root string) (State, error) {
	sp, err := statePath(root)
	if err != nil {
		return State{}, err
	}
	var state State
	if err := executil.ReadJSON(sp, &state); err != nil {
		return State{}, err
	}
	if state.Schema != 1 {
		return State{}, fmt.Errorf("unsupported state schema %d", state.Schema)
	}
	head, err := gitCmd(root, "rev-parse", "HEAD")
	if err != nil || head != state.Head {
		return State{}, errors.New("HEAD changed since Windows preparation.")
	}
	tree, err := gitCmd(root, "rev-parse", "HEAD^{tree}")
	if err != nil || tree != state.Tree {
		return State{}, errors.New("HEAD tree changed since Windows preparation.")
	}
	appHead, err := gitCmd(filepath.Join(root, filepath.FromSlash(ClientDir)), "rev-parse", "HEAD")
	if err != nil || appHead != state.AppSource {
		return State{}, errors.New("SFW HEAD changed since Windows preparation.")
	}
	for _, p := range state.Patches {
		h, err := executil.SHA256File(filepath.Join(root, filepath.FromSlash(p.File)))
		if err != nil {
			return State{}, err
		}
		if h != p.After {
			return State{}, fmt.Errorf("Modified client patch: %s", p.File)
		}
	}
	if err := ValidateChangedSourceScope(root, state); err != nil {
		return State{}, err
	}
	return state, nil
}

func build(root string) error {
	if runtime.GOOS != "windows" {
		return errors.New("SFW installer must be built on a Windows runner.")
	}
	state, err := validateState(root)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(ClientDir), "signing.local.json")); err != nil {
		return errors.New("Run the Windows signing helper with persistent certificate secrets first.")
	}
	pnpmEnv := map[string]string{"CSC_IDENTITY_AUTO_DISCOVERY": "false"}
	if _, err := runCmd(root, "pnpm", []string{"-C", ClientDir, "install", "--frozen-lockfile"}, pnpmEnv, false); err != nil {
		return err
	}
	// Upstream generation rewrites iconPaths.ts, which is a tracked generated
	// dashboard file. Generate it before packaging and bind that exact output
	// digest; the package command reruns the generator and must reproduce it.
	if _, err := runCmd(root, "pnpm", []string{"-C", DashboardDir, "install", "--frozen-lockfile"}, pnpmEnv, false); err != nil {
		return err
	}
	if _, err := runCmd(root, "pnpm", []string{"-C", DashboardDir, "generate"}, pnpmEnv, false); err != nil {
		return err
	}
	dashboardPrefix := DashboardDir + "/"
	declaredDashboard := make(map[string]bool)
	for _, p := range state.Patches {
		if strings.HasPrefix(p.File, dashboardPrefix) {
			declaredDashboard[strings.TrimPrefix(p.File, dashboardPrefix)] = true
		}
	}
	dashboardChanges, err := changedFiles(filepath.Join(root, filepath.FromSlash(DashboardDir)))
	if err != nil {
		return err
	}
	var unexpected []string
	iconPathsChanged := false
	for _, f := range dashboardChanges {
		if f == "src/components/iconPaths.ts" {
			iconPathsChanged = true
			continue
		}
		if !declaredDashboard[f] {
			unexpected = append(unexpected, f)
		}
	}
	if len(unexpected) > 0 {
		return fmt.Errorf("Unexpected dashboard generator changes: %s", strings.Join(unexpected, ", "))
	}
	iconHash, err := executil.SHA256File(filepath.Join(root, filepath.FromSlash(GeneratedIconPaths)))
	if err != nil {
		return err
	}
	state.Generated = []GeneratedRecord{{
		File:    GeneratedIconPaths,
		SHA256:  iconHash,
		Command: []string{"pnpm", "-C", DashboardDir, "generate"},
		Changed: iconPathsChanged,
	}}
	sp, err := statePath(root)
	if err != nil {
		return err
	}
	if err := executil.WriteJSON(sp, state, 0o644); err != nil {
		return err
	}
	if _, err := validateState(root); err != nil {
		return err
	}
	// Upstream's package command builds cmd/internal/build_boxdd from repository
	// root; its afterPack signs both daemon and Rust module, retaining peer checks.
	_, err = runCmd(root, "pnpm", []string{"-C", ClientDir, "package:win", "--", "x64"}, pnpmEnv, false)
	return err
}

func PortableExecutableMachine(data []byte) (uint16, error) {
	if len(data) < 64 || data[0] != 0x4d || data[1] != 0x5a {
		return 0, errors.New("Not a PE executable.")
	}
	offset := uint64(binary.LittleEndian.Uint32(data[0x3c:0x40]))
	if offset < 64 || offset+6 > uint64(len(data)) || !bytes.Equal(data[offset:offset+4], []byte("PE\x00\x00")) {
		return 0, errors.New("Not a valid PE header.")
	}
	return binary.LittleEndian.Uint16(data[offset+4 : offset+6]), nil
}

func ExecutableContentDigest(data []byte) (string, error) {
	if _, err := PortableExecutableMachine(data); err != nil {
		return "", err
	}
	header := uint64(binary.LittleEndian.Uint32(data[0x3c:0x40]))
	optional := header + 24
	if optional+2 > uint64(len(data)) {
		return "", errors.New("Truncated PE optional header.")
	}
	magic := binary.LittleEndian.Uint16(data[optional : optional+2])
	var dataDirOffset uint64
	switch magic {
	case 0x20b:
		dataDirOffset = 112
	case 0x10b:
		dataDirOffset = 96
	default:
		return "", errors.New("Unsupported PE optional header.")
	}
	securityDirectory := optional + dataDirOffset + 4*8
	if securityDirectory+8 > uint64(len(data)) {
		return "", errors.New("Truncated PE security directory.")
	}
	certOffset := uint64(binary.LittleEndian.Uint32(data[securityDirectory : securityDirectory+4]))
	certSize := uint64(binary.LittleEndian.Uint32(data[securityDirectory+4 : securityDirectory+8]))
	if !((certOffset == 0 && certSize == 0) ||
		(certOffset > securityDirectory+8 && certOffset+certSize == uint64(len(data)))) {
		return "", errors.New("Unexpected Authenticode overlay.")
	}
	end := uint64(len(data))
	if certOffset != 0 {
		end = certOffset
	}
	payload := make([]byte, end)
	copy(payload, data[:end])
	// SignTool changes only these header fields and appends an aligned certificate.
	for i := optional + 64; i < optional+68; i++ {
		payload[i] = 0
	}
	for i := securityDirectory; i < securityDirectory+8; i++ {
		payload[i] = 0
	}
	if rem := len(payload) % 8; rem != 0 {
		payload = append(payload, make([]byte, 8-rem)...)
	}
	return executil.SHA256Bytes(payload), nil
}

type packagedPaths struct {
	app           string
	daemon        string
	sharingModule string
	installer     string
}

func verify(root string) error {
	if runtime.GOOS != "windows" {
		return errors.New("SFW verification must run on a Windows runner.")
	}
	state, err := validateState(root)
	if err != nil {
		return err
	}
	clientRoot := filepath.Join(root, filepath.FromSlash(ClientDir))
	unpacked := filepath.Join(clientRoot, "release", "win-unpacked")
	app := filepath.Join(unpacked, Product+".exe")
	daemon := filepath.Join(unpacked, "resources", "daemon", "sing-box-daemon.exe")
	sharingModule := filepath.Join(unpacked, "resources", "native", "windows_share.node")
	releaseEntries, err := os.ReadDir(filepath.Join(clientRoot, "release"))
	if err != nil {
		return err
	}
	var filenames []string
	for _, entry := range releaseEntries {
		if reInstallerName.MatchString(entry.Name()) {
			filenames = append(filenames, entry.Name())
		}
	}
	expectedInstaller := fmt.Sprintf("SFW-%s-x64.exe", state.Version)
	if !reflect.DeepEqual(filenames, []string{expectedInstaller}) {
		return fmt.Errorf("expected installer [%s], found %v", expectedInstaller, filenames)
	}
	installer := filepath.Join(clientRoot, "release", filenames[0])
	daemonVerOut, err := runCmd(root, daemon, []string{"version"}, nil, true)
	if err != nil {
		return err
	}
	firstLine := strings.Split(strings.ReplaceAll(daemonVerOut, "\r\n", "\n"), "\n")[0]
	if firstLine != "sing-box-daemon version "+state.Version {
		return fmt.Errorf("Packaged daemon cannot run or its core version differs from the GUI: %q", firstLine)
	}
	for _, exe := range []string{app, daemon, sharingModule} {
		exeBytes, err := os.ReadFile(exe)
		if err != nil {
			return err
		}
		machine, err := PortableExecutableMachine(exeBytes)
		if err != nil {
			return err
		}
		if machine != 0x8664 {
			return fmt.Errorf("executable %s machine 0x%x != 0x8664", exe, machine)
		}
	}
	daemonBytes, err := os.ReadFile(daemon)
	if err != nil {
		return err
	}
	if err := ValidateCustomOutbounds(daemonBytes); err != nil {
		return err
	}
	builtDaemonBytes, err := os.ReadFile(filepath.Join(clientRoot, "bin", "windows", "x64", "sing-box-daemon.exe"))
	if err != nil {
		return err
	}
	packagedDigest, err := ExecutableContentDigest(daemonBytes)
	if err != nil {
		return err
	}
	builtDigest, err := ExecutableContentDigest(builtDaemonBytes)
	if err != nil {
		return err
	}
	if packagedDigest != builtDigest {
		return errors.New("Packaged daemon content differs from the daemon built from this fork.")
	}
	sp, err := statePath(root)
	if err != nil {
		return err
	}
	// Paths only; credentials stay in runner secret environment and ignored files.
	signatureMetadataPath := filepath.Join(filepath.Dir(sp), "baidu-windows-signatures.json")
	if _, err := runCmd(root, "pwsh", []string{
		"-NoProfile", "-File", "tools/baidu-windows-signing.ps1", "-Verify",
		"-ApplicationPath", app, "-DaemonPath", daemon, "-ModulePath", sharingModule,
		"-InstallerPath", installer, "-MetadataPath", signatureMetadataPath,
	}, nil, false); err != nil {
		return err
	}
	var signatures signatureMetadata
	if err := executil.ReadJSON(signatureMetadataPath, &signatures); err != nil {
		return err
	}
	if signatures.Product != Product {
		return fmt.Errorf("signature product %q != %q", signatures.Product, Product)
	}
	if !reHex64.MatchString(signatures.SignerSHA256) {
		return fmt.Errorf("invalid signer SHA-256: %q", signatures.SignerSHA256)
	}
	if err := verifyWithDaemonTrustPolicy(root, packagedPaths{
		app:           app,
		daemon:        daemon,
		sharingModule: sharingModule,
		installer:     installer,
	}, state.Version); err != nil {
		return err
	}
	installerHash, err := executil.SHA256File(installer)
	if err != nil {
		return err
	}
	artifact := artifactEntry{Filename: filenames[0], SHA256: installerHash}
	destination := filepath.Join(root, filepath.FromSlash(PackageDirectory))
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}
	if err := executil.CopyFile(installer, filepath.Join(destination, artifact.Filename)); err != nil {
		return err
	}
	receipt := validationReceipt{
		Schema:              1,
		Success:             true,
		Head:                state.Head,
		Tree:                state.Tree,
		UpstreamTag:         state.UpstreamTag,
		AppSource:           state.AppSource,
		DashboardSource:     state.DashboardSource,
		Generated:           state.Generated,
		Version:             state.Version,
		Target:              "windows/amd64-gui",
		Checks:              Checks,
		SignerSHA256:        signatures.SignerSHA256,
		CoreContainsBaidu:   true,
		CoreContainsMieru:   true,
		CoreContainsTsubasa: true,
		ApplicationMachine:  "amd64",
		DaemonSHA256:        executil.SHA256Bytes(daemonBytes),
		Patches:             state.Patches,
		Artifacts:           []artifactEntry{artifact},
	}
	if err := executil.WriteJSON(filepath.Join(destination, "WINDOWS-VALIDATION.json"), receipt, 0o644); err != nil {
		return err
	}
	fmt.Printf("Verified %s: AMD64 GUI, custom Baidu daemon, matching self-signed identity.\n", artifact.Filename)
	return nil
}

func verifyWithDaemonTrustPolicy(root string, paths packagedPaths, expectedVersion string) error {
	fixture := filepath.Join(root, "experimental", "boxdd", "baidu_packaging_ci_test.go")
	if _, err := os.Stat(fixture); err == nil {
		return errors.New("Temporary package verification fixture already exists.")
	}
	// These test entry points run the actual unmodified upstream certificate
	// verifier and layout/update validation. No service is installed or started.
	source := `//go:build windows
package main
import (
  "crypto/sha256"
  "fmt"
  "os"
  "strings"
  "testing"
  "github.com/sagernet/sing-box/common/badversion"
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
  if !badversion.IsValid(identity.version) || identity.version != os.Getenv("BAIDU_CI_VERSION") {
    t.Fatalf("installer file version %q does not match expected %q", identity.version, os.Getenv("BAIDU_CI_VERSION"))
  }
  if err := validateNSISExecutable(os.Getenv("BAIDU_CI_INSTALLER")); err != nil { t.Fatal(err) }
}
`
	f, err := os.OpenFile(fixture, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(source); err != nil {
		_ = f.Close()
		_ = os.Remove(fixture)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(fixture)
		return err
	}
	defer func() { _ = os.Remove(fixture) }()

	var clientMeta struct {
		GoVersion string `json:"go_version"`
	}
	if err := executil.ReadJSON(filepath.Join(root, filepath.FromSlash(ClientDir), "version.json"), &clientMeta); err != nil {
		return err
	}
	winTagsBytes, err := os.ReadFile(filepath.Join(root, "release", "DEFAULT_BUILD_TAGS_WINDOWS"))
	if err != nil {
		return err
	}
	tags := strings.TrimSpace(string(winTagsBytes)) + ",with_external_windivert,with_external_usbip_drivers"
	ldflagsBytes, err := os.ReadFile(filepath.Join(root, "release", "LDFLAGS"))
	if err != nil {
		return err
	}
	ldflags := strings.TrimSpace(string(ldflagsBytes))
	env := map[string]string{
		"BAIDU_CI_APPLICATION": paths.app,
		"BAIDU_CI_DAEMON":      paths.daemon,
		"BAIDU_CI_MODULE":      paths.sharingModule,
		"BAIDU_CI_INSTALLER":   paths.installer,
		"BAIDU_CI_VERSION":     expectedVersion,
		"GOTOOLCHAIN":          clientMeta.GoVersion,
	}
	_, err = runCmd(root, "go", []string{
		"test", "-count=1", "-timeout=5m", "-run", "^TestBaiduPackagedSignatures$",
		"-tags", tags, "-ldflags", ldflags, "./experimental/boxdd",
	}, env, false)
	return err
}

func Run(args []string) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		return errors.New("Usage: baiductl windows prepare --version <version> | build | verify")
	}
	mode := args[0]
	rest := args[1:]
	switch mode {
	case "prepare":
		if len(rest) != 2 || rest[0] != "--version" {
			return errors.New("Usage: baiductl windows prepare --version <version>")
		}
		return prepare(root, rest[1])
	case "build":
		if len(rest) != 0 {
			return errors.New("Usage: baiductl windows build")
		}
		return build(root)
	case "verify":
		if len(rest) != 0 {
			return errors.New("Usage: baiductl windows verify")
		}
		return verify(root)
	default:
		return errors.New("Usage: baiductl windows prepare --version <version> | build | verify")
	}
}
