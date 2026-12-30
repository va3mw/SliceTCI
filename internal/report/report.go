// Package report writes the problem report a user pastes into a GitHub issue.
// The same package is used by all VA3MW tools. It sends nothing.
package report

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"
)

// maxSize keeps a report under the 65,536 characters GitHub accepts in an
// issue, with room for what the user writes.
const maxSize = 55000

// Version tells the report window whether this is the latest release.
type Version struct {
	Version string `json:"version"`
	Latest  string `json:"latest"` // "" when it could not be checked
	Newer   bool   `json:"newer"`  // Latest is newer than Version
}

// File is a saved report.
type File struct {
	Path string `json:"path"`
	Text string `json:"text"`
}

// Report is what goes in. Details must already be free of private details;
// Crash and Logs are put through Redact.
type Report struct {
	App     string
	Version Version
	Again   bool   // the user says the problem happened again on this version
	Hidden  string // what was replaced, for the note to the user
	Details string // the program's own settings and status
	Crash   string
	Logs    []string // oldest line first
	Redact  func(string) string
	Now     time.Time
}

// Text is the report as GitHub Markdown.
func (r Report) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, `### What happened

(Describe the problem, and when it happened.)

### How to make it happen again

1. 
2. 

### What you expected



### Details collected by %s

%s replaced with labels in square brackets. Please still read this before posting it.

`, r.App, r.Hidden)
	version := r.Version.Version + " (latest version)"
	switch {
	case r.Version.Latest == "":
		version = r.Version.Version + " (could not check for a newer version)"
	case r.Version.Newer:
		version = fmt.Sprintf("%s, NOT the latest version (%s)", r.Version.Version, r.Version.Latest)
	}
	again := "NOT CONFIRMED"
	if r.Again {
		again = "yes, the user confirmed"
	}
	fmt.Fprintf(&b, "```text\n%-21s %s\n%-21s %s\n%-21s %s\n%-21s %s\n%s\n```\n\n",
		"Report made:", r.Now.Format("2006-01-02 15:04:05 -07:00"), r.App+":", version, "Happened again on it:", again,
		"System:", systemVersion(), strings.TrimRight(fence(r.Details), "\n"))
	if r.Crash != "" {
		fmt.Fprintf(&b, "%s crashed recently:\n\n```text\n%s\n```\n\n", r.App, strings.TrimRight(fence(r.Redact(r.Crash)), "\n"))
	}
	if len(r.Logs) == 0 {
		return b.String()
	}

	const head, foot = "Log, newest at the end:\n\n```text\n", "```\n"
	room := maxSize - b.Len() - len(head) - len(foot)
	var keep []string
	for _, l := range slices.Backward(r.Logs) { // the newest lines matter most
		l = fence(r.Redact(l)) + "\n"
		if room -= len(l); room < 0 {
			break
		}
		keep = append(keep, l)
	}
	slices.Reverse(keep)
	b.WriteString(head + strings.Join(keep, "") + foot)
	return b.String()
}

// fence keeps text from ending the code block it is put in.
func fence(s string) string { return strings.ReplaceAll(s, "```", "'''") }

// Save writes the report in the user's Documents folder and opens it, so that
// it is read before it is posted.
func (r Report) Save() (File, error) {
	dir, err := documentsDir()
	if err != nil {
		return File{}, err
	}
	f := File{Path: filepath.Join(dir, r.App+"-report-"+r.Now.Format("2006-01-02-150405")+".txt"), Text: r.Text()}
	if err := os.WriteFile(f.Path, []byte(strings.ReplaceAll(f.Text, "\n", newline)), 0o600); err != nil {
		return File{}, fmt.Errorf("could not save the report: %w", err)
	}
	// The file is saved even if nothing opens it; the window shows where.
	_ = exec.Command(viewer[0], append(viewer[1:], f.Path)...).Start()
	return f, nil
}

// Or returns v, or empty if there is nothing in it.
func Or(v, empty string) string { return cmp.Or(v, empty) }

// YesNo writes a setting.
func YesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

// ReadLogs returns the lines of the two newest daily logs named
// <prefix>2006-01-02.log, so a report also covers what happened before a
// restart. Entries of the skipped level are left out.
func ReadLogs(dir, prefix, skipLevel string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, prefix+"*.log"))
	slices.Sort(files) // the names hold the date
	var out []string
	for _, f := range files[max(0, len(files)-2):] {
		text, err := readTail(f, 512<<10)
		if err != nil {
			continue
		}
		out = append(out, "--- "+strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), prefix), ".log")+" ---")
		skip := false // in a skipped entry, which can span lines
		for l := range strings.Lines(text) {
			l = strings.TrimRight(l, "\r\n")
			if isEntry(l) {
				level, _, _ := strings.Cut(l[len(logTime)+1:], " ")
				skip = level == skipLevel
			}
			if !skip && l != "" {
				out = append(out, l)
			}
		}
	}
	return out
}

const logTime = "15:04:05.000"

func isEntry(l string) bool {
	if len(l) <= len(logTime) || l[len(logTime)] != ' ' {
		return false
	}
	_, err := time.Parse(logTime, l[:len(logTime)])
	return err == nil
}

// readTail returns the last n bytes of a file, from the start of a line.
func readTail(path string, n int) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if len(b) > n {
		_, rest, _ := strings.Cut(string(b[len(b)-n:]), "\n")
		return rest, nil
	}
	return string(b), nil
}

// WatchCrashes makes the Go runtime write a crash to a file in dir: a window
// program has nowhere else to show it. If the last run crashed, it returns
// when, and keeps the details for the next report.
func WatchCrashes(dir string) (crashed time.Time, err error) {
	path := filepath.Join(dir, "crash.txt")
	if fi, err := os.Stat(path); err == nil && fi.Size() > 0 && os.Rename(path, lastCrash(dir)) == nil {
		crashed = fi.ModTime()
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return crashed, err
	}
	return crashed, errors.Join(debug.SetCrashOutput(f, debug.CrashOptions{}), f.Close())
}

func lastCrash(dir string) string { return filepath.Join(dir, "crash-last.txt") }

// ReadCrash returns the start of a crash from the last two weeks, where the
// cause is.
func ReadCrash(dir string) string {
	fi, err := os.Stat(lastCrash(dir))
	if err != nil || time.Since(fi.ModTime()) > 14*24*time.Hour {
		return ""
	}
	b, err := os.ReadFile(lastCrash(dir))
	if err != nil {
		return ""
	}
	return fi.ModTime().Format("2006-01-02 15:04:05") + "\n" + strings.ToValidUTF8(string(b[:min(len(b), 6000)]), "")
}
