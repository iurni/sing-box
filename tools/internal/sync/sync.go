package sync

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iurni/sing-box/tools/internal/executil"
)

const (
	VersionFile        = ".github/baidu-upstream-version"
	BaselineFile       = ".github/baidu-stable-baseline.json"
	OfficialRepository = "SagerNet/sing-box"
	OfficialURL        = "https://github.com/SagerNet/sing-box.git"
	TargetBranch       = "custom"

	ReleaseQuery = `query($endCursor: String) {
  repository(owner: "SagerNet", name: "sing-box") {
    releases(first: 100, after: $endCursor) {
      nodes { tagName isDraft isPrerelease }
      pageInfo { hasNextPage endCursor }
    }
  }
}`
	ReleaseJQ = `[.data.repository.releases.nodes[] | {tag_name:.tagName,draft:.isDraft,prerelease:.isPrerelease}]`
)

var (
	stableTagPattern        = regexp.MustCompile(`^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$`)
	simpleStablePattern     = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	gitObjectHashPattern    = regexp.MustCompile(`^[0-9a-f]{40,64}$`)
	transientReleasePattern = regexp.MustCompile(`(?i)\bHTTP (?:429|5\d\d)\b|\b(?:ETIMEDOUT|ECONNRESET|ECONNREFUSED|EAI_AGAIN|ENETUNREACH|EHOSTUNREACH)\b|\b(?:connection reset|connection timed out|timeout awaiting|TLS handshake timeout|unexpected EOF)\b`)
)

// ReleaseMeta holds minimal GitHub release metadata needed to select a version.
type ReleaseMeta struct {
	TagName    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

// Baseline records the reviewed tree digest against an official stable release.
type Baseline struct {
	Schema         int    `json:"schema"`
	Tag            string `json:"tag"`
	UpstreamCommit string `json:"upstreamCommit"`
	Fingerprint    string `json:"fingerprint"`
}

// SyncState is persisted inside the local git dir between prepare and publish.
type SyncState struct {
	Schema        int    `json:"schema"`
	Branch        string `json:"branch"`
	Candidate     string `json:"candidate"`
	Base          string `json:"base"`
	Previous      string `json:"previous"`
	Tag           string `json:"tag"`
	ReleaseCommit string `json:"releaseCommit"`
	MergeCommit   string `json:"mergeCommit"`
}

// ValidationReceipt is the schema-2 approval written by pipeline collect.
type ValidationReceipt struct {
	Schema      int      `json:"schema"`
	Success     bool     `json:"success"`
	Head        string   `json:"head"`
	Tree        string   `json:"tree"`
	UpstreamTag string   `json:"upstreamTag"`
	Targets     []string `json:"targets"`
	Checks      []string `json:"checks"`
}

// StableParts validates and extracts major/minor/patch integers from vX.Y.Z.
func StableParts(tag string) ([3]int, error) {
	m := stableTagPattern.FindStringSubmatch(tag)
	if m == nil {
		return [3]int{}, fmt.Errorf("Not an exact stable release tag: %s", tag)
	}
	var out [3]int
	for i := range 3 {
		v, err := strconv.Atoi(m[i+1])
		if err != nil {
			return [3]int{}, fmt.Errorf("Not an exact stable release tag: %s", tag)
		}
		out[i] = v
	}
	return out, nil
}

// CompareTags compares two stable release tags numerically.
func CompareTags(left, right string) (int, error) {
	a, err := StableParts(left)
	if err != nil {
		return 0, err
	}
	b, err := StableParts(right)
	if err != nil {
		return 0, err
	}
	for i := range 3 {
		if a[i] < b[i] {
			return -1, nil
		}
		if a[i] > b[i] {
			return 1, nil
		}
	}
	return 0, nil
}

// LatestStableTag picks the highest published non-draft non-prerelease vX.Y.Z tag.
func LatestStableTag(releases []ReleaseMeta) (string, error) {
	var tags []string
	for _, r := range releases {
		if !r.Draft && !r.Prerelease && simpleStablePattern.MatchString(r.TagName) {
			if _, err := StableParts(r.TagName); err == nil {
				tags = append(tags, r.TagName)
			}
		}
	}
	if len(tags) == 0 {
		return "", errors.New("Official GitHub releases contain no stable vX.Y.Z release.")
	}
	sort.Slice(tags, func(i, j int) bool {
		cmp, _ := CompareTags(tags[i], tags[j])
		return cmp < 0
	})
	return tags[len(tags)-1], nil
}

// ParseReleasePages parses compact JSON-array lines emitted by gh --paginate --jq.
func ParseReleasePages(jsonLines string) ([]ReleaseMeta, error) {
	trimmed := strings.TrimSpace(jsonLines)
	if trimmed == "" {
		return nil, nil
	}
	var all []ReleaseMeta
	for _, line := range strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n") {
		if line == "" {
			continue
		}
		var page []ReleaseMeta
		if err := json.Unmarshal([]byte(line), &page); err != nil {
			return nil, errors.New("Expected a compact release metadata page array.")
		}
		all = append(all, page...)
	}
	return all, nil
}

// FetchOptions configures FetchReleaseMetadata (allowing deterministic unit tests).
type FetchOptions struct {
	Cwd  string
	Run  func(program string, args []string) executil.RunResult
	Wait func(d time.Duration)
}

func transientReleaseError(res executil.RunResult) bool {
	msg := res.Stderr + " " + res.Stdout
	if res.Err != nil {
		msg += " " + res.Err.Error()
	}
	return transientReleasePattern.MatchString(msg)
}

// FetchReleaseMetadata queries SagerNet/sing-box releases via paginated GraphQL with bounded retries.
func FetchReleaseMetadata(opts FetchOptions) ([]ReleaseMeta, error) {
	cwd := opts.Cwd
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	runFn := opts.Run
	if runFn == nil {
		runFn = func(program string, args []string) executil.RunResult {
			return executil.RunExec(cwd, program, args, nil, 60*time.Second)
		}
	}
	waitFn := opts.Wait
	if waitFn == nil {
		waitFn = time.Sleep
	}
	args := []string{"api", "graphql", "--paginate", "-f", "query=" + ReleaseQuery, "--jq", ReleaseJQ}
	for attempt := range 3 {
		res := runFn("gh", args)
		if res.Err == nil && res.ExitCode == 0 {
			return ParseReleasePages(res.Stdout)
		}
		if !transientReleaseError(res) || attempt == 2 {
			errMsg := res.Stderr
			if res.Err != nil {
				errMsg += res.Err.Error()
			}
			return nil, fmt.Errorf("GitHub release query failed (%d).\n%s", res.ExitCode, errMsg)
		}
		waitFn(time.Duration(1<<attempt) * time.Second)
	}
	return nil, errors.New("GitHub release query failed.")
}

func statePaths(cwd string) (statePath, receiptPath string, err error) {
	gitDir, err := executil.Git(cwd, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", "", err
	}
	return filepath.Join(gitDir, "baidu-sync-state.json"), filepath.Join(gitDir, "baidu-validation.json"), nil
}

func assertClean(cwd string) error {
	status, err := executil.Git(cwd, "status", "--porcelain")
	if err != nil {
		return err
	}
	if status != "" {
		return errors.New("Checkout is dirty; commit or stash changes before preparing a sync.")
	}
	return nil
}

func fetchRelease(cwd, upstream, tag string) (string, error) {
	if _, err := StableParts(tag); err != nil {
		return "", err
	}
	if err := executil.GitInherit(cwd, "fetch", "--no-tags", upstream, "refs/tags/"+tag); err != nil {
		return "", err
	}
	return executil.Git(cwd, "rev-parse", "FETCH_HEAD^{commit}")
}

// baselineDigest fingerprints every committed fork difference against the recorded
// stable tag, excluding the baseline file itself to avoid a self-referential digest.
func baselineDigest(cwd, upstreamCommit, tree string) (string, error) {
	if tree == "" {
		tree = "HEAD"
	}
	raw, err := executil.RunBytes(cwd, "git", []string{
		"diff", "--raw", "--no-abbrev", "--no-renames", "-z",
		upstreamCommit, tree, "--", ".", ":(exclude)" + BaselineFile,
	}, nil)
	if err != nil {
		return "", err
	}
	// Preserve exact parity with Node's string.trim() on git diff -z stdout
	// (whitespace trimmed at boundaries, NUL bytes retained).
	trimmed := bytes.TrimSpace(raw)
	return executil.SHA256Bytes(trimmed), nil
}

// BaselineOptions configures RecordBaseline / CheckBaseline.
type BaselineOptions struct {
	Cwd      string
	Upstream string
}

// RecordBaseline updates .github/baidu-stable-baseline.json for the current tree.
func RecordBaseline(opts BaselineOptions) error {
	cwd := opts.Cwd
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		return err
	}
	upstream := opts.Upstream
	if upstream == "" {
		upstream = OfficialURL
	}
	rawTag, err := os.ReadFile(filepath.Join(cwd, VersionFile))
	if err != nil {
		return err
	}
	tag := strings.TrimSpace(string(rawTag))
	commit, err := fetchRelease(cwd, upstream, tag)
	if err != nil {
		return err
	}
	fingerprint, err := baselineDigest(cwd, commit, "HEAD")
	if err != nil {
		return err
	}
	return executil.WriteJSON(filepath.Join(cwd, BaselineFile), Baseline{
		Schema:         1,
		Tag:            tag,
		UpstreamCommit: commit,
		Fingerprint:    fingerprint,
	}, 0o644)
}

func assertBaseline(cwd, tag, commit string) error {
	baselinePath := filepath.Join(cwd, BaselineFile)
	if _, err := os.Stat(baselinePath); err != nil {
		return errors.New("Stable baseline is missing; review the full upstream diff and record it before syncing.")
	}
	var baseline Baseline
	if err := executil.ReadJSON(baselinePath, &baseline); err != nil {
		return err
	}
	digest, err := baselineDigest(cwd, commit, "HEAD")
	if err != nil {
		return err
	}
	if baseline.Schema != 1 || baseline.Tag != tag || baseline.UpstreamCommit != commit || baseline.Fingerprint != digest {
		return errors.New("Stable baseline mismatch: fork changes or upstream tree changed; review the full diff, then run go -C tools run ./cmd/baiductl sync --record-baseline and commit the result.")
	}
	return nil
}

// CheckBaseline verifies the checkout is clean and matches the recorded stable baseline.
func CheckBaseline(opts BaselineOptions) (tag, commit string, err error) {
	cwd := opts.Cwd
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return "", "", err
		}
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return "", "", err
	}
	upstream := opts.Upstream
	if upstream == "" {
		upstream = OfficialURL
	}
	if err := assertClean(cwd); err != nil {
		return "", "", err
	}
	rawTag, err := os.ReadFile(filepath.Join(cwd, VersionFile))
	if err != nil {
		return "", "", err
	}
	tag = strings.TrimSpace(string(rawTag))
	commit, err = fetchRelease(cwd, upstream, tag)
	if err != nil {
		return "", "", err
	}
	if err := assertBaseline(cwd, tag, commit); err != nil {
		return "", "", err
	}
	return tag, commit, nil
}

// expectedStableMerge uses a synthetic commit rooted at previousCommit so merge-base
// cannot be skewed by reverted testing merges in real history.
func expectedStableMerge(cwd, base, previousCommit, releaseCommit string) (string, error) {
	tree, err := executil.Git(cwd, "rev-parse", base+"^{tree}")
	if err != nil {
		return "", err
	}
	synthetic, err := executil.Git(cwd, "-c", "commit.gpgsign=false", "commit-tree", tree,
		"-p", previousCommit, "-m", "Temporary stable merge validation")
	if err != nil {
		return "", err
	}
	result, err := executil.Git(cwd, "merge-tree", "--write-tree", "--no-messages", synthetic, releaseCommit)
	if err != nil || !gitObjectHashPattern.MatchString(result) {
		return "", errors.New("Stable merge has conflicts; review manually before syncing.")
	}
	return result, nil
}

func fetchReleaseTagMetadata(cwd, tag string) (ReleaseMeta, error) {
	args := []string{
		"api", fmt.Sprintf("repos/%s/releases/tags/%s", OfficialRepository, tag),
		"--jq", "{tag_name,draft,prerelease}",
	}
	for attempt := range 3 {
		res := executil.RunExec(cwd, "gh", args, nil, 60*time.Second)
		if res.Err == nil && res.ExitCode == 0 {
			var rel ReleaseMeta
			if err := json.Unmarshal([]byte(res.Stdout), &rel); err != nil {
				return ReleaseMeta{}, err
			}
			return rel, nil
		}
		if !transientReleaseError(res) || attempt == 2 {
			errMsg := res.Stderr
			if res.Err != nil {
				errMsg += res.Err.Error()
			}
			return ReleaseMeta{}, fmt.Errorf("GitHub release tag query failed (%d).\n%s", res.ExitCode, errMsg)
		}
		time.Sleep(time.Duration(1<<attempt) * time.Second)
	}
	return ReleaseMeta{}, errors.New("GitHub release tag query failed.")
}

// PrepareOptions configures Prepare.
type PrepareOptions struct {
	Cwd                   string
	Tag                   string
	Upstream              string
	DryRun                bool
	RejectWorkflowChanges bool
}

// PrepareResult summarizes Prepare's outcome.
type PrepareResult struct {
	Changed       bool
	Tag           string
	Previous      string
	Base          string
	ReleaseCommit string
	State         *SyncState
}

// Prepare creates a local candidate merge branch for the latest official stable release without pushing.
func Prepare(opts PrepareOptions) (PrepareResult, error) {
	cwd := opts.Cwd
	var err error
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return PrepareResult{}, err
		}
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return PrepareResult{}, err
	}
	upstream := opts.Upstream
	if upstream == "" {
		upstream = OfficialURL
	}
	if err := assertClean(cwd); err != nil {
		return PrepareResult{}, err
	}
	branch, err := executil.Git(cwd, "branch", "--show-current")
	if err != nil {
		return PrepareResult{}, err
	}
	if branch != TargetBranch {
		return PrepareResult{}, fmt.Errorf("Prepare must start on the %s branch.", TargetBranch)
	}
	statePath, receiptPath, err := statePaths(cwd)
	if err != nil {
		return PrepareResult{}, err
	}
	if _, err := os.Stat(statePath); err == nil {
		return PrepareResult{}, errors.New("A prepared candidate already exists; inspect it before starting another sync.")
	}
	rawPrev, err := os.ReadFile(filepath.Join(cwd, VersionFile))
	if err != nil {
		return PrepareResult{}, err
	}
	previous := strings.TrimSpace(string(rawPrev))
	if _, err := StableParts(previous); err != nil {
		return PrepareResult{}, err
	}
	tag := opts.Tag
	if tag != "" && upstream == OfficialURL {
		if _, err := StableParts(tag); err != nil {
			return PrepareResult{}, err
		}
		rel, err := fetchReleaseTagMetadata(cwd, tag)
		if err != nil {
			return PrepareResult{}, err
		}
		if rel.TagName != tag || rel.Draft || rel.Prerelease {
			return PrepareResult{}, errors.New("Requested tag is not a published official stable release.")
		}
	} else if tag == "" {
		releases, err := FetchReleaseMetadata(FetchOptions{Cwd: cwd})
		if err != nil {
			return PrepareResult{}, err
		}
		tag, err = LatestStableTag(releases)
		if err != nil {
			return PrepareResult{}, err
		}
	}
	if _, err := StableParts(tag); err != nil {
		return PrepareResult{}, err
	}
	base, err := executil.Git(cwd, "rev-parse", "HEAD")
	if err != nil {
		return PrepareResult{}, err
	}
	previousCommit, err := fetchRelease(cwd, upstream, previous)
	if err != nil {
		return PrepareResult{}, err
	}
	if err := assertBaseline(cwd, previous, previousCommit); err != nil {
		return PrepareResult{}, err
	}
	cmp, err := CompareTags(tag, previous)
	if err != nil {
		return PrepareResult{}, err
	}
	if cmp <= 0 {
		if err := executil.WriteGitHubOutput(map[string]any{"changed": false, "tag": tag, "previous": previous}, true); err != nil {
			return PrepareResult{}, err
		}
		return PrepareResult{Changed: false, Tag: tag, Previous: previous}, nil
	}
	if _, err := executil.Git(cwd, "merge-base", "--is-ancestor", previousCommit, base); err != nil {
		return PrepareResult{}, errors.New("Recorded upstream release is not an ancestor of the custom branch; stop and review the version marker.")
	}
	releaseCommit, err := fetchRelease(cwd, upstream, tag)
	if err != nil {
		return PrepareResult{}, err
	}
	if _, err := executil.Git(cwd, "merge-base", previousCommit, releaseCommit); err != nil {
		return PrepareResult{}, errors.New("New stable tag has no common history with the previous release; upstream history needs manual review.")
	}
	expectedTree, err := expectedStableMerge(cwd, base, previousCommit, releaseCommit)
	if err != nil {
		return PrepareResult{}, err
	}
	if opts.RejectWorkflowChanges {
		paths, err := touchedWorkflowPaths(cwd, base, releaseCommit, expectedTree)
		if err != nil {
			return PrepareResult{}, err
		}
		if len(paths) > 0 {
			return PrepareResult{}, fmt.Errorf(
				"Upstream release %s modifies GitHub workflow files (%s), which the default GITHUB_TOKEN cannot push; merge manually or configure BAIDU_SYNC_TOKEN with contents and workflows write permissions.",
				tag, strings.Join(paths, ", "),
			)
		}
	}
	if opts.DryRun {
		if err := executil.WriteGitHubOutput(map[string]any{
			"changed": true, "dry_run": true, "tag": tag, "previous": previous, "base": base, "upstream_commit": releaseCommit,
		}, true); err != nil {
			return PrepareResult{}, err
		}
		return PrepareResult{Changed: true, Tag: tag, Previous: previous, Base: base, ReleaseCommit: releaseCommit}, nil
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return PrepareResult{}, err
	}
	candidate := fmt.Sprintf("custom-sync/%s-%s", tag, hex.EncodeToString(suffix[:]))
	if err := executil.GitInherit(cwd, "switch", "-c", candidate); err != nil {
		return PrepareResult{}, err
	}
	rollback := func() {
		_, _ = executil.Git(cwd, "merge", "--abort")
		_, _ = executil.Git(cwd, "restore", "--source=HEAD", "--staged", "--worktree", "--", VersionFile, BaselineFile)
		_ = executil.GitInherit(cwd, "switch", branch)
		_, _ = executil.Git(cwd, "branch", "-D", candidate)
	}
	if err := executil.GitInherit(cwd, "merge", "--no-ff", "--no-edit", "-m", "Merge official sing-box "+tag, releaseCommit); err != nil {
		rollback()
		return PrepareResult{}, err
	}
	actualTree, err := executil.Git(cwd, "rev-parse", "HEAD^{tree}")
	if err != nil || actualTree != expectedTree {
		rollback()
		return PrepareResult{}, errors.New("Merge differs from the independently calculated stable tree; testing history may have hidden upstream changes.")
	}
	if err := os.WriteFile(filepath.Join(cwd, VersionFile), []byte(tag+"\n"), 0o644); err != nil {
		rollback()
		return PrepareResult{}, err
	}
	if _, err := executil.Git(cwd, "add", "--", VersionFile); err != nil {
		rollback()
		return PrepareResult{}, err
	}
	if err := executil.GitInherit(cwd, "commit", "-m", fmt.Sprintf("Track upstream %s for validation", tag)); err != nil {
		rollback()
		return PrepareResult{}, err
	}
	if err := RecordBaseline(BaselineOptions{Cwd: cwd, Upstream: upstream}); err != nil {
		rollback()
		return PrepareResult{}, err
	}
	if _, err := executil.Git(cwd, "add", "--", BaselineFile); err != nil {
		rollback()
		return PrepareResult{}, err
	}
	if err := executil.GitInherit(cwd, "commit", "--amend", "--no-edit"); err != nil {
		rollback()
		return PrepareResult{}, err
	}
	mergeCommit, err := executil.Git(cwd, "rev-parse", "HEAD")
	if err != nil {
		rollback()
		return PrepareResult{}, err
	}
	state := &SyncState{
		Schema:        1,
		Branch:        TargetBranch,
		Candidate:     candidate,
		Base:          base,
		Previous:      previous,
		Tag:           tag,
		ReleaseCommit: releaseCommit,
		MergeCommit:   mergeCommit,
	}
	if err := executil.WriteJSON(statePath, state, 0o600); err != nil {
		rollback()
		return PrepareResult{}, err
	}
	_ = os.Remove(receiptPath)
	if err := executil.WriteGitHubOutput(map[string]any{"changed": true, "tag": tag, "previous": previous, "candidate": candidate}, true); err != nil {
		_ = os.Remove(statePath)
		rollback()
		return PrepareResult{}, err
	}
	return PrepareResult{Changed: true, Tag: tag, Previous: previous, Base: base, ReleaseCommit: releaseCommit, State: state}, nil
}

// PublishOptions configures Publish.
type PublishOptions struct {
	Cwd    string
	Origin string
}

// Publish fast-forward pushes a fully verified candidate branch to TargetBranch.
func Publish(opts PublishOptions) error {
	cwd := opts.Cwd
	var err error
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return err
	}
	origin := opts.Origin
	if origin == "" {
		origin = "origin"
	}
	statePath, receiptPath, err := statePaths(cwd)
	if err != nil {
		return err
	}
	if _, err := os.Stat(statePath); err != nil {
		return errors.New("A prepared sync and successful validation receipt are required; no branch was pushed.")
	}
	if _, err := os.Stat(receiptPath); err != nil {
		return errors.New("A prepared sync and successful validation receipt are required; no branch was pushed.")
	}
	var state SyncState
	if err := executil.ReadJSON(statePath, &state); err != nil {
		return err
	}
	var receipt ValidationReceipt
	if err := executil.ReadJSON(receiptPath, &receipt); err != nil {
		return err
	}
	if state.Schema != 1 || state.Branch != TargetBranch || receipt.Schema != 2 || !receipt.Success {
		return errors.New("Invalid sync state or validation receipt.")
	}
	head, err := executil.Git(cwd, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	tree, err := executil.Git(cwd, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return err
	}
	curBranch, err := executil.Git(cwd, "branch", "--show-current")
	if err != nil {
		return err
	}
	if curBranch != state.Candidate || head != state.MergeCommit ||
		receipt.Head != head || receipt.Tree != tree || receipt.UpstreamTag != state.Tag {
		return errors.New("Candidate changed after validation; no branch was pushed.")
	}
	status, err := executil.Git(cwd, "status", "--porcelain")
	if err != nil {
		return err
	}
	if status != "" {
		return errors.New("Candidate checkout must remain clean after validation; no branch was pushed.")
	}
	const wantTargets = "linux/amd64,windows/amd64,android/arm64,windows/amd64-gui,android/arm64-v8a"
	const wantChecks = "sync-fixtures,pipeline-fixtures,root-go-tests,baidu-race-tests,config-smoke,e2e-loopback,windows-client-signed,android-client-signed"
	if strings.Join(receipt.Targets, ",") != wantTargets || strings.Join(receipt.Checks, ",") != wantChecks {
		return errors.New("Validation did not include every required check and target.")
	}
	lsRemote, err := executil.Git(cwd, "ls-remote", "--exit-code", origin, "refs/heads/"+TargetBranch)
	if err != nil {
		return err
	}
	remoteHead := strings.Fields(lsRemote)[0]
	if remoteHead != state.Base {
		return errors.New("Remote custom branch advanced while checks ran; stop and rerun from its latest commit.")
	}
	if err := executil.GitInherit(cwd, "push", origin, "HEAD:refs/heads/"+TargetBranch); err != nil {
		return err
	}
	_ = os.Remove(statePath)
	_ = os.Remove(receiptPath)
	commit, err := executil.Git(cwd, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	return executil.WriteGitHubOutput(map[string]any{"published": true, "tag": state.Tag, "commit": commit}, true)
}

func touchedWorkflowPaths(cwd, base, releaseCommit, expectedTree string) ([]string, error) {
	seen := make(map[string]struct{})
	addNulList := func(raw []byte) {
		for _, item := range strings.Split(string(raw), "\x00") {
			item = strings.Trim(item, "\r\n")
			if item != "" {
				seen[item] = struct{}{}
			}
		}
	}
	logRaw, err := executil.RunBytes(cwd, "git", []string{
		"log", "-z", "--format=", "--name-only", "--no-renames",
		base + ".." + releaseCommit, "--", ".github/workflows",
	}, nil)
	if err != nil {
		return nil, err
	}
	addNulList(logRaw)
	diffRaw, err := executil.RunBytes(cwd, "git", []string{
		"diff", "-z", "--name-only", "--no-renames",
		base, expectedTree, "--", ".github/workflows",
	}, nil)
	if err != nil {
		return nil, err
	}
	addNulList(diffRaw)
	if len(seen) == 0 {
		return nil, nil
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, nil
}

// RunCLI executes the `sync` subcommand for upstream stable tracking and baseline checks.
func RunCLI(args []string) error {
	for _, a := range args {
		switch a {
		case "--check-baseline":
			if len(args) != 1 {
				return errors.New("Baseline checking accepts no extra arguments.")
			}
			if _, _, err := CheckBaseline(BaselineOptions{}); err != nil {
				return err
			}
			fmt.Println("Stable baseline matches the committed tree.")
			return nil
		case "--record-baseline":
			if len(args) != 1 {
				return errors.New("Baseline recording accepts no extra arguments.")
			}
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			if err := assertClean(cwd); err != nil {
				return err
			}
			return RecordBaseline(BaselineOptions{Cwd: cwd})
		case "--publish":
			if len(args) != 1 {
				return errors.New("Publish accepts no extra arguments.")
			}
			return Publish(PublishOptions{})
		}
	}
	var opts PrepareOptions
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--dry-run":
			opts.DryRun = true
		case "--prepare":
			continue
		case "--reject-workflow-changes":
			opts.RejectWorkflowChanges = true
		case "--tag":
			if i+1 >= len(args) {
				return errors.New("Missing value for --tag")
			}
			i++
			opts.Tag = args[i]
		default:
			return fmt.Errorf("Unknown argument: %s", args[i])
		}
	}
	_, err := Prepare(opts)
	return err
}
