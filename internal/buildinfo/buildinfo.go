// Package buildinfo carries the release identity stamped into the binary.
package buildinfo

// Commit is the source revision, set at build time with
//
//	-ldflags "-X github.com/AlhasanIQ/forms-relay/internal/buildinfo.Commit=<sha>"
var Commit = "dev"
