// sensitive_regression_test.go: the system places read by the path's parts
//
// Copyright (c) 2026 AGILira - A. Giordano
// SPDX-License-Identifier: MPL-2.0

package argus

import (
	"strings"
	"testing"
)

// A folder named dev, sys or proc in a project is an ordinary folder:
// they were refused because "/dev/" was searched anywhere in the path.
func TestSecurePathOrdinaryFoldersNamedAsKernelTrees(t *testing.T) {
	for _, p := range []string{
		"/home/u/dev/project/config.yaml",
		"/home/u/projects/sys/x.json",
		"/home/u/proc/notes.md",
		"/home/u/devices/a.yaml",
		`C:\Users\u\dev\app\config.yaml`,
		"dev/config.yaml",
		"/home/u/my.ssh.notes/x",
		"/home/u/program files backup/x",
		"/home/u/etc/app.yaml",
	} {
		if err := ValidateSecurePath(p); err != nil {
			t.Errorf("%q refused: %v", p, err)
		}
	}
}

// The kernel's trees at the root, the account files and their backups,
// Windows' system folders and the credentials' folders, wherever they
// are and in any case, at the end of the path too.
func TestSecurePathSystemPlacesByParts(t *testing.T) {
	for _, p := range []string{
		"/proc", "/proc/self/environ", "//sys/kernel", "/DEV/zero", `\dev\null`,
		"/etc/passwd", "/etc/shadow-", "/etc/passwd.bak", "x/etc/hosts",
		`C:\Windows\System32\drivers`, "c:/windows/system32", `C:\Program Files\x`, `C:\Program Files (x86)\x`,
		`D:\System Volume Information`, "/home/u/.ssh", "/home/u/.ssh/id_rsa", "/home/u/.AWS/credentials", "config/.docker/config.json",
	} {
		err := ValidateSecurePath(p)
		if err == nil || !strings.Contains(err.Error(), "system file/directory not allowed") {
			t.Errorf("%q: %v", p, err)
		}
	}
}
