package pipeline

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/iurni/sing-box/tools/internal/executil"
	bsync "github.com/iurni/sing-box/tools/internal/sync"
)

var (
	winFP         = strings.Repeat("a", 64)
	andFP         = strings.Repeat("b", 64)
	desktopCommit = strings.Repeat("d", 40)
	androidCommit = strings.Repeat("e", 40)
)

func gitMust(t *testing.T, cwd string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "core.autocrlf=false"}, args...)
	out, err := executil.Git(cwd, full...)
	if err != nil {
		t.Fatalf("git %v failed: %v", args, err)
	}
	return out
}

type pipelineFixture struct {
	root string
	repo string
	head string
	tree string
}

func newPipelineFixture(t *testing.T) *pipelineFixture {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".github"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitMust(t, repo, "init", "-b", "custom")
	gitMust(t, repo, "config", "user.name", "Pipeline fixture")
	gitMust(t, repo, "config", "user.email", "fixture@example.invalid")
	gitMust(t, repo, "config", "commit.gpgsign", "false")
	_ = os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("/dist/\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, ".github", "baidu-upstream-version"), []byte("v1.0.0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "core.txt"), []byte("one source\n"), 0o644)
	gitMust(t, repo, "add", ".")
	gitMust(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+desktopCommit+",clients/desktop")
	gitMust(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+androidCommit+",clients/android")
	_ = os.MkdirAll(filepath.Join(repo, "clients", "desktop"), 0o755)
	_ = os.MkdirAll(filepath.Join(repo, "clients", "android"), 0o755)
	gitMust(t, repo, "commit", "-m", "Fixture stable source")
	gitMust(t, repo, "tag", "v1.0.0")
	return &pipelineFixture{
		root: root, repo: repo,
		head: gitMust(t, repo, "rev-parse", "HEAD"),
		tree: gitMust(t, repo, "rev-parse", "HEAD^{tree}"),
	}
}

func (f *pipelineFixture) transfer(t *testing.T) (string, CandidateMetadata) {
	t.Helper()
	dir := filepath.Join(f.root, "transfer")
	meta, err := ExportCandidate(ExportOptions{Cwd: f.repo, Directory: dir, RunID: "123", NowMillis: 1800000000000})
	if err != nil {
		t.Fatal(err)
	}
	gitDir := gitMust(t, f.repo, "rev-parse", "--absolute-git-dir")
	if err := executil.WriteJSON(filepath.Join(gitDir, "baidu-candidate.json"), meta, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, meta
}

func makeArtifacts(t *testing.T, dir string, names []string) []ArtifactItem {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	items := make([]ArtifactItem, 0, len(names))
	for _, name := range names {
		data := []byte("fixture checked installer " + name)
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		items = append(items, ArtifactItem{Filename: name, SHA256: executil.SHA256Bytes(data)})
	}
	return items
}

type fixturePackages struct {
	opts    CollectOptions
	core    BuilderReceipt
	windows BuilderReceipt
	android BuilderReceipt
}

func (f *pipelineFixture) packages(t *testing.T) *fixturePackages {
	t.Helper()
	f.transfer(t)
	version := "1.0.0-baidu.123"
	coreDir := filepath.Join(f.root, "core")
	winDir := filepath.Join(f.root, "windows")
	andDir := filepath.Join(f.root, "android")

	core := BuilderReceipt{
		Schema: 1, Success: true, Head: f.head, Tree: f.tree, UpstreamTag: "v1.0.0",
		Version: "1.0.0-baidu." + f.head[:12],
		Targets: append([]string(nil), RequiredTargets[:3]...),
		Checks:  append([]string(nil), CoreChecks...),
		Artifacts: makeArtifacts(t, coreDir, []string{
			"sing-box-1.0.0-baidu.fixture-linux-amd64.tar.gz",
			"sing-box-1.0.0-baidu.fixture-windows-amd64.zip",
			"sing-box-1.0.0-baidu.fixture-android-arm64.tar.gz",
		}),
	}
	windows := BuilderReceipt{
		Schema: 1, Success: true, Head: f.head, Tree: f.tree, UpstreamTag: "v1.0.0",
		Version: version, AppSource: desktopCommit, Target: "windows/amd64-gui",
		SignerSHA256: winFP, CoreContainsBaidu: true, CoreContainsMieru: true, CoreContainsTsubasa: true,
		Checks:    append([]string(nil), WindowsChecks...),
		Artifacts: makeArtifacts(t, winDir, []string{"SFW-" + version + "-x64.exe"}),
	}
	android := BuilderReceipt{
		Schema: 1, Success: true, Head: f.head, Tree: f.tree, UpstreamTag: "v1.0.0",
		Version: version, VersionCode: 1800000000, AppSource: androidCommit, Target: "android/arm64-v8a",
		SignerSHA256: andFP, CoreContainsBaidu: true, CoreContainsMieru: true, CoreContainsTsubasa: true, GoVersion: "1.26.8",
		Checks:    append([]string(nil), AndroidChecks...),
		Artifacts: makeArtifacts(t, andDir, []string{"SFA-Baidu-" + version + "-arm64-v8a.apk", "SFA-version-metadata.json"}),
	}
	_ = executil.WriteJSON(filepath.Join(coreDir, "VALIDATION.json"), core, 0o644)
	_ = executil.WriteJSON(filepath.Join(winDir, "WINDOWS-VALIDATION.json"), windows, 0o644)
	_ = executil.WriteJSON(filepath.Join(andDir, "ANDROID-VALIDATION.json"), android, 0o644)
	return &fixturePackages{
		opts: CollectOptions{
			Cwd: f.repo, CoreDirectory: coreDir, WindowsDirectory: winDir, AndroidDirectory: andDir,
			Directory: filepath.Join(f.root, "release"), WindowsFingerprint: winFP, AndroidFingerprint: andFP,
		},
		core: core, windows: windows, android: android,
	}
}

func assertErrContains(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", substr)
	}
	if substr != "" && !strings.Contains(err.Error(), substr) {
		t.Fatalf("error %q does not contain %q", err.Error(), substr)
	}
}

func TestRejectsClientWithoutMieru(t *testing.T) {
	f := newPipelineFixture(t)
	p := f.packages(t)
	p.android.CoreContainsMieru = false
	_ = executil.WriteJSON(filepath.Join(p.opts.AndroidDirectory, "ANDROID-VALIDATION.json"), p.android, 0o644)
	_, err := CollectRelease(p.opts)
	assertErrContains(t, err, "must contain the mieru protocol")
}

func TestRejectsClientWithoutTsubasa(t *testing.T) {
	f := newPipelineFixture(t)
	p := f.packages(t)
	p.windows.CoreContainsTsubasa = false
	_ = executil.WriteJSON(filepath.Join(p.opts.WindowsDirectory, "WINDOWS-VALIDATION.json"), p.windows, 0o644)
	_, err := CollectRelease(p.opts)
	assertErrContains(t, err, "must contain the tsubasa protocol")
}

func TestFullCandidateBundleImport(t *testing.T) {
	f := newPipelineFixture(t)
	dir, _ := f.transfer(t)
	runner := filepath.Join(f.root, "runner")
	gitMust(t, f.root, "clone", "--no-checkout", f.repo, runner)
	gitMust(t, runner, "checkout", "--detach", f.head)
	actual, err := ImportCandidate(ImportOptions{Cwd: runner, Directory: dir, ExpectedHead: f.head, ExpectedRunID: "123"})
	if err != nil || actual.Tree != f.tree {
		t.Fatalf("ImportCandidate = (%+v, %v)", actual, err)
	}
	if gitMust(t, runner, "rev-parse", "HEAD") != f.head || gitMust(t, runner, "status", "--porcelain") != "" {
		t.Fatal("runner checkout mismatch")
	}
	_, err = ImportCandidate(ImportOptions{Cwd: runner, Directory: dir, ExpectedHead: strings.Repeat("0", 40)})
	assertErrContains(t, err, "preparation job")
	_, err = ImportCandidate(ImportOptions{Cwd: runner, Directory: dir, ExpectedRunID: "124"})
	assertErrContains(t, err, "another workflow")
}

func TestRejectsTamperedBundle(t *testing.T) {
	f := newPipelineFixture(t)
	dir, _ := f.transfer(t)
	_ = os.WriteFile(filepath.Join(dir, "candidate.bundle"), []byte("tampered"), 0o644)
	_, err := ImportCandidate(ImportOptions{Cwd: f.repo, Directory: dir, ExpectedHead: f.head})
	assertErrContains(t, err, "bundle changed")
	if gitMust(t, f.repo, "rev-parse", "HEAD") != f.head {
		t.Fatal("HEAD changed on failed import")
	}
}

func TestUnpushedStableCandidateTransfer(t *testing.T) {
	f := newPipelineFixture(t)
	runner := filepath.Join(f.root, "runner")
	upstream := filepath.Join(f.root, "upstream")
	gitMust(t, f.root, "clone", f.repo, upstream)
	if err := bsync.RecordBaseline(bsync.BaselineOptions{Cwd: f.repo, Upstream: upstream}); err != nil {
		t.Fatal(err)
	}
	gitMust(t, f.repo, "add", bsync.BaselineFile)
	gitMust(t, f.repo, "commit", "-m", "Record fixture baseline")
	f.head = gitMust(t, f.repo, "rev-parse", "HEAD")
	gitMust(t, f.root, "clone", f.repo, runner)
	gitMust(t, upstream, "config", "user.name", "Upstream fixture")
	gitMust(t, upstream, "config", "user.email", "upstream@example.invalid")
	gitMust(t, upstream, "config", "commit.gpgsign", "false")
	_ = os.WriteFile(filepath.Join(upstream, "stable.txt"), []byte("new official stable\n"), 0o644)
	gitMust(t, upstream, "add", ".")
	gitMust(t, upstream, "commit", "-m", "Stable update")
	gitMust(t, upstream, "tag", "v1.0.1")

	res, err := bsync.Prepare(bsync.PrepareOptions{Cwd: f.repo, Tag: "v1.0.1", Upstream: upstream})
	if err != nil {
		t.Fatal(err)
	}
	if gitMust(t, f.repo, "rev-parse", "custom") != f.head {
		t.Fatal("custom branch moved")
	}
	dir := filepath.Join(f.root, "candidate")
	meta, err := ExportCandidate(ExportOptions{Cwd: f.repo, Directory: dir, RunID: "123", NowMillis: 1800000000000})
	if err != nil || meta.SyncState.MergeCommit != res.State.MergeCommit {
		t.Fatalf("ExportCandidate = (%+v, %v)", meta, err)
	}
	if _, err := ImportCandidate(ImportOptions{Cwd: runner, Directory: dir, ExpectedHead: res.State.MergeCommit, ExpectedRunID: "123"}); err != nil {
		t.Fatal(err)
	}
	if gitMust(t, runner, "rev-parse", "HEAD") != res.State.MergeCommit ||
		gitMust(t, runner, "branch", "--show-current") != res.State.Candidate ||
		gitMust(t, runner, "rev-parse", "custom") != f.head {
		t.Fatal("runner state mismatch")
	}
	var synced bsync.SyncState
	gitDir := gitMust(t, runner, "rev-parse", "--absolute-git-dir")
	if err := executil.ReadJSON(filepath.Join(gitDir, "baidu-sync-state.json"), &synced); err != nil || synced.Base != f.head {
		t.Fatalf("runner syncState = (%+v, %v)", synced, err)
	}
}

func TestPublicationApprovalGates(t *testing.T) {
	f := newPipelineFixture(t)
	p := f.packages(t)

	badAnd := p.android
	badAnd.Success = false
	_ = executil.WriteJSON(filepath.Join(p.opts.AndroidDirectory, "ANDROID-VALIDATION.json"), badAnd, 0o644)
	_, err := CollectRelease(p.opts)
	assertErrContains(t, err, "did not pass")

	badAnd = p.android
	badAnd.Head = strings.Repeat("f", 40)
	_ = executil.WriteJSON(filepath.Join(p.opts.AndroidDirectory, "ANDROID-VALIDATION.json"), badAnd, 0o644)
	_, err = CollectRelease(p.opts)
	assertErrContains(t, err, "head differs")
	_ = executil.WriteJSON(filepath.Join(p.opts.AndroidDirectory, "ANDROID-VALIDATION.json"), p.android, 0o644)

	badWin := p.windows
	badWin.CoreContainsBaidu = false
	_ = executil.WriteJSON(filepath.Join(p.opts.WindowsDirectory, "WINDOWS-VALIDATION.json"), badWin, 0o644)
	_, err = CollectRelease(p.opts)
	assertErrContains(t, err, "custom Baidu core")

	_, err = VerifyRelease(VerifyOptions{Cwd: f.repo, Directory: p.opts.CoreDirectory})
	assertErrContains(t, err, "GUI and APK")
}

func TestPinnedCommitsSignersChecksAndArtifactTampering(t *testing.T) {
	f := newPipelineFixture(t)
	p := f.packages(t)
	mutations := []func(*BuilderReceipt){
		func(r *BuilderReceipt) { r.AppSource = strings.Repeat("f", 40) },
		func(r *BuilderReceipt) { r.SignerSHA256 = strings.Repeat("c", 64) },
		func(r *BuilderReceipt) { r.Checks = nil },
		func(r *BuilderReceipt) { r.Version = "1.0.0-baidu.124" },
	}
	for _, m := range mutations {
		w := p.windows
		m(&w)
		_ = executil.WriteJSON(filepath.Join(p.opts.WindowsDirectory, "WINDOWS-VALIDATION.json"), w, 0o644)
		_, err := CollectRelease(p.opts)
		assertErrContains(t, err, "")
	}
	_ = executil.WriteJSON(filepath.Join(p.opts.WindowsDirectory, "WINDOWS-VALIDATION.json"), p.windows, 0o644)
	_ = os.WriteFile(filepath.Join(p.opts.AndroidDirectory, p.android.Artifacts[0].Filename), []byte("changed APK"), 0o644)
	_, err := CollectRelease(p.opts)
	assertErrContains(t, err, "Changed artifact")
}

func TestAndroidGoToolchainGate(t *testing.T) {
	f := newPipelineFixture(t)
	p := f.packages(t)
	bad := p.android
	bad.Checks = nil
	for _, c := range p.android.Checks {
		if c != "official-client-go-toolchain" {
			bad.Checks = append(bad.Checks, c)
		}
	}
	_ = executil.WriteJSON(filepath.Join(p.opts.AndroidDirectory, "ANDROID-VALIDATION.json"), bad, 0o644)
	_, err := CollectRelease(p.opts)
	assertErrContains(t, err, "")

	for _, gv := range []string{"", "go1.26.8", "1.26", "1.26.8rc1", "1.026.8"} {
		bad = p.android
		bad.GoVersion = gv
		_ = executil.WriteJSON(filepath.Join(p.opts.AndroidDirectory, "ANDROID-VALIDATION.json"), bad, 0o644)
		_, err := CollectRelease(p.opts)
		assertErrContains(t, err, "verified stable Go toolchain")
	}
	_ = executil.WriteJSON(filepath.Join(p.opts.AndroidDirectory, "ANDROID-VALIDATION.json"), p.android, 0o644)
	r, err := CollectRelease(p.opts)
	if err != nil || r.Schema != 2 {
		t.Fatalf("CollectRelease = (%+v, %v)", r, err)
	}
}

func TestCompleteConsistentReleaseAndCorruptionDetection(t *testing.T) {
	f := newPipelineFixture(t)
	p := f.packages(t)
	receipt, err := CollectRelease(p.opts)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Schema != 2 || !reflect.DeepEqual(receipt.Targets, RequiredTargets) || !reflect.DeepEqual(receipt.Checks, RequiredChecks) || receipt.Head != f.head {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}
	verified, err := VerifyRelease(VerifyOptions{Cwd: f.repo, Directory: p.opts.Directory})
	if err != nil || verified.Head != f.head {
		t.Fatalf("VerifyRelease = (%+v, %v)", verified, err)
	}
	_ = os.WriteFile(filepath.Join(p.opts.Directory, p.windows.Artifacts[0].Filename), []byte("changed release installer"), 0o644)
	_, err = VerifyRelease(VerifyOptions{Cwd: f.repo, Directory: p.opts.Directory})
	assertErrContains(t, err, "Changed release artifact")
}

func TestAndroidVersionCodeOverflowAndExtraFiles(t *testing.T) {
	f := newPipelineFixture(t)
	_, err := ExportCandidate(ExportOptions{Cwd: f.repo, Directory: filepath.Join(f.root, "overflow"), RunID: "123", NowMillis: 2147483648000})
	assertErrContains(t, err, "signed integer")

	p := f.packages(t)
	if _, err := CollectRelease(p.opts); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(p.opts.Directory, "unexpected-secret.txt"), []byte("fixture only"), 0o644)
	_, err = VerifyRelease(VerifyOptions{Cwd: f.repo, Directory: p.opts.Directory})
	assertErrContains(t, err, "")
}

func TestWorkflowEntryAndPublicationInvariants(t *testing.T) {
	root, err := executil.FindRepoRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"baidu-build.yml", "baidu-sync.yml"} {
		data, err := os.ReadFile(filepath.Join(root, ".github", "workflows", file))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "uses: ./.github/workflows/baidu-apps.yml") {
			t.Fatalf("%s must use reusable baidu-apps.yml", file)
		}
	}
	raw, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "baidu-apps.yml"))
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(raw)
	if !strings.Contains(workflow, "needs: [prepare, core, android, windows]") {
		t.Fatal("publish must depend on prepare, core, android, windows")
	}
	pubIdx := strings.Index(workflow, "\n  publish:")
	if pubIdx < 0 {
		t.Fatal("missing publish job")
	}
	publication := workflow[pubIdx:]
	if strings.Contains(publication, "if: always()") {
		t.Fatal("publish must never use if: always()")
	}
	retainIdx := strings.Index(workflow, "Retain the complete verified app release artifact")
	syncPubIdx := strings.Index(workflow, "baiductl sync --publish")
	if retainIdx < 0 || syncPubIdx < 0 || retainIdx >= syncPubIdx {
		t.Fatalf("retain artifact (%d) must precede branch publish (%d)", retainIdx, syncPubIdx)
	}
	if !strings.Contains(publication, "baiductl pipeline collect") {
		t.Fatal("publish must run baiductl pipeline collect")
	}
	if !strings.Contains(publication, `test "$remote_head" = "$EXPECTED_HEAD"`) {
		t.Fatal("publish must check remote_head == EXPECTED_HEAD")
	}
	if strings.Count(workflow, "github.event_name != 'pull_request'") < 3 {
		t.Fatal("expected >= 3 pull_request guards in baidu-apps.yml")
	}
}
