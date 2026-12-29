package android

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/iurni/sing-box/tools/internal/executil"
)

const (
	AppID            = "io.github.iurni.singbox.baidu"
	AppName          = "SFA Baidu"
	ClientURL        = "https://github.com/SagerNet/sing-box-for-android.git"
	PackageDirectory = "dist/baidu-android-packages"
)

type Requirements struct {
	Java        int      `json:"java"`
	GoVersion   string   `json:"goVersion"`
	SDKPackages []string `json:"sdkPackages"`
	BuildTools  string   `json:"buildTools"`
	NDK         string   `json:"ndk"`
}

type requirementsOutput struct {
	Requirements
	ClientCommit string `json:"clientCommit"`
}

type buildOwnerMarker struct {
	Schema  int    `json:"schema"`
	Purpose string `json:"purpose"`
	Root    string `json:"root"`
}

type pinnedClientInfo struct {
	Directory string
	Commit    string
}

type artifactEntry struct {
	Filename string `json:"filename"`
	SHA256   string `json:"sha256"`
}

type versionMetadata struct {
	VersionCode   int    `json:"version_code"`
	VersionName   string `json:"version_name"`
	ApplicationID string `json:"application_id"`
}

type validationReceipt struct {
	Schema              int             `json:"schema"`
	Success             bool            `json:"success"`
	Head                string          `json:"head"`
	Tree                string          `json:"tree"`
	UpstreamTag         string          `json:"upstreamTag"`
	Version             string          `json:"version"`
	VersionCode         int             `json:"versionCode"`
	ApplicationID       string          `json:"applicationId"`
	AppSource           string          `json:"appSource"`
	AppSourceRepository string          `json:"appSourceRepository"`
	Target              string          `json:"target"`
	MinSDK              int             `json:"minSdk"`
	GoVersion           string          `json:"goVersion"`
	CertificateSHA256   string          `json:"certificateSha256"`
	SignerSHA256        string          `json:"signerSHA256"`
	CoreContainsBaidu   bool            `json:"coreContainsBaidu"`
	CoreContainsMieru   bool            `json:"coreContainsMieru"`
	CoreContainsTsubasa bool            `json:"coreContainsTsubasa"`
	LibrarySHA256       string          `json:"librarySha256"`
	APKLibboxSHA256     string          `json:"apkLibboxSha256"`
	BuildTags           []string        `json:"buildTags"`
	Checks              []string        `json:"checks"`
	Artifacts           []artifactEntry `json:"artifacts"`
}

var (
	reGoVersionLine    = regexp.MustCompile(`(?m)^GO_VERSION=([^\r\n]*)\r?$`)
	reGoVersionValue   = regexp.MustCompile(`^go((?:[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*))$`)
	reCompileSdk       = regexp.MustCompile(`\bcompileSdk\s*=\s*(\d+)\b`)
	reCompileSdkMinor  = regexp.MustCompile(`\bcompileSdkMinor\s*=\s*(\d+)\b`)
	reNDKVersion       = regexp.MustCompile(`\bndkVersion\s*=\s*"(\d+(?:\.\d+){2})"`)
	reProfileAutoUpd   = regexp.MustCompile(`(?m)^( *)<string name="profile_auto_update">[^<]*</string>$`)
	reAppNameString    = regexp.MustCompile(`(<string\s+name="app_name"[^>]*>)[^<]*(</string>)`)
	reActionPrefix     = regexp.MustCompile(`"io\.nekohasekai\.sfa\.(SERVICE|action\.|INSTALL_COMPLETE)`)
	reVersionNameProp  = regexp.MustCompile(`(?m)^VERSION_NAME=[^\r\n]+(\r?)$`)
	reVersionCodeProp  = regexp.MustCompile(`(?m)^VERSION_CODE=\d+(\r?)$`)
	reGitlinkAndroid   = regexp.MustCompile(`^160000 commit ([0-9a-f]{40})\tclients/android$`)
	reBadgingMetaLine  = regexp.MustCompile(`^(?:package:|application-label:|minSdkVersion:|sdkVersion:|native-code:)`)
	reBadgingAppLabel  = regexp.MustCompile(`(?m)^application-label(?:-[^:]+)?:'SFA Baidu'\r?$`)
	reBadgingMinSdk    = regexp.MustCompile(`(?m)^(?:minSdkVersion|sdkVersion):'([^']+)'\r?$`)
	reBadgingNativeABI = regexp.MustCompile(`(?m)^native-code: 'arm64-v8a'\r?$`)
	reCertDigestLine   = regexp.MustCompile(`(?m)^([^\r\n]+) certificate SHA-256 digest: ([0-9a-fA-F]{64})\r?$`)
	reSourceStamp      = regexp.MustCompile(`^Source Stamp Signer:?$`)
	reAllowedSigner    = regexp.MustCompile(`^(?:Signer #1:?|Signer \(minSdkVersion=[^\r\n]+\)|V[12] Signer:|V3\.[01] Signer: \(minSdkVersion=[^\r\n]+\))$`)
	reNumberOfSigners  = regexp.MustCompile(`(?m)^Number of signers: (\d+)\r?$`)
	reSigSummaryLine   = regexp.MustCompile(`^Number of signers:| certificate SHA-256 digest:`)
	reStableTag        = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	reHex64            = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reBase64Chars      = regexp.MustCompile(`^[A-Za-z0-9+/=\r\n]+$`)
	reOpenJDK17        = regexp.MustCompile(`openjdk 17\b`)
	reSharedTagsBlock  = regexp.MustCompile(`sharedTags = append\(sharedTags,([\s\S]*?)\)`)
	reQuotedTag        = regexp.MustCompile(`"([a-z0-9_]+)"`)
)

func isDescendant(parent, target string) bool {
	rel, err := filepath.Rel(parent, target)
	if err != nil {
		return false
	}
	return rel != "" && rel != "." && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
		!filepath.IsAbs(rel)
}

func assertGeneratedPath(root, target string) (string, error) {
	absolute, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	workRoot, err := filepath.Abs(filepath.Join(root, "dist", "baidu-android-work"))
	if err != nil {
		return "", err
	}
	if !isDescendant(workRoot, absolute) {
		return "", errors.New("Refusing to clean outside the generated Android work directory.")
	}
	existingAncestor := absolute
	for {
		if _, err := os.Lstat(existingAncestor); err == nil {
			break
		}
		parent := filepath.Dir(existingAncestor)
		if parent == existingAncestor {
			return "", fmt.Errorf("cannot locate existing ancestor for %s", absolute)
		}
		existingAncestor = parent
	}
	physicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	physicalAncestor, err := filepath.EvalSymlinks(existingAncestor)
	if err != nil {
		return "", err
	}
	if physicalAncestor != physicalRoot && !isDescendant(physicalRoot, physicalAncestor) {
		return "", errors.New("Generated Android build path resolves outside the core workspace.")
	}
	return absolute, nil
}

func requiredEnv(name string) (string, error) {
	val := os.Getenv(name)
	if val == "" {
		return "", fmt.Errorf("Required build setting %s is missing.", name)
	}
	return val, nil
}

func replaceOnce(text, from, to, label string) (string, error) {
	if strings.Count(text, from) != 1 {
		return "", fmt.Errorf("Upstream Android %s changed; update the build overlay before releasing.", label)
	}
	return strings.Replace(text, from, to, 1), nil
}

func ReadAndroidRequirements(clientRoot string) (Requirements, error) {
	buildBytes, err := os.ReadFile(filepath.Join(clientRoot, "app", "build.gradle.kts"))
	if err != nil {
		return Requirements{}, err
	}
	build := string(buildBytes)
	propertiesPath := filepath.Join(clientRoot, "version.properties")
	if _, err := os.Stat(propertiesPath); err != nil {
		return Requirements{}, errors.New("The pinned Android client version.properties is missing; cannot determine its Go toolchain.")
	}
	propertiesBytes, err := os.ReadFile(propertiesPath)
	if err != nil {
		return Requirements{}, err
	}
	properties := string(propertiesBytes)
	goEntries := reGoVersionLine.FindAllStringSubmatch(properties, -1)
	var goVersion string
	if len(goEntries) == 1 {
		if m := reGoVersionValue.FindStringSubmatch(goEntries[0][1]); m != nil {
			goVersion = m[1]
		}
	}
	if len(goEntries) != 1 || goVersion == "" {
		return Requirements{}, errors.New("The pinned Android client must declare exactly one valid stable GO_VERSION (for example go1.26.8) in version.properties.")
	}
	compileSdkMatch := reCompileSdk.FindStringSubmatch(build)
	ndkMatch := reNDKVersion.FindStringSubmatch(build)
	if compileSdkMatch == nil || ndkMatch == nil {
		return Requirements{}, errors.New("Cannot determine the pinned Android SDK/NDK requirements.")
	}
	compileSdk := compileSdkMatch[1]
	ndk := ndkMatch[1]
	minor := ""
	if m := reCompileSdkMinor.FindStringSubmatch(build); m != nil {
		minor = m[1]
	}
	platformTarget := "platforms;android-" + compileSdk
	if minor != "" {
		platformTarget += "." + minor
	}
	return Requirements{
		Java:      17,
		GoVersion: goVersion,
		// gomobile v0.1.13 only recognizes integer platform directory suffixes;
		// android-37.1 alone cannot supply its API-24 Java binding bootclasspath.
		SDKPackages: []string{"platforms;android-24", platformTarget, "build-tools;" + compileSdk + ".0.0", "ndk;" + ndk},
		BuildTools:  compileSdk + ".0.0",
		NDK:         ndk,
	}, nil
}

func ValidateGoToolchain(actual, expected string) error {
	if actual != "go"+expected {
		return fmt.Errorf("Android libbox requires the pinned client's Go toolchain go%s; actual GOVERSION is %s.", expected, actual)
	}
	return nil
}

func OverlayGradle(text string) (string, error) {
	var err error
	if text, err = replaceOnce(text, `applicationId = "io.nekohasekai.sfa"`, fmt.Sprintf(`applicationId = "%s"`, AppID), "application identifier"); err != nil {
		return "", err
	}
	if text, err = replaceOnce(text, `base.archivesName.set("SFA-${versionName}")`, `base.archivesName.set("SFA-Baidu-${versionName}")`, "archive name"); err != nil {
		return "", err
	}
	if text, err = replaceOnce(text, `include("armeabi-v7a", "arm64-v8a", "x86", "x86_64")`, `include("arm64-v8a")`, "ABI splits"); err != nil {
		return "", err
	}
	if text, err = replaceOnce(text, `isUniversalApk = true`, `isUniversalApk = false`, "universal APK"); err != nil {
		return "", err
	}
	// AGP rejects defaultConfig.ndk.abiFilters together with ABI splits. The
	// single ABI split filters native dependencies too; verify the final APK below.
	// Keep the upstream namespace so generated and handwritten classes match.
	return text, nil
}

func indentLines(block string) string {
	lines := strings.Split(block, "\n")
	for i, line := range lines {
		lines[i] = "    " + line
	}
	return strings.Join(lines, "\n")
}

func OverlayHookStatusClient(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var err error
	if text, err = replaceOnce(
		text,
		"import android.content.pm.PackageInfo\n",
		"import android.content.pm.PackageInfo\nimport android.os.RemoteException\n",
		"optional hook imports",
	); err != nil {
		return "", err
	}
	refresh := `        ConnectivityBinderUtils.withParcel { data, reply ->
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
        }`
	packages := `        return ConnectivityBinderUtils.withParcel { data, reply ->
            data.writeInterfaceToken(HookStatusKeys.DESCRIPTOR)
            data.writeLong(flags)
            data.writeInt(userId)
            val ok = binder.transact(HookStatusKeys.TRANSACTION_GET_INSTALLED_PACKAGES, data, reply, 0)
            if (!ok) return@withParcel null
            reply.readException()
            val slice = ParceledListSlice.CREATOR.createFromParcel(reply, PackageInfo::class.java.classLoader)
            @Suppress("UNCHECKED_CAST")
            (slice as ParceledListSlice<PackageInfo>).list
        }`
	if text, err = replaceOnce(text, refresh, "        optionalHook {\n"+indentLines(refresh)+"\n        }", "optional hook status IPC"); err != nil {
		return "", err
	}
	if text, err = replaceOnce(
		text,
		packages,
		"        return optionalHook {\n"+indentLines(strings.Replace(packages, "        return ", "        ", 1))+"\n        }",
		"optional hook package IPC",
	); err != nil {
		return "", err
	}
	// The official module may reject this fork's separate application ID. Treat
	// only IPC permission/transport failures as an unavailable optional hook.
	// Keep withParcel unchanged so its finally block always recycles both parcels.
	if text, err = replaceOnce(text, "    }\n}\n", `    }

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
`, "optional hook fallback"); err != nil {
		return "", err
	}
	return text, nil
}

func OverlayHookErrorClient(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	query := `        return ConnectivityBinderUtils.withParcel { data, reply ->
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
                return@withParcel failureResult(Failure.PROTOCOL_ERROR, "reply too short: ${reply.dataAvail()}")
            }
            val hasWarnings = reply.readInt() != 0
            val slice = ParceledListSlice.CREATOR.createFromParcel(reply, LogEntry::class.java.classLoader)
            @Suppress("UNCHECKED_CAST")
            Result(logs = slice.list as List<LogEntry>, hasWarnings = hasWarnings)
        }`
	// v1.14.4 also handles malformed parcelables; keep that protection intact.
	// Match either known upstream body exactly so an unreviewed IPC change
	// continues to block publication.
	queryV1144 := strings.Replace(
		query,
		"            val slice = ParceledListSlice.CREATOR.createFromParcel(reply, LogEntry::class.java.classLoader)",
		`            val slice =
                try {
                    ParceledListSlice.CREATOR.createFromParcel(reply, LogEntry::class.java.classLoader)
                } catch (e: BadParcelableException) {
                    return@withParcel failureResult(Failure.REMOTE_ERROR, e.message)
                }`,
		1,
	)
	var matched []string
	for _, candidate := range []string{query, queryV1144} {
		if strings.Count(text, candidate) == 1 {
			matched = append(matched, candidate)
		}
	}
	if len(matched) != 1 {
		return "", errors.New("Upstream Android optional hook error IPC changed; update the build overlay before releasing.")
	}
	selected := matched[0]
	block := strings.Replace(selected, "        return ", "        ", 1)
	block = strings.Replace(block, `            try {
                reply.readException()
            } catch (e: RemoteException) {
                return@withParcel failureResult(Failure.REMOTE_ERROR, e.message)
            }`, "            reply.readException()", 1)
	replacement := "        return try {\n" + indentLines(block) + `
        } catch (e: SecurityException) {
            failureResult(Failure.REMOTE_ERROR, e.message)
        } catch (e: RemoteException) {
            failureResult(Failure.REMOTE_ERROR, e.message)
        }`
	return replaceOnce(text, selected, replacement, "optional hook error IPC")
}

func ProfileAgeKeysSource() string {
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
`
}

func OverlayHTTPClient(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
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
    }`, "HTTPClient getString")
}

func OverlayProfileManager(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var err error
	if text, err = replaceOnce(text, `    suspend fun delete(profile: Profile): Int {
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
    }`, "ProfileManager single delete"); err != nil {
		return "", err
	}
	return replaceOnce(text, `    suspend fun delete(profiles: List<Profile>): Int {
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
    }`, "ProfileManager batch delete")
}

func OverlayUpdateProfileWork(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var err error
	if text, err = replaceOnce(
		text,
		"import io.nekohasekai.sfa.database.ProfileManager\n",
		"import io.nekohasekai.sfa.database.ProfileAgeKeys\nimport io.nekohasekai.sfa.database.ProfileManager\n",
		"UpdateProfileWork imports",
	); err != nil {
		return "", err
	}
	return replaceOnce(
		text,
		"val content = HTTPClient().use { it.getString(profile.typed.remoteURL) }",
		"val content = HTTPClient().use { it.getString(profile.typed.remoteURL, ProfileAgeKeys.get(profile.id)) }",
		"UpdateProfileWork fetch",
	)
}

func OverlayDashboardViewModel(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var err error
	if text, err = replaceOnce(
		text,
		"import io.nekohasekai.sfa.database.ProfileManager\n",
		"import io.nekohasekai.sfa.database.ProfileAgeKeys\nimport io.nekohasekai.sfa.database.ProfileManager\n",
		"DashboardViewModel imports",
	); err != nil {
		return "", err
	}
	return replaceOnce(
		text,
		"val content = HTTPClient().use { it.getString(profile.typed.remoteURL) }",
		"val content = HTTPClient().use { it.getString(profile.typed.remoteURL, ProfileAgeKeys.get(profile.id)) }",
		"DashboardViewModel remote update",
	)
}

func OverlayNewProfileViewModel(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var err error
	if text, err = replaceOnce(
		text,
		"import io.nekohasekai.sfa.database.ProfileManager\n",
		"import io.nekohasekai.sfa.database.ProfileAgeKeys\nimport io.nekohasekai.sfa.database.ProfileManager\n",
		"NewProfileViewModel imports",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(text, `    // Remote profile fields
    val remoteUrl: String = "",
    val autoUpdate: Boolean = true,`, `    // Remote profile fields
    val remoteUrl: String = "",
    val ageSecretKey: String = "",
    val autoUpdate: Boolean = true,`, "NewProfileUiState ageSecretKey"); err != nil {
		return "", err
	}
	if text, err = replaceOnce(text, `    fun updateRemoteUrl(url: String) {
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
    }`, "NewProfileViewModel updateAgeSecretKey"); err != nil {
		return "", err
	}
	return replaceOnce(text, `        // Fetch initial config - this MUST succeed for remote profiles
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
        ProfileAgeKeys.set(profile.id, state.ageSecretKey)`, "NewProfileViewModel createRemoteProfile")
}

func OverlayNewProfileScreen(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var err error
	if text, err = replaceOnce(
		text,
		"import androidx.compose.material.icons.filled.Save\n",
		"import androidx.compose.material.icons.filled.Save\nimport androidx.compose.material.icons.filled.Visibility\nimport androidx.compose.material.icons.filled.VisibilityOff\n",
		"NewProfileScreen icon imports",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(
		text,
		"import androidx.compose.ui.text.input.KeyboardType\n",
		"import androidx.compose.ui.text.input.KeyboardType\nimport androidx.compose.ui.text.input.PasswordVisualTransformation\nimport androidx.compose.ui.text.input.VisualTransformation\n",
		"NewProfileScreen visual transformation imports",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(text, `    val uiState by viewModel.uiState.collectAsStateWithLifecycle()
    val context = LocalContext.current`, `    val uiState by viewModel.uiState.collectAsStateWithLifecycle()
    val context = LocalContext.current
    var ageSecretKeyVisible by remember { mutableStateOf(false) }`, "NewProfileScreen ageSecretKeyVisible state"); err != nil {
		return "", err
	}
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

                        HorizontalDivider()`, "NewProfileScreen ageSecretKey field")
}

func OverlayEditProfileViewModel(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var err error
	if text, err = replaceOnce(
		text,
		"import io.nekohasekai.sfa.database.ProfileManager\n",
		"import io.nekohasekai.sfa.database.ProfileAgeKeys\nimport io.nekohasekai.sfa.database.ProfileManager\n",
		"EditProfileViewModel imports",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(text, `    val remoteUrl: String = "",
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
    val originalAgeSecretKey: String = "",`, "EditProfileUiState ageSecretKey"); err != nil {
		return "", err
	}
	if text, err = replaceOnce(text, `                val typedProfile = profile.typed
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
                        originalAgeSecretKey = ageSecretKey,`, "EditProfileViewModel loadProfile"); err != nil {
		return "", err
	}
	if text, err = replaceOnce(text, `    fun updateRemoteUrl(url: String) {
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
    }`, "EditProfileViewModel updateAgeSecretKey"); err != nil {
		return "", err
	}
	if text, err = replaceOnce(text, `    private fun checkHasChanges(state: EditProfileUiState): Boolean = state.name != state.originalName ||
        state.icon != state.originalIcon ||
        state.remoteUrl != state.originalRemoteUrl ||
        state.autoUpdate != state.originalAutoUpdate ||
        state.autoUpdateInterval != state.originalAutoUpdateInterval`, `    private fun checkHasChanges(state: EditProfileUiState): Boolean = state.name != state.originalName ||
        state.icon != state.originalIcon ||
        state.remoteUrl != state.originalRemoteUrl ||
        state.ageSecretKey.trim() != state.originalAgeSecretKey ||
        state.autoUpdate != state.originalAutoUpdate ||
        state.autoUpdateInterval != state.originalAutoUpdateInterval`, "EditProfileViewModel checkHasChanges"); err != nil {
		return "", err
	}
	if text, err = replaceOnce(text, `                // Save to database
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
                        originalAutoUpdate = state.autoUpdate,`, "EditProfileViewModel saveChanges"); err != nil {
		return "", err
	}
	return replaceOnce(
		text,
		"val content = HTTPClient().use { it.getString(profile.typed.remoteURL) }",
		"val content = HTTPClient().use { it.getString(state.remoteUrl.trim().ifEmpty { profile.typed.remoteURL }, state.ageSecretKey) }",
		"EditProfileViewModel updateRemoteProfile",
	)
}

func OverlayEditProfileScreen(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var err error
	if text, err = replaceOnce(
		text,
		"import androidx.compose.foundation.verticalScroll\n",
		"import androidx.compose.foundation.text.KeyboardOptions\nimport androidx.compose.foundation.verticalScroll\n",
		"EditProfileScreen KeyboardOptions import",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(
		text,
		"import androidx.compose.material.icons.filled.Update\n",
		"import androidx.compose.material.icons.filled.Update\nimport androidx.compose.material.icons.filled.Visibility\nimport androidx.compose.material.icons.filled.VisibilityOff\n",
		"EditProfileScreen visibility icons imports",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(
		text,
		"import androidx.compose.ui.res.stringResource\n",
		"import androidx.compose.ui.res.stringResource\nimport androidx.compose.ui.text.input.KeyboardType\nimport androidx.compose.ui.text.input.PasswordVisualTransformation\nimport androidx.compose.ui.text.input.VisualTransformation\n",
		"EditProfileScreen visual transformation imports",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(text, `    val uiState by viewModel.uiState.collectAsStateWithLifecycle()
    val context = LocalContext.current`, `    val uiState by viewModel.uiState.collectAsStateWithLifecycle()
    val context = LocalContext.current
    var ageSecretKeyVisible by remember { mutableStateOf(false) }`, "EditProfileScreen ageSecretKeyVisible state"); err != nil {
		return "", err
	}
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

                            HorizontalDivider()`, "EditProfileScreen ageSecretKey field")
}

type ageLocaleStrings struct {
	Label string
	Hint  string
}

var androidAgeStrings = map[string]ageLocaleStrings{
	"values": {
		Label: "Age Secret Key",
		Hint:  "Optional (AGE-SECRET-KEY-...)",
	},
	"values-zh-rCN": {
		Label: "Age 私钥",
		Hint:  "可选（AGE-SECRET-KEY-...）",
	},
	"values-zh-rTW": {
		Label: "Age 私鑰",
		Hint:  "可選（AGE-SECRET-KEY-...）",
	},
	"values-fa": {
		Label: "کلید خصوصی Age",
		Hint:  "اختیاری (AGE-SECRET-KEY-...)",
	},
	"values-ru-rRU": {
		Label: "Секретный ключ Age",
		Hint:  "Необязательно (AGE-SECRET-KEY-...)",
	},
}

func OverlayAgeStrings(text, localeDirectory string) (string, error) {
	entry, ok := androidAgeStrings[localeDirectory]
	if !ok {
		return text, nil
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	match := reProfileAutoUpd.FindStringSubmatch(text)
	if match == nil {
		return "", fmt.Errorf("Upstream Android strings.xml (%s) changed; update the build overlay before releasing.", localeDirectory)
	}
	indent := match[1]
	addition := fmt.Sprintf(
		"%s<string name=\"profile_age_secret_key\">%s</string>\n%s<string name=\"profile_age_secret_key_hint\">%s</string>\n%s",
		indent, entry.Label, indent, entry.Hint, match[0],
	)
	return replaceOnce(text, match[0], addition, fmt.Sprintf("strings.xml (%s) Age strings", localeDirectory))
}

func AndroidUpdateChecker() string {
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
`
}

func splitLines(s string) []string {
	return strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

func ValidateBadging(badging, version string, versionCode int) error {
	var meta []string
	for _, line := range splitLines(badging) {
		if reBadgingMetaLine.MatchString(line) {
			meta = append(meta, truncate(line, 300))
			if len(meta) == 8 {
				break
			}
		}
	}
	metadata := strings.Join(meta, " | ")
	if metadata == "" {
		metadata = "<missing>"
	}
	fail := func(msg string) error {
		return fmt.Errorf("%s Actual APK metadata: %s", msg, metadata)
	}
	if !strings.Contains(badging, fmt.Sprintf("name='%s'", AppID)) ||
		!strings.Contains(badging, fmt.Sprintf("versionCode='%d'", versionCode)) ||
		!strings.Contains(badging, fmt.Sprintf("versionName='%s'", version)) {
		return fail("APK package/version metadata does not match this fork build.")
	}
	if !reBadgingAppLabel.MatchString(badging) {
		return fail("APK application name was not overlaid.")
	}
	// Current AAPT2 uses minSdkVersion; older releases used sdkVersion. Accept
	// only API 24 (including its zero-minor spelling), never another minimum API.
	m := reBadgingMinSdk.FindStringSubmatch(badging)
	if m == nil || (m[1] != "24" && m[1] != "24.0") {
		return fail("The modern APK must have minimum SDK 24 (Android 7).")
	}
	if !reBadgingNativeABI.MatchString(badging) {
		return fail("APK is not exclusively arm64-v8a.")
	}
	return nil
}

func ValidateNativeCore(native []byte, version string) error {
	if len(native) < 64 ||
		!bytes.Equal(native[:4], []byte{0x7f, 0x45, 0x4c, 0x46}) ||
		native[4] != 2 || native[5] != 1 ||
		binary.LittleEndian.Uint16(native[18:20]) != 183 {
		return errors.New("APK libbox is not an ELF64 AArch64 library.")
	}
	if !bytes.Contains(native, []byte("github.com/sagernet/sing-box/protocol/baidu")) ||
		!bytes.Contains(native, []byte(version)) {
		return errors.New("The APK does not contain this custom Baidu core / expected core version.")
	}
	if !bytes.Contains(native, []byte("github.com/sagernet/sing-box/protocol/mieru.NewOutbound")) ||
		!bytes.Contains(native, []byte("github.com/sagernet/sing-box/protocol/mieru.NewInbound")) {
		return errors.New("The APK libbox does not contain the custom mieru protocol.")
	}
	if !bytes.Contains(native, []byte("github.com/sagernet/sing-box/protocol/tsubasa.NewOutbound")) ||
		!bytes.Contains(native, []byte("github.com/sagernet/sing-box/protocol/tsubasa.NewInbound")) {
		return errors.New("The APK libbox does not contain the custom tsubasa protocol.")
	}
	return nil
}

func ValidateSignature(signature, expectedCertificate string) (string, error) {
	// SDK 37's exact apksigner prints "V2 Signer:" and "V3.0 Signer: (SDK...)".
	// Older tools use "Signer #1". All printed signing-scheme certificates must
	// retain this fork's identity; a source-stamp certificate is not an APK signer.
	certMatches := reCertDigestLine.FindAllStringSubmatch(signature, -1)
	var signers [][]string
	for _, m := range certMatches {
		if !reSourceStamp.MatchString(m[1]) {
			signers = append(signers, m)
		}
	}
	var count string
	if m := reNumberOfSigners.FindStringSubmatch(signature); m != nil {
		count = m[1]
	}
	var summaryLines []string
	for _, line := range splitLines(signature) {
		if reSigSummaryLine.MatchString(line) {
			summaryLines = append(summaryLines, truncate(line, 300))
			if len(summaryLines) == 8 {
				break
			}
		}
	}
	summary := strings.Join(summaryLines, " | ")
	if summary == "" {
		summary = "<missing>"
	}
	expected := strings.ToLower(strings.ReplaceAll(expectedCertificate, ":", ""))
	bad := count != "1" || len(signers) == 0
	if !bad {
		for _, m := range signers {
			if strings.ToLower(m[2]) != expected || !reAllowedSigner.MatchString(m[1]) {
				bad = true
				break
			}
		}
	}
	if bad {
		return "", fmt.Errorf("APK signer does not match the persistent fork signing certificate. Expected SHA-256 %s; actual signature metadata: %s", expected, summary)
	}
	return expected, nil
}

func pinnedClient(root string) (pinnedClientInfo, error) {
	treeLine, err := executil.Git(root, "ls-tree", "HEAD", "clients/android")
	if err != nil {
		return pinnedClientInfo{}, err
	}
	m := reGitlinkAndroid.FindStringSubmatch(treeLine)
	if m == nil {
		return pinnedClientInfo{}, errors.New("The official clients/android pinned submodule is missing.")
	}
	gitlink := m[1]
	directory, err := assertGeneratedPath(root, filepath.Join(root, "dist", "baidu-android-work", "client"))
	if err != nil {
		return pinnedClientInfo{}, err
	}
	if _, err := os.Stat(filepath.Join(directory, ".git")); err != nil {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return pinnedClientInfo{}, err
		}
		if _, err := executil.Git(root, "init", directory); err != nil {
			return pinnedClientInfo{}, err
		}
		if _, err := executil.Git(root, "-C", directory, "remote", "add", "origin", ClientURL); err != nil {
			return pinnedClientInfo{}, err
		}
	}
	originURL, err := executil.Git(root, "-C", directory, "remote", "get-url", "origin")
	if err != nil {
		return pinnedClientInfo{}, err
	}
	if originURL != ClientURL {
		return pinnedClientInfo{}, errors.New("Android build checkout has an unexpected remote.")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return pinnedClientInfo{}, err
	}
	markerPath := filepath.Join(root, "dist", "baidu-android-work", "BUILD-OWNER.json")
	marker := buildOwnerMarker{Schema: 1, Purpose: "baidu-android-build", Root: absRoot}
	if _, err := os.Stat(markerPath); err == nil {
		var existing buildOwnerMarker
		if err := executil.ReadJSON(markerPath, &existing); err != nil || existing != marker {
			return pinnedClientInfo{}, errors.New("Generated Android build directory belongs to a different checkout.")
		}
	}
	rawMarker, err := json.Marshal(marker)
	if err != nil {
		return pinnedClientInfo{}, err
	}
	if err := os.WriteFile(markerPath, append(rawMarker, '\n'), 0o644); err != nil {
		return pinnedClientInfo{}, err
	}
	if err := executil.GitInherit(root, "-C", directory, "fetch", "--depth=1", "origin", gitlink); err != nil {
		return pinnedClientInfo{}, err
	}
	if err := executil.GitInherit(root, "-C", directory, "checkout", "--force", "--detach", gitlink); err != nil {
		return pinnedClientInfo{}, err
	}
	// This is the isolated generated checkout only, never clients/android or user files.
	if _, err := assertGeneratedPath(root, directory); err != nil {
		return pinnedClientInfo{}, err
	}
	if err := executil.GitInherit(root, "-C", directory, "clean", "-ffd"); err != nil {
		return pinnedClientInfo{}, err
	}
	return pinnedClientInfo{Directory: directory, Commit: gitlink}, nil
}

func applyFileOverlay(filePath string, overlay func(string) (string, error)) error {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	patched, err := overlay(string(raw))
	if err != nil {
		return err
	}
	return os.WriteFile(filePath, []byte(patched), 0o644)
}

func OverlayShortcuts(source string) (string, error) {
	const oldPkg = `android:targetPackage="io.nekohasekai.sfa"`
	const newPkg = `android:targetPackage="` + AppID + `"`
	if strings.Count(source, oldPkg) != 1 {
		return "", errors.New("Upstream Android shortcuts.xml format changed; update the build overlay.")
	}
	return strings.Replace(source, oldPkg, newPkg, 1), nil
}

func OverlayVendorUpdateSources(source string) (string, error) {
	source = strings.ReplaceAll(source, "\r\n", "\n")
	const oldSources = `override val updateSources = listOf(UpdateSource.GITHUB, UpdateSource.FDROID)`
	const newSources = `override val updateSources = listOf(UpdateSource.GITHUB)`
	if strings.Count(source, oldSources) != 1 {
		return "", errors.New("Upstream Android Vendor.kt updateSources changed; update the build overlay.")
	}
	const oldCheck = `UpdateSource.FDROID -> checkFDroidUpdate(Application.application)`
	const newCheck = `UpdateSource.FDROID -> {
            val track = UpdateTrack.fromString(Settings.updateTrack)
            GitHubUpdateChecker().use { checker ->
                checker.checkUpdate(track, Settings.githubToken)
            }
        }`
	if strings.Count(source, oldCheck) != 1 {
		return "", errors.New("Upstream Android Vendor.kt checkUpdateAsync changed; update the build overlay.")
	}
	const oldImportAnchor = "import android.util.Log\n"
	const newImportAnchor = "import android.content.pm.PackageManager\nimport android.os.Build\nimport android.util.Log\nimport androidx.core.content.pm.PackageInfoCompat\nimport java.io.File\n"
	const oldDownloadAndInstall = `    override suspend fun downloadAndInstall(context: android.content.Context, downloadUrl: String) {
        val cachedApk = UpdateState.cachedApkFile.value
        val apkFile = if (cachedApk != null && cachedApk.exists() && cachedApk.length() > 0) {
            cachedApk
        } else {
            ApkDownloader().use { it.download(downloadUrl) }
        }
        ApkInstaller.install(context, apkFile)
    }`
	const newDownloadAndInstall = `    private fun isValidCachedApk(context: android.content.Context, apkFile: File): Boolean {
        if (!apkFile.exists() || apkFile.length() == 0L) {
            return false
        }
        val packageInfo = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            context.packageManager.getPackageArchiveInfo(
                apkFile.absolutePath,
                PackageManager.PackageInfoFlags.of(0),
            )
        } else {
            @Suppress("DEPRECATION")
            context.packageManager.getPackageArchiveInfo(apkFile.absolutePath, 0)
        } ?: return false
        if (packageInfo.packageName != context.packageName) {
            return false
        }
        val expectedVersionCode = UpdateState.updateInfo.value?.versionCode
        if (expectedVersionCode != null && PackageInfoCompat.getLongVersionCode(packageInfo) != expectedVersionCode.toLong()) {
            return false
        }
        return true
    }

    override suspend fun downloadAndInstall(context: android.content.Context, downloadUrl: String) {
        val cachedApk = UpdateState.cachedApkFile.value
        val apkFile = if (cachedApk != null && isValidCachedApk(context, cachedApk)) {
            cachedApk
        } else {
            if (cachedApk != null) {
                UpdateState.cachedApkFile.value = null
                Settings.cachedApkPath = ""
            }
            if (downloadUrl.isBlank()) {
                throw IllegalStateException("Update package is no longer cached; please retry update")
            }
            ApkDownloader().use { it.download(downloadUrl) }
        }
        ApkInstaller.install(context, apkFile)
    }`
	var err error
	updated := strings.Replace(source, oldSources, newSources, 1)
	updated = strings.Replace(updated, oldCheck, newCheck, 1)
	if updated, err = replaceOnce(updated, oldImportAnchor, newImportAnchor, "Vendor.kt imports"); err != nil {
		return "", err
	}
	if updated, err = replaceOnce(updated, oldDownloadAndInstall, newDownloadAndInstall, "Vendor.kt downloadAndInstall"); err != nil {
		return "", err
	}
	return updated, nil
}

func OverlayUpdateState(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var err error
	if text, err = replaceOnce(
		text,
		"package io.nekohasekai.sfa.update\n\n",
		"package io.nekohasekai.sfa.update\n\nimport android.content.Intent\n",
		"UpdateState.kt imports",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(
		text,
		"    val cachedApkFile = mutableStateOf<File?>(null)\n",
		"    val cachedApkFile = mutableStateOf<File?>(null)\n    val pendingInstallApk = mutableStateOf<File?>(null)\n    val pendingInstallAfterPermission = mutableStateOf(false)\n    val pendingConfirmIntent = mutableStateOf<Intent?>(null)\n",
		"UpdateState.kt pending fields",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(
		text,
		`    fun setUpdate(info: UpdateInfo?) {
        updateInfo.value = info
        hasUpdate.value = info != null
        saveToCache(info)
    }`,
		`    fun setUpdate(info: UpdateInfo?) {
        if (info == null || updateInfo.value?.versionCode != info.versionCode) {
            cachedApkFile.value = null
            Settings.cachedApkPath = ""
            pendingInstallApk.value = null
            pendingInstallAfterPermission.value = false
        }
        updateInfo.value = info
        hasUpdate.value = info != null
        saveToCache(info)
    }`,
		"UpdateState.kt setUpdate",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(
		text,
		`        installStatus.value = InstallStatus.Idle
        cachedApkFile.value = null
        clearCache()`,
		`        installStatus.value = InstallStatus.Idle
        cachedApkFile.value = null
        pendingInstallApk.value = null
        pendingInstallAfterPermission.value = false
        pendingConfirmIntent.value = null
        clearCache()`,
		"UpdateState.kt clear",
	); err != nil {
		return "", err
	}
	return text, nil
}

func OverlayApkDownloader(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return replaceOnce(
		text,
		`    suspend fun download(url: String): File = withContext(Dispatchers.IO) {
        val cacheDir = File(Application.application.cacheDir, "updates")
        cacheDir.mkdirs()
        val apkFile = File(cacheDir, "update.apk")

        if (apkFile.exists()) apkFile.delete()

        val request = client.newRequest()
        request.setUserAgent(HTTPClient.userAgent)
        request.setURL(url)

        val response = request.execute()
        response.writeToWithProgress(
            apkFile.absolutePath,
            object : HTTPResponseWriteToProgressHandler {
                override fun update(progress: Long, total: Long) {
                    UpdateState.downloadProgress.value =
                        if (total > 0) progress.toFloat() / total.toFloat() else null
                }
            },
        )

        if (!apkFile.exists() || apkFile.length() == 0L) {
            throw Exception("Download failed: empty file")
        }

        UpdateState.saveApkPath(apkFile)
        apkFile
    }`,
		`    suspend fun download(url: String): File = withContext(Dispatchers.IO) {
        val cacheDir = File(Application.application.cacheDir, "updates")
        cacheDir.mkdirs()
        val apkFile = File(cacheDir, "update.apk")
        val tempFile = File(cacheDir, "update.apk.tmp")

        UpdateState.downloadProgress.value = null
        if (tempFile.exists()) tempFile.delete()

        try {
            val request = client.newRequest()
            request.setUserAgent(HTTPClient.userAgent)
            request.setURL(url)

            val response = request.execute()
            response.writeToWithProgress(
                tempFile.absolutePath,
                object : HTTPResponseWriteToProgressHandler {
                    override fun update(progress: Long, total: Long) {
                        UpdateState.downloadProgress.value =
                            if (total > 0) progress.toFloat() / total.toFloat() else null
                    }
                },
            )

            if (!tempFile.exists() || tempFile.length() == 0L) {
                throw Exception("Download failed: empty file")
            }

            if (apkFile.exists()) apkFile.delete()
            if (!tempFile.renameTo(apkFile)) {
                tempFile.copyTo(apkFile, overwrite = true)
                tempFile.delete()
            }

            UpdateState.saveApkPath(apkFile)
            apkFile
        } catch (e: Throwable) {
            tempFile.delete()
            throw e
        }
    }`,
		"ApkDownloader.kt download",
	)
}

func OverlaySystemPackageInstaller(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if strings.Count(text, "fun canSystemSilentInstall(): Boolean = Build.VERSION.SDK_INT >= Build.VERSION_CODES.S") != 1 ||
		strings.Count(text, "params.setRequireUserAction(AndroidPackageInstaller.SessionParams.USER_ACTION_NOT_REQUIRED)") != 1 {
		return "", errors.New("Upstream Android SystemPackageInstaller.kt changed; update the build overlay before releasing.")
	}
	return `package io.nekohasekai.sfa.vendor

import android.app.Activity
import android.app.PendingIntent
import android.content.Context
import android.content.ContextWrapper
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.provider.Settings as AndroidSettings
import android.util.Log
import androidx.core.content.FileProvider
import io.nekohasekai.sfa.Application
import io.nekohasekai.sfa.database.Settings
import io.nekohasekai.sfa.update.UpdateState
import io.nekohasekai.sfa.utils.AppLifecycleObserver
import java.io.File
import java.io.FileInputStream
import android.content.pm.PackageInstaller as AndroidPackageInstaller

object SystemPackageInstaller {
    private const val TAG = "SystemPackageInstaller"

    private tailrec fun Context.findActivity(): Activity? = when (this) {
        is Activity -> this
        is ContextWrapper -> baseContext.findActivity()
        else -> null
    }

    fun canRequestPackageInstalls(context: Context): Boolean =
        Build.VERSION.SDK_INT < Build.VERSION_CODES.O || context.packageManager.canRequestPackageInstalls()

    fun canSystemSilentInstall(): Boolean =
        Build.VERSION.SDK_INT >= Build.VERSION_CODES.S && canRequestPackageInstalls(Application.application)

    fun install(context: Context, apkFile: File) {
        val activity = context.findActivity()
        val foregroundActivity = activity?.takeIf {
            !it.isFinishing && !it.isDestroyed && AppLifecycleObserver.isForeground.value
        }
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O && !context.packageManager.canRequestPackageInstalls()) {
            if (foregroundActivity != null) {
                UpdateState.pendingInstallApk.value = apkFile
                UpdateState.pendingInstallAfterPermission.value = true
                UpdateState.setInstallStatus(UpdateState.InstallStatus.Idle)
                val intent = Intent(
                    AndroidSettings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                    Uri.parse("package:${foregroundActivity.packageName}"),
                )
                foregroundActivity.startActivity(intent)
            } else if (activity != null) {
                UpdateState.pendingInstallApk.value = apkFile
                UpdateState.pendingInstallAfterPermission.value = false
                UpdateState.setInstallStatus(UpdateState.InstallStatus.Idle)
            } else {
                UpdateState.setInstallStatus(UpdateState.InstallStatus.Failed("Install permission not granted"))
            }
            return
        }

        if (activity != null && !Settings.silentInstallEnabled) {
            if (foregroundActivity == null) {
                UpdateState.pendingInstallApk.value = apkFile
                UpdateState.pendingInstallAfterPermission.value = false
                UpdateState.setInstallStatus(UpdateState.InstallStatus.Idle)
                return
            }
            if (launchInteractiveInstall(foregroundActivity, apkFile)) {
                UpdateState.setInstallStatus(UpdateState.InstallStatus.Idle)
                return
            }
        }

        installWithSession(context, apkFile)
    }

    private fun launchInteractiveInstall(activity: Activity, apkFile: File): Boolean = try {
        val apkUri = FileProvider.getUriForFile(activity, "${activity.packageName}.cache", apkFile)
        val intent = Intent(Intent.ACTION_VIEW).apply {
            setDataAndType(apkUri, "application/vnd.android.package-archive")
            addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
        }
        activity.startActivity(intent)
        true
    } catch (e: Exception) {
        Log.w(TAG, "Interactive ACTION_VIEW install failed, falling back to PackageInstaller session", e)
        false
    }

    private fun installWithSession(context: Context, apkFile: File) {
        UpdateState.setInstallStatus(UpdateState.InstallStatus.Installing)
        val packageInstaller = context.packageManager.packageInstaller
        val params = AndroidPackageInstaller.SessionParams(AndroidPackageInstaller.SessionParams.MODE_FULL_INSTALL)
        params.setAppPackageName(context.packageName)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            params.setRequireUserAction(
                if (Settings.silentInstallEnabled) {
                    AndroidPackageInstaller.SessionParams.USER_ACTION_NOT_REQUIRED
                } else {
                    AndroidPackageInstaller.SessionParams.USER_ACTION_REQUIRED
                },
            )
        }

        val sessionId = packageInstaller.createSession(params)
        var committed = false
        try {
            packageInstaller.openSession(sessionId).use { session ->
                session.openWrite("update.apk", 0, apkFile.length()).use { outputStream ->
                    FileInputStream(apkFile).use { inputStream ->
                        inputStream.copyTo(outputStream)
                    }
                    session.fsync(outputStream)
                }

                val intent = Intent(context, InstallResultReceiver::class.java).apply {
                    action = InstallResultReceiver.ACTION_INSTALL_COMPLETE
                }
                val pendingIntent = PendingIntent.getBroadcast(
                    context,
                    sessionId,
                    intent,
                    PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_MUTABLE,
                )

                session.commit(pendingIntent.intentSender)
                committed = true
            }
        } catch (e: Throwable) {
            if (!committed) {
                runCatching { packageInstaller.abandonSession(sessionId) }
            }
            Log.e(TAG, "PackageInstaller session failed", e)
            UpdateState.setInstallStatus(UpdateState.InstallStatus.Failed(e.message ?: "Install session failed"))
            throw e
        }
    }
}
`, nil
}

func OverlayInstallResultReceiver(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return replaceOnce(
		text,
		`                confirmIntent?.let {
                    it.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                    context.startActivity(it)
                }`,
		`                confirmIntent?.let {
                    UpdateState.pendingConfirmIntent.value = it
                }`,
		"InstallResultReceiver.kt confirmation launch",
	)
}

func OverlayApkInstaller(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var err error
	if text, err = replaceOnce(
		text,
		"import kotlinx.coroutines.delay\n",
		"import android.util.Log\nimport kotlinx.coroutines.CancellationException\nimport kotlinx.coroutines.delay\nimport kotlinx.coroutines.withTimeoutOrNull\n",
		"ApkInstaller.kt imports",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(
		text,
		`    suspend fun install(context: Context, apkFile: File, method: InstallMethod = getConfiguredMethod()) {
        stopServiceIfRunning()
        when (method) {`,
		`    suspend fun install(context: Context, apkFile: File, method: InstallMethod = getConfiguredMethod()) {
        if (method == InstallMethod.PACKAGE_INSTALLER && !SystemPackageInstaller.canRequestPackageInstalls(context)) {
            SystemPackageInstaller.install(context, apkFile)
            return
        }
        stopServiceIfRunning()
        when (method) {`,
		"ApkInstaller.kt permission pre-check",
	); err != nil {
		return "", err
	}
	return replaceOnce(
		text,
		"            InstallMethod.ROOT -> RootInstaller.install(apkFile)\n",
		`            InstallMethod.ROOT -> {
                val installed = try {
                    withTimeoutOrNull(10_000L) {
                        RootInstaller.install(apkFile)
                        true
                    } ?: false
                } catch (e: CancellationException) {
                    throw e
                } catch (e: Exception) {
                    Log.w("ApkInstaller", "Root install failed, falling back to PackageInstaller", e)
                    false
                }
                if (!installed) {
                    Log.w("ApkInstaller", "Root install timed out or failed, falling back to PackageInstaller")
                    SystemPackageInstaller.install(context, apkFile)
                }
            }
`,
		"ApkInstaller.kt root install timeout fallback",
	)
}

func OverlayMainActivity(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var err error
	if text, err = replaceOnce(
		text,
		"import io.nekohasekai.sfa.utils.RemoteControlManager\n",
		"import io.nekohasekai.sfa.utils.AppLifecycleObserver\nimport io.nekohasekai.sfa.utils.RemoteControlManager\n",
		"MainActivity.kt AppLifecycleObserver import",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(
		text,
		`                lifecycleScope.launch(Dispatchers.IO) {
                    try {
                        val updateInfo = Vendor.checkUpdateAsync()
                        UpdateState.setUpdate(updateInfo)
                    } catch (_: Exception) {
                        UpdateState.setUpdate(null)
                    }
                }`,
		`                lifecycleScope.launch(Dispatchers.IO) {
                    try {
                        val updateInfo = Vendor.checkUpdateAsync()
                        UpdateState.setUpdate(updateInfo)
                    } catch (e: Exception) {
                        Log.w("MainActivity", "Startup update check failed; keeping cached update state", e)
                    }
                }`,
		"MainActivity.kt keep cached update on error",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(
		text,
		`                            withContext(Dispatchers.IO) {
                                Vendor.downloadAndInstall(
                                    this@MainActivity,
                                    updateInfo!!.downloadUrl,
                                )
                            }
                            showDownloadDialog = false`,
		`                            withContext(Dispatchers.IO) {
                                Vendor.downloadAndInstall(
                                    this@MainActivity,
                                    updateInfo!!.downloadUrl,
                                )
                            }
                            UpdateState.downloadProgress.value = null
                            showDownloadDialog = false`,
		"MainActivity.kt reset downloadProgress",
	); err != nil {
		return "", err
	}
	if text, err = replaceOnce(
		text,
		`                        Text(stringResource(if (downloadError != null) R.string.ok else android.R.string.cancel))
                    }
                },
            )
        }

        val remoteServer by RemoteControlManager.remoteServer.collectAsState()`,
		`                        Text(stringResource(if (downloadError != null) R.string.ok else android.R.string.cancel))
                    }
                },
            )
        }

        val pendingConfirmIntent by UpdateState.pendingConfirmIntent
        val isAppForeground by AppLifecycleObserver.isForeground.collectAsState()
        LaunchedEffect(pendingConfirmIntent, isAppForeground) {
            if (!isAppForeground) return@LaunchedEffect
            val confirmIntent = pendingConfirmIntent ?: return@LaunchedEffect
            UpdateState.pendingConfirmIntent.value = null
            try {
                startActivity(confirmIntent)
            } catch (e: Exception) {
                Log.e("MainActivity", "Failed to launch install confirmation", e)
                UpdateState.setInstallStatus(UpdateState.InstallStatus.Failed(e.message ?: "Failed to launch installer"))
            }
        }

        val installStatus by UpdateState.installStatus
        val failedInstall = installStatus as? UpdateState.InstallStatus.Failed
        if (failedInstall != null) {
            AlertDialog(
                onDismissRequest = { UpdateState.setInstallStatus(UpdateState.InstallStatus.Idle) },
                title = { Text(stringResource(R.string.update)) },
                text = { Text(failedInstall.error) },
                confirmButton = {
                    TextButton(onClick = { UpdateState.setInstallStatus(UpdateState.InstallStatus.Idle) }) {
                        Text(stringResource(R.string.ok))
                    }
                },
            )
        }

        val remoteServer by RemoteControlManager.remoteServer.collectAsState()`,
		"MainActivity.kt install status observers",
	); err != nil {
		return "", err
	}
	return replaceOnce(
		text,
		"    override fun onDestroy() {",
		`    override fun onResume() {
        super.onResume()
        val pendingFile = UpdateState.pendingInstallApk.value ?: return
        val waitingPermission = UpdateState.pendingInstallAfterPermission.value
        UpdateState.pendingInstallApk.value = null
        UpdateState.pendingInstallAfterPermission.value = false
        if (!pendingFile.exists()) {
            return
        }
        if (waitingPermission &&
            Build.VERSION.SDK_INT >= Build.VERSION_CODES.O &&
            !packageManager.canRequestPackageInstalls()
        ) {
            return
        }
        val downloadUrl = UpdateState.updateInfo.value?.downloadUrl.orEmpty()
        lifecycleScope.launch(Dispatchers.IO) {
            try {
                Vendor.downloadAndInstall(this@MainActivity, downloadUrl)
            } catch (e: Exception) {
                Log.e("MainActivity", "Failed to resume pending update install", e)
                UpdateState.setInstallStatus(UpdateState.InstallStatus.Failed(e.message ?: "Failed to install update"))
            }
        }
    }

    override fun onDestroy() {`,
		"MainActivity.kt onResume pending install",
	)
}

func OverlayAppSettingsScreen(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return replaceOnce(
		text,
		`                        withContext(Dispatchers.IO) {
                            Vendor.downloadAndInstall(context, updateInfo!!.downloadUrl)
                        }
                        showDownloadDialog = false`,
		`                        withContext(Dispatchers.IO) {
                            Vendor.downloadAndInstall(context, updateInfo!!.downloadUrl)
                        }
                        UpdateState.downloadProgress.value = null
                        showDownloadDialog = false`,
		"AppSettingsScreen.kt reset downloadProgress",
	)
}

func OverlayUpdateSource(source string) (string, error) {
	const oldBranch = `"fdroid" -> FDROID`
	const newBranch = `"fdroid" -> GITHUB`
	if strings.Count(source, oldBranch) != 1 {
		return "", errors.New("Upstream Android UpdateSource.kt changed; update the build overlay.")
	}
	return strings.Replace(source, oldBranch, newBranch, 1), nil
}

func OverlayUpdateWorker(source string) (string, error) {
	const oldCheck = `UpdateSource.FDROID -> checkFDroidUpdate(appContext)`
	const newCheck = `UpdateSource.FDROID -> {
                    val track = UpdateTrack.fromString(Settings.updateTrack)
                    GitHubUpdateChecker().use { it.checkUpdate(track, Settings.githubToken) }
                }`
	if strings.Count(source, oldCheck) != 1 {
		return "", errors.New("Upstream Android UpdateWorker.kt changed; update the build overlay.")
	}
	return strings.Replace(source, oldCheck, newCheck, 1), nil
}

func overlayClient(client pinnedClientInfo, version string, versionCode int) error {
	overlays := []struct {
		rel string
		fn  func(string) (string, error)
	}{
		{"app/build.gradle.kts", OverlayGradle},
		{"app/src/main/res/xml/shortcuts.xml", OverlayShortcuts},
		{"app/src/main/java/io/nekohasekai/sfa/update/UpdateSource.kt", OverlayUpdateSource},
		{"app/src/main/java/io/nekohasekai/sfa/update/UpdateState.kt", OverlayUpdateState},
		{"app/src/other/java/io/nekohasekai/sfa/vendor/Vendor.kt", OverlayVendorUpdateSources},
		{"app/src/other/java/io/nekohasekai/sfa/vendor/ApkInstaller.kt", OverlayApkInstaller},
		{"app/src/github/java/io/nekohasekai/sfa/vendor/ApkDownloader.kt", OverlayApkDownloader},
		{"app/src/github/java/io/nekohasekai/sfa/vendor/SystemPackageInstaller.kt", OverlaySystemPackageInstaller},
		{"app/src/github/java/io/nekohasekai/sfa/vendor/InstallResultReceiver.kt", OverlayInstallResultReceiver},
		{"app/src/github/java/io/nekohasekai/sfa/vendor/UpdateWorker.kt", OverlayUpdateWorker},
		{"app/src/main/java/io/nekohasekai/sfa/compose/MainActivity.kt", OverlayMainActivity},
		{"app/src/main/java/io/nekohasekai/sfa/compose/screen/settings/AppSettingsScreen.kt", OverlayAppSettingsScreen},
		{"app/src/main/java/io/nekohasekai/sfa/utils/HookStatusClient.kt", OverlayHookStatusClient},
		{"app/src/main/java/io/nekohasekai/sfa/utils/HookErrorClient.kt", OverlayHookErrorClient},
		{"app/src/main/java/io/nekohasekai/sfa/utils/HTTPClient.kt", OverlayHTTPClient},
		{"app/src/main/java/io/nekohasekai/sfa/database/ProfileManager.kt", OverlayProfileManager},
		{"app/src/main/java/io/nekohasekai/sfa/bg/UpdateProfileWork.kt", OverlayUpdateProfileWork},
		{"app/src/main/java/io/nekohasekai/sfa/compose/screen/dashboard/DashboardViewModel.kt", OverlayDashboardViewModel},
		{"app/src/main/java/io/nekohasekai/sfa/compose/screen/configuration/NewProfileViewModel.kt", OverlayNewProfileViewModel},
		{"app/src/main/java/io/nekohasekai/sfa/compose/screen/configuration/NewProfileScreen.kt", OverlayNewProfileScreen},
		{"app/src/main/java/io/nekohasekai/sfa/compose/screen/profile/EditProfileViewModel.kt", OverlayEditProfileViewModel},
		{"app/src/main/java/io/nekohasekai/sfa/compose/screen/profile/EditProfileScreen.kt", OverlayEditProfileScreen},
	}
	for _, item := range overlays {
		if err := applyFileOverlay(filepath.Join(client.Directory, filepath.FromSlash(item.rel)), item.fn); err != nil {
			return err
		}
	}
	ageKeysPath := filepath.Join(client.Directory, "app", "src", "main", "java", "io", "nekohasekai", "sfa", "database", "ProfileAgeKeys.kt")
	if err := os.WriteFile(ageKeysPath, []byte(ProfileAgeKeysSource()), 0o644); err != nil {
		return err
	}
	resources := filepath.Join(client.Directory, "app", "src", "main", "res")
	resEntries, err := os.ReadDir(resources)
	if err != nil {
		return err
	}
	for _, entry := range resEntries {
		if !entry.IsDir() {
			continue
		}
		stringsPath := filepath.Join(resources, entry.Name(), "strings.xml")
		raw, err := os.ReadFile(stringsPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		text := reAppNameString.ReplaceAllString(string(raw), "${1}"+AppName+"${2}")
		text, err = OverlayAgeStrings(text, entry.Name())
		if err != nil {
			return err
		}
		if err := os.WriteFile(stringsPath, []byte(text), 0o644); err != nil {
			return err
		}
	}
	// Keep broadcast actions separate while preserving the upstream class namespace.
	actions := []string{
		"app/src/main/java/io/nekohasekai/sfa/constant/Action.kt",
		"app/src/main/java/io/nekohasekai/sfa/bg/USBIPService.kt",
		"app/src/main/java/io/nekohasekai/sfa/bg/TaildropSendService.kt",
		"app/src/main/java/io/nekohasekai/sfa/compose/screen/usbip/UsbAttach.kt",
		"app/src/github/java/io/nekohasekai/sfa/vendor/InstallResultReceiver.kt",
		"app/src/github/AndroidManifest.xml",
		"app/src/other/AndroidManifest.xml",
	}
	for _, filename := range actions {
		p := filepath.Join(client.Directory, filepath.FromSlash(filename))
		raw, err := os.ReadFile(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("Pinned client action location changed: %s", filename)
			}
			return err
		}
		updated := reActionPrefix.ReplaceAllString(string(raw), `"`+AppID+`.$1`)
		if err := os.WriteFile(p, []byte(updated), 0o644); err != nil {
			return err
		}
	}
	updaterPath := filepath.Join(client.Directory, "app", "src", "github", "java", "io", "nekohasekai", "sfa", "vendor", "GitHubUpdateChecker.kt")
	if err := os.WriteFile(updaterPath, []byte(AndroidUpdateChecker()), 0o644); err != nil {
		return err
	}
	propsPath := filepath.Join(client.Directory, "version.properties")
	propsRaw, err := os.ReadFile(propsPath)
	if err != nil {
		return err
	}
	props := string(propsRaw)
	if !reVersionNameProp.MatchString(props) || !reVersionCodeProp.MatchString(props) {
		return errors.New("Client version.properties format changed.")
	}
	props = reVersionNameProp.ReplaceAllString(props, "VERSION_NAME="+version+"$1")
	props = reVersionCodeProp.ReplaceAllString(props, "VERSION_CODE="+strconv.Itoa(versionCode)+"$1")
	return os.WriteFile(propsPath, []byte(props), 0o644)
}

func javaProperty(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\f':
			b.WriteString(`\f`)
		case ' ', ':', '=', '#', '!':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			if r >= 0x20 && r <= 0x7e {
				b.WriteRune(r)
			} else {
				for _, unit := range utf16.Encode([]rune{r}) {
					fmt.Fprintf(&b, `\u%04x`, unit)
				}
			}
		}
	}
	return b.String()
}

func inspectAPKLibbox(apkPath string) ([]byte, error) {
	zr, err := zip.OpenReader(apkPath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	var libboxFile *zip.File
	for _, f := range zr.File {
		if f.Name == "lib/arm64-v8a/libbox.so" {
			libboxFile = f
		}
		if strings.HasPrefix(f.Name, "lib/") && !strings.HasPrefix(f.Name, "lib/arm64-v8a/") {
			return nil, errors.New("APK native ABI set is incorrect.")
		}
	}
	if libboxFile == nil {
		return nil, errors.New("APK native ABI set is incorrect.")
	}
	rc, err := libboxFile.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func Run(args []string) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	mode := "build"
	if len(args) > 1 {
		return errors.New("Use baiductl android [build|requirements].")
	}
	if len(args) == 1 {
		mode = args[0]
	}
	if mode != "build" && mode != "requirements" {
		return errors.New("Use baiductl android [build|requirements].")
	}
	client, err := pinnedClient(root)
	if err != nil {
		return err
	}
	requirements, err := ReadAndroidRequirements(client.Directory)
	if err != nil {
		return err
	}
	if mode == "requirements" {
		out, err := json.Marshal(requirementsOutput{Requirements: requirements, ClientCommit: client.Commit})
		if err != nil {
			return err
		}
		fmt.Println(string(out))
		return executil.WriteGitHubOutput(map[string]any{
			"sdk_packages": strings.Join(requirements.SDKPackages, " "),
			"ndk":          requirements.NDK,
			"go_version":   requirements.GoVersion,
		}, false)
	}

	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return errors.New("APK builds run on the GitHub Actions Linux amd64 runner.")
	}
	status, err := executil.Git(root, "status", "--porcelain")
	if err != nil {
		return err
	}
	if status != "" {
		return errors.New("APK construction requires a clean committed core checkout.")
	}
	upstreamTagBytes, err := os.ReadFile(filepath.Join(root, ".github", "baidu-upstream-version"))
	if err != nil {
		return err
	}
	upstreamTag := strings.TrimSpace(string(upstreamTagBytes))
	if !reStableTag.MatchString(upstreamTag) {
		return errors.New("Only a stable upstream release can build this APK.")
	}
	head, err := executil.Git(root, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	tree, err := executil.Git(root, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return err
	}
	version, err := requiredEnv("BAIDU_APP_VERSION")
	if err != nil {
		return err
	}
	versionRe := regexp.MustCompile(`^` + regexp.QuoteMeta(upstreamTag[1:]) + `-baidu\.[1-9][0-9]*$`)
	if !versionRe.MatchString(version) {
		return errors.New("App version must match the stable fork release and Actions run ID.")
	}
	versionCodeRaw, err := requiredEnv("BAIDU_ANDROID_VERSION_CODE")
	if err != nil {
		return err
	}
	versionCode, err := strconv.Atoi(versionCodeRaw)
	if err != nil || versionCode < 1 || versionCode > 2147483647 {
		return errors.New("Android versionCode must be a positive signed 32-bit integer.")
	}
	certEnv, err := requiredEnv("BAIDU_ANDROID_CERT_SHA256")
	if err != nil {
		return err
	}
	expectedCertificate := strings.ToLower(strings.ReplaceAll(certEnv, ":", ""))
	if !reHex64.MatchString(expectedCertificate) {
		return errors.New("Invalid expected Android signing certificate SHA-256.")
	}
	storePass, err := requiredEnv("BAIDU_ANDROID_STORE_PASSWORD")
	if err != nil {
		return err
	}
	keyAlias, err := requiredEnv("BAIDU_ANDROID_KEY_ALIAS")
	if err != nil {
		return err
	}
	keyPass, err := requiredEnv("BAIDU_ANDROID_KEY_PASSWORD")
	if err != nil {
		return err
	}
	keystoreBase64, err := requiredEnv("BAIDU_ANDROID_KEYSTORE_BASE64")
	if err != nil {
		return err
	}
	if !reBase64Chars.MatchString(keystoreBase64) {
		return errors.New("Android signing keystore must be base64 encoded.")
	}
	cleanBase64 := strings.NewReplacer("\r", "", "\n", "").Replace(keystoreBase64)
	keystoreBytes, err := base64.StdEncoding.DecodeString(cleanBase64)
	if err != nil {
		return fmt.Errorf("failed to decode Android signing keystore base64: %w", err)
	}
	signingPath := filepath.Join(client.Directory, "app", "release.keystore")
	if err := os.WriteFile(signingPath, keystoreBytes, 0o600); err != nil {
		return err
	}
	defer func() { _ = os.Remove(signingPath) }()

	localProps := fmt.Sprintf("KEYSTORE_PASS=%s\nALIAS_NAME=%s\nALIAS_PASS=%s\n",
		javaProperty(storePass), javaProperty(keyAlias), javaProperty(keyPass))
	localPropsB64 := base64.StdEncoding.EncodeToString([]byte(localProps))

	outputDir, err := filepath.Abs(PackageDirectory)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(outputDir, "ANDROID-VALIDATION.json"))

	if err := overlayClient(client, version, versionCode); err != nil {
		return err
	}
	sdk := os.Getenv("ANDROID_HOME")
	if sdk == "" {
		sdk = os.Getenv("ANDROID_SDK_ROOT")
	}
	if sdk == "" {
		return errors.New("Android SDK path is missing.")
	}
	toolsDir := filepath.Join(sdk, "build-tools", requirements.BuildTools)
	ndkDir := filepath.Join(sdk, "ndk", requirements.NDK)
	if _, err := os.Stat(filepath.Join(ndkDir, "source.properties")); err != nil {
		return errors.New("Pinned Android SDK build-tools / NDK are not installed.")
	}
	if _, err := os.Stat(filepath.Join(toolsDir, "apksigner")); err != nil {
		return errors.New("Pinned Android SDK build-tools / NDK are not installed.")
	}
	javaVersion, err := executil.Run(root, "java", []string{"--version"}, nil, false)
	if err != nil {
		return err
	}
	if !reOpenJDK17.MatchString(javaVersion) {
		return errors.New("The Android library requires OpenJDK 17.")
	}
	goEnv := map[string]string{"GOTOOLCHAIN": "local"}
	goVersionActual, err := executil.Run(root, "go", []string{"env", "GOVERSION"}, goEnv, false)
	if err != nil {
		return err
	}
	if err := ValidateGoToolchain(goVersionActual, requirements.GoVersion); err != nil {
		return err
	}
	if _, err := executil.Run(root, "make", []string{"lib_install"}, goEnv, true); err != nil {
		return err
	}
	gopath, err := executil.Run(root, "go", []string{"env", "GOPATH"}, goEnv, false)
	if err != nil {
		return err
	}
	gomobile := filepath.Join(gopath, "bin", "gomobile")
	builderSourceBytes, err := os.ReadFile(filepath.Join(root, "cmd", "internal", "build_libbox", "main.go"))
	if err != nil {
		return err
	}
	builderSource := string(builderSourceBytes)
	var tags []string
	for _, block := range reSharedTagsBlock.FindAllStringSubmatch(builderSource, -1) {
		for _, tagMatch := range reQuotedTag.FindAllStringSubmatch(block[1], -1) {
			tags = append(tags, tagMatch[1])
		}
	}
	tagSet := make(map[string]bool, len(tags))
	for _, t := range tags {
		tagSet[t] = true
	}
	for _, req := range []string{"with_quic", "with_gvisor", "with_clash_api", "with_utls", "with_naive_outbound"} {
		if !tagSet[req] {
			return fmt.Errorf("Official Android library build tags changed (%s missing).", req)
		}
	}
	library := filepath.Join(client.Directory, "app", "libs", "libbox.aar")
	if err := os.MkdirAll(filepath.Join(client.Directory, "app", "libs"), 0o755); err != nil {
		return err
	}
	ldflagsRaw, err := os.ReadFile(filepath.Join(root, "release", "LDFLAGS"))
	if err != nil {
		return err
	}
	ldflags := fmt.Sprintf("-X github.com/sagernet/sing-box/constant.Version=%s %s -s -w -buildid=", version, strings.TrimSpace(string(ldflagsRaw)))
	bindEnv := map[string]string{
		"ANDROID_HOME":     sdk,
		"ANDROID_NDK_HOME": ndkDir,
		"NDK":              ndkDir,
		"PATH":             filepath.Join(gopath, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GOTOOLCHAIN":      "local",
	}
	if _, err := executil.Run(root, gomobile, []string{
		"bind", "-v", "-o", library, "-target", "android/arm64", "-androidapi", "24",
		"-javapkg=io.nekohasekai", "-libname=box", "-trimpath", "-buildvcs=false",
		"-ldflags", ldflags, "-tags", strings.Join(tags, ","), "./experimental/libbox",
	}, bindEnv, true); err != nil {
		return err
	}
	// Output directories are generated in this isolated checkout. Drop stale
	// APK outputs so a retry cannot package an artifact from an earlier run.
	apkReleaseDir, err := assertGeneratedPath(root, filepath.Join(client.Directory, "app", "build", "outputs", "apk", "other", "release"))
	if err != nil {
		return err
	}
	if err := os.RemoveAll(apkReleaseDir); err != nil {
		return err
	}
	gradleEnv := map[string]string{
		"LOCAL_PROPERTIES": localPropsB64,
		"ANDROID_HOME":     sdk,
		"ANDROID_NDK_HOME": ndkDir,
	}
	if _, err := executil.Run(client.Directory, "bash", []string{"gradlew", "--no-daemon", ":app:assembleOtherRelease"}, gradleEnv, true); err != nil {
		return err
	}
	apkEntries, err := os.ReadDir(apkReleaseDir)
	if err != nil {
		return err
	}
	var apks []string
	for _, entry := range apkEntries {
		if strings.HasSuffix(entry.Name(), ".apk") {
			apks = append(apks, entry.Name())
		}
	}
	if len(apks) != 1 || !strings.HasSuffix(apks[0], "-arm64-v8a.apk") {
		return errors.New("Expected one modern arm64-v8a APK.")
	}
	builtAPK := filepath.Join(apkReleaseDir, apks[0])
	badging, err := executil.Run(root, filepath.Join(toolsDir, "aapt2"), []string{"dump", "badging", builtAPK}, nil, false)
	if err != nil {
		return err
	}
	if err := ValidateBadging(badging, version, versionCode); err != nil {
		return err
	}
	signature, err := executil.Run(root, filepath.Join(toolsDir, "apksigner"), []string{"verify", "--verbose", "--print-certs", builtAPK}, nil, false)
	if err != nil {
		return err
	}
	certificate, err := ValidateSignature(signature, expectedCertificate)
	if err != nil {
		return err
	}
	native, err := inspectAPKLibbox(builtAPK)
	if err != nil {
		return err
	}
	nativePath := filepath.Join(client.Directory, "libbox-from-apk.so")
	if err := os.WriteFile(nativePath, native, 0o644); err != nil {
		return err
	}
	if err := ValidateNativeCore(native, version); err != nil {
		return err
	}
	filename := fmt.Sprintf("SFA-Baidu-%s-arm64-v8a.apk", version)
	if err := executil.CopyFile(builtAPK, filepath.Join(outputDir, filename)); err != nil {
		return err
	}
	if err := executil.WriteJSON(filepath.Join(outputDir, "SFA-version-metadata.json"), versionMetadata{
		VersionCode:   versionCode,
		VersionName:   version,
		ApplicationID: AppID,
	}, 0o644); err != nil {
		return err
	}
	headAfter, err := executil.Git(root, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	treeAfter, err := executil.Git(root, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return err
	}
	statusAfter, err := executil.Git(root, "status", "--porcelain")
	if err != nil {
		return err
	}
	if headAfter != head || treeAfter != tree || statusAfter != "" {
		return errors.New("Core checkout changed during APK construction.")
	}
	apkHash, err := executil.SHA256File(filepath.Join(outputDir, filename))
	if err != nil {
		return err
	}
	metaHash, err := executil.SHA256File(filepath.Join(outputDir, "SFA-version-metadata.json"))
	if err != nil {
		return err
	}
	libraryHash, err := executil.SHA256File(library)
	if err != nil {
		return err
	}
	nativeHash, err := executil.SHA256File(nativePath)
	if err != nil {
		return err
	}
	receipt := validationReceipt{
		Schema:              1,
		Success:             true,
		Head:                head,
		Tree:                tree,
		UpstreamTag:         upstreamTag,
		Version:             version,
		VersionCode:         versionCode,
		ApplicationID:       AppID,
		AppSource:           client.Commit,
		AppSourceRepository: ClientURL,
		Target:              "android/arm64-v8a",
		MinSDK:              24,
		GoVersion:           requirements.GoVersion,
		CertificateSHA256:   certificate,
		SignerSHA256:        certificate,
		CoreContainsBaidu:   true,
		CoreContainsMieru:   true,
		CoreContainsTsubasa: true,
		LibrarySHA256:       libraryHash,
		APKLibboxSHA256:     nativeHash,
		BuildTags:           tags,
		Checks: []string{
			"official-pinned-client",
			"official-client-go-toolchain",
			"custom-libbox-built-from-core",
			"apk-assembly",
			"apk-signature",
			"package-id",
			"version-metadata",
			"arm64-v8a-only",
			"elf64-aarch64-libbox",
			"baidu-core-provenance",
		},
		Artifacts: []artifactEntry{
			{Filename: filename, SHA256: apkHash},
			{Filename: "SFA-version-metadata.json", SHA256: metaHash},
		},
	}
	if err := executil.WriteJSON(filepath.Join(outputDir, "ANDROID-VALIDATION.json"), receipt, 0o644); err != nil {
		return err
	}
	fmt.Printf("Built and verified %s (%s, Android 7+, arm64-v8a).\n", filename, AppID)
	return nil
}
