// file: internal/books/updater_options.go
// guid: 1e5b7494-99e5-4671-9824-3c749090589f

package books

import (
	"strings"

	coreupdater "github.com/falkcorp/mediacore/updater"
	"github.com/falkcorp/mediacore/updater/github"
)

// ABO's side of core's updater (05-updater §5U.3): the options core's updater
// is built with, which name the repository, the binary and the release asset,
// so core names no app. They lived in internal/updater until F8-04b (slice
// 8b-4), which deleted that package with HEAD's gin update routes.
const (
	// releaseOwner and releaseRepo name this app's release repository.
	releaseOwner = "falkcorp"
	releaseRepo  = "audiobook-organizer"
	// releaseBinary is the raw release asset's prefix ("<releaseBinary>_<Os>_<arch>"
	// in a published release, ReleasedAsset) and the user agent's product.
	releaseBinary = "audiobook-organizer"
	// releaseChannelsURL is the raw base URL of the release-channels branch,
	// where release-channels.yml keeps <channel>.json for bleeding-edge,
	// nightly and stable: ABO's default of core.updater.channel_manifest_url
	// (coreDefaults).
	releaseChannelsURL = "https://raw.githubusercontent.com/" + releaseOwner + "/" + releaseRepo + "/release-channels"
)

// releaseSource is the release source core's updater is built with: GitHub
// releases of falkcorp/audiobook-organizer. The asset looked for in a release
// is the Options' AssetName (CoreOptions).
func releaseSource(opts ...github.Option) coreupdater.Source {
	return github.New(releaseOwner, releaseRepo, opts...)
}

// CoreOptions is the core updater's Options for this app: the source, the
// binary name, the app ID its self-test holds a downloaded binary to (AppID,
// what main's --version-json prints) and the asset name releases really
// publish (ReleasedAsset, owner ruling O-5). It is app.Options.Updater for
// serve, whose kernel registers the core.updater.* tasks and routes over it,
// and for `updater fetch-release`.
//
// Core's RawBinary default, HEAD's "audiobook-organizer-<goos>-<goarch>", is
// not used: no release has ever published that name (issue #5306).
func CoreOptions() coreupdater.Options {
	return coreupdater.Options{AppID: AppID, BinaryName: releaseBinary, Source: releaseSource(), DefaultMode: coreupdater.ModeCheck, AssetName: ReleasedAsset}
}

// ReleasedAsset is the raw-binary asset of a published release for goos and
// goarch, as .goreleaser.yml names it: "{{ .ProjectName }}_{{ title .Os }}_"
// then x86_64 for amd64, i386 for 386 and the architecture as it is
// otherwise, such as audiobook-organizer_Linux_x86_64. TestReleasedAssetMatchesGoreleaser
// holds it to the file. (The Arm suffix goreleaser adds for goarm is not
// built: the matrix is linux and darwin on amd64 and arm64.)
func ReleasedAsset(_ coreupdater.Release, goos, goarch string) string {
	arch := goarch
	switch goarch {
	case "amd64":
		arch = "x86_64"
	case "386":
		arch = "i386"
	}
	osName := goos
	if osName != "" {
		osName = strings.ToUpper(osName[:1]) + osName[1:]
	}
	return releaseBinary + "_" + osName + "_" + arch
}
