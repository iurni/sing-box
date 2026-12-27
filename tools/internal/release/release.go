package release

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/iurni/sing-box/tools/internal/executil"
	"github.com/iurni/sing-box/tools/internal/pipeline"
)

var (
	forkVersionPattern = regexp.MustCompile(`^\d+\.\d+\.\d+-baidu\.[1-9]\d*$`)
	trailingDigitsRe   = regexp.MustCompile(`\.\d+$`)
	sha256HexRe        = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// Options configures PreparePublicRelease.
type Options struct {
	Source      string
	Destination string
	Version     string
}

// PreparePublicRelease copies only the 5 verified installable assets into destination.
func PreparePublicRelease(opts Options) error {
	if !forkVersionPattern.MatchString(opts.Version) {
		return errors.New("Invalid fork version.")
	}
	source, err := filepath.Abs(opts.Source)
	if err != nil {
		return err
	}
	destination, err := filepath.Abs(opts.Destination)
	if err != nil {
		return err
	}
	if source == destination {
		return errors.New("Source and destination directories must differ.")
	}
	var receipt pipeline.ReleaseReceipt
	if err := executil.ReadJSON(filepath.Join(source, "VALIDATION.json"), &receipt); err != nil {
		return err
	}
	if receipt.Schema != 2 || !receipt.Success || receipt.Version != opts.Version {
		return errors.New("Invalid release validation receipt.")
	}
	corePrefix := "sing-box-" + trailingDigitsRe.ReplaceAllString(opts.Version, ".")
	type matcher struct {
		match  func(string) bool
		target string
	}
	matchers := []matcher{
		{
			match:  func(n string) bool { return n == fmt.Sprintf("SFW-%s-x64.exe", opts.Version) },
			target: fmt.Sprintf("SFW-%s-x64.exe", opts.Version),
		},
		{
			match:  func(n string) bool { return n == fmt.Sprintf("SFA-Baidu-%s-arm64-v8a.apk", opts.Version) },
			target: fmt.Sprintf("SFA-Baidu-%s-arm64-v8a.apk", opts.Version),
		},
	}
	for _, suffix := range []string{"windows-amd64.zip", "android-arm64.tar.gz", "linux-amd64.tar.gz"} {
		suf := suffix
		matchers = append(matchers, matcher{
			match:  func(n string) bool { return strings.HasPrefix(n, corePrefix) && strings.HasSuffix(n, "-"+suf) },
			target: fmt.Sprintf("sing-box-%s-%s", opts.Version, suf),
		})
	}
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(destination)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("Public release directory must be empty.")
	}
	for _, m := range matchers {
		var found []pipeline.ArtifactItem
		for _, item := range receipt.Artifacts {
			if m.match(item.Filename) {
				found = append(found, item)
			}
		}
		if len(found) != 1 {
			return fmt.Errorf("Expected exactly one verified asset for %s.", m.target)
		}
		artifact := found[0]
		if filepath.Base(artifact.Filename) != artifact.Filename || strings.ContainsAny(artifact.Filename, `/\`) {
			return fmt.Errorf("Invalid artifact filename: %s", artifact.Filename)
		}
		if !sha256HexRe.MatchString(artifact.SHA256) {
			return fmt.Errorf("Invalid artifact sha256: %s", artifact.Filename)
		}
		srcFile := filepath.Join(source, artifact.Filename)
		actual, err := executil.SHA256File(srcFile)
		if err != nil {
			return err
		}
		if actual != artifact.SHA256 {
			return fmt.Errorf("Asset changed: %s", artifact.Filename)
		}
		if err := executil.CopyFile(srcFile, filepath.Join(destination, m.target)); err != nil {
			return err
		}
	}
	return nil
}

// RunCLI executes `release <source> <destination> <version>`.
func RunCLI(args []string) error {
	if len(args) != 3 {
		return errors.New("Usage: baiductl release SOURCE DESTINATION VERSION")
	}
	return PreparePublicRelease(Options{Source: args[0], Destination: args[1], Version: args[2]})
}
