#!/usr/bin/env node
// Build the official pinned Android UI with this checkout's custom libbox.
// Signing material lives only in Actions secrets / an ignored build directory.
import { copyFileSync, existsSync, mkdirSync, readFileSync, readdirSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { createHash } from 'node:crypto';
import { dirname, isAbsolute, join, relative, resolve, sep } from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

export const APP_ID = 'io.github.iurni.singbox.baidu';
export const APP_NAME = 'SFA Baidu';
export const CLIENT_URL = 'https://github.com/SagerNet/sing-box-for-android.git';
export const PACKAGE_DIRECTORY = 'dist/baidu-android-packages';

function run(command, args, { cwd = process.cwd(), env = {}, capture = false } = {}) {
  const result = spawnSync(command, args, {
    cwd, env: { ...process.env, ...env }, encoding: 'utf8',
    stdio: capture ? 'pipe' : 'inherit', maxBuffer: 32 * 1024 * 1024,
  });
  if (result.error) throw result.error;
  if (result.status !== 0) throw new Error(`${command} failed (${result.status}). ${capture ? result.stderr || '' : ''}`);
  return (result.stdout || '').trim();
}
function git(...args) { return run('git', args, { capture: true }); }
function sha256(path) { return createHash('sha256').update(readFileSync(path)).digest('hex'); }
function isDescendant(parent, path) {
  const child = relative(parent, path);
  return child !== '' && child !== '..' && !child.startsWith(`..${sep}`) && !isAbsolute(child);
}
function assertGeneratedPath(root, path) {
  const absolute = resolve(path);
  const workRoot = resolve(root, 'dist/baidu-android-work');
  if (!isDescendant(workRoot, absolute)) throw new Error('Refusing to clean outside the generated Android work directory.');
  let existingAncestor = absolute;
  while (!existsSync(existingAncestor)) existingAncestor = dirname(existingAncestor);
  const physicalRoot = realpathSync(root);
  const physicalAncestor = realpathSync(existingAncestor);
  if (physicalAncestor !== physicalRoot && !isDescendant(physicalRoot, physicalAncestor))
    throw new Error('Generated Android build path resolves outside the core workspace.');
  return absolute;
}
function requiredEnv(name) {
  if (!process.env[name]) throw new Error(`Required build setting ${name} is missing.`);
  return process.env[name];
}
function replaceOnce(text, from, to, label) {
  if (text.split(from).length !== 2) throw new Error(`Upstream Android ${label} changed; update the build overlay before releasing.`);
  return text.replace(from, to);
}

export function readAndroidRequirements(clientRoot) {
  const build = readFileSync(join(clientRoot, 'app/build.gradle.kts'), 'utf8');
  const propertiesPath = join(clientRoot, 'version.properties');
  if (!existsSync(propertiesPath)) throw new Error('The pinned Android client version.properties is missing; cannot determine its Go toolchain.');
  const properties = readFileSync(propertiesPath, 'utf8');
  const goEntries = [...properties.matchAll(/^GO_VERSION=([^\r\n]*)\r?$/gm)];
  const goVersion = goEntries[0]?.[1].match(/^go((?:[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*))$/)?.[1];
  if (goEntries.length !== 1 || !goVersion) throw new Error('The pinned Android client must declare exactly one valid stable GO_VERSION (for example go1.26.8) in version.properties.');
  const compileSdk = build.match(/\bcompileSdk\s*=\s*(\d+)\b/)?.[1];
  const minor = build.match(/\bcompileSdkMinor\s*=\s*(\d+)\b/)?.[1];
  const ndk = build.match(/\bndkVersion\s*=\s*"(\d+(?:\.\d+){2})"/)?.[1];
  if (!compileSdk || !ndk) throw new Error('Cannot determine the pinned Android SDK/NDK requirements.');
  return {
    java: 17, goVersion,
    // gomobile v0.1.13 only recognizes integer platform directory suffixes;
    // android-37.1 alone cannot supply its API-24 Java binding bootclasspath.
    sdkPackages: ['platforms;android-24', `platforms;android-${compileSdk}${minor ? `.${minor}` : ''}`, `build-tools;${compileSdk}.0.0`, `ndk;${ndk}`],
    buildTools: `${compileSdk}.0.0`, ndk,
  };
}

export function validateGoToolchain(actual, expected) {
  if (actual !== `go${expected}`)
    throw new Error(`Android libbox requires the pinned client's Go toolchain go${expected}; actual GOVERSION is ${actual}.`);
}

export function overlayGradle(text) {
  text = replaceOnce(text, 'applicationId = "io.nekohasekai.sfa"', `applicationId = "${APP_ID}"`, 'application identifier');
  text = replaceOnce(text, 'base.archivesName.set("SFA-${versionName}")', 'base.archivesName.set("SFA-Baidu-${versionName}")', 'archive name');
  text = replaceOnce(text, 'include("armeabi-v7a", "arm64-v8a", "x86", "x86_64")', 'include("arm64-v8a")', 'ABI splits');
  text = replaceOnce(text, 'isUniversalApk = true', 'isUniversalApk = false', 'universal APK');
  // AGP rejects defaultConfig.ndk.abiFilters together with ABI splits. The
  // single ABI split filters native dependencies too; verify the final APK below.
  // Keep the upstream namespace so generated and handwritten classes match.
  return text;
}

export function overlayHookStatusClient(text) {
  text = text.replaceAll('\r\n', '\n');
  text = replaceOnce(text, 'import android.content.pm.PackageInfo\n', 'import android.content.pm.PackageInfo\nimport android.os.RemoteException\n', 'optional hook imports');
  const refresh = `        ConnectivityBinderUtils.withParcel { data, reply ->
            data.writeInterfaceToken(HookStatusKeys.DESCRIPTOR)
            val ok = binder.transact(HookStatusKeys.TRANSACTION_STATUS, data, reply, 0)
            if (!ok) {
                statusFlow.value = null
                return
            }
            reply.readException()
            statusFlow.value = Status(
                active = reply.readInt() != 0,
                lastPatchedAt = reply.readLong(),
                version = reply.readInt(),
                systemPid = reply.readInt(),
            )
        }`;
  const packages = `        return ConnectivityBinderUtils.withParcel { data, reply ->
            data.writeInterfaceToken(HookStatusKeys.DESCRIPTOR)
            data.writeLong(flags)
            data.writeInt(userId)
            val ok = binder.transact(HookStatusKeys.TRANSACTION_GET_INSTALLED_PACKAGES, data, reply, 0)
            if (!ok) return@withParcel null
            reply.readException()
            val slice = ParceledListSlice.CREATOR.createFromParcel(reply, PackageInfo::class.java.classLoader)
            @Suppress("UNCHECKED_CAST")
            (slice as ParceledListSlice<PackageInfo>).list
        }`;
  const indent = block => block.split('\n').map(line => `    ${line}`).join('\n');
  text = replaceOnce(text, refresh, `        optionalHook {\n${indent(refresh)}\n        }`, 'optional hook status IPC');
  text = replaceOnce(text, packages, `        return optionalHook {\n${indent(packages.replace('        return ', '        '))}\n        }`, 'optional hook package IPC');
  // The official module may reject this fork's separate application ID. Treat
  // only IPC permission/transport failures as an unavailable optional hook.
  // Keep withParcel unchanged so its finally block always recycles both parcels.
  text = replaceOnce(text, '    }\n}\n', `    }

    private inline fun <T> optionalHook(block: () -> T): T? = try {
        block()
    } catch (_: SecurityException) {
        statusFlow.value = null
        null
    } catch (_: RemoteException) {
        statusFlow.value = null
        null
    }
}
`, 'optional hook fallback');
  return text;
}

export function overlayHookErrorClient(text) {
  text = text.replaceAll('\r\n', '\n');
  const query = `        return ConnectivityBinderUtils.withParcel { data, reply ->
            data.writeInterfaceToken(HookStatusKeys.DESCRIPTOR)
            if (!binder.transact(HookStatusKeys.TRANSACTION_GET_ERRORS, data, reply, 0)) {
                return@withParcel failureResult(Failure.TRANSACTION_FAILED)
            }
            try {
                reply.readException()
            } catch (e: RemoteException) {
                return@withParcel failureResult(Failure.REMOTE_ERROR, e.message)
            }
            if (reply.dataAvail() < 4) {
                return@withParcel failureResult(Failure.PROTOCOL_ERROR, "reply too short: \${reply.dataAvail()}")
            }
            val hasWarnings = reply.readInt() != 0
            val slice = ParceledListSlice.CREATOR.createFromParcel(reply, LogEntry::class.java.classLoader)
            @Suppress("UNCHECKED_CAST")
            Result(logs = slice.list as List<LogEntry>, hasWarnings = hasWarnings)
        }`;
  // v1.14.4 also handles malformed parcelables; keep that protection intact.
  // Match either known upstream body exactly so an unreviewed IPC change
  // continues to block publication.
  const queryV1144 = query.replace(
    '            val slice = ParceledListSlice.CREATOR.createFromParcel(reply, LogEntry::class.java.classLoader)',
    `            val slice =
                try {
                    ParceledListSlice.CREATOR.createFromParcel(reply, LogEntry::class.java.classLoader)
                } catch (e: BadParcelableException) {
                    return@withParcel failureResult(Failure.REMOTE_ERROR, e.message)
                }`,
  );
  const variants = [query, queryV1144].filter(candidate => text.split(candidate).length === 2);
  if (variants.length !== 1) throw new Error('Upstream Android optional hook error IPC changed; update the build overlay before releasing.');
  const selected = variants[0];
  const block = selected.replace('        return ', '        ').replace(`            try {
                reply.readException()
            } catch (e: RemoteException) {
                return@withParcel failureResult(Failure.REMOTE_ERROR, e.message)
            }`, '            reply.readException()');
  return replaceOnce(text, selected, `        return try {
${block.split('\n').map(line => `    ${line}`).join('\n')}
        } catch (e: SecurityException) {
            failureResult(Failure.REMOTE_ERROR, e.message)
        } catch (e: RemoteException) {
            failureResult(Failure.REMOTE_ERROR, e.message)
        }`, 'optional hook error IPC');
}

export function profileAgeKeysSource() {
  return `package io.nekohasekai.sfa.database

object ProfileAgeKeys {
    private const val KEY_PREFIX = "baidu_profile_age_secret_key_"

    fun get(profileId: Long): String =
        if (profileId > 0L) Settings.dataStore.getString("$KEY_PREFIX$profileId") ?: "" else ""

    suspend fun set(profileId: Long, secretKey: String) {
        if (profileId <= 0L) return
        val trimmed = secretKey.trim()
        val key = "$KEY_PREFIX$profileId"
        if (trimmed.isEmpty()) {
            Settings.dataStore.remove(key)
        } else {
            Settings.dataStore.putString(key, trimmed)
        }
        Settings.dataStore.flush()
    }

    suspend fun remove(profileId: Long) {
        if (profileId <= 0L) return
        Settings.dataStore.remove("$KEY_PREFIX$profileId")
        Settings.dataStore.flush()
    }
}
`;
}

export function overlayHTTPClient(text) {
  text = text.replaceAll('\r\n', '\n');
  return replaceOnce(text, `    fun getString(url: String): String {
        val request = client.newRequest()
        request.setUserAgent(userAgent)
        request.setURL(url)
        val response = request.execute()
        return response.content.unwrap
    }`, `    fun getString(url: String, ageSecretKey: String = ""): String {
        val request = client.newRequest()
        request.setUserAgent(userAgent)
        request.setURL(url)
        if (ageSecretKey.isNotBlank()) {
            request.setAgeSecretKey(ageSecretKey)
        }
        val response = request.execute()
        return response.content.unwrap
    }`, 'HTTPClient getString');
}

export function overlayProfileManager(text) {
  text = text.replaceAll('\r\n', '\n');
  text = replaceOnce(text, `    suspend fun delete(profile: Profile): Int {
        try {
            return instance.profileDao().delete(profile)
        } finally {
            onProfilesChanged()
        }
    }`, `    suspend fun delete(profile: Profile): Int {
        try {
            return instance.profileDao().delete(profile)
        } finally {
            ProfileAgeKeys.remove(profile.id)
            onProfilesChanged()
        }
    }`, 'ProfileManager single delete');
  text = replaceOnce(text, `    suspend fun delete(profiles: List<Profile>): Int {
        try {
            return instance.profileDao().delete(profiles)
        } finally {
            onProfilesChanged()
        }
    }`, `    suspend fun delete(profiles: List<Profile>): Int {
        try {
            return instance.profileDao().delete(profiles)
        } finally {
            for (profile in profiles) {
                ProfileAgeKeys.remove(profile.id)
            }
            onProfilesChanged()
        }
    }`, 'ProfileManager batch delete');
  return text;
}

export function overlayUpdateProfileWork(text) {
  text = text.replaceAll('\r\n', '\n');
  text = replaceOnce(text, 'import io.nekohasekai.sfa.database.ProfileManager\n',
    'import io.nekohasekai.sfa.database.ProfileAgeKeys\nimport io.nekohasekai.sfa.database.ProfileManager\n',
    'UpdateProfileWork imports');
  return replaceOnce(text,
    'val content = HTTPClient().use { it.getString(profile.typed.remoteURL) }',
    'val content = HTTPClient().use { it.getString(profile.typed.remoteURL, ProfileAgeKeys.get(profile.id)) }',
    'UpdateProfileWork fetch');
}

export function overlayDashboardViewModel(text) {
  text = text.replaceAll('\r\n', '\n');
  text = replaceOnce(text, 'import io.nekohasekai.sfa.database.ProfileManager\n',
    'import io.nekohasekai.sfa.database.ProfileAgeKeys\nimport io.nekohasekai.sfa.database.ProfileManager\n',
    'DashboardViewModel imports');
  return replaceOnce(text,
    'val content = HTTPClient().use { it.getString(profile.typed.remoteURL) }',
    'val content = HTTPClient().use { it.getString(profile.typed.remoteURL, ProfileAgeKeys.get(profile.id)) }',
    'DashboardViewModel remote update');
}

export function overlayNewProfileViewModel(text) {
  text = text.replaceAll('\r\n', '\n');
  text = replaceOnce(text, 'import io.nekohasekai.sfa.database.ProfileManager\n',
    'import io.nekohasekai.sfa.database.ProfileAgeKeys\nimport io.nekohasekai.sfa.database.ProfileManager\n',
    'NewProfileViewModel imports');
  text = replaceOnce(text, `    // Remote profile fields
    val remoteUrl: String = "",
    val autoUpdate: Boolean = true,`, `    // Remote profile fields
    val remoteUrl: String = "",
    val ageSecretKey: String = "",
    val autoUpdate: Boolean = true,`, 'NewProfileUiState ageSecretKey');
  text = replaceOnce(text, `    fun updateRemoteUrl(url: String) {
        _uiState.update {
            it.copy(
                remoteUrl = url,
                remoteUrlError = if (url.isNotBlank()) null else it.remoteUrlError,
            )
        }
    }`, `    fun updateRemoteUrl(url: String) {
        _uiState.update {
            it.copy(
                remoteUrl = url,
                remoteUrlError = if (url.isNotBlank()) null else it.remoteUrlError,
            )
        }
    }

    fun updateAgeSecretKey(secretKey: String) {
        _uiState.update { it.copy(ageSecretKey = secretKey) }
    }`, 'NewProfileViewModel updateAgeSecretKey');
  text = replaceOnce(text, `        // Fetch initial config - this MUST succeed for remote profiles
        val content = HTTPClient().use { it.getString(state.remoteUrl) }
        Libbox.checkConfig(content)
        val configContent = content

        configFile.writeText(configContent)

        // Create profile in database and select it
        ProfileManager.create(profile, andSelect = true)`, `        // Fetch initial config - this MUST succeed for remote profiles
        val content = HTTPClient().use { it.getString(state.remoteUrl, state.ageSecretKey) }
        Libbox.checkConfig(content)
        val configContent = content

        configFile.writeText(configContent)

        // Create profile in database and select it
        ProfileManager.create(profile, andSelect = true)
        ProfileAgeKeys.set(profile.id, state.ageSecretKey)`, 'NewProfileViewModel createRemoteProfile');
  return text;
}

export function overlayNewProfileScreen(text) {
  text = text.replaceAll('\r\n', '\n');
  text = replaceOnce(text, 'import androidx.compose.material.icons.filled.Save\n',
    'import androidx.compose.material.icons.filled.Save\nimport androidx.compose.material.icons.filled.Visibility\nimport androidx.compose.material.icons.filled.VisibilityOff\n',
    'NewProfileScreen icon imports');
  text = replaceOnce(text, 'import androidx.compose.ui.text.input.KeyboardType\n',
    'import androidx.compose.ui.text.input.KeyboardType\nimport androidx.compose.ui.text.input.PasswordVisualTransformation\nimport androidx.compose.ui.text.input.VisualTransformation\n',
    'NewProfileScreen visual transformation imports');
  text = replaceOnce(text, `    val uiState by viewModel.uiState.collectAsStateWithLifecycle()
    val context = LocalContext.current`, `    val uiState by viewModel.uiState.collectAsStateWithLifecycle()
    val context = LocalContext.current
    var ageSecretKeyVisible by remember { mutableStateOf(false) }`, 'NewProfileScreen ageSecretKeyVisible state');
  return replaceOnce(text, `                        OutlinedTextField(
                            value = uiState.remoteUrl,
                            onValueChange = viewModel::updateRemoteUrl,
                            label = { Text(stringResource(R.string.profile_url)) },
                            modifier = Modifier.fillMaxWidth(),
                            singleLine = true,
                            isError = uiState.remoteUrlError != null,
                            supportingText = {
                                uiState.remoteUrlError?.let { error ->
                                    Text(
                                        text = error,
                                        color = MaterialTheme.colorScheme.error,
                                    )
                                }
                            },
                        )

                        HorizontalDivider()`, `                        OutlinedTextField(
                            value = uiState.remoteUrl,
                            onValueChange = viewModel::updateRemoteUrl,
                            label = { Text(stringResource(R.string.profile_url)) },
                            modifier = Modifier.fillMaxWidth(),
                            singleLine = true,
                            isError = uiState.remoteUrlError != null,
                            supportingText = {
                                uiState.remoteUrlError?.let { error ->
                                    Text(
                                        text = error,
                                        color = MaterialTheme.colorScheme.error,
                                    )
                                }
                            },
                        )

                        OutlinedTextField(
                            value = uiState.ageSecretKey,
                            onValueChange = viewModel::updateAgeSecretKey,
                            label = { Text(stringResource(R.string.profile_age_secret_key)) },
                            placeholder = { Text(stringResource(R.string.profile_age_secret_key_hint)) },
                            modifier = Modifier.fillMaxWidth(),
                            singleLine = true,
                            visualTransformation =
                            if (ageSecretKeyVisible) {
                                VisualTransformation.None
                            } else {
                                PasswordVisualTransformation()
                            },
                            trailingIcon = {
                                IconButton(onClick = { ageSecretKeyVisible = !ageSecretKeyVisible }) {
                                    Icon(
                                        imageVector =
                                        if (ageSecretKeyVisible) {
                                            Icons.Default.VisibilityOff
                                        } else {
                                            Icons.Default.Visibility
                                        },
                                        contentDescription = null,
                                    )
                                }
                            },
                            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Password),
                        )

                        HorizontalDivider()`, 'NewProfileScreen ageSecretKey field');
}

export function overlayEditProfileViewModel(text) {
  text = text.replaceAll('\r\n', '\n');
  text = replaceOnce(text, 'import io.nekohasekai.sfa.database.ProfileManager\n',
    'import io.nekohasekai.sfa.database.ProfileAgeKeys\nimport io.nekohasekai.sfa.database.ProfileManager\n',
    'EditProfileViewModel imports');
  text = replaceOnce(text, `    val remoteUrl: String = "",
    val autoUpdate: Boolean = false,
    val autoUpdateInterval: Int = 60,
    val lastUpdated: Date? = null,
    // Original values for change detection
    val originalName: String = "",
    val originalIcon: String? = null,
    val originalRemoteUrl: String = "",`, `    val remoteUrl: String = "",
    val ageSecretKey: String = "",
    val autoUpdate: Boolean = false,
    val autoUpdateInterval: Int = 60,
    val lastUpdated: Date? = null,
    // Original values for change detection
    val originalName: String = "",
    val originalIcon: String? = null,
    val originalRemoteUrl: String = "",
    val originalAgeSecretKey: String = "",`, 'EditProfileUiState ageSecretKey');
  text = replaceOnce(text, `                val typedProfile = profile.typed
                _uiState.update {
                    it.copy(
                        profile = profile,
                        name = profile.name,
                        originalName = profile.name,
                        icon = profile.icon,
                        originalIcon = profile.icon,
                        profileType = typedProfile.type,
                        remoteUrl = typedProfile.remoteURL,
                        originalRemoteUrl = typedProfile.remoteURL,`, `                val typedProfile = profile.typed
                val ageSecretKey = ProfileAgeKeys.get(profile.id)
                _uiState.update {
                    it.copy(
                        profile = profile,
                        name = profile.name,
                        originalName = profile.name,
                        icon = profile.icon,
                        originalIcon = profile.icon,
                        profileType = typedProfile.type,
                        remoteUrl = typedProfile.remoteURL,
                        originalRemoteUrl = typedProfile.remoteURL,
                        ageSecretKey = ageSecretKey,
                        originalAgeSecretKey = ageSecretKey,`, 'EditProfileViewModel loadProfile');
  text = replaceOnce(text, `    fun updateRemoteUrl(url: String) {
        _uiState.update { state ->
            state.copy(
                remoteUrl = url,
                hasChanges =
                checkHasChanges(
                    state.copy(remoteUrl = url),
                ),
            )
        }
    }`, `    fun updateRemoteUrl(url: String) {
        _uiState.update { state ->
            state.copy(
                remoteUrl = url,
                hasChanges =
                checkHasChanges(
                    state.copy(remoteUrl = url),
                ),
            )
        }
    }

    fun updateAgeSecretKey(secretKey: String) {
        _uiState.update { state ->
            state.copy(
                ageSecretKey = secretKey,
                hasChanges =
                checkHasChanges(
                    state.copy(ageSecretKey = secretKey),
                ),
            )
        }
    }`, 'EditProfileViewModel updateAgeSecretKey');
  text = replaceOnce(text, `    private fun checkHasChanges(state: EditProfileUiState): Boolean = state.name != state.originalName ||
        state.icon != state.originalIcon ||
        state.remoteUrl != state.originalRemoteUrl ||
        state.autoUpdate != state.originalAutoUpdate ||
        state.autoUpdateInterval != state.originalAutoUpdateInterval`, `    private fun checkHasChanges(state: EditProfileUiState): Boolean = state.name != state.originalName ||
        state.icon != state.originalIcon ||
        state.remoteUrl != state.originalRemoteUrl ||
        state.ageSecretKey.trim() != state.originalAgeSecretKey ||
        state.autoUpdate != state.originalAutoUpdate ||
        state.autoUpdateInterval != state.originalAutoUpdateInterval`, 'EditProfileViewModel checkHasChanges');
  text = replaceOnce(text, `                // Save to database
                ProfileManager.update(profile)

                // Update UI state with new original values
                _uiState.update {
                    it.copy(
                        originalName = state.name,
                        originalIcon = state.icon,
                        originalRemoteUrl = state.remoteUrl,
                        originalAutoUpdate = state.autoUpdate,`, `                // Save to database
                val normalizedAgeSecretKey = state.ageSecretKey.trim()
                ProfileManager.update(profile)
                ProfileAgeKeys.set(profile.id, normalizedAgeSecretKey)

                // Update UI state with new original values
                _uiState.update {
                    it.copy(
                        originalName = state.name,
                        originalIcon = state.icon,
                        originalRemoteUrl = state.remoteUrl,
                        ageSecretKey = normalizedAgeSecretKey,
                        originalAgeSecretKey = normalizedAgeSecretKey,
                        originalAutoUpdate = state.autoUpdate,`, 'EditProfileViewModel saveChanges');
  return replaceOnce(text,
    'val content = HTTPClient().use { it.getString(profile.typed.remoteURL) }',
    'val content = HTTPClient().use { it.getString(state.remoteUrl.trim().ifEmpty { profile.typed.remoteURL }, state.ageSecretKey) }',
    'EditProfileViewModel updateRemoteProfile');
}

export function overlayEditProfileScreen(text) {
  text = text.replaceAll('\r\n', '\n');
  text = replaceOnce(text, 'import androidx.compose.foundation.verticalScroll\n',
    'import androidx.compose.foundation.text.KeyboardOptions\nimport androidx.compose.foundation.verticalScroll\n',
    'EditProfileScreen KeyboardOptions import');
  text = replaceOnce(text, 'import androidx.compose.material.icons.filled.Update\n',
    'import androidx.compose.material.icons.filled.Update\nimport androidx.compose.material.icons.filled.Visibility\nimport androidx.compose.material.icons.filled.VisibilityOff\n',
    'EditProfileScreen visibility icons imports');
  text = replaceOnce(text, 'import androidx.compose.ui.res.stringResource\n',
    'import androidx.compose.ui.res.stringResource\nimport androidx.compose.ui.text.input.KeyboardType\nimport androidx.compose.ui.text.input.PasswordVisualTransformation\nimport androidx.compose.ui.text.input.VisualTransformation\n',
    'EditProfileScreen visual transformation imports');
  text = replaceOnce(text, `    val uiState by viewModel.uiState.collectAsStateWithLifecycle()
    val context = LocalContext.current`, `    val uiState by viewModel.uiState.collectAsStateWithLifecycle()
    val context = LocalContext.current
    var ageSecretKeyVisible by remember { mutableStateOf(false) }`, 'EditProfileScreen ageSecretKeyVisible state');
  return replaceOnce(text, `                            OutlinedTextField(
                                value = uiState.remoteUrl,
                                onValueChange = viewModel::updateRemoteUrl,
                                label = { Text(stringResource(R.string.profile_url)) },
                                modifier = Modifier.fillMaxWidth(),
                                singleLine = true,
                            )

                            HorizontalDivider()`, `                            OutlinedTextField(
                                value = uiState.remoteUrl,
                                onValueChange = viewModel::updateRemoteUrl,
                                label = { Text(stringResource(R.string.profile_url)) },
                                modifier = Modifier.fillMaxWidth(),
                                singleLine = true,
                            )

                            OutlinedTextField(
                                value = uiState.ageSecretKey,
                                onValueChange = viewModel::updateAgeSecretKey,
                                label = { Text(stringResource(R.string.profile_age_secret_key)) },
                                placeholder = { Text(stringResource(R.string.profile_age_secret_key_hint)) },
                                modifier = Modifier.fillMaxWidth(),
                                singleLine = true,
                                visualTransformation =
                                if (ageSecretKeyVisible) {
                                    VisualTransformation.None
                                } else {
                                    PasswordVisualTransformation()
                                },
                                trailingIcon = {
                                    IconButton(onClick = { ageSecretKeyVisible = !ageSecretKeyVisible }) {
                                        Icon(
                                            imageVector =
                                            if (ageSecretKeyVisible) {
                                                Icons.Default.VisibilityOff
                                            } else {
                                                Icons.Default.Visibility
                                            },
                                            contentDescription = null,
                                        )
                                    }
                                },
                                keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Password),
                            )

                            HorizontalDivider()`, 'EditProfileScreen ageSecretKey field');
}

const ANDROID_AGE_STRINGS = {
  values: {
    label: 'Age Secret Key',
    hint: 'Optional (AGE-SECRET-KEY-...)',
  },
  'values-zh-rCN': {
    label: 'Age 私钥',
    hint: '可选（AGE-SECRET-KEY-...）',
  },
  'values-zh-rTW': {
    label: 'Age 私鑰',
    hint: '可選（AGE-SECRET-KEY-...）',
  },
  'values-fa': {
    label: 'کلید خصوصی Age',
    hint: 'اختیاری (AGE-SECRET-KEY-...)',
  },
  'values-ru-rRU': {
    label: 'Секретный ключ Age',
    hint: 'Необязательно (AGE-SECRET-KEY-...)',
  },
};

export function overlayAgeStrings(text, localeDirectory) {
  const entry = ANDROID_AGE_STRINGS[localeDirectory];
  if (!entry) return text;
  text = text.replaceAll('\r\n', '\n');
  const match = text.match(/^( *)<string name="profile_auto_update">[^<]*<\/string>$/m);
  if (!match) throw new Error(`Upstream Android strings.xml (${localeDirectory}) changed; update the build overlay before releasing.`);
  const indent = match[1];
  const addition = `${indent}<string name="profile_age_secret_key">${entry.label}</string>\n${indent}<string name="profile_age_secret_key_hint">${entry.hint}</string>\n${match[0]}`;
  return replaceOnce(text, match[0], addition, `strings.xml (${localeDirectory}) Age strings`);
}

export function androidUpdateChecker() {
  return `package io.nekohasekai.sfa.vendor

import io.nekohasekai.libbox.Libbox
import io.nekohasekai.sfa.BuildConfig
import io.nekohasekai.sfa.ktx.unwrap
import io.nekohasekai.sfa.update.UpdateInfo
import io.nekohasekai.sfa.update.UpdateTrack
import io.nekohasekai.sfa.utils.HTTPClient
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import java.io.Closeable

// A single hidden release-note marker carries the actual APK versionCode.
// Reject missing, malformed or duplicate markers rather than guessing.
internal fun baiduVersionCode(body: String?): Int? {
    if (body == null || Regex("android-version-code").findAll(body).count() != 1) return null
    val marker = Regex("<!-- android-version-code: ([1-9][0-9]*) -->").find(body) ?: return null
    return marker.groupValues[1].toIntOrNull()?.takeIf { it > 0 }
}

internal fun baiduVersionParts(version: String): List<String>? {
    val pattern = Regex("(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)-baidu[.]([1-9][0-9]*)")
    return pattern.matchEntire(version)?.groupValues?.drop(1)
}

internal fun baiduReleaseVersion(tag: String): String? {
    if (!tag.startsWith("v")) return null
    val version = tag.substring(1)
    return if (baiduVersionParts(version) != null) version else null
}

internal fun baiduVersionIsNewer(version: String, installed: String): Boolean {
    val next = baiduVersionParts(version) ?: return false
    val current = baiduVersionParts(installed) ?: return false
    for ((a, b) in next.zip(current)) {
        if (a.length != b.length) return a.length > b.length
        if (a != b) return a > b
    }
    return false
}

// The fork has its own signature and application ID. Never install upstream APKs.
class GitHubUpdateChecker : Closeable {
    companion object {
        private const val RELEASES_URL = "https://api.github.com/repos/iurni/sing-box/releases"
    }

    private val client = Libbox.newHTTPClient().apply {
        modernTLS()
        keepAlive()
    }
    private val json = Json { ignoreUnknownKeys = true }

    @Suppress("UNUSED_PARAMETER")
    fun checkUpdate(track: UpdateTrack, githubToken: String): UpdateInfo? {
        val request = client.newRequest()
        request.setURL("$RELEASES_URL/latest")
        request.setHeader("Accept", "application/vnd.github+json")
        val token = githubToken.trim()
        if (token.isNotEmpty()) request.setHeader("Authorization", "Bearer $token")
        request.setUserAgent(HTTPClient.userAgent)
        val release = json.decodeFromString<GitHubRelease>(request.execute().content.unwrap)
        if (release.draft || release.prerelease) return null
        val version = baiduReleaseVersion(release.tagName) ?: return null
        val versionCode = baiduVersionCode(release.body) ?: return null
        if (versionCode <= BuildConfig.VERSION_CODE || !baiduVersionIsNewer(version, BuildConfig.VERSION_NAME)) return null
        val asset = release.assets.singleOrNull {
            it.name == "SFA-Baidu-$version-arm64-v8a.apk"
        } ?: return null
        return UpdateInfo(
            versionCode = versionCode,
            versionName = version,
            downloadUrl = asset.browserDownloadUrl,
            releaseUrl = release.htmlUrl,
            releaseNotes = release.body,
            isPrerelease = false,
            fileSize = asset.size,
        )
    }

    override fun close() { client.close() }

    @Serializable
    data class GitHubRelease(
        val body: String? = null,
        val draft: Boolean = false,
        val prerelease: Boolean = false,
        @SerialName("tag_name") val tagName: String = "",
        @SerialName("html_url") val htmlUrl: String = "",
        val assets: List<GitHubAsset> = emptyList(),
    )
    @Serializable
    data class GitHubAsset(
        val name: String = "",
        @SerialName("browser_download_url") val browserDownloadUrl: String = "",
        val size: Long = 0,
    )
}
`;
}

export function validateBadging(badging, version, versionCode) {
  const metadata = badging.split(/\r?\n/).filter(line => /^(?:package:|application-label:|minSdkVersion:|sdkVersion:|native-code:)/.test(line))
    .map(line => line.slice(0, 300)).slice(0, 8).join(' | ');
  const fail = message => { throw new Error(`${message} Actual APK metadata: ${metadata || '<missing>'}`); };
  if (!badging.includes(`name='${APP_ID}'`) || !badging.includes(`versionCode='${versionCode}'`) || !badging.includes(`versionName='${version}'`))
    fail('APK package/version metadata does not match this fork build.');
  if (!/^application-label(?:-[^:]+)?:'SFA Baidu'\r?$/m.test(badging)) fail('APK application name was not overlaid.');
  // Current AAPT2 uses minSdkVersion; older releases used sdkVersion. Accept
  // only API 24 (including its zero-minor spelling), never another minimum API.
  const minimumSdk = badging.match(/^(?:minSdkVersion|sdkVersion):'([^']+)'\r?$/m)?.[1];
  if (!['24', '24.0'].includes(minimumSdk)) fail('The modern APK must have minimum SDK 24 (Android 7).');
  if (!/^native-code: 'arm64-v8a'\r?$/m.test(badging)) fail('APK is not exclusively arm64-v8a.');
}

export function validateNativeCore(native, version) {
  if (native.length < 64 || !native.subarray(0, 4).equals(Buffer.from([0x7f, 0x45, 0x4c, 0x46])) ||
      native[4] !== 2 || native[5] !== 1 || native.readUInt16LE(18) !== 183)
    throw new Error('APK libbox is not an ELF64 AArch64 library.');
  if (!native.includes(Buffer.from('github.com/sagernet/sing-box/protocol/baidu')) || !native.includes(Buffer.from(version)))
    throw new Error('The APK does not contain this custom Baidu core / expected core version.');
  if (!native.includes(Buffer.from('github.com/sagernet/sing-box/protocol/mieru.NewOutbound')))
    throw new Error('The APK libbox does not contain the custom mieru outbound.');
}

export function validateSignature(signature, expectedCertificate) {
  // SDK 37's exact apksigner prints "V2 Signer:" and "V3.0 Signer: (SDK...)".
  // Older tools use "Signer #1". All printed signing-scheme certificates must
  // retain this fork's identity; a source-stamp certificate is not an APK signer.
  const certificateLines = [...signature.matchAll(/^([^\r\n]+) certificate SHA-256 digest: ([0-9a-fA-F]{64})\r?$/gm)];
  const signers = certificateLines.filter(match => !/^Source Stamp Signer:?$/.test(match[1]));
  const signerName = /^(?:Signer #1:?|Signer \(minSdkVersion=[^\r\n]+\)|V[12] Signer:|V3\.[01] Signer: \(minSdkVersion=[^\r\n]+\))$/;
  const count = signature.match(/^Number of signers: (\d+)\r?$/m)?.[1];
  const summary = signature.split(/\r?\n/).filter(line => /^Number of signers:| certificate SHA-256 digest:/.test(line))
    .map(line => line.slice(0, 300)).slice(0, 8).join(' | ');
  const expected = expectedCertificate.replaceAll(':', '').toLowerCase();
  if (count !== '1' || signers.length === 0 || signers.some(match => match[2].toLowerCase() !== expected || !signerName.test(match[1])))
    throw new Error(`APK signer does not match the persistent fork signing certificate. Expected SHA-256 ${expected}; actual signature metadata: ${summary || '<missing>'}`);
  return expected;
}

function pinnedClient(root) {
  const gitlink = git('ls-tree', 'HEAD', 'clients/android').match(/^160000 commit ([0-9a-f]{40})\tclients\/android$/)?.[1];
  if (!gitlink) throw new Error('The official clients/android pinned submodule is missing.');
  const directory = assertGeneratedPath(root, join(root, 'dist/baidu-android-work/client'));
  if (!existsSync(join(directory, '.git'))) {
    mkdirSync(directory, { recursive: true });
    run('git', ['init', directory], { capture: true });
    run('git', ['-C', directory, 'remote', 'add', 'origin', CLIENT_URL], { capture: true });
  }
  if (run('git', ['-C', directory, 'remote', 'get-url', 'origin'], { capture: true }) !== CLIENT_URL)
    throw new Error('Android build checkout has an unexpected remote.');
  const markerPath = join(root, 'dist/baidu-android-work/BUILD-OWNER.json');
  const marker = { schema: 1, purpose: 'baidu-android-build', root: resolve(root) };
  if (existsSync(markerPath) && JSON.stringify(JSON.parse(readFileSync(markerPath, 'utf8'))) !== JSON.stringify(marker))
    throw new Error('Generated Android build directory belongs to a different checkout.');
  writeFileSync(markerPath, `${JSON.stringify(marker)}\n`);
  run('git', ['-C', directory, 'fetch', '--depth=1', 'origin', gitlink]);
  run('git', ['-C', directory, 'checkout', '--force', '--detach', gitlink]);
  // This is the isolated generated checkout only, never clients/android or user files.
  assertGeneratedPath(root, directory);
  run('git', ['-C', directory, 'clean', '-ffd']);
  return { directory, commit: gitlink };
}

function overlayClient(client, version, versionCode) {
  const gradlePath = join(client.directory, 'app/build.gradle.kts');
  writeFileSync(gradlePath, overlayGradle(readFileSync(gradlePath, 'utf8')));
  const hookPath = join(client.directory, 'app/src/main/java/io/nekohasekai/sfa/utils/HookStatusClient.kt');
  writeFileSync(hookPath, overlayHookStatusClient(readFileSync(hookPath, 'utf8')));
  const hookErrorPath = join(client.directory, 'app/src/main/java/io/nekohasekai/sfa/utils/HookErrorClient.kt');
  writeFileSync(hookErrorPath, overlayHookErrorClient(readFileSync(hookErrorPath, 'utf8')));
  writeFileSync(join(client.directory, 'app/src/main/java/io/nekohasekai/sfa/database/ProfileAgeKeys.kt'), profileAgeKeysSource());
  for (const [relativePath, overlay] of [
    ['app/src/main/java/io/nekohasekai/sfa/utils/HTTPClient.kt', overlayHTTPClient],
    ['app/src/main/java/io/nekohasekai/sfa/database/ProfileManager.kt', overlayProfileManager],
    ['app/src/main/java/io/nekohasekai/sfa/bg/UpdateProfileWork.kt', overlayUpdateProfileWork],
    ['app/src/main/java/io/nekohasekai/sfa/compose/screen/dashboard/DashboardViewModel.kt', overlayDashboardViewModel],
    ['app/src/main/java/io/nekohasekai/sfa/compose/screen/configuration/NewProfileViewModel.kt', overlayNewProfileViewModel],
    ['app/src/main/java/io/nekohasekai/sfa/compose/screen/configuration/NewProfileScreen.kt', overlayNewProfileScreen],
    ['app/src/main/java/io/nekohasekai/sfa/compose/screen/profile/EditProfileViewModel.kt', overlayEditProfileViewModel],
    ['app/src/main/java/io/nekohasekai/sfa/compose/screen/profile/EditProfileScreen.kt', overlayEditProfileScreen],
  ]) {
    const filePath = join(client.directory, relativePath);
    writeFileSync(filePath, overlay(readFileSync(filePath, 'utf8')));
  }
  const resources = join(client.directory, 'app/src/main/res');
  for (const entry of readdirSync(resources)) {
    const strings = join(resources, entry, 'strings.xml');
    if (!existsSync(strings)) continue;
    let text = readFileSync(strings, 'utf8');
    text = text.replace(/(<string\s+name="app_name"[^>]*>)[^<]*(<\/string>)/g, `$1${APP_NAME}$2`);
    text = overlayAgeStrings(text, entry);
    writeFileSync(strings, text);
  }
  // Keep broadcast actions separate while preserving the upstream class namespace.
  const actions = [
    'app/src/main/java/io/nekohasekai/sfa/constant/Action.kt',
    'app/src/main/java/io/nekohasekai/sfa/bg/USBIPService.kt',
    'app/src/main/java/io/nekohasekai/sfa/bg/TaildropSendService.kt',
    'app/src/main/java/io/nekohasekai/sfa/compose/screen/usbip/UsbAttach.kt',
    'app/src/github/java/io/nekohasekai/sfa/vendor/InstallResultReceiver.kt',
    'app/src/github/AndroidManifest.xml', 'app/src/other/AndroidManifest.xml',
  ];
  for (const filename of actions) {
    const path = join(client.directory, filename);
    if (!existsSync(path)) throw new Error(`Pinned client action location changed: ${filename}`);
    writeFileSync(path, readFileSync(path, 'utf8').replace(/"io\.nekohasekai\.sfa\.(?=SERVICE|action\.|INSTALL_COMPLETE)/g, `"${APP_ID}.`));
  }
  writeFileSync(join(client.directory, 'app/src/github/java/io/nekohasekai/sfa/vendor/GitHubUpdateChecker.kt'), androidUpdateChecker());
  const propsPath = join(client.directory, 'version.properties');
  let props = readFileSync(propsPath, 'utf8');
  if (!/^VERSION_NAME=.+$/m.test(props) || !/^VERSION_CODE=\d+$/m.test(props)) throw new Error('Client version.properties format changed.');
  props = props.replace(/^VERSION_NAME=.+$/m, `VERSION_NAME=${version}`).replace(/^VERSION_CODE=\d+$/m, `VERSION_CODE=${versionCode}`);
  writeFileSync(propsPath, props);
}

function javaProperty(value) {
  return value.replace(/\\/g, '\\\\').replace(/[\n\r\t\f]/g, char => ({ '\n': '\\n', '\r': '\\r', '\t': '\\t', '\f': '\\f' }[char]))
    .replace(/([ :=#!])/g, '\\$1').replace(/[^\x20-\x7e]/g, char => `\\u${char.charCodeAt(0).toString(16).padStart(4, '0')}`);
}

async function main() {
  const root = process.cwd();
  const mode = process.argv[2] || 'build';
  if (!['build', 'requirements'].includes(mode) || process.argv.length > 3) throw new Error('Use baidu-android-build.mjs [build|requirements].');
  const client = pinnedClient(root);
  const requirements = readAndroidRequirements(client.directory);
  if (mode === 'requirements') {
    console.log(JSON.stringify({ ...requirements, clientCommit: client.commit }));
    if (process.env.GITHUB_OUTPUT) writeFileSync(process.env.GITHUB_OUTPUT, `sdk_packages=${requirements.sdkPackages.join(' ')}\nndk=${requirements.ndk}\ngo_version=${requirements.goVersion}\n`, { flag: 'a' });
    return;
  }
  if (process.platform !== 'linux' || process.arch !== 'x64') throw new Error('APK builds run on the GitHub Actions Linux amd64 runner.');
  if (git('status', '--porcelain')) throw new Error('APK construction requires a clean committed core checkout.');
  const upstreamTag = readFileSync('.github/baidu-upstream-version', 'utf8').trim();
  if (!/^v\d+\.\d+\.\d+$/.test(upstreamTag)) throw new Error('Only a stable upstream release can build this APK.');
  const head = git('rev-parse', 'HEAD');
  const tree = git('rev-parse', 'HEAD^{tree}');
  const version = requiredEnv('BAIDU_APP_VERSION');
  if (!new RegExp(`^${upstreamTag.slice(1).replaceAll('.', '\\.')}\\-baidu\\.[0-9]+$`).test(version)) throw new Error('App version must match the stable fork release and Actions run ID.');
  const versionCode = Number(requiredEnv('BAIDU_ANDROID_VERSION_CODE'));
  if (!Number.isInteger(versionCode) || versionCode < 1 || versionCode > 2147483647) throw new Error('Android versionCode must be a positive signed 32-bit integer.');
  const expectedCertificate = requiredEnv('BAIDU_ANDROID_CERT_SHA256').replaceAll(':', '').toLowerCase();
  if (!/^[0-9a-f]{64}$/.test(expectedCertificate)) throw new Error('Invalid expected Android signing certificate SHA-256.');
  const signing = {
    KEYSTORE_PASS: requiredEnv('BAIDU_ANDROID_STORE_PASSWORD'),
    ALIAS_NAME: requiredEnv('BAIDU_ANDROID_KEY_ALIAS'),
    ALIAS_PASS: requiredEnv('BAIDU_ANDROID_KEY_PASSWORD'),
  };
  const keystoreBase64 = requiredEnv('BAIDU_ANDROID_KEYSTORE_BASE64');
  if (!/^[A-Za-z0-9+/=\r\n]+$/.test(keystoreBase64)) throw new Error('Android signing keystore must be base64 encoded.');
  const signingPath = join(client.directory, 'app/release.keystore');
  writeFileSync(signingPath, Buffer.from(keystoreBase64, 'base64'), { mode: 0o600 });
  const secretEnv = { LOCAL_PROPERTIES: Buffer.from(Object.entries(signing).map(([key, value]) => `${key}=${javaProperty(value)}\n`).join('')).toString('base64') };
  const output = resolve(PACKAGE_DIRECTORY);
  mkdirSync(output, { recursive: true });
  rmSync(join(output, 'ANDROID-VALIDATION.json'), { force: true });
  try {
    overlayClient(client, version, versionCode);
    const sdk = process.env.ANDROID_HOME || process.env.ANDROID_SDK_ROOT;
    if (!sdk) throw new Error('Android SDK path is missing.');
    const tools = join(sdk, 'build-tools', requirements.buildTools);
    const ndk = join(sdk, 'ndk', requirements.ndk);
    if (!existsSync(join(ndk, 'source.properties')) || !existsSync(join(tools, 'apksigner'))) throw new Error('Pinned Android SDK build-tools / NDK are not installed.');
    const java = run('java', ['--version'], { capture: true });
    if (!/openjdk 17\b/.test(java)) throw new Error('The Android library requires OpenJDK 17.');
    const goEnv = { GOTOOLCHAIN: 'local' };
    validateGoToolchain(run('go', ['env', 'GOVERSION'], { capture: true, env: goEnv }), requirements.goVersion);
    run('make', ['lib_install'], { env: goEnv });
    const gopath = run('go', ['env', 'GOPATH'], { capture: true, env: goEnv });
    const gomobile = join(gopath, 'bin/gomobile');
    const builderSource = readFileSync('cmd/internal/build_libbox/main.go', 'utf8');
    const tags = [...builderSource.matchAll(/sharedTags = append\(sharedTags,([\s\S]*?)\)/g)].flatMap(match => [...match[1].matchAll(/"([a-z0-9_]+)"/g)].map(tag => tag[1]));
    for (const required of ['with_quic', 'with_gvisor', 'with_clash_api', 'with_utls', 'with_naive_outbound'])
      if (!tags.includes(required)) throw new Error(`Official Android library build tags changed (${required} missing).`);
    const library = join(client.directory, 'app/libs/libbox.aar');
    mkdirSync(join(client.directory, 'app/libs'), { recursive: true });
    const ldflags = `-X github.com/sagernet/sing-box/constant.Version=${version} ${readFileSync('release/LDFLAGS', 'utf8').trim()} -s -w -buildid=`;
    run(gomobile, ['bind', '-v', '-o', library, '-target', 'android/arm64', '-androidapi', '24', '-javapkg=io.nekohasekai', '-libname=box', '-trimpath', '-buildvcs=false', '-ldflags', ldflags, '-tags', tags.join(','), './experimental/libbox'], {
      env: { ANDROID_HOME: sdk, ANDROID_NDK_HOME: ndk, NDK: ndk, PATH: `${gopath}/bin:${process.env.PATH}`, GOTOOLCHAIN: 'local' },
    });
    // Output directories are generated in this isolated checkout. Drop stale
    // APK outputs so a retry cannot package an artifact from an earlier run.
    rmSync(assertGeneratedPath(root, join(client.directory, 'app/build/outputs/apk/other/release')), { recursive: true, force: true });
    run('bash', ['gradlew', '--no-daemon', ':app:assembleOtherRelease'], { cwd: client.directory, env: { ...secretEnv, ANDROID_HOME: sdk, ANDROID_NDK_HOME: ndk } });
    const apks = readdirSync(join(client.directory, 'app/build/outputs/apk/other/release')).filter(name => name.endsWith('.apk'));
    if (apks.length !== 1 || !apks[0].endsWith('-arm64-v8a.apk')) throw new Error('Expected one modern arm64-v8a APK.');
    const builtApk = join(client.directory, 'app/build/outputs/apk/other/release', apks[0]);
    validateBadging(run(join(tools, 'aapt2'), ['dump', 'badging', builtApk], { capture: true }), version, versionCode);
    const signature = run(join(tools, 'apksigner'), ['verify', '--verbose', '--print-certs', builtApk], { capture: true });
    const certificate = validateSignature(signature, expectedCertificate);
    const archiveEntries = run('unzip', ['-Z1', builtApk], { capture: true }).split('\n');
    if (!archiveEntries.includes('lib/arm64-v8a/libbox.so') || archiveEntries.some(name => /^lib\/(?!arm64-v8a\/)/.test(name))) throw new Error('APK native ABI set is incorrect.');
    const nativePath = join(client.directory, 'libbox-from-apk.so');
    const extracted = spawnSync('unzip', ['-p', builtApk, 'lib/arm64-v8a/libbox.so'], { maxBuffer: 256 * 1024 * 1024 });
    if (extracted.status !== 0 || extracted.error) throw extracted.error || new Error('Cannot inspect APK libbox.');
    writeFileSync(nativePath, extracted.stdout);
    const native = readFileSync(nativePath);
    validateNativeCore(native, version);
    const filename = `SFA-Baidu-${version}-arm64-v8a.apk`;
    copyFileSync(builtApk, join(output, filename));
    writeFileSync(join(output, 'SFA-version-metadata.json'), `${JSON.stringify({ version_code: versionCode, version_name: version, application_id: APP_ID }, null, 2)}\n`);
    if (git('rev-parse', 'HEAD') !== head || git('rev-parse', 'HEAD^{tree}') !== tree || git('status', '--porcelain')) throw new Error('Core checkout changed during APK construction.');
    const artifacts = [filename, 'SFA-version-metadata.json'].map(filename => ({ filename, sha256: sha256(join(output, filename)) }));
    const receipt = { schema: 1, success: true, head, tree, upstreamTag, version, versionCode, applicationId: APP_ID,
      appSource: client.commit, appSourceRepository: CLIENT_URL, target: 'android/arm64-v8a', minSdk: 24, goVersion: requirements.goVersion,
      certificateSha256: certificate, signerSHA256: certificate, coreContainsBaidu: true, coreContainsMieru: true,
      librarySha256: sha256(library), apkLibboxSha256: sha256(nativePath),
      buildTags: tags, checks: ['official-pinned-client', 'official-client-go-toolchain', 'custom-libbox-built-from-core', 'apk-assembly', 'apk-signature', 'package-id', 'version-metadata', 'arm64-v8a-only', 'elf64-aarch64-libbox', 'baidu-core-provenance'], artifacts };
    writeFileSync(join(output, 'ANDROID-VALIDATION.json'), `${JSON.stringify(receipt, null, 2)}\n`);
    console.log(`Built and verified ${filename} (${APP_ID}, Android 7+, arm64-v8a).`);
  } finally {
    rmSync(signingPath, { force: true });
  }
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) main().catch(error => { console.error(error.message); process.exitCode = 1; });
