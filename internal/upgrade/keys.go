package upgrade

import (
	"slices"

	"github.com/cyqlelabs/factor/internal/upgrade/releasesig"
)

// releaseKeys are the Ed25519 keys whose signature over a release's
// SHA256SUMS this build accepts. Their private halves are kept off GitHub, so
// being able to publish a release asset — which is all it takes to replace a
// binary and its checksum together — is not enough to ship a binary this
// build installs.
//
// Pinning a key is the one line
//
//	go run ./internal/upgrade/cmd/signrelease keygen -out factor-release.key
//
// prints. From the first release that ships with a key pinned, every release
// after it must be signed, with `make sign-release TAG=vX.Y.Z KEY=...`: the
// builds pinning the key refuse an unsigned release outright, so a release
// left unsigned is one they cannot upgrade to. Set the repository variable
// RELEASE_SIGNING=offline in the same change, and the release workflow leaves
// each release a draft until it is signed, so /releases/latest never points
// at one those builds would refuse.
//
// Rotating is adding the new key's line and signing with both keys
// (KEY="old.key new.key") until no build that pins only the old key is still
// in use; only then is the old line removed. A key is never replaced in
// place: every build that pins only the old one would refuse every release
// from then on, with no signed way forward.
//
// The list is empty until the first key is pinned, and while it is empty an
// upgrade is exactly what it was before signing existed.
// TestPinnedReleaseKeysParse checks every line, since a malformed key in a
// shipped build fails every upgrade closed.
var releaseKeys = []releasesig.PublicKey{
	// {ID: "0123456789abcdef", Key: "…44 characters of base64…"}, // who holds it, since when
}

// ReleaseKeys returns the keys this build pins, for the signing tool to check
// a signature against exactly what the binaries built from this tree trust.
func ReleaseKeys() []releasesig.PublicKey { return slices.Clone(releaseKeys) }
