package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iurni/sing-box/tools/internal/executil"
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

func setGitIdentity(t *testing.T, cwd string) {
	t.Helper()
	gitMust(t, cwd, "config", "user.name", "Baidu sync fixture")
	gitMust(t, cwd, "config", "user.email", "fixture@example.invalid")
	gitMust(t, cwd, "config", "commit.gpgsign", "false")
	gitMust(t, cwd, "config", "core.autocrlf", "false")
}

func writeFileMust(t *testing.T, cwd, rel, text string) {
	t.Helper()
	p := filepath.Join(cwd, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

type syncFixture struct {
	root     string
	upstream string
	custom   string
	remote   string
	base     string
}

func newFixture(t *testing.T) *syncFixture {
	t.Helper()
	root := t.TempDir()
	upstream := filepath.Join(root, "upstream")
	custom := filepath.Join(root, "custom")
	remote := filepath.Join(root, "remote.git")
	if err := os.MkdirAll(upstream, 0o755); err != nil {
		t.Fatal(err)
	}
	gitMust(t, upstream, "init", "-b", "stable")
	setGitIdentity(t, upstream)
	writeFileMust(t, upstream, "upstream.txt", "release zero\n")
	gitMust(t, upstream, "add", ".")
	gitMust(t, upstream, "commit", "-m", "Initial upstream")
	gitMust(t, upstream, "tag", "v1.0.0")
	gitMust(t, root, "clone", upstream, custom)
	setGitIdentity(t, custom)
	gitMust(t, custom, "switch", "-c", "custom")
	writeFileMust(t, custom, VersionFile, "v1.0.0\n")
	writeFileMust(t, custom, "baidu.txt", "custom protocol\n")
	gitMust(t, custom, "add", ".")
	gitMust(t, custom, "commit", "-m", "Custom protocol")
	if err := RecordBaseline(BaselineOptions{Cwd: custom, Upstream: upstream}); err != nil {
		t.Fatal(err)
	}
	gitMust(t, custom, "add", BaselineFile)
	gitMust(t, custom, "commit", "-m", "Review stable baseline")
	gitMust(t, root, "init", "--bare", remote)
	gitMust(t, custom, "remote", "set-url", "origin", remote)
	gitMust(t, custom, "push", "-u", "origin", "custom")
	return &syncFixture{
		root: root, upstream: upstream, custom: custom, remote: remote,
		base: gitMust(t, custom, "rev-parse", "HEAD"),
	}
}

func (f *syncFixture) nextRelease(t *testing.T, conflict bool, tag string) {
	t.Helper()
	if tag == "" {
		tag = "v1.0.1"
	}
	if conflict {
		writeFileMust(t, f.custom, "upstream.txt", "custom side\n")
		gitMust(t, f.custom, "add", ".")
		gitMust(t, f.custom, "commit", "-m", "Custom edit")
		if err := RecordBaseline(BaselineOptions{Cwd: f.custom, Upstream: f.upstream}); err != nil {
			t.Fatal(err)
		}
		gitMust(t, f.custom, "add", BaselineFile)
		gitMust(t, f.custom, "commit", "-m", "Review custom edit")
		gitMust(t, f.custom, "push", "origin", "custom")
		f.base = gitMust(t, f.custom, "rev-parse", "HEAD")
	}
	writeFileMust(t, f.upstream, "upstream.txt", "next stable\n")
	gitMust(t, f.upstream, "add", ".")
	gitMust(t, f.upstream, "commit", "-m", "Next upstream")
	gitMust(t, f.upstream, "tag", tag)
}

func (f *syncFixture) remoteHead(t *testing.T) string {
	t.Helper()
	return strings.Fields(gitMust(t, f.custom, "ls-remote", "origin", "refs/heads/custom"))[0]
}

func (f *syncFixture) writeReceipt(t *testing.T, state *SyncState, mutate func(*ValidationReceipt)) {
	t.Helper()
	gitDir := gitMust(t, f.custom, "rev-parse", "--absolute-git-dir")
	r := ValidationReceipt{
		Schema:      2,
		Success:     true,
		Head:        state.MergeCommit,
		Tree:        gitMust(t, f.custom, "rev-parse", "HEAD^{tree}"),
		UpstreamTag: state.Tag,
		Targets:     []string{"linux/amd64", "windows/amd64", "android/arm64", "windows/amd64-gui", "android/arm64-v8a"},
		Checks:      []string{"sync-fixtures", "pipeline-fixtures", "root-go-tests", "baidu-race-tests", "config-smoke", "e2e-loopback", "windows-client-signed", "android-client-signed"},
	}
	if mutate != nil {
		mutate(&r)
	}
	if err := executil.WriteJSON(filepath.Join(gitDir, "baidu-validation.json"), r, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertErrContains(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", substr)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Fatalf("error %q does not contain %q", err.Error(), substr)
	}
}

func TestLatestStableAndCompareTags(t *testing.T) {
	tag, err := LatestStableTag([]ReleaseMeta{
		{TagName: "v1.9.9"},
		{TagName: "v1.10.2"},
		{TagName: "v2.0.0-alpha.1", Prerelease: true},
		{TagName: "v3.0.0", Draft: true},
		{TagName: "v2.0.0", Prerelease: true},
		{TagName: "nightly"},
	})
	if err != nil || tag != "v1.10.2" {
		t.Fatalf("LatestStableTag = (%q, %v), want v1.10.2", tag, err)
	}
	if cmp, err := CompareTags("v1.10.0", "v1.9.99"); err != nil || cmp <= 0 {
		t.Fatalf("CompareTags(v1.10.0, v1.9.99) = (%d, %v), want > 0", cmp, err)
	}
	_, err = LatestStableTag([]ReleaseMeta{{TagName: "nightly"}})
	assertErrContains(t, err, "no stable")
	_, err = CompareTags("v1.2.3-beta.1", "v1.2.3")
	assertErrContains(t, err, "stable release")
}

func TestParseReleasePages(t *testing.T) {
	out := "[{\"tag_name\":\"v1.9.9\",\"draft\":false,\"prerelease\":false}]\r\n" +
		"[{\"tag_name\":\"v1.10.2\",\"draft\":false,\"prerelease\":false},{\"tag_name\":\"v2.0.0-alpha.1\",\"draft\":false,\"prerelease\":true}]\n"
	releases, err := ParseReleasePages(out)
	if err != nil || len(releases) != 3 {
		t.Fatalf("ParseReleasePages = (%d, %v), want 3", len(releases), err)
	}
	tag, err := LatestStableTag(releases)
	if err != nil || tag != "v1.10.2" {
		t.Fatalf("LatestStableTag = (%q, %v), want v1.10.2", tag, err)
	}
	_, err = ParseReleasePages(`{"assets":[]}`)
	assertErrContains(t, err, "page array")
}

func TestAlreadyCurrentReleaseNoop(t *testing.T) {
	f := newFixture(t)
	res, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.0"})
	if err != nil || res.Changed {
		t.Fatalf("Prepare = (%+v, %v), want changed=false", res, err)
	}
	if got := gitMust(t, f.custom, "rev-parse", "HEAD"); got != f.base {
		t.Fatalf("HEAD changed: %s != %s", got, f.base)
	}
	if got := f.remoteHead(t); got != f.base {
		t.Fatalf("remote changed: %s != %s", got, f.base)
	}
}

func TestDryRunLeavesCheckoutUntouched(t *testing.T) {
	f := newFixture(t)
	f.nextRelease(t, false, "v1.0.1")
	res, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1", DryRun: true})
	if err != nil || !res.Changed {
		t.Fatalf("Prepare dry-run = (%+v, %v), want changed=true", res, err)
	}
	if got := gitMust(t, f.custom, "branch", "--show-current"); got != "custom" {
		t.Fatalf("branch = %q, want custom", got)
	}
	if got := gitMust(t, f.custom, "rev-parse", "HEAD"); got != f.base {
		t.Fatalf("HEAD changed")
	}
	if raw, _ := os.ReadFile(filepath.Join(f.custom, VersionFile)); string(raw) != "v1.0.0\n" {
		t.Fatalf("version file changed: %q", string(raw))
	}
	if got := gitMust(t, f.custom, "status", "--porcelain"); got != "" {
		t.Fatalf("dirty status: %q", got)
	}
	if got := f.remoteHead(t); got != f.base {
		t.Fatalf("remote changed")
	}
}

func TestPreparePreservesCustomAndRemote(t *testing.T) {
	f := newFixture(t)
	f.nextRelease(t, false, "v1.0.1")
	res, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1"})
	if err != nil || !res.Changed || res.State == nil {
		t.Fatalf("Prepare = (%+v, %v)", res, err)
	}
	if got := gitMust(t, f.custom, "branch", "--show-current"); got != res.State.Candidate {
		t.Fatalf("branch = %q, want %q", got, res.State.Candidate)
	}
	if got := gitMust(t, f.custom, "rev-parse", "custom"); got != f.base {
		t.Fatalf("custom branch moved")
	}
	if got := f.remoteHead(t); got != f.base {
		t.Fatalf("remote moved")
	}
	if raw, _ := os.ReadFile(filepath.Join(f.custom, "baidu.txt")); string(raw) != "custom protocol\n" {
		t.Fatalf("baidu.txt = %q", string(raw))
	}
	if raw, _ := os.ReadFile(filepath.Join(f.custom, "upstream.txt")); string(raw) != "next stable\n" {
		t.Fatalf("upstream.txt = %q", string(raw))
	}
	if raw, _ := os.ReadFile(filepath.Join(f.custom, VersionFile)); string(raw) != "v1.0.1\n" {
		t.Fatalf("version = %q", string(raw))
	}
	if got := gitMust(t, f.custom, "status", "--porcelain"); got != "" {
		t.Fatalf("dirty status: %q", got)
	}
	if got := gitMust(t, f.custom, "show", res.State.MergeCommit+":"+VersionFile); got != "v1.0.1" {
		t.Fatalf("committed version = %q", got)
	}
}

func TestMergeConflictsAbortAndRestore(t *testing.T) {
	f := newFixture(t)
	f.nextRelease(t, true, "v1.0.1")
	_, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1"})
	assertErrContains(t, err, "conflicts")
	if got := gitMust(t, f.custom, "branch", "--show-current"); got != "custom" {
		t.Fatalf("branch = %q, want custom", got)
	}
	if got := gitMust(t, f.custom, "rev-parse", "HEAD"); got != f.base {
		t.Fatalf("HEAD changed")
	}
	if got := gitMust(t, f.custom, "status", "--porcelain"); got != "" {
		t.Fatalf("dirty status: %q", got)
	}
	if got := f.remoteHead(t); got != f.base {
		t.Fatalf("remote changed")
	}
}

func TestParallelUpstreamMinorBranchMergesSharedHistory(t *testing.T) {
	f := newFixture(t)
	writeFileMust(t, f.upstream, "old-patch.txt", "patch release\n")
	gitMust(t, f.upstream, "add", ".")
	gitMust(t, f.upstream, "commit", "-m", "Old stable patch")
	gitMust(t, f.upstream, "tag", "v1.0.1")
	gitMust(t, f.custom, "fetch", "--no-tags", f.upstream, "refs/tags/v1.0.1")
	gitMust(t, f.custom, "merge", "--no-ff", "--no-edit", "FETCH_HEAD")
	writeFileMust(t, f.custom, VersionFile, "v1.0.1\n")
	gitMust(t, f.custom, "add", VersionFile)
	gitMust(t, f.custom, "commit", "-m", "Track old stable patch")
	if err := RecordBaseline(BaselineOptions{Cwd: f.custom, Upstream: f.upstream}); err != nil {
		t.Fatal(err)
	}
	gitMust(t, f.custom, "add", BaselineFile)
	gitMust(t, f.custom, "commit", "-m", "Review stable patch")
	gitMust(t, f.custom, "push", "origin", "custom")
	f.base = gitMust(t, f.custom, "rev-parse", "HEAD")

	gitMust(t, f.upstream, "switch", "-c", "next-minor", "v1.0.0")
	writeFileMust(t, f.upstream, "new-minor.txt", "next minor\n")
	gitMust(t, f.upstream, "add", ".")
	gitMust(t, f.upstream, "commit", "-m", "New minor")
	gitMust(t, f.upstream, "tag", "v1.1.0")

	res, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.1.0"})
	if err != nil || res.Previous != "v1.0.1" || res.Tag != "v1.1.0" {
		t.Fatalf("Prepare = (%+v, %v)", res, err)
	}
	if raw, _ := os.ReadFile(filepath.Join(f.custom, "new-minor.txt")); string(raw) != "next minor\n" {
		t.Fatalf("new-minor.txt = %q", string(raw))
	}
	if raw, _ := os.ReadFile(filepath.Join(f.custom, "baidu.txt")); string(raw) != "custom protocol\n" {
		t.Fatalf("baidu.txt = %q", string(raw))
	}
	if got := f.remoteHead(t); got != f.base {
		t.Fatalf("remote changed")
	}
}

func TestPublishValidationGates(t *testing.T) {
	// Missing or failed validation
	t.Run("failed_or_skipped", func(t *testing.T) {
		f := newFixture(t)
		f.nextRelease(t, false, "v1.0.1")
		res, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		assertErrContains(t, Publish(PublishOptions{Cwd: f.custom}), "successful validation receipt")
		f.writeReceipt(t, res.State, func(r *ValidationReceipt) { r.Success = false })
		assertErrContains(t, Publish(PublishOptions{Cwd: f.custom}), "Invalid sync state")
		if f.remoteHead(t) != f.base {
			t.Fatal("remote changed")
		}
	})

	// Incomplete matrix
	t.Run("incomplete_matrix", func(t *testing.T) {
		f := newFixture(t)
		f.nextRelease(t, false, "v1.0.1")
		res, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		f.writeReceipt(t, res.State, func(r *ValidationReceipt) { r.Targets = []string{"windows/amd64"} })
		assertErrContains(t, Publish(PublishOptions{Cwd: f.custom}), "every required check")
		if f.remoteHead(t) != f.base {
			t.Fatal("remote changed")
		}
	})

	// Unstaged edit after validation
	t.Run("unstaged_edit", func(t *testing.T) {
		f := newFixture(t)
		f.nextRelease(t, false, "v1.0.1")
		res, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		f.writeReceipt(t, res.State, nil)
		writeFileMust(t, f.custom, "baidu.txt", "changed after test\n")
		assertErrContains(t, Publish(PublishOptions{Cwd: f.custom}), "must remain clean")
		if f.remoteHead(t) != f.base {
			t.Fatal("remote changed")
		}
	})

	// Staged edit after validation
	t.Run("staged_edit", func(t *testing.T) {
		f := newFixture(t)
		f.nextRelease(t, false, "v1.0.1")
		res, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		f.writeReceipt(t, res.State, nil)
		writeFileMust(t, f.custom, "baidu.txt", "changed after test\n")
		gitMust(t, f.custom, "add", "baidu.txt")
		assertErrContains(t, Publish(PublishOptions{Cwd: f.custom}), "must remain clean")
		if f.remoteHead(t) != f.base {
			t.Fatal("remote changed")
		}
	})

	// Concurrent human push
	t.Run("concurrent_human_push", func(t *testing.T) {
		f := newFixture(t)
		f.nextRelease(t, false, "v1.0.1")
		res, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		f.writeReceipt(t, res.State, nil)
		human := filepath.Join(f.root, "human")
		gitMust(t, f.root, "clone", "-b", "custom", f.remote, human)
		setGitIdentity(t, human)
		writeFileMust(t, human, "human.txt", "preserve this\n")
		gitMust(t, human, "add", ".")
		gitMust(t, human, "commit", "-m", "Human changes")
		gitMust(t, human, "push", "origin", "custom")
		humanHead := f.remoteHead(t)
		assertErrContains(t, Publish(PublishOptions{Cwd: f.custom}), "advanced while checks ran")
		if f.remoteHead(t) != humanHead {
			t.Fatal("human push overwritten")
		}
	})

	// Old schema 1 / core-only receipt
	t.Run("core_only_receipt", func(t *testing.T) {
		f := newFixture(t)
		f.nextRelease(t, false, "v1.0.1")
		res, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		f.writeReceipt(t, res.State, func(r *ValidationReceipt) { r.Schema = 1 })
		assertErrContains(t, Publish(PublishOptions{Cwd: f.custom}), "Invalid sync state")
		f.writeReceipt(t, res.State, func(r *ValidationReceipt) { r.Targets = []string{"linux/amd64", "windows/amd64", "android/arm64"} })
		assertErrContains(t, Publish(PublishOptions{Cwd: f.custom}), "every required check")
		f.writeReceipt(t, res.State, func(r *ValidationReceipt) {
			r.Checks = []string{"sync-fixtures", "root-go-tests", "baidu-race-tests", "config-smoke", "e2e-loopback"}
		})
		assertErrContains(t, Publish(PublishOptions{Cwd: f.custom}), "every required check")
	})

	// Complete matching validation publishes cleanly
	t.Run("complete_publish", func(t *testing.T) {
		f := newFixture(t)
		f.nextRelease(t, false, "v1.0.1")
		res, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		f.writeReceipt(t, res.State, nil)
		if err := Publish(PublishOptions{Cwd: f.custom}); err != nil {
			t.Fatal(err)
		}
		published := f.remoteHead(t)
		if published != res.State.MergeCommit || published == f.base {
			t.Fatalf("published = %s, want %s (base %s)", published, res.State.MergeCommit, f.base)
		}
		gitMust(t, f.custom, "merge-base", "--is-ancestor", f.base, published)
		if got := gitMust(t, f.custom, "show", published+":baidu.txt"); got != "custom protocol" {
			t.Fatalf("published baidu.txt = %q", got)
		}
		if got := gitMust(t, f.custom, "show", published+":"+VersionFile); got != "v1.0.1" {
			t.Fatalf("published version = %q", got)
		}
	})
}

func TestDirtyOrWrongBranchStopsPrepare(t *testing.T) {
	f := newFixture(t)
	f.nextRelease(t, false, "v1.0.1")
	writeFileMust(t, f.custom, "baidu.txt", "unsaved work\n")
	_, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1"})
	assertErrContains(t, err, "dirty")
	gitMust(t, f.custom, "restore", "baidu.txt")
	gitMust(t, f.custom, "switch", "stable")
	_, err = Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1"})
	assertErrContains(t, err, "custom branch")
}

func TestBaselineDriftAndRevertedTestingMerge(t *testing.T) {
	t.Run("unreviewed_drift", func(t *testing.T) {
		f := newFixture(t)
		writeFileMust(t, f.custom, "upstream.txt", "unreleased testing change\n")
		gitMust(t, f.custom, "add", ".")
		gitMust(t, f.custom, "commit", "-m", "Accidentally merge testing")
		_, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.0"})
		assertErrContains(t, err, "baseline mismatch")
	})

	t.Run("check_baseline", func(t *testing.T) {
		f := newFixture(t)
		tag, _, err := CheckBaseline(BaselineOptions{Cwd: f.custom, Upstream: f.upstream})
		if err != nil || tag != "v1.0.0" {
			t.Fatalf("CheckBaseline = (%q, %v)", tag, err)
		}
		writeFileMust(t, f.custom, "baidu.txt", "intentional custom change\n")
		gitMust(t, f.custom, "add", ".")
		gitMust(t, f.custom, "commit", "-m", "Custom edit")
		_, _, err = CheckBaseline(BaselineOptions{Cwd: f.custom, Upstream: f.upstream})
		assertErrContains(t, err, "baseline mismatch")
		if err := RecordBaseline(BaselineOptions{Cwd: f.custom, Upstream: f.upstream}); err != nil {
			t.Fatal(err)
		}
		gitMust(t, f.custom, "add", BaselineFile)
		gitMust(t, f.custom, "commit", "-m", "Review custom baseline")
		tag, _, err = CheckBaseline(BaselineOptions{Cwd: f.custom, Upstream: f.upstream})
		if err != nil || tag != "v1.0.0" {
			t.Fatalf("CheckBaseline after record = (%q, %v)", tag, err)
		}
	})

	t.Run("reverted_testing_merge", func(t *testing.T) {
		f := newFixture(t)
		f.nextRelease(t, false, "v1.0.1")
		gitMust(t, f.custom, "fetch", f.upstream, "refs/tags/v1.0.1")
		gitMust(t, f.custom, "merge", "--no-ff", "--no-edit", "FETCH_HEAD")
		merge := gitMust(t, f.custom, "rev-parse", "HEAD")
		gitMust(t, f.custom, "revert", "--no-edit", "-m", "1", merge)
		if err := RecordBaseline(BaselineOptions{Cwd: f.custom, Upstream: f.upstream}); err != nil {
			t.Fatal(err)
		}
		if got := gitMust(t, f.custom, "status", "--porcelain"); got != "" {
			t.Fatalf("expected unchanged baseline after revert, got %q", got)
		}
		_, err := Prepare(PrepareOptions{Cwd: f.custom, Upstream: f.upstream, Tag: "v1.0.1"})
		assertErrContains(t, err, "differs from the independently calculated stable tree")
		if got := gitMust(t, f.custom, "branch", "--show-current"); got != "custom" {
			t.Fatalf("branch = %q, want custom", got)
		}
	})
}

func TestFetchReleaseMetadataRetriesAndStops(t *testing.T) {
	// Paginated happy path
	calls := 0
	releases, err := FetchReleaseMetadata(FetchOptions{
		Run: func(program string, args []string) executil.RunResult {
			calls++
			if program != "gh" {
				t.Fatalf("program = %q, want gh", program)
			}
			joined := strings.Join(args, " ")
			if !strings.Contains(joined, "--paginate") || !strings.Contains(joined, "hasNextPage endCursor") {
				t.Fatalf("unexpected gh args: %v", args)
			}
			return executil.RunResult{
				Stdout: "[{\"tag_name\":\"v1.9.9\",\"draft\":false,\"prerelease\":false}]\n" +
					"[{\"tag_name\":\"v1.10.2\",\"draft\":false,\"prerelease\":false},{\"tag_name\":\"v9.0.0\",\"draft\":false,\"prerelease\":true}]\n",
			}
		},
	})
	if err != nil || calls != 1 {
		t.Fatalf("FetchReleaseMetadata = (%d calls, %v)", calls, err)
	}
	if tag, err := LatestStableTag(releases); err != nil || tag != "v1.10.2" {
		t.Fatalf("LatestStableTag = (%q, %v)", tag, err)
	}

	// Transient retry discards partial pages
	calls = 0
	var waits []time.Duration
	releases, err = FetchReleaseMetadata(FetchOptions{
		Run: func(string, []string) executil.RunResult {
			calls++
			if calls == 1 {
				return executil.RunResult{ExitCode: 1, Stdout: "[{\"tag_name\":\"v99.0.0\"}]\n", Stderr: "HTTP 504: Gateway Timeout"}
			}
			return executil.RunResult{Stdout: "[{\"tag_name\":\"v1.2.3\",\"draft\":false,\"prerelease\":false}]\n"}
		},
		Wait: func(d time.Duration) { waits = append(waits, d) },
	})
	if err != nil || calls != 2 || len(waits) != 1 || waits[0] != time.Second {
		t.Fatalf("transient retry = (calls=%d, waits=%v, err=%v)", calls, waits, err)
	}
	if tag, err := LatestStableTag(releases); err != nil || tag != "v1.2.3" {
		t.Fatalf("LatestStableTag = (%q, %v)", tag, err)
	}

	// Permanent error stops immediately
	calls = 0
	_, err = FetchReleaseMetadata(FetchOptions{
		Run: func(string, []string) executil.RunResult {
			calls++
			return executil.RunResult{ExitCode: 1, Stderr: "HTTP 401: Unauthorized"}
		},
		Wait: func(time.Duration) { t.Fatal("must not retry permanent error") },
	})
	assertErrContains(t, err, "401")
	if calls != 1 {
		t.Fatalf("permanent error calls = %d, want 1", calls)
	}

	// Bounded transient failures
	calls = 0
	waits = nil
	_, err = FetchReleaseMetadata(FetchOptions{
		Run: func(string, []string) executil.RunResult {
			calls++
			return executil.RunResult{ExitCode: 1, Stderr: "HTTP 503: Service Unavailable"}
		},
		Wait: func(d time.Duration) { waits = append(waits, d) },
	})
	assertErrContains(t, err, "503")
	if calls != 3 || len(waits) != 2 || waits[0] != time.Second || waits[1] != 2*time.Second {
		t.Fatalf("bounded retries = (calls=%d, waits=%v)", calls, waits)
	}
}

func TestRejectWorkflowChangesStopsPrepareEarly(t *testing.T) {
	t.Run("modified_workflow", func(t *testing.T) {
		f := newFixture(t)
		writeFileMust(t, f.upstream, ".github/workflows/build.yml", "name: build\n")
		gitMust(t, f.upstream, "add", ".")
		gitMust(t, f.upstream, "commit", "-m", "Modify upstream workflow")
		gitMust(t, f.upstream, "tag", "v1.0.1")

		for _, dryRun := range []bool{false, true} {
			_, err := Prepare(PrepareOptions{
				Cwd:                   f.custom,
				Upstream:              f.upstream,
				Tag:                   "v1.0.1",
				DryRun:                dryRun,
				RejectWorkflowChanges: true,
			})
			assertErrContains(t, err, ".github/workflows/build.yml")
			assertErrContains(t, err, "BAIDU_SYNC_TOKEN")
			if got := gitMust(t, f.custom, "branch", "--show-current"); got != "custom" {
				t.Fatalf("dryRun=%v branch = %q, want custom", dryRun, got)
			}
			if got := gitMust(t, f.custom, "rev-parse", "HEAD"); got != f.base {
				t.Fatalf("dryRun=%v HEAD changed", dryRun)
			}
			if got := gitMust(t, f.custom, "status", "--porcelain"); got != "" {
				t.Fatalf("dryRun=%v dirty status: %q", dryRun, got)
			}
			if got := gitMust(t, f.custom, "branch", "--list", "custom-sync/*"); got != "" {
				t.Fatalf("dryRun=%v candidate branch created: %q", dryRun, got)
			}
		}

		res, err := Prepare(PrepareOptions{
			Cwd:                   f.custom,
			Upstream:              f.upstream,
			Tag:                   "v1.0.1",
			RejectWorkflowChanges: false,
		})
		if err != nil || !res.Changed {
			t.Fatalf("Prepare without RejectWorkflowChanges = (%+v, %v), want changed=true", res, err)
		}
	})

	t.Run("reverted_workflow_commit_still_caught", func(t *testing.T) {
		f := newFixture(t)
		writeFileMust(t, f.upstream, ".github/workflows/build.yml", "name: temp\n")
		gitMust(t, f.upstream, "add", ".")
		gitMust(t, f.upstream, "commit", "-m", "Add workflow temporarily")
		gitMust(t, f.upstream, "rm", ".github/workflows/build.yml")
		gitMust(t, f.upstream, "commit", "-m", "Revert temporary workflow")
		gitMust(t, f.upstream, "tag", "v1.0.1")

		_, err := Prepare(PrepareOptions{
			Cwd:                   f.custom,
			Upstream:              f.upstream,
			Tag:                   "v1.0.1",
			RejectWorkflowChanges: true,
		})
		assertErrContains(t, err, ".github/workflows/build.yml")
		if got := gitMust(t, f.custom, "branch", "--show-current"); got != "custom" {
			t.Fatalf("branch = %q, want custom", got)
		}
		if got := gitMust(t, f.custom, "rev-parse", "HEAD"); got != f.base {
			t.Fatalf("HEAD changed")
		}
	})
}
