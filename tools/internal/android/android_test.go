package android

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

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

func readFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "tools", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(data)
}

func TestReadAndroidRequirementsSDKAndGo(t *testing.T) {
	client := t.TempDir()
	if err := os.MkdirAll(filepath.Join(client, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(client, "app", "build.gradle.kts"), []byte("compileSdk = 37\ncompileSdkMinor = 1\nndkVersion = \"28.0.13004108\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(client, "version.properties"), []byte("VERSION_CODE=743\nVERSION_NAME=1.14.3\nGO_VERSION=go1.26.8\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	req, err := ReadAndroidRequirements(client)
	if err != nil {
		t.Fatalf("ReadAndroidRequirements: %v", err)
	}
	want := []string{"platforms;android-24", "platforms;android-37.1", "build-tools;37.0.0", "ndk;28.0.13004108"}
	if !reflect.DeepEqual(req.SDKPackages, want) {
		t.Fatalf("sdkPackages = %v, want %v", req.SDKPackages, want)
	}
	if req.GoVersion != "1.26.8" {
		t.Fatalf("goVersion = %q, want 1.26.8", req.GoVersion)
	}
}

func TestReadAndroidRequirementsRefusesInvalidGoVersion(t *testing.T) {
	client := t.TempDir()
	if err := os.MkdirAll(filepath.Join(client, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(client, "app", "build.gradle.kts"), []byte("compileSdk = 37\nndkVersion = \"28.0.13004108\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAndroidRequirements(client); err == nil || !strings.Contains(err.Error(), "version.properties is missing") {
		t.Fatalf("expected missing version.properties error, got %v", err)
	}
	invalidProps := []string{
		"VERSION_NAME=1.14.3\n",
		"GO_VERSION=\n",
		"GO_VERSION=1.26.8\n",
		"GO_VERSION=go1.26\n",
		"GO_VERSION=go1.26.8rc1\n",
		"GO_VERSION=go1.26.8\nGO_VERSION=go1.26.9\n",
	}
	for _, props := range invalidProps {
		if err := os.WriteFile(filepath.Join(client, "version.properties"), []byte(props), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadAndroidRequirements(client); err == nil || !strings.Contains(err.Error(), "exactly one valid stable GO_VERSION") {
			t.Fatalf("props %q: expected invalid GO_VERSION error, got %v", props, err)
		}
	}
	if err := os.WriteFile(filepath.Join(client, "version.properties"), []byte("GO_VERSION=go1.26.8\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	req, err := ReadAndroidRequirements(client)
	if err != nil {
		t.Fatalf("CRLF version.properties failed: %v", err)
	}
	if req.GoVersion != "1.26.8" {
		t.Fatalf("goVersion = %q, want 1.26.8", req.GoVersion)
	}
}

func TestValidateGoToolchain(t *testing.T) {
	if err := ValidateGoToolchain("go1.26.8", "1.26.8"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, actual := range []string{"go1.25.5", "go1.26.9", "go1.26.8rc1"} {
		err := ValidateGoToolchain(actual, "1.26.8")
		if err == nil || !strings.Contains(err.Error(), "requires the pinned client's Go toolchain go1.26.8") {
			t.Fatalf("actual=%s: expected mismatch error, got %v", actual, err)
		}
	}
}

func TestOverlayGradle(t *testing.T) {
	upstream := "applicationId = \"io.nekohasekai.sfa\"\nbase.archivesName.set(\"SFA-${versionName}\")\ninclude(\"armeabi-v7a\", \"arm64-v8a\", \"x86\", \"x86_64\")\nisUniversalApk = true\ntargetSdk = 37"
	patched, err := OverlayGradle(upstream)
	if err != nil {
		t.Fatalf("OverlayGradle: %v", err)
	}
	if !strings.Contains(patched, `applicationId = "io.github.iurni.singbox.baidu"`) {
		t.Fatalf("missing overlaid applicationId: %s", patched)
	}
	if !strings.Contains(patched, `include("arm64-v8a")`) {
		t.Fatalf("missing arm64-v8a split: %s", patched)
	}
	if strings.Contains(patched, "abiFilters") {
		t.Fatalf("unexpected abiFilters: %s", patched)
	}
	if !strings.Contains(patched, "isUniversalApk = false") {
		t.Fatalf("missing isUniversalApk = false: %s", patched)
	}
	if strings.Contains(patched, "armeabi-v7a") || strings.Contains(patched, "x86") {
		t.Fatalf("non-arm64 ABI remained: %s", patched)
	}
	if _, err := OverlayGradle(strings.Replace(upstream, "isUniversalApk = true", "isUniversalApk = false", 1)); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("expected drift error, got %v", err)
	}
}

func TestOverlayHookStatusClient(t *testing.T) {
	upstream := readFixture(t, "HookStatusClient.kt")
	patched, err := OverlayHookStatusClient(upstream)
	if err != nil {
		t.Fatalf("OverlayHookStatusClient: %v", err)
	}
	if strings.Count(patched, "ConnectivityBinderUtils.withParcel { data, reply ->") != 2 {
		t.Fatal("expected 2 withParcel blocks")
	}
	if strings.Count(patched, "optionalHook {") != 2 {
		t.Fatal("expected 2 optionalHook blocks")
	}
	reCatch := regexp.MustCompile(`catch \(_: ([^)]+)\)`)
	var caught []string
	for _, m := range reCatch.FindAllStringSubmatch(patched, -1) {
		caught = append(caught, m[1])
	}
	if !reflect.DeepEqual(caught, []string{"SecurityException", "RemoteException"}) {
		t.Fatalf("caught = %v, want [SecurityException RemoteException]", caught)
	}
	for _, ex := range []string{"SecurityException", "RemoteException"} {
		want := "catch (_: " + ex + ") {\n        statusFlow.value = null\n        null\n    }"
		if !strings.Contains(patched, want) {
			t.Fatalf("missing catch handler for %s", ex)
		}
	}
	for _, tx := range []string{"TRANSACTION_STATUS", "TRANSACTION_GET_INSTALLED_PACKAGES"} {
		if strings.Count(patched, tx) != 1 {
			t.Fatalf("expected 1 occurrence of %s", tx)
		}
	}
	if !regexp.MustCompile(`if \(!ok\) \{\n\s+statusFlow\.value = null\n\s+return\n\s+\}`).MatchString(patched) {
		t.Fatal("missing !ok return block")
	}
	if !strings.Contains(patched, "if (!ok) return@withParcel null") {
		t.Fatal("missing !ok return@withParcel null")
	}
	if strings.Count(patched, "reply.readException()") != 2 {
		t.Fatal("expected 2 reply.readException() calls")
	}
	if regexp.MustCompile(`BuildConfig|setCalling|clearCalling|isCallerAllowed`).MatchString(patched) {
		t.Fatal("unexpected caller override symbols")
	}
	for _, pair := range [][2]string{
		{"TRANSACTION_STATUS", "NEW_TRANSACTION_STATUS"},
		{"data.writeLong(flags)", "data.writeLong(flags + 1)"},
	} {
		if _, err := OverlayHookStatusClient(strings.Replace(upstream, pair[0], pair[1], 1)); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
			t.Fatalf("mutated %s: expected drift error, got %v", pair[0], err)
		}
	}
	if _, err := OverlayHookStatusClient(patched); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
		t.Fatalf("re-applying overlay should fail with drift error, got %v", err)
	}
}

func TestOverlayHookErrorClient(t *testing.T) {
	upstream := readFixture(t, "HookErrorClient.kt")
	patched, err := OverlayHookErrorClient(upstream)
	if err != nil {
		t.Fatalf("OverlayHookErrorClient: %v", err)
	}
	reCatch := regexp.MustCompile(`catch \(e: ([^)]+)\)`)
	var caught []string
	for _, m := range reCatch.FindAllStringSubmatch(patched, -1) {
		caught = append(caught, m[1])
	}
	if !reflect.DeepEqual(caught, []string{"SecurityException", "RemoteException"}) {
		t.Fatalf("caught = %v, want [SecurityException RemoteException]", caught)
	}
	if !regexp.MustCompile(`return try \{\n\s+ConnectivityBinderUtils\.withParcel`).MatchString(patched) {
		t.Fatal("missing wrapped return try withParcel")
	}
	if strings.Count(patched, "failureResult(Failure.REMOTE_ERROR, e.message)") != 2 {
		t.Fatal("expected 2 REMOTE_ERROR failureResult calls")
	}
	if strings.Count(patched, "reply.readException()") != 1 {
		t.Fatal("expected 1 reply.readException() call")
	}
	for _, unchanged := range []string{
		"?: return failureResult(Failure.SERVICE_UNAVAILABLE)",
		"return@withParcel failureResult(Failure.TRANSACTION_FAILED)",
		`failureResult(Failure.PROTOCOL_ERROR, "reply too short: ${reply.dataAvail()}")`,
		"Result(logs = slice.list as List<LogEntry>, hasWarnings = hasWarnings)",
	} {
		if !strings.Contains(patched, unchanged) {
			t.Fatalf("missing unchanged line: %s", unchanged)
		}
	}
	if regexp.MustCompile(`BuildConfig|setCalling|clearCalling|isCallerAllowed`).MatchString(patched) {
		t.Fatal("unexpected caller override symbols")
	}
	if _, err := OverlayHookErrorClient(strings.Replace(upstream, "TRANSACTION_GET_ERRORS", "NEW_TRANSACTION_GET_ERRORS", 1)); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
		t.Fatalf("expected drift error, got %v", err)
	}
	if _, err := OverlayHookErrorClient(patched); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
		t.Fatalf("expected drift error on re-apply, got %v", err)
	}
}

func TestOverlayHookErrorClientV1144(t *testing.T) {
	upstream := readFixture(t, "HookErrorClient-v1.14.4.kt")
	patched, err := OverlayHookErrorClient(upstream)
	if err != nil {
		t.Fatalf("OverlayHookErrorClient v1.14.4: %v", err)
	}
	if !regexp.MustCompile(`return try \{\n\s+ConnectivityBinderUtils\.withParcel`).MatchString(patched) {
		t.Fatal("missing wrapped return try withParcel")
	}
	reCatch := regexp.MustCompile(`catch \(e: ([^)]+)\)`)
	var caught []string
	for _, m := range reCatch.FindAllStringSubmatch(patched, -1) {
		caught = append(caught, m[1])
	}
	if !reflect.DeepEqual(caught, []string{"BadParcelableException", "SecurityException", "RemoteException"}) {
		t.Fatalf("caught = %v", caught)
	}
	if !regexp.MustCompile(`catch \(e: BadParcelableException\) \{\n\s+return@withParcel failureResult\(Failure\.REMOTE_ERROR, e\.message\)`).MatchString(patched) {
		t.Fatal("missing BadParcelableException catch handler")
	}
	if _, err := OverlayHookErrorClient(strings.Replace(upstream, "TRANSACTION_GET_ERRORS", "NEW_TRANSACTION_GET_ERRORS", 1)); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
		t.Fatalf("expected drift error, got %v", err)
	}
	if _, err := OverlayHookErrorClient(patched); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
		t.Fatalf("expected drift error on re-apply, got %v", err)
	}
}

func TestValidateBadging(t *testing.T) {
	correct := "package: name='" + AppID + "' versionCode='1791958400' versionName='1.14.3-baidu.1234'\napplication-label:'SFA Baidu'\nsdkVersion:'24'\nnative-code: 'arm64-v8a'"
	if err := ValidateBadging(correct, "1.14.3-baidu.1234", 1791958400); err != nil {
		t.Fatalf("expected valid badging, got %v", err)
	}
	for _, field := range []string{"sdkVersion", "minSdkVersion"} {
		for _, val := range []string{"24", "24.0"} {
			if err := ValidateBadging(strings.Replace(correct, "sdkVersion:'24'", field+":'"+val+"'", 1), "1.14.3-baidu.1234", 1791958400); err != nil {
				t.Fatalf("%s=%s should pass: %v", field, val, err)
			}
		}
		for _, val := range []string{"23", "25", "24.1"} {
			err := ValidateBadging(strings.Replace(correct, "sdkVersion:'24'", field+":'"+val+"'", 1), "1.14.3-baidu.1234", 1791958400)
			if err == nil || !strings.Contains(err.Error(), "minimum SDK 24") || !strings.Contains(err.Error(), "Actual APK metadata") {
				t.Fatalf("%s=%s: expected minSdk error, got %v", field, val, err)
			}
		}
	}
	for _, pair := range [][2]string{
		{AppID, "io.nekohasekai.sfa"},
		{"sdkVersion:'24'", "sdkVersion:'21'"},
		{"native-code: 'arm64-v8a'", "native-code: 'arm64-v8a' 'x86'"},
		{"1791958400", "1791958401"},
	} {
		if err := ValidateBadging(strings.Replace(correct, pair[0], pair[1], 1), "1.14.3-baidu.1234", 1791958400); err == nil {
			t.Fatalf("replacement %s -> %s should fail", pair[0], pair[1])
		}
	}
}

func TestAndroidUpdateCheckerSource(t *testing.T) {
	updater := AndroidUpdateChecker()
	for _, snippet := range []string{
		"repos/iurni/sing-box/releases",
		"release.draft || release.prerelease",
		"versionCode <= BuildConfig.VERSION_CODE",
		`it.name == "SFA-Baidu-$version-arm64-v8a.apk"`,
	} {
		if !strings.Contains(updater, snippet) {
			t.Fatalf("updater missing %q", snippet)
		}
	}
	if strings.Contains(updater, "SagerNet/sing-box") || strings.Contains(updater, "SFA-version-metadata.json") {
		t.Fatal("updater must not reference upstream repo or metadata filename")
	}
}

func TestActualAndroidKotlinParser(t *testing.T) {
	embedded := os.Getenv("BAIDU_KOTLIN_LIB_DIR")
	if embedded == "" {
		if _, err := exec.LookPath("kotlinc"); err != nil {
			t.Skip("Kotlin compiler unavailable; CI runs this test on its Kotlin-equipped runner")
		}
	}
	dir := t.TempDir()
	updater := AndroidUpdateChecker()
	start := strings.Index(updater, "internal fun baiduVersionCode(")
	end := strings.Index(updater[start:], "// The fork has its own signature")
	if start < 0 || end <= 0 {
		t.Fatal("Kotlin parsing helpers must remain identifiable")
	}
	testKt := readFixture(t, "AndroidUpdateCheckerTest.kt")
	source := filepath.Join(dir, "Updater.kt")
	if err := os.WriteFile(source, []byte(updater[start:start+end]+testKt), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "test.jar")
	var compiler string
	var args []string
	var stdlib string
	if embedded != "" {
		stdlib = filepath.Join(embedded, "kotlin-stdlib-2.2.21.jar")
		compiler = "java"
		args = []string{"-cp", filepath.Join(embedded, "*"), "org.jetbrains.kotlin.cli.jvm.K2JVMCompiler", "-no-stdlib", "-no-reflect", "-classpath", stdlib, source, "-d", target}
	} else {
		compiler = "kotlinc"
		args = []string{source, "-include-runtime", "-d", target}
	}
	compiled := executil.RunExec(dir, compiler, args, nil, 120*time.Second)
	if compiled.Err != nil || compiled.ExitCode != 0 {
		t.Fatalf("kotlin compile failed (code=%d err=%v): %s %s", compiled.ExitCode, compiled.Err, compiled.Stderr, compiled.Stdout)
	}
	var runArgs []string
	if embedded != "" {
		runArgs = []string{"-cp", target + string(os.PathListSeparator) + stdlib, "UpdaterKt"}
	} else {
		runArgs = []string{"-jar", target}
	}
	res := executil.RunExec(dir, "java", runArgs, nil, 30*time.Second)
	if res.Err != nil || res.ExitCode != 0 {
		t.Fatalf("kotlin test execution failed (code=%d err=%v): %s %s", res.ExitCode, res.Err, res.Stderr, res.Stdout)
	}
}

func TestValidateNativeCore(t *testing.T) {
	header := make([]byte, 64)
	copy(header, []byte{0x7f, 0x45, 0x4c, 0x46, 2, 1})
	binary.LittleEndian.PutUint16(header[18:20], 183)
	native := append(append([]byte{}, header...), []byte("github.com/sagernet/sing-box/protocol/baidu\x00github.com/sagernet/sing-box/protocol/mieru.NewOutbound\x00github.com/sagernet/sing-box/protocol/mieru.NewInbound\x00github.com/sagernet/sing-box/protocol/tsubasa.NewOutbound\x00github.com/sagernet/sing-box/protocol/tsubasa.NewInbound\x00v1.14.3-baidu.1234")...)
	if err := ValidateNativeCore(native, "1.14.3-baidu.1234"); err != nil {
		t.Fatalf("expected valid native core, got %v", err)
	}
	otherArch := append([]byte{}, native...)
	binary.LittleEndian.PutUint16(otherArch[18:20], 62)
	if err := ValidateNativeCore(otherArch, "1.14.3-baidu.1234"); err == nil || !strings.Contains(err.Error(), "AArch64") {
		t.Fatalf("expected AArch64 error, got %v", err)
	}
	if err := ValidateNativeCore(header, "1.14.3-baidu.1234"); err == nil || !strings.Contains(err.Error(), "custom Baidu") {
		t.Fatalf("expected custom Baidu error, got %v", err)
	}
	if err := ValidateNativeCore(native, "1.14.3-baidu.9999"); err == nil || !strings.Contains(err.Error(), "expected core version") {
		t.Fatalf("expected version error, got %v", err)
	}
	withoutMieru := append(append([]byte{}, header...), []byte("github.com/sagernet/sing-box/protocol/baidu\x00v1.14.3-baidu.1234")...)
	if err := ValidateNativeCore(withoutMieru, "1.14.3-baidu.1234"); err == nil || !strings.Contains(err.Error(), "mieru protocol") {
		t.Fatalf("expected mieru error, got %v", err)
	}
	withoutMieruIn := append(append([]byte{}, header...), []byte("github.com/sagernet/sing-box/protocol/baidu\x00github.com/sagernet/sing-box/protocol/mieru.NewOutbound\x00v1.14.3-baidu.1234")...)
	if err := ValidateNativeCore(withoutMieruIn, "1.14.3-baidu.1234"); err == nil || !strings.Contains(err.Error(), "mieru protocol") {
		t.Fatalf("expected mieru inbound error, got %v", err)
	}
	withoutTsubasa := append(append([]byte{}, header...), []byte("github.com/sagernet/sing-box/protocol/baidu\x00github.com/sagernet/sing-box/protocol/mieru.NewOutbound\x00github.com/sagernet/sing-box/protocol/mieru.NewInbound\x00v1.14.3-baidu.1234")...)
	if err := ValidateNativeCore(withoutTsubasa, "1.14.3-baidu.1234"); err == nil || !strings.Contains(err.Error(), "tsubasa protocol") {
		t.Fatalf("expected tsubasa error, got %v", err)
	}
}

func findPinnedClientDir(t *testing.T) string {
	t.Helper()
	root := repoRoot(t)
	for _, dir := range []string{
		filepath.Join(root, "clients", "android"),
		filepath.Join(root, "dist", "baidu-android-work", "client"),
	} {
		if _, err := os.Stat(filepath.Join(dir, "app", "build.gradle.kts")); err == nil {
			return dir
		}
	}
	return ""
}

func TestOverlayShortcutsAndVendorUpdateSources(t *testing.T) {
	pinnedDir := findPinnedClientDir(t)
	readOrFallback := func(rel, fallback string) string {
		if pinnedDir != "" {
			if raw, err := os.ReadFile(filepath.Join(pinnedDir, filepath.FromSlash(rel))); err == nil {
				return string(raw)
			}
		}
		return fallback
	}

	upstreamShortcuts := readOrFallback("app/src/main/res/xml/shortcuts.xml", `<?xml version="1.0" encoding="utf-8"?>
<shortcuts xmlns:android="http://schemas.android.com/apk/res/android">
    <shortcut android:shortcutId="toggle">
        <intent
            android:action="android.intent.action.MAIN"
            android:targetClass="io.nekohasekai.sfa.ui.ShortcutActivity"
            android:targetPackage="io.nekohasekai.sfa" />
    </shortcut>
</shortcuts>
`)
	patchedShortcuts, err := OverlayShortcuts(upstreamShortcuts)
	if err != nil {
		t.Fatalf("OverlayShortcuts: %v", err)
	}
	if !strings.Contains(patchedShortcuts, `android:targetPackage="`+AppID+`"`) {
		t.Fatalf("shortcuts.xml missing AppID targetPackage: %s", patchedShortcuts)
	}
	if strings.Contains(patchedShortcuts, `android:targetPackage="io.nekohasekai.sfa"`) {
		t.Fatal("shortcuts.xml still references official package")
	}
	if _, err := OverlayShortcuts(patchedShortcuts); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
		t.Fatalf("expected drift error on re-applying shortcuts overlay, got %v", err)
	}

	upstreamUpdateSource := readOrFallback("app/src/main/java/io/nekohasekai/sfa/update/UpdateSource.kt", `package io.nekohasekai.sfa.update
enum class UpdateSource {
    GITHUB,
    FDROID,
    ;
    companion object {
        fun fromString(value: String): UpdateSource = when (value.lowercase()) {
            "fdroid" -> FDROID
            else -> GITHUB
        }
    }
}
`)
	patchedUpdateSource, err := OverlayUpdateSource(upstreamUpdateSource)
	if err != nil {
		t.Fatalf("OverlayUpdateSource: %v", err)
	}
	if !strings.Contains(patchedUpdateSource, `"fdroid" -> GITHUB`) || strings.Contains(patchedUpdateSource, `"fdroid" -> FDROID`) {
		t.Fatalf("UpdateSource.kt did not normalize fdroid to GITHUB: %s", patchedUpdateSource)
	}
	if _, err := OverlayUpdateSource(patchedUpdateSource); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
		t.Fatalf("expected drift error on re-applying UpdateSource.kt overlay, got %v", err)
	}

	upstreamVendor := readOrFallback("app/src/other/java/io/nekohasekai/sfa/vendor/Vendor.kt", `package io.nekohasekai.sfa.vendor
import android.util.Log
object Vendor : VendorInterface {
    override val updateSources = listOf(UpdateSource.GITHUB, UpdateSource.FDROID)

    override fun checkUpdateAsync(): UpdateInfo? = when (UpdateSource.fromString(Settings.updateSource)) {
        UpdateSource.FDROID -> checkFDroidUpdate(Application.application)
        UpdateSource.GITHUB -> {
            val track = UpdateTrack.fromString(Settings.updateTrack)
            GitHubUpdateChecker().use { checker ->
                checker.checkUpdate(track, Settings.githubToken)
            }
        }
    }

    override suspend fun downloadAndInstall(context: android.content.Context, downloadUrl: String) {
        val cachedApk = UpdateState.cachedApkFile.value
        val apkFile = if (cachedApk != null && cachedApk.exists() && cachedApk.length() > 0) {
            cachedApk
        } else {
            ApkDownloader().use { it.download(downloadUrl) }
        }
        ApkInstaller.install(context, apkFile)
    }
}
`)
	patchedVendor, err := OverlayVendorUpdateSources(upstreamVendor)
	if err != nil {
		t.Fatalf("OverlayVendorUpdateSources: %v", err)
	}
	if !strings.Contains(patchedVendor, "override val updateSources = listOf(UpdateSource.GITHUB)") {
		t.Fatal("Vendor.kt missing GitHub-only updateSources")
	}
	if strings.Contains(patchedVendor, "checkFDroidUpdate(") {
		t.Fatal("Vendor.kt still invokes checkFDroidUpdate")
	}
	if !strings.Contains(patchedVendor, "isValidCachedApk") ||
		!strings.Contains(patchedVendor, "PackageInfoCompat.getLongVersionCode") ||
		!strings.Contains(patchedVendor, "Update package is no longer cached") {
		t.Fatal("Vendor.kt missing cached APK validation or blank URL guard")
	}
	if _, err := OverlayVendorUpdateSources(patchedVendor); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
		t.Fatalf("expected drift error on re-applying Vendor.kt overlay, got %v", err)
	}

	upstreamWorker := readOrFallback("app/src/github/java/io/nekohasekai/sfa/vendor/UpdateWorker.kt", `package io.nekohasekai.sfa.vendor
class UpdateWorker {
    suspend fun doWork() {
        val updateInfo = when (UpdateSource.fromString(Settings.updateSource)) {
            UpdateSource.FDROID -> checkFDroidUpdate(appContext)
            UpdateSource.GITHUB -> {
                val track = UpdateTrack.fromString(Settings.updateTrack)
                GitHubUpdateChecker().use { it.checkUpdate(track, Settings.githubToken) }
            }
        }
    }
}
`)
	patchedWorker, err := OverlayUpdateWorker(upstreamWorker)
	if err != nil {
		t.Fatalf("OverlayUpdateWorker: %v", err)
	}
	if strings.Contains(patchedWorker, "checkFDroidUpdate(") {
		t.Fatal("UpdateWorker.kt still invokes checkFDroidUpdate")
	}
	if _, err := OverlayUpdateWorker(patchedWorker); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
		t.Fatalf("expected drift error on re-applying UpdateWorker.kt overlay, got %v", err)
	}
}

func TestValidateSignature(t *testing.T) {
	cert := strings.Repeat("12", 32)
	oldOutput := "Number of signers: 1\nSigner #1 certificate SHA-256 digest: " + cert
	newOutput := "Number of signers: 1\nSigner (minSdkVersion=33, maxSdkVersion=2147483647) certificate SHA-256 digest: " + cert + "\nSigner (minSdkVersion=24, maxSdkVersion=32) certificate SHA-256 digest: " + cert
	got, err := ValidateSignature(oldOutput, cert)
	if err != nil || got != cert {
		t.Fatalf("oldOutput: got=%q err=%v", got, err)
	}
	got, err = ValidateSignature(newOutput, cert)
	if err != nil || got != cert {
		t.Fatalf("newOutput: got=%q err=%v", got, err)
	}
	if _, err := ValidateSignature(strings.Replace(newOutput, cert, strings.Repeat("34", 32), 1), cert); err == nil || !strings.Contains(err.Error(), "actual signature metadata") {
		t.Fatalf("expected mismatch error, got %v", err)
	}
	if _, err := ValidateSignature(strings.Replace(oldOutput, "Number of signers: 1", "Number of signers: 2", 1), cert); err == nil {
		t.Fatal("expected error for 2 signers")
	}
	if _, err := ValidateSignature(oldOutput+"\nSigner #2 certificate SHA-256 digest: "+cert, cert); err == nil {
		t.Fatal("expected error for Signer #2")
	}
	if _, err := ValidateSignature("Number of signers: 1\nSource Stamp Signer certificate SHA-256 digest: "+cert, cert); err == nil {
		t.Fatal("expected error for source stamp only")
	}
}

func TestValidateSignatureSDK37OfficialFixture(t *testing.T) {
	actual := readFixture(t, "apksigner-37-official.txt")
	officialFingerprint := "32250a4b5f3a6733df57a3b9ec16c38d2c7fc5f2f693a9636f8f7b3be3549641"
	got, err := ValidateSignature(actual, officialFingerprint)
	if err != nil || got != officialFingerprint {
		t.Fatalf("got=%q err=%v", got, err)
	}
	if _, err := ValidateSignature(actual, strings.Repeat("12", 32)); err == nil || !strings.Contains(err.Error(), "V2 Signer: certificate SHA-256 digest") {
		t.Fatalf("expected V2 signer mismatch detail, got %v", err)
	}
	sdk37V3 := actual + "\nV3.0 Signer: (minSdkVersion=28, maxSdkVersion=2147483647) certificate SHA-256 digest: " + officialFingerprint
	if got, err := ValidateSignature(sdk37V3, officialFingerprint); err != nil || got != officialFingerprint {
		t.Fatalf("sdk37V3: got=%q err=%v", got, err)
	}
	if _, err := ValidateSignature(strings.Replace(sdk37V3, "V3.0 Signer", "Unknown Signer", 1), officialFingerprint); err == nil {
		t.Fatal("expected Unknown Signer rejection")
	}
}

func TestAgeSecretKeyHelperAndStringsOverlay(t *testing.T) {
	helper := ProfileAgeKeysSource()
	for _, snippet := range []string{
		"package io.nekohasekai.sfa.database",
		`Settings.dataStore.getString("$KEY_PREFIX$profileId")`,
		"Settings.dataStore.flush()",
	} {
		if !strings.Contains(helper, snippet) {
			t.Fatalf("helper missing %q", snippet)
		}
	}
	sampleStrings := "<resources>\n    <string name=\"profile_auto_update\">Auto Update</string>\n</resources>\n"
	locales := [][2]string{
		{"values", "Age Secret Key"},
		{"values-zh-rCN", "Age 私钥"},
		{"values-zh-rTW", "Age 私鑰"},
		{"values-fa", "کلید خصوصی Age"},
		{"values-ru-rRU", "Секретный ключ Age"},
	}
	for _, loc := range locales {
		patched, err := OverlayAgeStrings(sampleStrings, loc[0])
		if err != nil {
			t.Fatalf("locale %s: %v", loc[0], err)
		}
		if !strings.Contains(patched, `<string name="profile_age_secret_key">`+loc[1]+`</string>`) {
			t.Fatalf("locale %s missing label", loc[0])
		}
		if !strings.Contains(patched, `<string name="profile_age_secret_key_hint">`) {
			t.Fatalf("locale %s missing hint", loc[0])
		}
		if _, err := OverlayAgeStrings("<resources></resources>", loc[0]); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
			t.Fatalf("locale %s should fail drift check, got %v", loc[0], err)
		}
	}
	unchanged, err := OverlayAgeStrings(sampleStrings, "values-v26")
	if err != nil || unchanged != sampleStrings {
		t.Fatalf("unmatched locale should be unchanged, err=%v", err)
	}
}

func TestAndroidAgeOverlaysAgainstPinnedClient(t *testing.T) {
	root := repoRoot(t)
	var candidate string
	for _, dir := range []string{
		filepath.Join(root, "clients", "android"),
		filepath.Join(root, "dist", "baidu-android-work", "client"),
	} {
		if _, err := os.Stat(filepath.Join(dir, "app", "src", "main", "java", "io", "nekohasekai", "sfa", "utils", "HTTPClient.kt")); err == nil {
			candidate = dir
			break
		}
	}
	if candidate == "" {
		t.Skip("Pinned Android client checkout not present; CI runs this after requirements checkout")
	}
	check := func(rel string, overlay func(string) (string, error), expectedSnippets []string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(candidate, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		patched, err := overlay(string(raw))
		if err != nil {
			t.Fatalf("overlay %s: %v", rel, err)
		}
		for _, snippet := range expectedSnippets {
			if !strings.Contains(patched, snippet) {
				t.Fatalf("%s missing expected snippet: %s", rel, snippet)
			}
		}
		if _, err := overlay(patched); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
			t.Fatalf("%s re-apply should fail with drift error, got %v", rel, err)
		}
	}
	check("app/src/main/java/io/nekohasekai/sfa/utils/HTTPClient.kt", OverlayHTTPClient, []string{
		`fun getString(url: String, ageSecretKey: String = ""): String`,
		"request.setAgeSecretKey(ageSecretKey)",
	})
	check("app/src/main/java/io/nekohasekai/sfa/database/ProfileManager.kt", OverlayProfileManager, []string{
		"ProfileAgeKeys.remove(profile.id)",
	})
	check("app/src/main/java/io/nekohasekai/sfa/bg/UpdateProfileWork.kt", OverlayUpdateProfileWork, []string{
		"import io.nekohasekai.sfa.database.ProfileAgeKeys",
		"it.getString(profile.typed.remoteURL, ProfileAgeKeys.get(profile.id))",
	})
	check("app/src/main/java/io/nekohasekai/sfa/compose/screen/dashboard/DashboardViewModel.kt", OverlayDashboardViewModel, []string{
		"import io.nekohasekai.sfa.database.ProfileAgeKeys",
		"it.getString(profile.typed.remoteURL, ProfileAgeKeys.get(profile.id))",
	})
	check("app/src/main/java/io/nekohasekai/sfa/compose/screen/configuration/NewProfileViewModel.kt", OverlayNewProfileViewModel, []string{
		`val ageSecretKey: String = ""`,
		"fun updateAgeSecretKey(secretKey: String)",
		"it.getString(state.remoteUrl, state.ageSecretKey)",
		"ProfileAgeKeys.set(profile.id, state.ageSecretKey)",
	})
	check("app/src/main/java/io/nekohasekai/sfa/compose/screen/configuration/NewProfileScreen.kt", OverlayNewProfileScreen, []string{
		"R.string.profile_age_secret_key",
		"viewModel::updateAgeSecretKey",
		"PasswordVisualTransformation()",
		"Icons.Default.VisibilityOff",
	})
	check("app/src/main/java/io/nekohasekai/sfa/compose/screen/profile/EditProfileViewModel.kt", OverlayEditProfileViewModel, []string{
		`val originalAgeSecretKey: String = ""`,
		"val ageSecretKey = ProfileAgeKeys.get(profile.id)",
		"fun updateAgeSecretKey(secretKey: String)",
		"ProfileAgeKeys.set(profile.id, normalizedAgeSecretKey)",
		"it.getString(state.remoteUrl.trim().ifEmpty { profile.typed.remoteURL }, state.ageSecretKey)",
	})
	check("app/src/main/java/io/nekohasekai/sfa/compose/screen/profile/EditProfileScreen.kt", OverlayEditProfileScreen, []string{
		"R.string.profile_age_secret_key",
		"viewModel::updateAgeSecretKey",
		"PasswordVisualTransformation()",
		"Icons.Default.VisibilityOff",
	})
	for _, locale := range []string{"values", "values-zh-rCN", "values-zh-rTW", "values-fa", "values-ru-rRU"} {
		raw, err := os.ReadFile(filepath.Join(candidate, "app", "src", "main", "res", locale, "strings.xml"))
		if err != nil {
			t.Fatalf("read strings.xml for %s: %v", locale, err)
		}
		patched, err := OverlayAgeStrings(string(raw), locale)
		if err != nil {
			t.Fatalf("OverlayAgeStrings(%s): %v", locale, err)
		}
		if !strings.Contains(patched, `name="profile_age_secret_key"`) || !strings.Contains(patched, `name="profile_age_secret_key_hint"`) {
			t.Fatalf("strings.xml (%s) missing Age strings", locale)
		}
	}
}

func TestOverlayClientHandlesNonDirResFiles(t *testing.T) {
	src := findPinnedClientDir(t)
	if src == "" {
		t.Skip("Pinned Android client checkout not present")
	}
	dst := t.TempDir()
	err := filepath.Walk(src, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return executil.CopyFile(path, target)
	})
	if err != nil {
		t.Fatalf("copy android client fixture: %v", err)
	}
	// Ensure a top-level file like resources.properties inside res/ does not cause ENOTDIR.
	if err := os.WriteFile(filepath.Join(dst, "app", "src", "main", "res", "resources.properties"), []byte("unqualifiedResLocale=en\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := overlayClient(pinnedClientInfo{Directory: dst, Commit: "test"}, "1.14.11-baidu.123", 12345); err != nil {
		t.Fatalf("overlayClient failed: %v", err)
	}
	props, err := os.ReadFile(filepath.Join(dst, "version.properties"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(props), "VERSION_NAME=1.14.11-baidu.123") || !strings.Contains(string(props), "VERSION_CODE=12345") {
		t.Fatalf("unexpected version.properties: %s", string(props))
	}
	receiver, err := os.ReadFile(filepath.Join(dst, "app", "src", "github", "java", "io", "nekohasekai", "sfa", "vendor", "InstallResultReceiver.kt"))
	if err != nil {
		t.Fatal(err)
	}
	receiverText := string(receiver)
	if !strings.Contains(receiverText, "UpdateState.pendingConfirmIntent") ||
		strings.Contains(receiverText, "AppLifecycleObserver") ||
		!strings.Contains(receiverText, `ACTION_INSTALL_COMPLETE = "`+AppID+`.INSTALL_COMPLETE"`) {
		t.Fatalf("InstallResultReceiver.kt did not compose pendingConfirmIntent cleanly with AppID action: %s", receiverText)
	}
	installer, err := os.ReadFile(filepath.Join(dst, "app", "src", "github", "java", "io", "nekohasekai", "sfa", "vendor", "SystemPackageInstaller.kt"))
	if err != nil {
		t.Fatal(err)
	}
	installerText := string(installer)
	for _, snippet := range []string{
		"FileProvider.getUriForFile",
		"Intent.ACTION_VIEW",
		"ACTION_MANAGE_UNKNOWN_APP_SOURCES",
		"canRequestPackageInstalls()",
		"AppLifecycleObserver.isForeground.value",
	} {
		if !strings.Contains(installerText, snippet) {
			t.Fatalf("SystemPackageInstaller.kt missing %q", snippet)
		}
	}
}

func TestAndroidUpdateInstallOverlaysAgainstPinnedClient(t *testing.T) {
	candidate := findPinnedClientDir(t)
	if candidate == "" {
		t.Skip("Pinned Android client checkout not present; CI runs this after requirements checkout")
	}
	check := func(rel string, overlay func(string) (string, error), expectedSnippets []string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(candidate, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		patched, err := overlay(string(raw))
		if err != nil {
			t.Fatalf("overlay %s: %v", rel, err)
		}
		for _, snippet := range expectedSnippets {
			if !strings.Contains(patched, snippet) {
				t.Fatalf("%s missing expected snippet: %s", rel, snippet)
			}
		}
		if _, err := overlay(patched); err == nil || !strings.Contains(err.Error(), "changed; update the build overlay") {
			t.Fatalf("%s re-apply should fail with drift error, got %v", rel, err)
		}
	}
	check("app/src/main/java/io/nekohasekai/sfa/update/UpdateState.kt", OverlayUpdateState, []string{
		"import android.content.Intent",
		"val pendingInstallApk = mutableStateOf<File?>(null)",
		"val pendingInstallAfterPermission = mutableStateOf(false)",
		"val pendingConfirmIntent = mutableStateOf<Intent?>(null)",
		"updateInfo.value?.versionCode != info.versionCode",
		"pendingConfirmIntent.value = null",
	})
	check("app/src/github/java/io/nekohasekai/sfa/vendor/ApkDownloader.kt", OverlayApkDownloader, []string{
		`File(cacheDir, "update.apk.tmp")`,
		"UpdateState.downloadProgress.value = null",
		"tempFile.renameTo(apkFile)",
		"tempFile.delete()",
	})
	check("app/src/github/java/io/nekohasekai/sfa/vendor/SystemPackageInstaller.kt", OverlaySystemPackageInstaller, []string{
		"canRequestPackageInstalls(context: Context)",
		"val foregroundActivity = activity?.takeIf",
		"Build.VERSION.SDK_INT >= Build.VERSION_CODES.O && !context.packageManager.canRequestPackageInstalls()",
		"UpdateState.pendingInstallAfterPermission.value = true",
		"AndroidSettings.ACTION_MANAGE_UNKNOWN_APP_SOURCES",
		"FileProvider.getUriForFile",
		"Intent.ACTION_VIEW",
		"AndroidPackageInstaller.SessionParams.USER_ACTION_REQUIRED",
		"packageInstaller.abandonSession(sessionId)",
	})
	check("app/src/github/java/io/nekohasekai/sfa/vendor/InstallResultReceiver.kt", OverlayInstallResultReceiver, []string{
		"UpdateState.pendingConfirmIntent.value = it",
		`const val ACTION_INSTALL_COMPLETE = "io.nekohasekai.sfa.INSTALL_COMPLETE"`,
	})
	check("app/src/other/java/io/nekohasekai/sfa/vendor/ApkInstaller.kt", OverlayApkInstaller, []string{
		"import kotlinx.coroutines.withTimeoutOrNull",
		"if (method == InstallMethod.PACKAGE_INSTALLER && !SystemPackageInstaller.canRequestPackageInstalls(context))",
		"withTimeoutOrNull(10_000L)",
		"catch (e: CancellationException)",
		"SystemPackageInstaller.install(context, apkFile)",
	})
	check("app/src/main/java/io/nekohasekai/sfa/compose/MainActivity.kt", OverlayMainActivity, []string{
		"import io.nekohasekai.sfa.utils.AppLifecycleObserver",
		"Startup update check failed; keeping cached update state",
		"UpdateState.downloadProgress.value = null",
		"LaunchedEffect(pendingConfirmIntent, isAppForeground)",
		"installStatus as? UpdateState.InstallStatus.Failed",
		"override fun onResume()",
		"val waitingPermission = UpdateState.pendingInstallAfterPermission.value",
	})
	check("app/src/main/java/io/nekohasekai/sfa/compose/screen/settings/AppSettingsScreen.kt", OverlayAppSettingsScreen, []string{
		"UpdateState.downloadProgress.value = null",
		"showDownloadDialog = false",
	})
}
