package corebuild

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/iurni/sing-box/tools/internal/e2e"
	"github.com/iurni/sing-box/tools/internal/executil"
	"github.com/iurni/sing-box/tools/internal/pipeline"
	bsync "github.com/iurni/sing-box/tools/internal/sync"
)

type buildTarget struct {
	goos   string
	goarch string
	binary string
}

type buildInfo struct {
	Version       string   `json:"version"`
	UpstreamTag   string   `json:"upstream_tag"`
	SourceCommit  string   `json:"source_commit"`
	ValidatedTree string   `json:"validated_tree"`
	Go            string   `json:"go"`
	GOOS          string   `json:"goos"`
	GOARCH        string   `json:"goarch"`
	CGOEnabled    bool     `json:"cgo_enabled"`
	BuildTags     []string `json:"build_tags"`
	Description   string   `json:"description"`
}

func createZip(archivePath, baseDir, dirName string) error {
	_ = os.Remove(archivePath)
	out, err := os.Create(archivePath)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(out)
	srcRoot := filepath.Join(baseDir, dirName)
	walkErr := filepath.Walk(srcRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(baseDir, path)
		if err != nil {
			return err
		}
		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		hdr.Method = zip.Deflate
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(w, f)
		_ = f.Close()
		return copyErr
	})
	closeZipErr := zw.Close()
	closeFileErr := out.Close()
	if walkErr != nil {
		return walkErr
	}
	if closeZipErr != nil {
		return closeZipErr
	}
	return closeFileErr
}

func createTarGz(archivePath, baseDir, dirName string) error {
	_ = os.Remove(archivePath)
	out, err := os.Create(archivePath)
	if err != nil {
		return err
	}
	gw := gzip.NewWriter(out)
	tw := tar.NewWriter(gw)
	srcRoot := filepath.Join(baseDir, dirName)
	walkErr := filepath.Walk(srcRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(baseDir, path)
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, f)
		_ = f.Close()
		return copyErr
	})
	closeTarErr := tw.Close()
	closeGzErr := gw.Close()
	closeFileErr := out.Close()
	if walkErr != nil {
		return walkErr
	}
	if closeTarErr != nil {
		return closeTarErr
	}
	if closeGzErr != nil {
		return closeGzErr
	}
	return closeFileErr
}

// Run validates the core, executes Go unit/race/E2E suites, and packages the 3 CLI archives.
func Run(cwd string) error {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return errors.New("Use a Linux amd64 host (the GitHub Actions Ubuntu runner) for this validation/build script.")
	}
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
	rawTags, err := os.ReadFile(filepath.Join(cwd, "release/DEFAULT_BUILD_TAGS_OTHERS"))
	if err != nil {
		return err
	}
	tags := strings.TrimSpace(string(rawTags))

	gitDir, err := executil.Git(cwd, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	receiptPath := filepath.Join(gitDir, "baidu-validation.json")
	_ = os.Remove(receiptPath)
	statePath := filepath.Join(gitDir, "baidu-sync-state.json")
	var state *bsync.SyncState
	if _, err := os.Stat(statePath); err == nil {
		var s bsync.SyncState
		if err := executil.ReadJSON(statePath, &s); err != nil {
			return err
		}
		state = &s
	}
	rawTag, err := os.ReadFile(filepath.Join(cwd, bsync.VersionFile))
	if err != nil {
		return err
	}
	upstreamTag := strings.TrimSpace(string(rawTag))
	if _, err := bsync.StableParts(upstreamTag); err != nil {
		return err
	}
	status, err := executil.Git(cwd, "status", "--porcelain")
	if err != nil {
		return err
	}
	if status != "" {
		return errors.New("Validation requires a clean committed checkout.")
	}
	head, err := executil.Git(cwd, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	tree, err := executil.Git(cwd, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return err
	}
	if state != nil && (state.MergeCommit != head || state.Tag != upstreamTag) {
		return errors.New("Sync state does not match this candidate checkout.")
	}
	baiduEntries, err := os.ReadDir(filepath.Join(cwd, "protocol/baidu"))
	if err != nil {
		return err
	}
	hasBaiduTest := false
	for _, entry := range baiduEntries {
		if strings.HasSuffix(entry.Name(), "_test.go") {
			hasBaiduTest = true
			break
		}
	}
	if !hasBaiduTest {
		return errors.New("Baidu protocol regression tests are missing.")
	}

	version := fmt.Sprintf("%s-baidu.%s", strings.TrimPrefix(upstreamTag, "v"), head[:12])
	rawSharedFlags, err := os.ReadFile(filepath.Join(cwd, "release/LDFLAGS"))
	if err != nil {
		return err
	}
	sharedFlags := strings.TrimSpace(string(rawSharedFlags))
	ldflags := fmt.Sprintf("-X github.com/sagernet/sing-box/constant.Version=%s %s -s -w -buildid=", version, sharedFlags)
	goHost := map[string]string{"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "1", "GOTOOLCHAIN": "local"}

	// Run Go tool fixture suites (baiductl CLI, executil, sync, pipeline, release).
	if _, err := executil.Run(filepath.Join(cwd, "tools"), "go", []string{
		"test", "-count=1", "./cmd/baiductl", "./internal/executil", "./internal/sync", "./internal/pipeline", "./internal/release",
	}, map[string]string{"GOTOOLCHAIN": "local"}, true); err != nil {
		return err
	}

	// Same root-module coverage as upstream .github/workflows/test.yml.
	if _, err := executil.Run(cwd, "go", []string{
		"test", "-v", "-count=1", "-timeout=15m", "-exec", "sudo", "-tags", tags, "-ldflags", sharedFlags, "./...",
	}, goHost, true); err != nil {
		return err
	}
	if _, err := executil.Run(cwd, "go", []string{
		"test", "-race", "-count=1", "-timeout=5m", "-tags", tags, "-ldflags", sharedFlags, "./protocol/baidu",
	}, goHost, true); err != nil {
		return err
	}
	if _, err := executil.Run(cwd, "go", []string{
		"test", "-race", "-count=1", "-timeout=5m", "-tags", tags, "-ldflags", sharedFlags, "./protocol/mieru",
	}, goHost, true); err != nil {
		return err
	}
	if _, err := executil.Run(cwd, "go", []string{
		"test", "-race", "-count=1", "-timeout=5m", "-tags", tags, "-ldflags", sharedFlags, "./protocol/tsubasa",
	}, goHost, true); err != nil {
		return err
	}

	goVer, err := executil.Run(cwd, "go", []string{"version"}, nil, false)
	if err != nil {
		return err
	}

	buildRoot := filepath.Join(cwd, "dist/baidu")
	packageRoot := filepath.Join(cwd, "dist/baidu-packages")
	if err := os.MkdirAll(buildRoot, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(packageRoot, 0o755); err != nil {
		return err
	}

	targets := []buildTarget{
		{goos: "linux", goarch: "amd64", binary: "sing-box"},
		{goos: "windows", goarch: "amd64", binary: "sing-box.exe"},
		{goos: "android", goarch: "arm64", binary: "sing-box"},
	}
	artifacts := make([]pipeline.ArtifactItem, 0, len(targets))
	targetNames := make([]string, 0, len(targets))
	for _, target := range targets {
		targetNames = append(targetNames, target.goos+"/"+target.goarch)
		dirName := fmt.Sprintf("sing-box-%s-%s-%s", version, target.goos, target.goarch)
		dirPath := filepath.Join(buildRoot, dirName)
		if err := os.MkdirAll(dirPath, 0o755); err != nil {
			return err
		}
		binPath := filepath.Join(dirPath, target.binary)
		if _, err := executil.Run(cwd, "go", []string{
			"build", "-trimpath", "-tags", tags, "-ldflags", ldflags, "-o", binPath, "./cmd/sing-box",
		}, map[string]string{
			"GOOS": target.goos, "GOARCH": target.goarch, "CGO_ENABLED": "0", "GOTOOLCHAIN": "local",
		}, true); err != nil {
			return err
		}
		if target.goos == "linux" {
			if _, err := executil.Run(cwd, binPath, []string{"version"}, nil, true); err != nil {
				return err
			}
			if _, err := executil.Run(cwd, binPath, []string{"check", "-c", ".github/baidu-smoke.json"}, nil, true); err != nil {
				return err
			}
			if _, err := executil.Run(cwd, binPath, []string{"check", "-c", ".github/mieru-smoke.json"}, nil, true); err != nil {
				return err
			}
			if _, err := executil.Run(cwd, binPath, []string{"check", "-c", ".github/tsubasa-smoke.json"}, nil, true); err != nil {
				return err
			}
			if err := e2e.RunBaidu(binPath); err != nil {
				return err
			}
			if err := e2e.RunMieru(binPath); err != nil {
				return err
			}
			if err := e2e.RunTsubasa(binPath); err != nil {
				return err
			}
		}
		if err := executil.CopyFile(filepath.Join(cwd, "LICENSE"), filepath.Join(dirPath, "LICENSE")); err != nil {
			return err
		}
		if err := executil.CopyFile(filepath.Join(cwd, "third_party/tsubasa/LICENSE"), filepath.Join(dirPath, "LICENSE-tsubasa")); err != nil {
			return err
		}
		if err := executil.CopyFile(filepath.Join(cwd, "third_party/tsubasa/NOTICE"), filepath.Join(dirPath, "NOTICE-tsubasa")); err != nil {
			return err
		}
		if err := executil.WriteJSON(filepath.Join(dirPath, "BUILD-INFO.json"), buildInfo{
			Version:       version,
			UpstreamTag:   upstreamTag,
			SourceCommit:  head,
			ValidatedTree: tree,
			Go:            goVer,
			GOOS:          target.goos,
			GOARCH:        target.goarch,
			CGOEnabled:    false,
			BuildTags:     strings.Split(tags, ","),
			Description:   "Custom Baidu / mieru / tsubasa build; source-built, no credentials included.",
		}, 0o644); err != nil {
			return err
		}
		ext := "tar.gz"
		if target.goos == "windows" {
			ext = "zip"
		}
		filename := dirName + "." + ext
		archive := filepath.Join(packageRoot, filename)
		if target.goos == "windows" {
			if err := createZip(archive, buildRoot, dirName); err != nil {
				return err
			}
		} else {
			if err := createTarGz(archive, buildRoot, dirName); err != nil {
				return err
			}
		}
		sum, err := executil.SHA256File(archive)
		if err != nil {
			return err
		}
		artifacts = append(artifacts, pipeline.ArtifactItem{Filename: filename, SHA256: sum})
	}

	afterHead, err := executil.Git(cwd, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	afterTree, err := executil.Git(cwd, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return err
	}
	afterStatus, err := executil.Git(cwd, "status", "--porcelain")
	if err != nil {
		return err
	}
	if afterHead != head || afterTree != tree || afterStatus != "" {
		return errors.New("Tracked sources changed during validation; no success receipt was written.")
	}

	var sums strings.Builder
	for _, item := range artifacts {
		fmt.Fprintf(&sums, "%s  %s\n", item.SHA256, item.Filename)
	}
	if err := os.WriteFile(filepath.Join(packageRoot, "SHA256SUMS"), []byte(sums.String()), 0o644); err != nil {
		return err
	}
	receipt := pipeline.BuilderReceipt{
		Schema:      1,
		Success:     true,
		Head:        head,
		Tree:        tree,
		UpstreamTag: upstreamTag,
		Version:     version,
		Checks:      []string{"sync-fixtures", "pipeline-fixtures", "root-go-tests", "baidu-race-tests", "config-smoke", "e2e-loopback"},
		Targets:     targetNames,
		Artifacts:   artifacts,
	}
	if err := executil.WriteJSON(filepath.Join(packageRoot, "VALIDATION.json"), receipt, 0o644); err != nil {
		return err
	}
	if err := executil.WriteJSON(receiptPath, receipt, 0o600); err != nil {
		return err
	}
	fmt.Printf("Validated %s; Windows amd64, Android arm64, and Linux amd64 packages are in dist/baidu-packages.\n", version)
	return nil
}

// RunCLI executes `build` (accepts no extra arguments).
func RunCLI(args []string) error {
	if len(args) != 0 {
		return errors.New("Build script accepts no unchecked target or tag overrides.")
	}
	return Run("")
}
