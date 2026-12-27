package pipeline

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iurni/sing-box/tools/internal/executil"
	bsync "github.com/iurni/sing-box/tools/internal/sync"
)

var (
	RequiredTargets = []string{"linux/amd64", "windows/amd64", "android/arm64", "windows/amd64-gui", "android/arm64-v8a"}
	RequiredChecks  = []string{"sync-fixtures", "pipeline-fixtures", "root-go-tests", "baidu-race-tests", "config-smoke", "e2e-loopback", "windows-client-signed", "android-client-signed"}
	CoreChecks      = RequiredChecks[:6]
	WindowsChecks   = []string{"pinned-sfw-source", "fork-update-source", "isolated-installation", "source-built-baidu-daemon", "amd64-pe", "matching-authenticode-signatures", "installer-product"}
	AndroidChecks   = []string{"official-pinned-client", "official-client-go-toolchain", "custom-libbox-built-from-core", "apk-assembly", "apk-signature", "package-id", "version-metadata", "arm64-v8a-only", "elf64-aarch64-libbox", "baidu-core-provenance"}

	runIDPattern       = regexp.MustCompile(`^[1-9]\d*$`)
	sha1Pattern        = regexp.MustCompile(`^[a-f0-9]{40}$`)
	sha256Pattern      = regexp.MustCompile(`^[a-f0-9]{64}$`)
	hex64Pattern       = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
	safeArtifactRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+_-]*\.(?:exe|apk|zip|tar\.gz|json)$`)
	sfaMetaPattern     = regexp.MustCompile(`^SFA-[A-Za-z0-9.+_-]+-metadata\.json$`)
	candidatePattern   = regexp.MustCompile(`^custom-sync/v\d+\.\d+\.\d+-[a-f0-9]{12}$`)
	stableGoPattern    = regexp.MustCompile(`^(?:[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)$`)
)

// ArtifactItem represents a verified release artifact and its SHA-256 digest.
type ArtifactItem struct {
	Filename string `json:"filename"`
	SHA256   string `json:"sha256"`
}

// CandidateMetadata describes the exported candidate Git bundle shared across builders.
type CandidateMetadata struct {
	Schema       int              `json:"schema"`
	Head         string           `json:"head"`
	Tree         string           `json:"tree"`
	UpstreamTag  string           `json:"upstreamTag"`
	RunID        string           `json:"runId"`
	AppVersion   string           `json:"appVersion"`
	VersionCode  int64            `json:"versionCode"`
	BundleSHA256 string           `json:"bundleSHA256"`
	SyncState    *bsync.SyncState `json:"syncState"`
}

// BuilderReceipt captures common and platform-specific fields from builder VALIDATION JSON files.
type BuilderReceipt struct {
	Schema              int            `json:"schema"`
	Success             bool           `json:"success"`
	Head                string         `json:"head"`
	Tree                string         `json:"tree"`
	UpstreamTag         string         `json:"upstreamTag"`
	Version             string         `json:"version"`
	VersionCode         int64          `json:"versionCode,omitempty"`
	AppSource           string         `json:"appSource,omitempty"`
	Target              string         `json:"target,omitempty"`
	Targets             []string       `json:"targets,omitempty"`
	Checks              []string       `json:"checks"`
	SignerSHA256        string         `json:"signerSHA256,omitempty"`
	CoreContainsBaidu   bool           `json:"coreContainsBaidu,omitempty"`
	CoreContainsMieru   bool           `json:"coreContainsMieru,omitempty"`
	CoreContainsTsubasa bool           `json:"coreContainsTsubasa,omitempty"`
	GoVersion           string         `json:"goVersion,omitempty"`
	Artifacts           []ArtifactItem `json:"artifacts"`
}

// ReleaseReceipt is the schema-2 combined verification receipt.
type ReleaseReceipt struct {
	Schema        int               `json:"schema"`
	Success       bool              `json:"success"`
	Head          string            `json:"head"`
	Tree          string            `json:"tree"`
	UpstreamTag   string            `json:"upstreamTag"`
	Version       string            `json:"version"`
	Targets       []string          `json:"targets"`
	Checks        []string          `json:"checks"`
	Artifacts     []ArtifactItem    `json:"artifacts"`
	ClientSigners map[string]string `json:"clientSigners"`
	ClientSources map[string]string `json:"clientSources"`
}

type sourceInfo struct {
	head        string
	tree        string
	upstreamTag string
}

func readSource(cwd string) (sourceInfo, error) {
	status, err := executil.Git(cwd, "status", "--porcelain")
	if err != nil {
		return sourceInfo{}, err
	}
	if status != "" {
		return sourceInfo{}, errors.New("Source checkout must be clean.")
	}
	rawTag, err := os.ReadFile(filepath.Join(cwd, bsync.VersionFile))
	if err != nil {
		return sourceInfo{}, err
	}
	upstreamTag := strings.TrimSpace(string(rawTag))
	if _, err := bsync.StableParts(upstreamTag); err != nil {
		return sourceInfo{}, err
	}
	head, err := executil.Git(cwd, "rev-parse", "HEAD")
	if err != nil {
		return sourceInfo{}, err
	}
	tree, err := executil.Git(cwd, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return sourceInfo{}, err
	}
	return sourceInfo{head: head, tree: tree, upstreamTag: upstreamTag}, nil
}

func checkIdentity(r BuilderReceipt, expected sourceInfo) error {
	if r.Schema != 1 {
		return errors.New("Unsupported builder receipt schema.")
	}
	if !r.Success {
		return errors.New("A builder did not pass its checks.")
	}
	if r.Head != expected.head {
		return errors.New("Builder head differs from the candidate.")
	}
	if r.Tree != expected.tree {
		return errors.New("Builder tree differs from the candidate.")
	}
	if r.UpstreamTag != expected.upstreamTag {
		return errors.New("Builder upstreamTag differs from the candidate.")
	}
	return nil
}

func safeArtifact(item ArtifactItem) error {
	if filepath.Base(item.Filename) != item.Filename || strings.ContainsAny(item.Filename, `/\`) {
		return errors.New("An artifact filename must not contain a path.")
	}
	if !safeArtifactRegexp.MatchString(item.Filename) {
		return fmt.Errorf("Invalid artifact filename: %s", item.Filename)
	}
	if !sha256Pattern.MatchString(item.SHA256) {
		return fmt.Errorf("Invalid artifact sha256 for %s", item.Filename)
	}
	return nil
}

func checkBuilderFiles(directory string, receipt BuilderReceipt, allowMetadata bool) error {
	if len(receipt.Artifacts) == 0 {
		return errors.New("Builder artifact list is empty.")
	}
	seen := make(map[string]bool, len(receipt.Artifacts))
	for _, artifact := range receipt.Artifacts {
		if err := safeArtifact(artifact); err != nil {
			return err
		}
		if seen[artifact.Filename] {
			return errors.New("Duplicate artifact filename.")
		}
		seen[artifact.Filename] = true
		actual, err := executil.SHA256File(filepath.Join(directory, artifact.Filename))
		if err != nil {
			return err
		}
		if actual != artifact.SHA256 {
			return fmt.Errorf("Changed artifact: %s", artifact.Filename)
		}
	}
	recognized := map[string]bool{
		"VALIDATION.json":         true,
		"ANDROID-VALIDATION.json": true,
		"WINDOWS-VALIDATION.json": true,
		"SHA256SUMS":              true,
	}
	for name := range seen {
		recognized[name] = true
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !recognized[name] && !(allowMetadata && sfaMetaPattern.MatchString(name)) {
			return fmt.Errorf("Unexpected builder file: %s", name)
		}
	}
	return nil
}

// ExportOptions configures ExportCandidate.
type ExportOptions struct {
	Cwd       string
	Directory string
	RunID     string
	NowMillis int64
}

// ExportCandidate bundles the exact committed source and writes CANDIDATE.json.
func ExportCandidate(opts ExportOptions) (CandidateMetadata, error) {
	cwd := opts.Cwd
	var err error
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return CandidateMetadata{}, err
		}
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return CandidateMetadata{}, err
	}
	directory, err := filepath.Abs(opts.Directory)
	if err != nil {
		return CandidateMetadata{}, err
	}
	runID := opts.RunID
	if runID == "" {
		runID = os.Getenv("GITHUB_RUN_ID")
	}
	if !runIDPattern.MatchString(runID) {
		return CandidateMetadata{}, errors.New("A numeric workflow run ID is required.")
	}
	info, err := readSource(cwd)
	if err != nil {
		return CandidateMetadata{}, err
	}
	gitDir, err := executil.Git(cwd, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return CandidateMetadata{}, err
	}
	var syncState *bsync.SyncState
	stateFile := filepath.Join(gitDir, "baidu-sync-state.json")
	if _, err := os.Stat(stateFile); err == nil {
		var s bsync.SyncState
		if err := executil.ReadJSON(stateFile, &s); err != nil {
			return CandidateMetadata{}, err
		}
		if s.Schema != 1 || s.Branch != bsync.TargetBranch || s.MergeCommit != info.head || s.Tag != info.upstreamTag {
			return CandidateMetadata{}, errors.New("Sync state does not match HEAD.")
		}
		syncState = &s
	}
	nowMs := opts.NowMillis
	if nowMs == 0 {
		nowMs = time.Now().UnixMilli()
	}
	versionCode := nowMs / 1000
	if versionCode <= 0 || versionCode > 2147483647 {
		return CandidateMetadata{}, errors.New("Android version code exceeds the signed integer range.")
	}
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return CandidateMetadata{}, err
	}
	bundlePath := filepath.Join(directory, "candidate.bundle")
	_ = os.Remove(bundlePath)
	if _, err := executil.Git(cwd, "bundle", "create", bundlePath, "HEAD"); err != nil {
		return CandidateMetadata{}, err
	}
	bundleSHA, err := executil.SHA256File(bundlePath)
	if err != nil {
		return CandidateMetadata{}, err
	}
	meta := CandidateMetadata{
		Schema:       1,
		Head:         info.head,
		Tree:         info.tree,
		UpstreamTag:  info.upstreamTag,
		RunID:        runID,
		AppVersion:   fmt.Sprintf("%s-baidu.%s", strings.TrimPrefix(info.upstreamTag, "v"), runID),
		VersionCode:  versionCode,
		BundleSHA256: bundleSHA,
		SyncState:    syncState,
	}
	if err := executil.WriteJSON(filepath.Join(directory, "CANDIDATE.json"), meta, 0o644); err != nil {
		return CandidateMetadata{}, err
	}
	if err := executil.WriteGitHubOutput(map[string]any{
		"source_sha":   info.head,
		"upstream_tag": info.upstreamTag,
		"app_version":  meta.AppVersion,
		"version_code": versionCode,
	}, true); err != nil {
		return CandidateMetadata{}, err
	}
	return meta, nil
}

// ImportOptions configures ImportCandidate.
type ImportOptions struct {
	Cwd           string
	Directory     string
	ExpectedHead  string
	ExpectedRunID string
}

// ImportCandidate verifies and checks out the exported bundle commit on a builder runner.
func ImportCandidate(opts ImportOptions) (CandidateMetadata, error) {
	cwd := opts.Cwd
	var err error
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return CandidateMetadata{}, err
		}
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return CandidateMetadata{}, err
	}
	directory, err := filepath.Abs(opts.Directory)
	if err != nil {
		return CandidateMetadata{}, err
	}
	var meta CandidateMetadata
	if err := executil.ReadJSON(filepath.Join(directory, "CANDIDATE.json"), &meta); err != nil {
		return CandidateMetadata{}, err
	}
	if meta.Schema != 1 {
		return CandidateMetadata{}, errors.New("Unsupported candidate metadata schema.")
	}
	if !sha1Pattern.MatchString(meta.Head) || !sha1Pattern.MatchString(meta.Tree) {
		return CandidateMetadata{}, errors.New("Invalid candidate git hashes.")
	}
	if _, err := bsync.StableParts(meta.UpstreamTag); err != nil {
		return CandidateMetadata{}, err
	}
	if opts.ExpectedHead != "" && meta.Head != opts.ExpectedHead {
		return CandidateMetadata{}, errors.New("Downloaded candidate differs from the preparation job.")
	}
	if opts.ExpectedRunID != "" && meta.RunID != opts.ExpectedRunID {
		return CandidateMetadata{}, errors.New("Candidate is from another workflow run.")
	}
	bundlePath := filepath.Join(directory, "candidate.bundle")
	actualBundleSHA, err := executil.SHA256File(bundlePath)
	if err != nil {
		return CandidateMetadata{}, err
	}
	if actualBundleSHA != meta.BundleSHA256 {
		return CandidateMetadata{}, errors.New("Candidate bundle changed after preparation.")
	}
	status, err := executil.Git(cwd, "status", "--porcelain")
	if err != nil {
		return CandidateMetadata{}, err
	}
	if status != "" {
		return CandidateMetadata{}, errors.New("Import requires a clean checkout.")
	}
	if _, err := executil.Git(cwd, "bundle", "verify", bundlePath); err != nil {
		return CandidateMetadata{}, err
	}
	if _, err := executil.Git(cwd, "fetch", "--no-tags", bundlePath, "HEAD"); err != nil {
		return CandidateMetadata{}, err
	}
	fetchedHead, err := executil.Git(cwd, "rev-parse", "FETCH_HEAD")
	if err != nil {
		return CandidateMetadata{}, err
	}
	if fetchedHead != meta.Head {
		return CandidateMetadata{}, errors.New("Fetched bundle HEAD differs from candidate metadata.")
	}
	if meta.SyncState != nil {
		if meta.SyncState.Branch != bsync.TargetBranch || meta.SyncState.MergeCommit != meta.Head {
			return CandidateMetadata{}, errors.New("Invalid candidate syncState.")
		}
		if !candidatePattern.MatchString(meta.SyncState.Candidate) {
			return CandidateMetadata{}, fmt.Errorf("Invalid candidate branch name: %s", meta.SyncState.Candidate)
		}
		if _, err := executil.Git(cwd, "switch", "-C", meta.SyncState.Candidate, meta.Head); err != nil {
			return CandidateMetadata{}, err
		}
	} else {
		if _, err := executil.Git(cwd, "checkout", "--detach", meta.Head); err != nil {
			return CandidateMetadata{}, err
		}
	}
	actual, err := readSource(cwd)
	if err != nil {
		return CandidateMetadata{}, err
	}
	if actual.head != meta.Head || actual.tree != meta.Tree || actual.upstreamTag != meta.UpstreamTag {
		return CandidateMetadata{}, errors.New("Checked-out source differs from candidate metadata.")
	}
	gitDir, err := executil.Git(cwd, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return CandidateMetadata{}, err
	}
	stateFile := filepath.Join(gitDir, "baidu-sync-state.json")
	if meta.SyncState != nil {
		if err := executil.WriteJSON(stateFile, meta.SyncState, 0o600); err != nil {
			return CandidateMetadata{}, err
		}
	} else {
		_ = os.Remove(stateFile)
	}
	_ = os.Remove(filepath.Join(gitDir, "baidu-validation.json"))
	if err := executil.WriteJSON(filepath.Join(gitDir, "baidu-candidate.json"), meta, 0o600); err != nil {
		return CandidateMetadata{}, err
	}
	return meta, nil
}

// CollectOptions configures CollectRelease.
type CollectOptions struct {
	Cwd                string
	CoreDirectory      string
	WindowsDirectory   string
	AndroidDirectory   string
	Directory          string
	WindowsFingerprint string
	AndroidFingerprint string
}

func lsTreeGitlink(cwd, subpath string) (string, error) {
	out, err := executil.Git(cwd, "ls-tree", "HEAD", subpath)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) < 3 {
		return "", fmt.Errorf("Missing gitlink for %s", subpath)
	}
	return fields[2], nil
}

// CollectRelease joins core, Windows, and Android builder receipts and writes the schema-2 release directory.
func CollectRelease(opts CollectOptions) (ReleaseReceipt, error) {
	cwd := opts.Cwd
	var err error
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return ReleaseReceipt{}, err
		}
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return ReleaseReceipt{}, err
	}
	directory, err := filepath.Abs(opts.Directory)
	if err != nil {
		return ReleaseReceipt{}, err
	}
	winFP := opts.WindowsFingerprint
	if winFP == "" {
		winFP = os.Getenv("BAIDU_WINDOWS_CERT_SHA256")
	}
	andFP := opts.AndroidFingerprint
	if andFP == "" {
		andFP = os.Getenv("BAIDU_ANDROID_CERT_SHA256")
	}
	expected, err := readSource(cwd)
	if err != nil {
		return ReleaseReceipt{}, err
	}
	var core, windows, android BuilderReceipt
	if err := executil.ReadJSON(filepath.Join(opts.CoreDirectory, "VALIDATION.json"), &core); err != nil {
		return ReleaseReceipt{}, err
	}
	if err := executil.ReadJSON(filepath.Join(opts.WindowsDirectory, "WINDOWS-VALIDATION.json"), &windows); err != nil {
		return ReleaseReceipt{}, err
	}
	if err := executil.ReadJSON(filepath.Join(opts.AndroidDirectory, "ANDROID-VALIDATION.json"), &android); err != nil {
		return ReleaseReceipt{}, err
	}
	for _, r := range []BuilderReceipt{core, windows, android} {
		if err := checkIdentity(r, expected); err != nil {
			return ReleaseReceipt{}, err
		}
	}
	gitDir, err := executil.Git(cwd, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return ReleaseReceipt{}, err
	}
	var candidate CandidateMetadata
	if err := executil.ReadJSON(filepath.Join(gitDir, "baidu-candidate.json"), &candidate); err != nil {
		return ReleaseReceipt{}, err
	}
	if candidate.Head != expected.head {
		return ReleaseReceipt{}, errors.New("Candidate head mismatch.")
	}
	if windows.Version != candidate.AppVersion || android.Version != candidate.AppVersion {
		return ReleaseReceipt{}, errors.New("Client version differs from candidate appVersion.")
	}
	if android.VersionCode != candidate.VersionCode {
		return ReleaseReceipt{}, errors.New("Android versionCode differs from candidate.")
	}
	winGitlink, err := lsTreeGitlink(cwd, "clients/desktop")
	if err != nil || windows.AppSource != winGitlink {
		return ReleaseReceipt{}, errors.New("Windows client differs from the stable source gitlink.")
	}
	andGitlink, err := lsTreeGitlink(cwd, "clients/android")
	if err != nil || android.AppSource != andGitlink {
		return ReleaseReceipt{}, errors.New("Android client differs from the stable source gitlink.")
	}
	if !sha1Pattern.MatchString(windows.AppSource) || !sha1Pattern.MatchString(android.AppSource) {
		return ReleaseReceipt{}, errors.New("Invalid client appSource SHA.")
	}
	if !reflect.DeepEqual(windows.Checks, WindowsChecks) {
		return ReleaseReceipt{}, errors.New("Windows checks do not match required list.")
	}
	if !reflect.DeepEqual(android.Checks, AndroidChecks) {
		return ReleaseReceipt{}, errors.New("Android checks do not match required list.")
	}
	if !stableGoPattern.MatchString(android.GoVersion) {
		return ReleaseReceipt{}, errors.New("Android receipt must record the verified stable Go toolchain.")
	}
	if !reflect.DeepEqual(core.Targets, RequiredTargets[:3]) || !reflect.DeepEqual(core.Checks, CoreChecks) || len(core.Artifacts) != 3 {
		return ReleaseReceipt{}, errors.New("Core receipt targets, checks, or artifacts mismatch.")
	}
	type clientGate struct {
		receipt     BuilderReceipt
		target      string
		fingerprint string
		ext         string
	}
	for _, g := range []clientGate{
		{windows, "windows/amd64-gui", winFP, ".exe"},
		{android, "android/arm64-v8a", andFP, ".apk"},
	} {
		if g.receipt.Target != g.target {
			return ReleaseReceipt{}, fmt.Errorf("Unexpected client target: %s", g.receipt.Target)
		}
		if !g.receipt.CoreContainsBaidu {
			return ReleaseReceipt{}, errors.New("The client must contain the custom Baidu core.")
		}
		if !g.receipt.CoreContainsMieru {
			return ReleaseReceipt{}, errors.New("The client must contain the mieru protocol.")
		}
		if !g.receipt.CoreContainsTsubasa {
			return ReleaseReceipt{}, errors.New("The client must contain the tsubasa protocol.")
		}
		if !hex64Pattern.MatchString(g.fingerprint) {
			return ReleaseReceipt{}, errors.New("Pinned signing certificate fingerprint is required.")
		}
		if !strings.EqualFold(g.receipt.SignerSHA256, g.fingerprint) {
			return ReleaseReceipt{}, errors.New("Client signing certificate changed.")
		}
		hasExt := false
		for _, item := range g.receipt.Artifacts {
			if strings.HasSuffix(item.Filename, g.ext) {
				hasExt = true
				break
			}
		}
		if !hasExt {
			return ReleaseReceipt{}, fmt.Errorf("Missing %s installer.", g.ext)
		}
	}
	if err := checkBuilderFiles(opts.CoreDirectory, core, false); err != nil {
		return ReleaseReceipt{}, err
	}
	if err := checkBuilderFiles(opts.WindowsDirectory, windows, false); err != nil {
		return ReleaseReceipt{}, err
	}
	if err := checkBuilderFiles(opts.AndroidDirectory, android, true); err != nil {
		return ReleaseReceipt{}, err
	}
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return ReleaseReceipt{}, err
	}
	existing, err := os.ReadDir(directory)
	if err != nil {
		return ReleaseReceipt{}, err
	}
	if len(existing) != 0 {
		return ReleaseReceipt{}, errors.New("Release staging directory must be empty.")
	}
	var artifacts []ArtifactItem
	seen := make(map[string]bool)
	type receiptSpec struct {
		originDir   string
		receipt     BuilderReceipt
		rawFile     string
		receiptName string
	}
	for _, spec := range []receiptSpec{
		{opts.CoreDirectory, core, "VALIDATION.json", "CORE-VALIDATION.json"},
		{opts.WindowsDirectory, windows, "WINDOWS-VALIDATION.json", "WINDOWS-VALIDATION.json"},
		{opts.AndroidDirectory, android, "ANDROID-VALIDATION.json", "ANDROID-VALIDATION.json"},
	} {
		for _, item := range spec.receipt.Artifacts {
			if seen[item.Filename] {
				return ReleaseReceipt{}, errors.New("Artifact filename collides across builders.")
			}
			seen[item.Filename] = true
			if err := executil.CopyFile(filepath.Join(spec.originDir, item.Filename), filepath.Join(directory, item.Filename)); err != nil {
				return ReleaseReceipt{}, err
			}
			artifacts = append(artifacts, item)
		}
		// Copy the full original builder receipt JSON verbatim so extra provenance fields are preserved.
		dstReceipt := filepath.Join(directory, spec.receiptName)
		if err := executil.CopyFile(filepath.Join(spec.originDir, spec.rawFile), dstReceipt); err != nil {
			return ReleaseReceipt{}, err
		}
		sum, err := executil.SHA256File(dstReceipt)
		if err != nil {
			return ReleaseReceipt{}, err
		}
		artifacts = append(artifacts, ArtifactItem{Filename: spec.receiptName, SHA256: sum})
	}
	receipt := ReleaseReceipt{
		Schema:      2,
		Success:     true,
		Head:        expected.head,
		Tree:        expected.tree,
		UpstreamTag: expected.upstreamTag,
		Version:     candidate.AppVersion,
		Targets:     append([]string(nil), RequiredTargets...),
		Checks:      append([]string(nil), RequiredChecks...),
		Artifacts:   artifacts,
		ClientSigners: map[string]string{
			"windows": windows.SignerSHA256,
			"android": android.SignerSHA256,
		},
		ClientSources: map[string]string{
			"windows": windows.AppSource,
			"android": android.AppSource,
		},
	}
	if err := executil.WriteJSON(filepath.Join(directory, "VALIDATION.json"), receipt, 0o644); err != nil {
		return ReleaseReceipt{}, err
	}
	var sums strings.Builder
	for _, item := range artifacts {
		fmt.Fprintf(&sums, "%s  %s\n", item.SHA256, item.Filename)
	}
	if err := os.WriteFile(filepath.Join(directory, "SHA256SUMS"), []byte(sums.String()), 0o644); err != nil {
		return ReleaseReceipt{}, err
	}
	if err := executil.WriteJSON(filepath.Join(gitDir, "baidu-validation.json"), receipt, 0o600); err != nil {
		return ReleaseReceipt{}, err
	}
	if _, err := VerifyRelease(VerifyOptions{Cwd: cwd, Directory: directory}); err != nil {
		return ReleaseReceipt{}, err
	}
	return receipt, nil
}

// VerifyOptions configures VerifyRelease.
type VerifyOptions struct {
	Cwd       string
	Directory string
}

// VerifyRelease validates a schema-2 release staging directory against HEAD and checksums.
func VerifyRelease(opts VerifyOptions) (ReleaseReceipt, error) {
	cwd := opts.Cwd
	var err error
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return ReleaseReceipt{}, err
		}
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return ReleaseReceipt{}, err
	}
	directory, err := filepath.Abs(opts.Directory)
	if err != nil {
		return ReleaseReceipt{}, err
	}
	var receipt ReleaseReceipt
	if err := executil.ReadJSON(filepath.Join(directory, "VALIDATION.json"), &receipt); err != nil {
		return ReleaseReceipt{}, err
	}
	if receipt.Schema != 2 {
		return ReleaseReceipt{}, errors.New("GUI and APK receipts are required for publication.")
	}
	if !receipt.Success {
		return ReleaseReceipt{}, errors.New("Release receipt did not succeed.")
	}
	expected, err := readSource(cwd)
	if err != nil {
		return ReleaseReceipt{}, err
	}
	if receipt.Head != expected.head || receipt.Tree != expected.tree || receipt.UpstreamTag != expected.upstreamTag {
		return ReleaseReceipt{}, errors.New("Release differs from validated source.")
	}
	if !reflect.DeepEqual(receipt.Targets, RequiredTargets) || !reflect.DeepEqual(receipt.Checks, RequiredChecks) {
		return ReleaseReceipt{}, errors.New("Release targets or checks mismatch.")
	}
	filenames := make(map[string]bool, len(receipt.Artifacts))
	hasWin, hasAnd := false, false
	var expectedSums strings.Builder
	for _, item := range receipt.Artifacts {
		if err := safeArtifact(item); err != nil {
			return ReleaseReceipt{}, err
		}
		if filenames[item.Filename] {
			return ReleaseReceipt{}, errors.New("Duplicate release artifact.")
		}
		filenames[item.Filename] = true
		actual, err := executil.SHA256File(filepath.Join(directory, item.Filename))
		if err != nil {
			return ReleaseReceipt{}, err
		}
		if actual != item.SHA256 {
			return ReleaseReceipt{}, fmt.Errorf("Changed release artifact: %s", item.Filename)
		}
		if strings.HasPrefix(item.Filename, "SFW-") && strings.HasSuffix(item.Filename, ".exe") {
			hasWin = true
		}
		if strings.HasPrefix(item.Filename, "SFA-") && strings.HasSuffix(item.Filename, ".apk") {
			hasAnd = true
		}
		fmt.Fprintf(&expectedSums, "%s  %s\n", item.SHA256, item.Filename)
	}
	if !hasWin || !hasAnd {
		return ReleaseReceipt{}, errors.New("Missing SFW or SFA installer in release.")
	}
	for _, req := range []string{"CORE-VALIDATION.json", "WINDOWS-VALIDATION.json", "ANDROID-VALIDATION.json"} {
		if !filenames[req] {
			return ReleaseReceipt{}, fmt.Errorf("Missing required receipt: %s", req)
		}
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return ReleaseReceipt{}, err
	}
	actualFiles := make([]string, 0, len(entries))
	for _, e := range entries {
		actualFiles = append(actualFiles, e.Name())
	}
	sort.Strings(actualFiles)
	wantFiles := make([]string, 0, len(filenames)+2)
	for name := range filenames {
		wantFiles = append(wantFiles, name)
	}
	wantFiles = append(wantFiles, "VALIDATION.json", "SHA256SUMS")
	sort.Strings(wantFiles)
	if !reflect.DeepEqual(actualFiles, wantFiles) {
		return ReleaseReceipt{}, errors.New("Unexpected files in release directory.")
	}
	actualSums, err := os.ReadFile(filepath.Join(directory, "SHA256SUMS"))
	if err != nil {
		return ReleaseReceipt{}, err
	}
	if string(actualSums) != expectedSums.String() {
		return ReleaseReceipt{}, errors.New("SHA256SUMS mismatch.")
	}
	if err := executil.WriteGitHubOutput(map[string]any{"upstream_tag": receipt.UpstreamTag, "commit": receipt.Head}, true); err != nil {
		return ReleaseReceipt{}, err
	}
	return receipt, nil
}

// RunCLI parses `pipeline <export|import|collect|verify> --key val ...`.
func RunCLI(args []string) error {
	if len(args) < 1 {
		return errors.New("Unknown pipeline operation.")
	}
	op := args[0]
	opts := map[string]string{}
	rest := args[1:]
	if len(rest)%2 != 0 {
		return errors.New("Expected option/value pair.")
	}
	for i := 0; i < len(rest); i += 2 {
		if !strings.HasPrefix(rest[i], "--") || rest[i+1] == "" {
			return errors.New("Expected option/value pair.")
		}
		opts[rest[i][2:]] = rest[i+1]
	}
	switch op {
	case "export":
		var nowMs int64
		if raw := opts["now"]; raw != "" {
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return err
			}
			nowMs = v
		}
		_, err := ExportCandidate(ExportOptions{
			Cwd:       opts["cwd"],
			Directory: opts["directory"],
			RunID:     opts["run-id"],
			NowMillis: nowMs,
		})
		return err
	case "import":
		_, err := ImportCandidate(ImportOptions{
			Cwd:           opts["cwd"],
			Directory:     opts["directory"],
			ExpectedHead:  opts["expected-head"],
			ExpectedRunID: opts["expected-run-id"],
		})
		return err
	case "collect":
		_, err := CollectRelease(CollectOptions{
			Cwd:                opts["cwd"],
			CoreDirectory:      opts["core-directory"],
			WindowsDirectory:   opts["windows-directory"],
			AndroidDirectory:   opts["android-directory"],
			Directory:          opts["directory"],
			WindowsFingerprint: opts["windows-fingerprint"],
			AndroidFingerprint: opts["android-fingerprint"],
		})
		return err
	case "verify":
		_, err := VerifyRelease(VerifyOptions{
			Cwd:       opts["cwd"],
			Directory: opts["directory"],
		})
		return err
	default:
		return errors.New("Unknown pipeline operation.")
	}
}
