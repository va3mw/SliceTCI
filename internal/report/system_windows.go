package report

import (
	"fmt"

	"golang.org/x/sys/windows"
)

const newline = "\r\n"

var viewer = []string{"notepad.exe"}

func documentsDir() (string, error) { return windows.KnownFolderPath(windows.FOLDERID_Documents, 0) }

func systemVersion() string {
	v := windows.RtlGetVersion()
	name := "Windows 10"
	if v.BuildNumber >= 22000 {
		name = "Windows 11"
	}
	return fmt.Sprintf("%s (build %d)", name, v.BuildNumber)
}
