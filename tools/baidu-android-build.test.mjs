import test from 'node:test';
import assert from 'node:assert/strict';
import { existsSync, mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { basename, dirname, join, resolve } from 'node:path';
import { spawnSync } from 'node:child_process';
import {
  overlayGradle,
  overlayHookStatusClient,
  overlayHookErrorClient,
  profileAgeKeysSource,
  overlayHTTPClient,
  overlayProfileManager,
  overlayUpdateProfileWork,
  overlayDashboardViewModel,
  overlayNewProfileViewModel,
  overlayNewProfileScreen,
  overlayEditProfileViewModel,
  overlayEditProfileScreen,
  overlayAgeStrings,
  readAndroidRequirements,
  validateGoToolchain,
  validateBadging,
  validateNativeCore,
  validateSignature,
  androidUpdateChecker,
  APP_ID,
} from './baidu-android-build.mjs';

test('SDK requirements provide an integer platform for gomobile alongside the GUI compile SDK', () => {
  const client = mkdtempSync(join(tmpdir(), 'baidu-android-sdk-fixture-'));
  try {
    mkdirSync(join(client, 'app'));
    writeFileSync(join(client, 'app/build.gradle.kts'), 'compileSdk = 37\ncompileSdkMinor = 1\nndkVersion = "28.0.13004108"\n');
    writeFileSync(join(client, 'version.properties'), 'VERSION_CODE=743\nVERSION_NAME=1.14.3\nGO_VERSION=go1.26.8\n');
    assert.deepEqual(readAndroidRequirements(client).sdkPackages, ['platforms;android-24', 'platforms;android-37.1', 'build-tools;37.0.0', 'ndk;28.0.13004108']);
    assert.equal(readAndroidRequirements(client).goVersion, '1.26.8');
  } finally {
    // The test deletes only the exact absolute directory returned by mkdtemp.
    assert.equal(dirname(resolve(client)), resolve(tmpdir()));
    assert.ok(basename(client).startsWith('baidu-android-sdk-fixture-'));
    rmSync(client, { recursive: true, force: true });
  }
});

test('Android requirements refuse a missing or invalid pinned Go version', () => {
  const client = mkdtempSync(join(tmpdir(), 'baidu-android-go-fixture-'));
  try {
    mkdirSync(join(client, 'app'));
    writeFileSync(join(client, 'app/build.gradle.kts'), 'compileSdk = 37\nndkVersion = "28.0.13004108"\n');
    assert.throws(() => readAndroidRequirements(client), /version\.properties is missing/);
    for (const props of ['VERSION_NAME=1.14.3\n', 'GO_VERSION=\n', 'GO_VERSION=1.26.8\n', 'GO_VERSION=go1.26\n', 'GO_VERSION=go1.26.8rc1\n', 'GO_VERSION=go1.26.8\nGO_VERSION=go1.26.9\n']) {
      writeFileSync(join(client, 'version.properties'), props);
      assert.throws(() => readAndroidRequirements(client), /exactly one valid stable GO_VERSION/);
    }
    writeFileSync(join(client, 'version.properties'), 'GO_VERSION=go1.26.8\r\n');
    assert.equal(readAndroidRequirements(client).goVersion, '1.26.8');
  } finally {
    assert.equal(dirname(resolve(client)), resolve(tmpdir()));
    assert.ok(basename(client).startsWith('baidu-android-go-fixture-'));
    rmSync(client, { recursive: true, force: true });
  }
});

test('Android libbox refuses a different installed Go compiler', () => {
  assert.doesNotThrow(() => validateGoToolchain('go1.26.8', '1.26.8'));
  for (const actual of ['go1.25.5', 'go1.26.9', 'go1.26.8rc1'])
    assert.throws(() => validateGoToolchain(actual, '1.26.8'), /requires the pinned client's Go toolchain go1\.26\.8/);
});

test('Android overlay uses a separate app ID and removes all non-arm64 outputs', () => {
  const upstream = 'applicationId = "io.nekohasekai.sfa"\nbase.archivesName.set("SFA-${versionName}")\ninclude("armeabi-v7a", "arm64-v8a", "x86", "x86_64")\nisUniversalApk = true\ntargetSdk = 37';
  const patched = overlayGradle(upstream);
  assert.match(patched, /applicationId = "io.github.iurni.singbox.baidu"/);
  assert.match(patched, /include\("arm64-v8a"\)/);
  assert.doesNotMatch(patched, /abiFilters/);
  assert.match(patched, /isUniversalApk = false/);
  assert.doesNotMatch(patched, /armeabi-v7a|x86/);
  assert.throws(() => overlayGradle(upstream.replace('isUniversalApk = true', 'isUniversalApk = false')), /changed/);
});

test('Optional official hook rejection is limited to IPC failures and keeps both parcel scopes', () => {
  const upstream = readFileSync(new URL('./fixtures/HookStatusClient.kt', import.meta.url), 'utf8');
  const patched = overlayHookStatusClient(upstream);
  assert.equal((patched.match(/ConnectivityBinderUtils\.withParcel \{ data, reply ->/g) || []).length, 2);
  assert.equal((patched.match(/optionalHook \{/g) || []).length, 2);
  assert.deepEqual([...patched.matchAll(/catch \(_: ([^)]+)\)/g)].map(match => match[1]), ['SecurityException', 'RemoteException']);
  for (const exception of ['SecurityException', 'RemoteException'])
    assert.match(patched, new RegExp(`catch \\(_: ${exception}\\) \\{\\n        statusFlow\\.value = null\\n        null\\n    \\}`));
  for (const transaction of ['TRANSACTION_STATUS', 'TRANSACTION_GET_INSTALLED_PACKAGES'])
    assert.equal((patched.match(new RegExp(transaction, 'g')) || []).length, 1);
  assert.match(patched, /if \(!ok\) \{\n\s+statusFlow\.value = null\n\s+return\n\s+\}/);
  assert.match(patched, /if \(!ok\) return@withParcel null/);
  assert.equal((patched.match(/reply\.readException\(\)/g) || []).length, 2);
  assert.doesNotMatch(patched, /BuildConfig|setCalling|clearCalling|isCallerAllowed/);
  for (const [from, to] of [
    ['TRANSACTION_STATUS', 'NEW_TRANSACTION_STATUS'],
    ['data.writeLong(flags)', 'data.writeLong(flags + 1)'],
  ]) assert.throws(() => overlayHookStatusClient(upstream.replace(from, to)), /changed; update the build overlay/);
  assert.throws(() => overlayHookStatusClient(patched), /changed; update the build overlay/);
});

test('Optional hook error-log IPC preserves result failures and catches transport or permission denial', () => {
  const upstream = readFileSync(new URL('./fixtures/HookErrorClient.kt', import.meta.url), 'utf8');
  const patched = overlayHookErrorClient(upstream);
  assert.deepEqual([...patched.matchAll(/catch \(e: ([^)]+)\)/g)].map(match => match[1]), ['SecurityException', 'RemoteException']);
  assert.match(patched, /return try \{\n\s+ConnectivityBinderUtils\.withParcel/);
  assert.equal((patched.match(/failureResult\(Failure\.REMOTE_ERROR, e\.message\)/g) || []).length, 2);
  assert.equal((patched.match(/reply\.readException\(\)/g) || []).length, 1);
  for (const unchanged of [
    '?: return failureResult(Failure.SERVICE_UNAVAILABLE)',
    'return@withParcel failureResult(Failure.TRANSACTION_FAILED)',
    'failureResult(Failure.PROTOCOL_ERROR, "reply too short: ${reply.dataAvail()}")',
    'Result(logs = slice.list as List<LogEntry>, hasWarnings = hasWarnings)',
  ]) assert.ok(patched.includes(unchanged));
  assert.doesNotMatch(patched, /BuildConfig|setCalling|clearCalling|isCallerAllowed/);
  assert.throws(() => overlayHookErrorClient(upstream.replace('TRANSACTION_GET_ERRORS', 'NEW_TRANSACTION_GET_ERRORS')), /changed; update the build overlay/);
  assert.throws(() => overlayHookErrorClient(patched), /changed; update the build overlay/);
});

test('Android 1.14.4 error IPC preserves malformed-parcel handling and rejects unreviewed changes', () => {
  const upstream = readFileSync(new URL('./fixtures/HookErrorClient-v1.14.4.kt', import.meta.url), 'utf8');
  const patched = overlayHookErrorClient(upstream);
  assert.match(patched, /return try \{\n\s+ConnectivityBinderUtils\.withParcel/);
  assert.deepEqual([...patched.matchAll(/catch \(e: ([^)]+)\)/g)].map(match => match[1]),
    ['BadParcelableException', 'SecurityException', 'RemoteException']);
  assert.match(patched, /catch \(e: BadParcelableException\) \{\n\s+return@withParcel failureResult\(Failure\.REMOTE_ERROR, e\.message\)/);
  assert.throws(() => overlayHookErrorClient(upstream.replace('TRANSACTION_GET_ERRORS', 'NEW_TRANSACTION_GET_ERRORS')), /changed; update the build overlay/);
  assert.throws(() => overlayHookErrorClient(patched), /changed; update the build overlay/);
});

test('APK metadata gate rejects another package, ABI, version or minimum SDK', () => {
  const correct = `package: name='${APP_ID}' versionCode='1791958400' versionName='1.14.3-baidu.1234'\napplication-label:'SFA Baidu'\nsdkVersion:'24'\nnative-code: 'arm64-v8a'`;
  assert.doesNotThrow(() => validateBadging(correct, '1.14.3-baidu.1234', 1791958400));
  for (const field of ['sdkVersion', 'minSdkVersion']) {
    for (const value of ['24', '24.0'])
      assert.doesNotThrow(() => validateBadging(correct.replace("sdkVersion:'24'", `${field}:'${value}'`), '1.14.3-baidu.1234', 1791958400));
    for (const value of ['23', '25', '24.1'])
      assert.throws(() => validateBadging(correct.replace("sdkVersion:'24'", `${field}:'${value}'`), '1.14.3-baidu.1234', 1791958400), /minimum SDK 24.*Actual APK metadata/);
  }
  for (const [from, to] of [[APP_ID, 'io.nekohasekai.sfa'], ["sdkVersion:'24'", "sdkVersion:'21'"], ["native-code: 'arm64-v8a'", "native-code: 'arm64-v8a' 'x86'"], ['1791958400', '1791958401']])
    assert.throws(() => validateBadging(correct.replace(from, to), '1.14.3-baidu.1234', 1791958400));
});

test('Android updater stays on fork stable APKs and compares release version codes', () => {
  const updater = androidUpdateChecker();
  assert.match(updater, /repos\/iurni\/sing-box\/releases/);
  assert.match(updater, /release\.draft \|\| release\.prerelease/);
  assert.match(updater, /versionCode <= BuildConfig\.VERSION_CODE/);
  assert.match(updater, /it\.name == "SFA-Baidu-\$version-arm64-v8a\.apk"/);
  assert.doesNotMatch(updater, /SagerNet\/sing-box|SFA-version-metadata\.json/);
});

test('actual Android Kotlin parser rejects ambiguous or invalid release metadata', t => {
  const embedded = process.env.BAIDU_KOTLIN_LIB_DIR;
  if (!embedded && spawnSync('kotlinc', ['-version']).error?.code === 'ENOENT') {
    t.skip('Kotlin compiler unavailable; CI runs this test on its Kotlin-equipped runner');
    return;
  }
  const dir = mkdtempSync(join(tmpdir(), 'baidu-android-update-'));
  try {
    const updater = androidUpdateChecker();
    const start = updater.indexOf('internal fun baiduVersionCode(');
    const end = updater.indexOf('// The fork has its own signature', start);
    assert(start >= 0 && end > start, 'Kotlin parsing helpers must remain identifiable');
    const source = join(dir, 'Updater.kt');
    writeFileSync(source, updater.slice(start, end) + readFileSync('tools/fixtures/AndroidUpdateCheckerTest.kt', 'utf8'));
    const target = join(dir, 'test.jar');
    const stdlib = embedded ? join(embedded, 'kotlin-stdlib-2.2.21.jar') : null;
    const compiler = embedded ? 'java' : 'kotlinc';
    const args = embedded
      ? ['-cp', join(embedded, '*'), 'org.jetbrains.kotlin.cli.jvm.K2JVMCompiler', '-no-stdlib', '-no-reflect', '-classpath', stdlib, source, '-d', target]
      : [source, '-include-runtime', '-d', target];
    const compiled = spawnSync(compiler, args, { encoding: 'utf8', timeout: 120000 });
    assert.equal(compiled.status, 0, compiled.error || compiled.stderr || compiled.stdout);
    const run = spawnSync('java', embedded ? ['-cp', `${target}${process.platform === 'win32' ? ';' : ':'}${stdlib}`, 'UpdaterKt'] : ['-jar', target],
      { encoding: 'utf8', timeout: 30000 });
    assert.equal(run.status, 0, run.error || run.stderr || run.stdout);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('Native core gate refuses a wrong ELF architecture or stock library', () => {
  const header = Buffer.alloc(64);
  header.set([0x7f, 0x45, 0x4c, 0x46, 2, 1]);
  header.writeUInt16LE(183, 18);
  const native = Buffer.concat([header, Buffer.from('github.com/sagernet/sing-box/protocol/baidu\0github.com/sagernet/sing-box/protocol/mieru.NewOutbound\0v1.14.3-baidu.1234')]);
  assert.doesNotThrow(() => validateNativeCore(native, '1.14.3-baidu.1234'));
  const otherArchitecture = Buffer.from(native);
  otherArchitecture.writeUInt16LE(62, 18);
  assert.throws(() => validateNativeCore(otherArchitecture, '1.14.3-baidu.1234'), /AArch64/);
  assert.throws(() => validateNativeCore(header, '1.14.3-baidu.1234'), /custom Baidu/);
  assert.throws(() => validateNativeCore(native, '1.14.3-baidu.9999'), /expected core version/);
  const withoutMieru = Buffer.concat([header, Buffer.from('github.com/sagernet/sing-box/protocol/baidu\0v1.14.3-baidu.1234')]);
  assert.throws(() => validateNativeCore(withoutMieru, '1.14.3-baidu.1234'), /mieru outbound/);
});

test('APK signature gate recognizes v3.1 SDK ranges without accepting a different signer', () => {
  const certificate = '12'.repeat(32);
  const oldOutput = `Number of signers: 1\nSigner #1 certificate SHA-256 digest: ${certificate}`;
  const newOutput = `Number of signers: 1\nSigner (minSdkVersion=33, maxSdkVersion=2147483647) certificate SHA-256 digest: ${certificate}\nSigner (minSdkVersion=24, maxSdkVersion=32) certificate SHA-256 digest: ${certificate}`;
  assert.equal(validateSignature(oldOutput, certificate), certificate);
  assert.equal(validateSignature(newOutput, certificate), certificate);
  assert.throws(() => validateSignature(newOutput.replace(certificate, '34'.repeat(32)), certificate), /actual signature metadata/);
  assert.throws(() => validateSignature(oldOutput.replace('Number of signers: 1', 'Number of signers: 2'), certificate));
  assert.throws(() => validateSignature(`${oldOutput}\nSigner #2 certificate SHA-256 digest: ${certificate}`, certificate));
  assert.throws(() => validateSignature(`Number of signers: 1\nSource Stamp Signer certificate SHA-256 digest: ${certificate}`, certificate));
});

test('Actual Google SDK 37 output for the official public SFA APK parses its signer fingerprint', () => {
  const actual = readFileSync(new URL('./fixtures/apksigner-37-official.txt', import.meta.url), 'utf8');
  const officialFingerprint = '32250a4b5f3a6733df57a3b9ec16c38d2c7fc5f2f693a9636f8f7b3be3549641';
  assert.equal(validateSignature(actual, officialFingerprint), officialFingerprint);
  assert.throws(() => validateSignature(actual, '12'.repeat(32)), /V2 Signer: certificate SHA-256 digest/);
  const sdk37V3 = `${actual}\nV3.0 Signer: (minSdkVersion=28, maxSdkVersion=2147483647) certificate SHA-256 digest: ${officialFingerprint}`;
  assert.equal(validateSignature(sdk37V3, officialFingerprint), officialFingerprint);
  assert.throws(() => validateSignature(sdk37V3.replace('V3.0 Signer', 'Unknown Signer'), officialFingerprint));
});

test('Android Age secret key storage helper and string overlays are valid and drift-checked', () => {
  const helper = profileAgeKeysSource();
  assert.match(helper, /package io\.nekohasekai\.sfa\.database/);
  assert.match(helper, /Settings\.dataStore\.getString\("\$KEY_PREFIX\$profileId"\)/);
  assert.match(helper, /Settings\.dataStore\.flush\(\)/);
  const sampleStrings = '<resources>\n    <string name="profile_auto_update">Auto Update</string>\n</resources>\n';
  for (const [locale, expected] of [
    ['values', 'Age Secret Key'],
    ['values-zh-rCN', 'Age 私钥'],
    ['values-zh-rTW', 'Age 私鑰'],
    ['values-fa', 'کلید خصوصی Age'],
    ['values-ru-rRU', 'Секретный ключ Age'],
  ]) {
    const patched = overlayAgeStrings(sampleStrings, locale);
    assert.ok(patched.includes(`<string name="profile_age_secret_key">${expected}</string>`));
    assert.ok(patched.includes('<string name="profile_age_secret_key_hint">'));
    assert.throws(() => overlayAgeStrings('<resources></resources>', locale), /changed; update the build overlay/);
  }
  assert.equal(overlayAgeStrings(sampleStrings, 'values-v26'), sampleStrings);
});

test('Android Age secret key UI and fetch overlays apply cleanly to pinned client sources', t => {
  const root = resolve(import.meta.dirname, '..');
  const candidate = [
    join(root, 'clients/android'),
    join(root, 'dist/baidu-android-work/client'),
  ].find(dir => existsSync(join(dir, 'app/src/main/java/io/nekohasekai/sfa/utils/HTTPClient.kt')));
  if (!candidate) {
    t.skip('Pinned Android client checkout not present; CI runs this after requirements checkout');
    return;
  }
  const check = (relativePath, overlay, expectedSnippets) => {
    const original = readFileSync(join(candidate, relativePath), 'utf8');
    const patched = overlay(original);
    for (const snippet of expectedSnippets) {
      assert.ok(patched.includes(snippet), `${relativePath} missing expected snippet: ${snippet}`);
    }
    assert.throws(() => overlay(patched), /changed; update the build overlay/);
  };
  check('app/src/main/java/io/nekohasekai/sfa/utils/HTTPClient.kt', overlayHTTPClient, [
    'fun getString(url: String, ageSecretKey: String = ""): String',
    'request.setAgeSecretKey(ageSecretKey)',
  ]);
  check('app/src/main/java/io/nekohasekai/sfa/database/ProfileManager.kt', overlayProfileManager, [
    'ProfileAgeKeys.remove(profile.id)',
  ]);
  check('app/src/main/java/io/nekohasekai/sfa/bg/UpdateProfileWork.kt', overlayUpdateProfileWork, [
    'import io.nekohasekai.sfa.database.ProfileAgeKeys',
    'it.getString(profile.typed.remoteURL, ProfileAgeKeys.get(profile.id))',
  ]);
  check('app/src/main/java/io/nekohasekai/sfa/compose/screen/dashboard/DashboardViewModel.kt', overlayDashboardViewModel, [
    'import io.nekohasekai.sfa.database.ProfileAgeKeys',
    'it.getString(profile.typed.remoteURL, ProfileAgeKeys.get(profile.id))',
  ]);
  check('app/src/main/java/io/nekohasekai/sfa/compose/screen/configuration/NewProfileViewModel.kt', overlayNewProfileViewModel, [
    'val ageSecretKey: String = ""',
    'fun updateAgeSecretKey(secretKey: String)',
    'it.getString(state.remoteUrl, state.ageSecretKey)',
    'ProfileAgeKeys.set(profile.id, state.ageSecretKey)',
  ]);
  check('app/src/main/java/io/nekohasekai/sfa/compose/screen/configuration/NewProfileScreen.kt', overlayNewProfileScreen, [
    'R.string.profile_age_secret_key',
    'viewModel::updateAgeSecretKey',
    'PasswordVisualTransformation()',
    'Icons.Default.VisibilityOff',
  ]);
  check('app/src/main/java/io/nekohasekai/sfa/compose/screen/profile/EditProfileViewModel.kt', overlayEditProfileViewModel, [
    'val originalAgeSecretKey: String = ""',
    'val ageSecretKey = ProfileAgeKeys.get(profile.id)',
    'fun updateAgeSecretKey(secretKey: String)',
    'ProfileAgeKeys.set(profile.id, normalizedAgeSecretKey)',
    'it.getString(state.remoteUrl.trim().ifEmpty { profile.typed.remoteURL }, state.ageSecretKey)',
  ]);
  check('app/src/main/java/io/nekohasekai/sfa/compose/screen/profile/EditProfileScreen.kt', overlayEditProfileScreen, [
    'R.string.profile_age_secret_key',
    'viewModel::updateAgeSecretKey',
    'PasswordVisualTransformation()',
    'Icons.Default.VisibilityOff',
  ]);
  for (const locale of ['values', 'values-zh-rCN', 'values-zh-rTW', 'values-fa', 'values-ru-rRU']) {
    const raw = readFileSync(join(candidate, 'app/src/main/res', locale, 'strings.xml'), 'utf8');
    const patched = overlayAgeStrings(raw, locale);
    assert.ok(patched.includes('name="profile_age_secret_key"'));
    assert.ok(patched.includes('name="profile_age_secret_key_hint"'));
  }
});
