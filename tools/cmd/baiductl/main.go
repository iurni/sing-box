package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/iurni/sing-box/tools/internal/android"
	"github.com/iurni/sing-box/tools/internal/corebuild"
	"github.com/iurni/sing-box/tools/internal/e2e"
	"github.com/iurni/sing-box/tools/internal/pipeline"
	"github.com/iurni/sing-box/tools/internal/release"
	bsync "github.com/iurni/sing-box/tools/internal/sync"
	"github.com/iurni/sing-box/tools/internal/winclient"
)

func normalizeWorkingDirectory() error {
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	if filepath.Base(wd) != "tools" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(wd, ".github", "baidu-upstream-version")); err == nil {
		return nil
	}
	parent := filepath.Dir(wd)
	if _, err := os.Stat(filepath.Join(parent, ".github", "baidu-upstream-version")); err == nil {
		return os.Chdir(parent)
	}
	return nil
}

func usage() string {
	return `Usage: baiductl <command> [args...]

Commands:
  sync      Manage upstream stable sync and baseline verification
  pipeline  Export/import candidates and collect/verify release receipts
  build     Run core test suites, loopback E2E, and package 3 CLI targets
  e2e       Run standalone loopback E2E suites (baidu | mieru | tsubasa)
  release   Stage public GitHub Release assets with SHA256SUMS
  android   Read Android requirements or build/sign/verify the arm64-v8a APK
  windows   Prepare, build, or verify the signed Windows SFW installer`
}

func dispatch(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%s", usage())
	}
	cmd := args[0]
	rest := args[1:]
	switch cmd {
	case "sync":
		return bsync.RunCLI(rest)
	case "pipeline":
		return pipeline.RunCLI(rest)
	case "build":
		return corebuild.RunCLI(rest)
	case "e2e":
		return e2e.RunCLI(rest)
	case "release":
		return release.RunCLI(rest)
	case "android":
		return android.Run(rest)
	case "windows":
		return winclient.Run(rest)
	case "-h", "--help", "help":
		fmt.Println(usage())
		return nil
	default:
		return fmt.Errorf("unknown command %q\n\n%s", cmd, usage())
	}
}

func main() {
	if err := normalizeWorkingDirectory(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := dispatch(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
