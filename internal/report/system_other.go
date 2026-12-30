//go:build !windows

package report

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const newline = "\n"

var viewer = map[bool][]string{true: {"open", "-t"}, false: {"xdg-open"}}[runtime.GOOS == "darwin"]

func documentsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if d := filepath.Join(home, "Documents"); isDir(d) {
		return d, nil
	}
	return home, nil
}

func isDir(p string) bool { fi, err := os.Stat(p); return err == nil && fi.IsDir() }

func systemVersion() string {
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("sw_vers", "-productVersion").Output(); err == nil {
			return "macOS " + strings.TrimSpace(string(out)) + " " + runtime.GOARCH
		}
	}
	return runtime.GOOS + " " + runtime.GOARCH
}
