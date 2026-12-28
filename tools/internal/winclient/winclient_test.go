package winclient

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/iurni/sing-box/tools/internal/executil"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to determine caller path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", ".."))
}

func TestPinnedSFWPreparation(t *testing.T) {
	root := repoRoot(t)
	if _, err := os.Stat(filepath.Join(root, "clients", "desktop", "version.json")); err != nil {
		t.Fatal("Initialize the pinned desktop submodule to run client preparation tests.")
	}
	plan, err := PlanWindowsPatches(root, "1.14.3-baidu.123")
	if err != nil {
		t.Fatalf("PlanWindowsPatches: %v", err)
	}
	after := func(file string) string {
		p, ok := plan.Files[file]
		if !ok {
			t.Fatalf("missing patch for %s", file)
		}
		return p.After
	}
	mustContain := func(file, needle string) {
		t.Helper()
		if !strings.Contains(after(file), needle) {
			t.Fatalf("%s missing %q", file, needle)
		}
	}
	mustNotContain := func(file, needle string) {
		t.Helper()
		if strings.Contains(after(file), needle) {
			t.Fatalf("%s unexpectedly contains %q", file, needle)
		}
	}

	mustContain("clients/desktop/electron-builder.yml", "forceCodeSigning: true")
	mustContain("clients/desktop/electron-builder.yml", "productName: sing-box Baidu")
	mustContain("clients/desktop/src/main/updates.ts", "/repos/iurni/sing-box/releases")
	mustNotContain("clients/desktop/src/main/updates.ts", "/repos/SagerNet/sing-box/releases")
	mustContain("experimental/boxdd/main.go", `const serviceName = "sing-box-baidu-daemon"`)
	mustContain("experimental/boxdd/server_windows.go", "Administrators\\sing-box-baidu`")
	mustContain("clients/desktop/src/main/daemon.ts", `Administrators\\sing-box-baidu"`)
	mustContain("clients/desktop/src/main/database.ts", "CREATE TABLE IF NOT EXISTS profile_age_keys")
	mustContain("clients/desktop/src/shared/ipc.ts", "ageSecretKey?: string;")
	mustContain("clients/desktop/src/main/profiles.ts", `spawn(daemonBinaryPath(), ["decrypt-age"]`)
	mustContain("clients/desktop/src/main/profiles.ts", `requestUrl.hash = "";`)
	mustContain("clients/desktop/src/main/profiles.ts", "DELETE FROM profile_age_keys WHERE profile_id = ?")
	mustContain("clients/desktop/dashboard/src/app/desktop.ts", "ageSecretKey?: string;")
	mustContain("clients/desktop/dashboard/src/app/translations.ts", `"Age Secret Key": { "zh-Hans": "Age 私钥"`)
	if strings.Count(after("clients/desktop/dashboard/src/views/ProfileViews.tsx"), `<Field label={t("Age Secret Key")}>`) != 2 {
		t.Fatal("expected 2 Age Secret Key fields in ProfileViews.tsx")
	}
	if strings.Count(after("clients/desktop/dashboard/src/views/ProfileViews.tsx"), `<SecretInput`) != 2 {
		t.Fatal("expected 2 SecretInput components in ProfileViews.tsx")
	}
	mustContain("experimental/boxdd/peer_windows.go", "sing-box Baidu.exe")
	mustContain("experimental/boxdd/peer_windows.go", "authenticodeSigner")
	mustContain("clients/desktop/src/main/worker.ts", "sing-box-baidu-worker.")
	mustContain("clients/desktop/src/main/index.ts", `"sing-box-baidu:"`)
	mustContain("clients/desktop/src/main/index.ts", `parsed.protocol !== "sing-box-baidu:" && parsed.protocol !== "sing-box:"`)
	mustContain("clients/desktop/src/main/index.ts", `argument.startsWith("sing-box-baidu://")`)
	mustContain("clients/desktop/src/main/installationLayout.ts", `SOFTWARE\iurni\sing-box-baidu`)
	mustContain("clients/desktop/build/installer.nsh", `Software\iurni\sing-box-baidu`)
	mustContain("clients/desktop/build/installer.nsh", `"$(taildropVerb) (Baidu)"`)
	mustNotContain("clients/desktop/build/installer.nsh", `$APPDATA\sing-box"`)

	var pkg struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(after("clients/desktop/package.json")), &pkg); err != nil || pkg.Name != "sing-box-baidu" {
		t.Fatalf("package.json name = %q, err = %v", pkg.Name, err)
	}
	reStateDir := regexp.MustCompile(`StrCpy \$dataTransitionStatePath "\$APPDATA\\([^\\]+)\\data-transition\.json"`)
	m := reStateDir.FindStringSubmatch(after("clients/desktop/build/installer.nsh"))
	if m == nil {
		t.Fatal("missing dataTransitionStatePath in installer.nsh")
	}
	stateDir := m[1]
	migration := after("clients/desktop/build/installer-data.ps1")
	if !strings.Contains(migration, `(Join-Path $commonApplicationData "`+stateDir+`")`) {
		t.Fatalf("installer-data.ps1 missing stateDir %q", stateDir)
	}
	if !strings.Contains(migration, `"AppData\Roaming\sing-box-baidu"`) {
		t.Fatal("installer-data.ps1 missing sing-box-baidu AppData path")
	}
	if strings.Contains(migration, `AppData\Roaming\sing-box-for-desktop`) {
		t.Fatal("installer-data.ps1 unexpectedly references sing-box-for-desktop")
	}
	var verMeta struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(after("clients/desktop/version.json")), &verMeta); err != nil || verMeta.Version != "1.14.3-baidu.123" {
		t.Fatalf("version.json version = %q, err = %v", verMeta.Version, err)
	}
	if _, ok := plan.Files["experimental/boxdd/authenticode_windows.go"]; ok {
		t.Fatal("authenticode_windows.go must not be patched")
	}
	if _, ok := plan.Files["clients/desktop/scripts/afterPack.cjs"]; ok {
		t.Fatal("afterPack.cjs must not be patched")
	}
	// Planning reads source files without writing, including on patch failure.
	for file, patch := range plan.Files {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != patch.Before {
			t.Fatalf("planning modified %s on disk", file)
		}
	}
}

func TestWindowsMigration(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows PowerShell migration test runs on Windows")
	}
	root := repoRoot(t)
	fixture := t.TempDir()
	plan, err := PlanWindowsPatches(root, "1.14.8-baidu.123")
	if err != nil {
		t.Fatal(err)
	}
	migration := plan.Files["clients/desktop/build/installer-data.ps1"].After
	reInit := regexp.MustCompile(`(?m)^    Initialize-TransitionStateStorage\r?$`)
	sandbox := reInit.ReplaceAllLiteralString(migration, `    $StatePath = Join-Path $PSScriptRoot "data-transition.json"`)
	if sandbox == migration || !strings.Contains(sandbox, `$StatePath = Join-Path $PSScriptRoot "data-transition.json"`) {
		t.Fatal("failed to replace Initialize-TransitionStateStorage")
	}
	script := filepath.Join(fixture, "migration.ps1")
	if err := os.WriteFile(script, []byte(sandbox), 0o644); err != nil {
		t.Fatal(err)
	}
	previous := filepath.Join(fixture, "old")
	target := filepath.Join(fixture, "new")
	state := filepath.Join(fixture, "data-transition.json")
	if err := os.MkdirAll(previous, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(previous, "profile"), []byte("old profile"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "profile"), []byte("already present"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Windows PowerShell must load its own Windows-only modules, including
	// Security, even when the outer runner is hosted in PowerShell 7.
	var env []string
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(k, "PSModulePath") {
			continue
		}
		env = append(env, entry)
	}
	transition := func(op string) (string, error) {
		cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
			"-File", script, "-Operation", op, "-StatePath", state,
			"-PreviousDaemonDataDirectory", previous, "-DaemonDataDirectory", target)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := transition("Prepare"); err == nil || !strings.Contains(out, "migration target is not empty") {
		t.Fatalf("expected non-empty target error, got err=%v out=%s", err, out)
	}
	if out, err := transition("Rollback"); err != nil {
		t.Fatalf("Rollback failed: %v %s", err, out)
	}
	if raw, _ := os.ReadFile(filepath.Join(target, "profile")); string(raw) != "already present" {
		t.Fatalf("target profile altered on rollback: %q", string(raw))
	}
	if raw, _ := os.ReadFile(filepath.Join(previous, "profile")); string(raw) != "old profile" {
		t.Fatalf("previous profile altered on rollback: %q", string(raw))
	}

	if err := os.Remove(filepath.Join(target, "profile")); err != nil {
		t.Fatal(err)
	}
	if out, err := transition("Prepare"); err != nil {
		t.Fatalf("Prepare failed: %v %s", err, out)
	}
	if raw, _ := os.ReadFile(filepath.Join(target, "profile")); string(raw) != "old profile" {
		t.Fatalf("target profile mismatch: %q", string(raw))
	}
	if _, err := os.Stat(filepath.Join(previous, "profile")); err != nil {
		t.Fatalf("previous profile missing after Prepare: %v", err)
	}
	if out, err := transition("Rollback"); err != nil {
		t.Fatalf("second Rollback failed: %v %s", err, out)
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatal("target should be removed after Rollback")
	}
	if _, err := os.Stat(filepath.Join(previous, "profile")); err != nil {
		t.Fatal("previous profile missing after second Rollback")
	}

	if out, err := transition("Prepare"); err != nil {
		t.Fatalf("second Prepare failed: %v %s", err, out)
	}
	if out, err := transition("Commit"); err != nil {
		t.Fatalf("Commit failed: %v %s", err, out)
	}
	if raw, _ := os.ReadFile(filepath.Join(target, "profile")); string(raw) != "old profile" {
		t.Fatalf("target profile mismatch after Commit: %q", string(raw))
	}
	if _, err := os.Stat(previous); err == nil {
		t.Fatal("previous dir should be removed after Commit")
	}
}

func TestChangedUpstreamPatchAnchorFailsBeforeWrite(t *testing.T) {
	root := repoRoot(t)
	fixture := t.TempDir()
	plan, err := PlanWindowsPatches(root, "1.14.3-baidu.123")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range plan.Order {
		if err := executil.CopyFile(filepath.Join(root, filepath.FromSlash(file)), filepath.Join(fixture, filepath.FromSlash(file))); err != nil {
			t.Fatal(err)
		}
	}
	anchorPath := filepath.Join(fixture, "clients", "desktop", "src", "main", "worker.ts")
	raw, err := os.ReadFile(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(anchorPath, []byte(strings.ReplaceAll(string(raw), "sing-box-worker.", "changed-worker.")), 0o644); err != nil {
		t.Fatal(err)
	}
	before := make(map[string]string, len(plan.Order))
	for _, file := range plan.Order {
		b, err := os.ReadFile(filepath.Join(fixture, filepath.FromSlash(file)))
		if err != nil {
			t.Fatal(err)
		}
		before[file] = string(b)
	}
	if _, err := PlanWindowsPatches(fixture, "1.14.3-baidu.123"); err == nil || !strings.Contains(err.Error(), "patch drift") {
		t.Fatalf("expected patch drift error, got %v", err)
	}
	for _, file := range plan.Order {
		b, err := os.ReadFile(filepath.Join(fixture, filepath.FromSlash(file)))
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != before[file] {
			t.Fatalf("file %s modified despite patch drift", file)
		}
	}
}

func fakeExecutable() []byte {
	data := make([]byte, 512)
	copy(data[0:], "MZ")
	binary.LittleEndian.PutUint32(data[0x3c:0x40], 64)
	copy(data[64:], "PE\x00\x00")
	binary.LittleEndian.PutUint16(data[68:70], 0x8664)
	binary.LittleEndian.PutUint16(data[88:90], 0x20b)
	copy(data[300:], "Baidu mock executable content")
	return data
}

func TestPEValidation(t *testing.T) {
	unsigned := fakeExecutable()
	machine, err := PortableExecutableMachine(unsigned)
	if err != nil || machine != 0x8664 {
		t.Fatalf("machine = 0x%x, err = %v", machine, err)
	}
	signed := append(append([]byte{}, unsigned...), make([]byte, 128)...)
	for i := len(unsigned); i < len(signed); i++ {
		signed[i] = 0x5a
	}
	binary.LittleEndian.PutUint32(signed[88+64:88+68], 123456)
	binary.LittleEndian.PutUint32(signed[88+112+32:88+112+36], 512)
	binary.LittleEndian.PutUint32(signed[88+112+36:88+112+40], 128)
	d1, err := ExecutableContentDigest(unsigned)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := ExecutableContentDigest(signed)
	if err != nil {
		t.Fatal(err)
	}
	if d1 != d2 {
		t.Fatalf("digest mismatch between unsigned and signed PE: %s != %s", d1, d2)
	}
	signed[300] ^= 1
	d3, err := ExecutableContentDigest(signed)
	if err != nil {
		t.Fatal(err)
	}
	if d1 == d3 {
		t.Fatal("tampered PE code produced identical digest")
	}
	if _, err := PortableExecutableMachine(make([]byte, 128)); err == nil || !strings.Contains(err.Error(), "PE executable") {
		t.Fatalf("expected PE executable error, got %v", err)
	}
}

func TestValidateCustomOutbounds(t *testing.T) {
	baidu := "github.com/sagernet/sing-box/protocol/baidu.NewOutbound"
	mieru := "github.com/sagernet/sing-box/protocol/mieru.NewOutbound"
	mieruIn := "github.com/sagernet/sing-box/protocol/mieru.NewInbound"
	tsubasaOut := "github.com/sagernet/sing-box/protocol/tsubasa.NewOutbound"
	tsubasaIn := "github.com/sagernet/sing-box/protocol/tsubasa.NewInbound"
	all := []byte(baidu + "\x00" + mieru + "\x00" + mieruIn + "\x00" + tsubasaOut + "\x00" + tsubasaIn)
	if err := ValidateCustomOutbounds(all); err != nil {
		t.Fatalf("expected valid daemon symbols, got %v", err)
	}
	if err := ValidateCustomOutbounds([]byte(baidu)); err == nil || !strings.Contains(err.Error(), "missing the mieru outbound") {
		t.Fatalf("expected missing mieru error, got %v", err)
	}
	if err := ValidateCustomOutbounds([]byte(mieru)); err == nil || !strings.Contains(err.Error(), "missing the baidu outbound") {
		t.Fatalf("expected missing baidu error, got %v", err)
	}
	if err := ValidateCustomOutbounds([]byte(baidu + "\x00" + mieru)); err == nil || !strings.Contains(err.Error(), "missing the tsubasa outbound") {
		t.Fatalf("expected missing tsubasa outbound error, got %v", err)
	}
	if err := ValidateCustomOutbounds([]byte(baidu + "\x00" + mieru + "\x00" + tsubasaOut + "\x00" + tsubasaIn)); err == nil || !strings.Contains(err.Error(), "missing the mieru inbound") {
		t.Fatalf("expected missing mieru inbound error, got %v", err)
	}
	if err := ValidateCustomOutbounds([]byte(baidu + "\x00" + mieru + "\x00" + mieruIn + "\x00" + tsubasaOut)); err == nil || !strings.Contains(err.Error(), "missing the tsubasa inbound") {
		t.Fatalf("expected missing tsubasa inbound error, got %v", err)
	}
	rustVersion, err := readRustVersion(filepath.Join(repoRoot(t), filepath.FromSlash(ClientDir)))
	if err != nil || rustVersion == "" {
		t.Fatalf("readRustVersion = (%q, %v), want non-empty version", rustVersion, err)
	}
}

func TestUnsafeOrNonMonotonicVersionsRefused(t *testing.T) {
	root := repoRoot(t)
	for _, version := range []string{"1.14.3", "v1.14.3-baidu.1", "1.14.3-baidu.0", "1.14.3-baidu.1;cmd"} {
		if _, err := PlanWindowsPatches(root, version); err == nil {
			t.Fatalf("version %q should have been refused", version)
		}
	}
}

func TestChangedSourceScope(t *testing.T) {
	fixture := t.TempDir()
	client := filepath.Join(fixture, "clients", "desktop")
	dashboard := filepath.Join(client, "dashboard")
	vendor := filepath.Join(dashboard, "vendor", "iterm2-color-schemes")
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := executil.Git(dir, args...)
		if err != nil {
			t.Fatalf("git %v in %s: %v", args, dir, err)
		}
		return out
	}
	commit := func(dir string) {
		t.Helper()
		git(dir, "-c", "user.name=Baidu test", "-c", "user.email=baidu-test@example.invalid",
			"-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	}

	if err := os.MkdirAll(vendor, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vendor, "colors.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(vendor, "init", "-q")
	git(vendor, "add", ".")
	commit(vendor)

	if err := os.MkdirAll(filepath.Join(dashboard, "src", "components"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dashboard, "src", "components", "iconPaths.ts"), []byte("original icons\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dashboard, "other.ts"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(dashboard, "init", "-q")
	git(dashboard, "add", ".")
	commit(dashboard)

	if err := os.WriteFile(filepath.Join(client, ".gitignore"), []byte("/bin/\n/signing.local.json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(client, "version.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(client, "other.ts"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(client, "init", "-q")
	git(client, "add", ".")
	commit(client)

	if err := os.WriteFile(filepath.Join(fixture, ".gitignore"), []byte("/dist/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture, "main.go"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture, "other.go"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(fixture, "init", "-q")
	git(fixture, "add", ".")
	commit(fixture)

	if err := os.WriteFile(filepath.Join(fixture, "main.go"), []byte("declared patch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(client, "version.json"), []byte("{\"version\":\"custom\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := State{
		Patches: []PatchRecord{
			{File: "main.go"},
			{File: "clients/desktop/version.json"},
		},
		DashboardSource: git(dashboard, "rev-parse", "HEAD"),
		Generated:       []GeneratedRecord{},
	}
	if err := os.MkdirAll(filepath.Join(client, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(client, "bin", "daemon.exe"), []byte("ignored build\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(client, "signing.local.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateChangedSourceScope(fixture, state); err != nil {
		t.Fatalf("expected valid scope, got %v", err)
	}
	if err := AssertClientOverlayPaths([]string{"version.json", "dashboard"}, []string{"version.json"}, true); err != nil {
		t.Fatalf("expected dashboardChecked=true to ignore dashboard gitlink: %v", err)
	}
	if err := AssertClientOverlayPaths([]string{"version.json", "dashboard"}, []string{"version.json"}, false); err == nil || !strings.Contains(err.Error(), "SFW tracked working changes") {
		t.Fatalf("expected dashboardChecked=false error, got %v", err)
	}
	git(client, "update-index", "--cacheinfo", "160000", git(client, "rev-parse", "HEAD"), "dashboard")
	if err := ValidateChangedSourceScope(fixture, state); err == nil || !strings.Contains(err.Error(), "index dashboard gitlink changed") {
		t.Fatalf("expected staged dashboard gitlink error, got %v", err)
	}
	git(client, "update-index", "--cacheinfo", "160000", state.DashboardSource, "dashboard")
	// Reproduce the CI failure: only an untracked generation/cache output makes
	// the parent report "dashboard" dirty, without any dashboard source diff.
	if err := os.WriteFile(filepath.Join(dashboard, ".pnpm-generated-state.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(git(client, "diff", "--ignore-submodules=none", "--name-only", "HEAD", "--"), "dashboard") {
		t.Fatal("expected parent diff to report dashboard dirty from untracked file")
	}
	if git(dashboard, "diff", "--ignore-submodules=none", "--name-only", "HEAD", "--") != "" {
		t.Fatal("expected dashboard diff to be empty")
	}
	if err := ValidateChangedSourceScope(fixture, state); err != nil {
		t.Fatalf("untracked dashboard cache should pass: %v", err)
	}
	generatedPath := filepath.Join(dashboard, "src", "components", "iconPaths.ts")
	generatedContent := "generated icons\n"
	if err := os.WriteFile(generatedPath, []byte(generatedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	state.Generated = []GeneratedRecord{{
		File:    "clients/desktop/dashboard/src/components/iconPaths.ts",
		SHA256:  executil.SHA256Bytes([]byte(generatedContent)),
		Changed: true,
		Command: []string{"pnpm", "-C", "clients/desktop/dashboard", "generate"},
	}}
	if err := ValidateChangedSourceScope(fixture, state); err != nil {
		t.Fatalf("declared generated iconPaths.ts should pass: %v", err)
	}
	if err := os.WriteFile(generatedPath, []byte("tampered icons\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateChangedSourceScope(fixture, state); err == nil || !strings.Contains(err.Error(), "output changed after generation") {
		t.Fatalf("expected tampered generated output error, got %v", err)
	}
	if err := os.WriteFile(generatedPath, []byte(generatedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dashboard, "other.ts"), []byte("declared dashboard overlay\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	state.Patches = append(state.Patches, PatchRecord{File: "clients/desktop/dashboard/other.ts"})
	if err := ValidateChangedSourceScope(fixture, state); err != nil {
		t.Fatalf("declared dashboard overlay should pass: %v", err)
	}
	state.Patches = state.Patches[:len(state.Patches)-1]
	if err := ValidateChangedSourceScope(fixture, state); err == nil || !strings.Contains(err.Error(), "Dashboard tracked changes") {
		t.Fatalf("expected undeclared dashboard change error, got %v", err)
	}
	if err := os.WriteFile(filepath.Join(dashboard, "other.ts"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vendor, "colors.json"), []byte("{\"tampered\":true}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateChangedSourceScope(fixture, state); err == nil || !strings.Contains(err.Error(), "theme vendor must remain pristine") {
		t.Fatalf("expected tampered vendor error, got %v", err)
	}
	if err := os.WriteFile(filepath.Join(vendor, "colors.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vendor, "untracked-color.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateChangedSourceScope(fixture, state); err == nil || !strings.Contains(err.Error(), "theme vendor must remain pristine") {
		t.Fatalf("expected untracked vendor error, got %v", err)
	}
	if err := os.Remove(filepath.Join(vendor, "untracked-color.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture, "other.go"), []byte("unrelated tracked edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateChangedSourceScope(fixture, state); err == nil || !strings.Contains(err.Error(), "Root tracked working changes") {
		t.Fatalf("expected root tracked change error, got %v", err)
	}
	if err := os.WriteFile(filepath.Join(fixture, "other.go"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(client, "other.ts"), []byte("unrelated tracked edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateChangedSourceScope(fixture, state); err == nil || !strings.Contains(err.Error(), "SFW tracked working changes") {
		t.Fatalf("expected SFW tracked change error, got %v", err)
	}
}

func TestPatchedSFWVersionSelector(t *testing.T) {
	root := repoRoot(t)
	plan, err := PlanWindowsPatches(root, "1.14.3-baidu.123")
	if err != nil {
		t.Fatal(err)
	}
	source := plan.Files["clients/desktop/src/main/updates.ts"].After
	rePrerelease := regexp.MustCompile(`(?m)^const APP_IS_PRERELEASE = .+;`)
	reDefaultTrack := regexp.MustCompile(`"update_track",\s*([^,\n]+),`)
	reSelector := regexp.MustCompile(`(?ms)^function shouldIncludeVersion[\s\S]*?^}`)
	prereleaseLine := rePrerelease.FindString(source)
	defaultTrackMatch := reDefaultTrack.FindStringSubmatch(source)
	selector := reSelector.FindString(source)
	if prereleaseLine == "" || defaultTrackMatch == nil || selector == "" {
		t.Fatal("patched updates.ts is missing expected version selector declarations")
	}
	if !strings.Contains(source, `if (track === "stable" && release.prerelease)`) {
		t.Fatal("updates.ts missing stable prerelease filter")
	}
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable; skipping live JS SemVer execution of patched updates.ts")
	}
	selectorJS := strings.Replace(selector, "version: string, track: UpdateTrack): boolean", "version, track)", 1)
	jsTest := `
const assert = require('node:assert/strict');
const { dirname, join } = require('node:path');
const { createRequire } = require('node:module');
let semver;
for (const npmMetadata of [
  join(dirname(process.execPath), 'node_modules/npm/package.json'),
  join(dirname(process.execPath), '../lib/node_modules/npm/package.json'),
]) {
  try { semver = createRequire(npmMetadata)('semver'); break; } catch {}
}
assert(semver, 'The Node distribution must provide npm with SemVer.');
const evaluate = new Function('__APP_VERSION__', 'prerelease', 'valid', 'gt', process.env.SELECTOR_SRC);
const forVersion = current => evaluate(current, semver.prerelease, semver.valid, semver.gt);
const installed = forVersion('1.14.3-baidu.100');
assert.equal(installed.defaultTrack, 'stable');
for (const [candidate, expected] of [
  ['1.14.3-baidu.100', false], ['1.14.3-baidu.99', false], ['1.14.3-baidu.101', true],
  ['1.14.4-baidu.1', true], ['1.14.4', true], ['1.14.2-baidu.999', false],
]) assert.equal(installed.include(candidate, 'stable'), expected, candidate);
const upstreamBeta = forVersion('1.14.4-beta.1');
assert.equal(upstreamBeta.defaultTrack, 'beta');
assert.equal(upstreamBeta.include('1.14.3', 'stable'), true);
assert.equal(forVersion('1.14.3').defaultTrack, 'stable');
assert.equal(forVersion('1.14.3').include('1.14.3', 'stable'), false);
`
	selectorSrc := prereleaseLine + "\n" + selectorJS + "\nreturn { defaultTrack: " + defaultTrackMatch[1] + ", include: shouldIncludeVersion };"
	cmd := exec.Command(nodePath, "-e", jsTest)
	cmd.Env = executil.MergeEnv(os.Environ(), map[string]string{"SELECTOR_SRC": selectorSrc})
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("patched SFW version selector JS check failed: %v\n%s", err, string(out))
	}
}
