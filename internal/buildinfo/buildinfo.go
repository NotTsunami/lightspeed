// Package buildinfo reports which release a binary was built from.
package buildinfo

import "runtime/debug"

// version is set by release builds:
//
//	go build -ldflags "-X github.com/NotTsunami/lightspeed/internal/buildinfo.version=v1.2.0"
var version string

// Version returns the release a binary was built from: the version stamped in
// by a release build, else the module version `go install` records, else
// "dev" for a build from a working tree.
func Version() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}
