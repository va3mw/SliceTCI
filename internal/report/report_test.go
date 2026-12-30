package report

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

func TestText(t *testing.T) {
	r := Report{App: "Tool", Version: Version{Version: "1.2.3", Latest: "1.2.3"}, Again: true, Hidden: "Names were", Details: "Mode: ``` x\n",
		Crash: "panic: secret", Logs: []string{"a secret", "b ``` c"}, Now: time.Now(),
		Redact: func(s string) string { return strings.ReplaceAll(s, "secret", "[hidden]") }}
	got := r.Text()
	for _, want := range []string{"1.2.3 (latest version)", "yes, the user confirmed", "panic: [hidden]", "a [hidden]\nb ''' c\n", "Mode: ''' x\n```"} {
		if !strings.Contains(got, want) {
			t.Errorf("the report lacks %q", want)
		}
	}
	if strings.Contains(got, "secret") || strings.Count(got, "```") != 6 {
		t.Error(got)
	}

	r.Again, r.Version = false, Version{Version: "1.2.2", Latest: "1.2.3", Newer: true}
	r.Logs = append([]string{}, make([]string, 3)...)
	for range 9000 {
		r.Logs = append(r.Logs, "an old line")
	}
	r.Logs = append(r.Logs, "the newest line")
	got = r.Text()
	if !strings.Contains(got, "NOT the latest version (1.2.3)") || !strings.Contains(got, "NOT CONFIRMED") {
		t.Error("an outdated, unconfirmed report does not say so")
	}
	if len(got) > maxSize || len(got) < maxSize-100 || !strings.Contains(got, "the newest line") {
		t.Errorf("the report has %d characters", len(got))
	}
}

func TestReadLogs(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"2026-01-01": "10:00:00.000 INFO    app        too old\n",
		"2026-01-02": "10:00:00.000 INFO    app        yesterday\n",
		"2026-01-03": "10:00:00.000 INFO    app        one\r\n10:00:01.000 TRAFFIC Morconi    > cw key secret\nmore of it\n10:00:02.000 WARN    app        two\n",
	} {
		_ = os.WriteFile(filepath.Join(dir, "Tool-"+name+".log"), []byte(text), 0o600)
	}
	got := strings.Join(ReadLogs(dir, "Tool-", "TRAFFIC"), "|")
	if want := "--- 2026-01-02 ---|10:00:00.000 INFO    app        yesterday|--- 2026-01-03 ---|10:00:00.000 INFO    app        one|10:00:02.000 WARN    app        two"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// TestCrash crashes a copy of this program and looks for the details at the
// next start.
func TestCrash(t *testing.T) {
	if dir := os.Getenv("REPORT_TEST_CRASH"); dir != "" {
		WatchCrashes(dir)
		go panic("crashed on purpose")
		time.Sleep(5 * time.Second)
		return
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrash$")
	cmd.Env = append(os.Environ(), "REPORT_TEST_CRASH="+dir)
	if err := cmd.Run(); err == nil {
		t.Fatal("it did not crash")
	}
	if ReadCrash(dir) != "" {
		t.Fatal("a crash is reported before the next start")
	}
	when, err := WatchCrashes(dir)
	defer debug.SetCrashOutput(nil, debug.CrashOptions{}) // so the folder can be deleted
	if err != nil || time.Since(when) > time.Minute {
		t.Fatalf("crashed %v, %v", when, err)
	}
	if got := ReadCrash(dir); !strings.Contains(got, "crashed on purpose") {
		t.Fatalf("crash details: %q", got)
	}
}
