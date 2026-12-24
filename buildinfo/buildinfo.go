// Package buildinfo tells a program which commit it was built from. Every
// binary that deploy-tool deploys must use it: a deploy finds the commit of a
// file or a running process by the stamp in it.
package buildinfo

import "strings"

// Set by the linker to a marker, a colon and the commit. The marker must not be
// written here: every binary would carry it a second time.
var stamp string

// Commit is the full commit, or "" when a deploy did not build the program.
func Commit() string {
	_, commit, _ := strings.Cut(stamp, ":")
	return commit
}
