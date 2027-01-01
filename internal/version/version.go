// Package version holds the version of this build. `hardcount version` and the
// Hardcount-Version header report it. The build sets it with
//
//	-ldflags "-X github.com/gethardcount/hardcount/internal/version.Version=v0.x.y"
//
// The Dockerfile takes it as ARG VERSION, and the release job passes the git
// tag.
package version

// Version is "dev" when the build did not set it.
var Version = "dev"
