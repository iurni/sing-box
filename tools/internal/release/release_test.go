package release

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/iurni/sing-box/tools/internal/executil"
	"github.com/iurni/sing-box/tools/internal/pipeline"
)

type releaseFixture struct {
	source      string
	destination string
	version     string
	filenames   []string
}

func newReleaseFixture(t *testing.T) *releaseFixture {
	t.Helper()
	root := t.TempDir()
	source := filepath.Join(root, "verified")
	destination := filepath.Join(root, "public")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	version := "1.14.4-baidu.12345"
	filenames := []string{
		"SFW-" + version + "-x64.exe",
		"SFA-Baidu-" + version + "-arm64-v8a.apk",
		"sing-box-1.14.4-baidu.abcdef123456-windows-amd64.zip",
		"sing-box-1.14.4-baidu.abcdef123456-android-arm64.tar.gz",
		"sing-box-1.14.4-baidu.abcdef123456-linux-amd64.tar.gz",
		"ANDROID-VALIDATION.json",
		"SFA-version-metadata.json",
	}
	artifacts := make([]pipeline.ArtifactItem, 0, len(filenames))
	for _, name := range filenames {
		content := []byte("verified " + name)
		if err := os.WriteFile(filepath.Join(source, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
		artifacts = append(artifacts, pipeline.ArtifactItem{
			Filename: name,
			SHA256:   executil.SHA256Bytes(content),
		})
	}
	receipt := pipeline.ReleaseReceipt{
		Schema:    2,
		Success:   true,
		Version:   version,
		Artifacts: artifacts,
	}
	if err := executil.WriteJSON(filepath.Join(source, "VALIDATION.json"), receipt, 0o644); err != nil {
		t.Fatal(err)
	}
	return &releaseFixture{source: source, destination: destination, version: version, filenames: filenames}
}

func TestPublishOnlyFiveVerifiedAssets(t *testing.T) {
	f := newReleaseFixture(t)
	if err := PreparePublicRelease(Options{Source: f.source, Destination: f.destination, Version: f.version}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(f.destination)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	sort.Strings(got)
	want := []string{
		"SFA-Baidu-" + f.version + "-arm64-v8a.apk",
		"SFW-" + f.version + "-x64.exe",
		"sing-box-" + f.version + "-android-arm64.tar.gz",
		"sing-box-" + f.version + "-linux-amd64.tar.gz",
		"sing-box-" + f.version + "-windows-amd64.zip",
	}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("published files = %v, want %v", got, want)
	}
}

func TestRejectsChangedAsset(t *testing.T) {
	f := newReleaseFixture(t)
	_ = os.WriteFile(filepath.Join(f.source, f.filenames[0]), []byte("changed"), 0o644)
	err := PreparePublicRelease(Options{Source: f.source, Destination: f.destination, Version: f.version})
	if err == nil || !strings.Contains(err.Error(), "Asset changed") {
		t.Fatalf("expected Asset changed error, got %v", err)
	}
}

func TestRejectsDuplicateMatchingAssets(t *testing.T) {
	f := newReleaseFixture(t)
	path := filepath.Join(f.source, "VALIDATION.json")
	var receipt pipeline.ReleaseReceipt
	if err := executil.ReadJSON(path, &receipt); err != nil {
		t.Fatal(err)
	}
	receipt.Artifacts = append(receipt.Artifacts, receipt.Artifacts[0])
	if err := executil.WriteJSON(path, receipt, 0o644); err != nil {
		t.Fatal(err)
	}
	err := PreparePublicRelease(Options{Source: f.source, Destination: f.destination, Version: f.version})
	if err == nil || !strings.Contains(err.Error(), "exactly one verified asset") {
		t.Fatalf("expected duplicate error, got %v", err)
	}
}
