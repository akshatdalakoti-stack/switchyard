// Package buildinfo exposes the version of the running binary.
//
// Version and Commit are stamped at build time:
//
//	go build -ldflags "-X github.com/akshatdalakoti-stack/switchyard/internal/buildinfo.Version=v0.1.0 \
//	                   -X github.com/akshatdalakoti-stack/switchyard/internal/buildinfo.Commit=$(git rev-parse --short HEAD)"
//
// When they are not stamped, Commit falls back to the VCS revision the Go
// toolchain embeds automatically.
package buildinfo

import "runtime/debug"

var (
	Version = "dev"
	Commit  = ""
)

// Info is the build metadata reported by the health endpoint.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit,omitempty"`
	GoVersion string `json:"go_version"`
}

// Get returns the build metadata of the running binary.
func Get() Info {
	info := Info{Version: Version, Commit: Commit}
	if bi, ok := debug.ReadBuildInfo(); ok {
		info.GoVersion = bi.GoVersion
		if info.Commit == "" {
			for _, s := range bi.Settings {
				if s.Key == "vcs.revision" && len(s.Value) >= 7 {
					info.Commit = s.Value[:7]
				}
			}
		}
	}
	return info
}
