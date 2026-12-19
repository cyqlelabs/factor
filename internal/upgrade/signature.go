package upgrade

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/cyqlelabs/factor/internal/upgrade/releasesig"
)

const (
	// sumsName is the checksum list every Factor release publishes, and
	// sigName the detached signature over it (see releasesig for the format).
	sumsName = "SHA256SUMS"
	sigName  = sumsName + ".sig"
)

// SignatureError is a release this build refuses because its checksum list
// is not signed by a key the build pins. It is its own type so the callers
// that speak to someone — the CLI, the upgrade tool, the watcher's log — can
// say plainly that nothing was installed, and tell a refusal apart from a
// network that failed.
type SignatureError struct {
	Tag string
	Err error // why: one of releasesig's errors, or a key that cannot be read
}

func (e *SignatureError) Error() string {
	return fmt.Sprintf("release %s %v. This build of Factor installs only releases signed with Factor's release key, so it was refused and nothing was changed", e.Tag, e.Err)
}

func (e *SignatureError) Unwrap() error { return e.Err }

// verifySums checks the checksum list of release tag against the keys this
// build pins and returns the id of the key that signed it. It runs before a
// single line of the list is read for a digest: a list nobody vouched for is
// not evidence of anything, however well the binary matches it.
func verifySums(ctx context.Context, releases, tag string, sums []byte) (string, error) {
	// A build that pins no key cannot be protected this way: it has nothing
	// to check a signature against. Refusing every release instead would
	// strand every such install on the version it has — including the
	// upgrade to the build that finally pins a key. So it goes on trusting
	// SHA256SUMS alone, exactly as before signing existed, and does not even
	// ask for the signature, so the lookup costs what it always did.
	if len(releaseKeys) == 0 {
		return "", nil
	}
	ring, err := releasesig.ParseKeyring(releaseKeys)
	if err != nil {
		// Failing closed: a pinned key that cannot be read is still a
		// statement that releases must be signed. TestPinnedReleaseKeysParse
		// keeps one from ever shipping.
		return "", &SignatureError{Tag: tag, Err: fmt.Errorf("cannot be checked, because this build's pinned release key is malformed (%w)", err)}
	}
	resp, err := fetch(ctx, releases+"/download/"+tag+"/"+sigName)
	if err != nil {
		// Only a release that answers "no such file" is unsigned. A rate
		// limit or a dropped connection says nothing about the release, and
		// calling it unsigned would send someone looking for a forgery.
		var status *statusError
		if errors.As(err, &status) && status.code == http.StatusNotFound {
			return "", &SignatureError{Tag: tag, Err: fmt.Errorf("%w: it publishes no %s", releasesig.ErrNoSignature, sigName)}
		}
		return "", fmt.Errorf("fetching the %s of release %s: %w", sigName, tag, err)
	}
	defer resp.Body.Close()
	// One byte past the bound, so a file over it is seen to be over it
	// rather than cut down to a size that happens to parse.
	sig, err := io.ReadAll(io.LimitReader(resp.Body, releasesig.MaxSize+1))
	if err != nil {
		return "", fmt.Errorf("reading the %s of release %s: %w", sigName, tag, err)
	}
	id, err := releasesig.Verify(ring, tag, sumsName, sums, sig)
	if err != nil {
		return "", &SignatureError{Tag: tag, Err: err}
	}
	return id, nil
}

// vouched reports whether rel may be installed as far as signing goes:
// anything, in a build that pins no key; otherwise only a release a pinned
// key signed. Latest never resolves any other kind, so a release that names
// no such key was put together some other way — by hand, or read back from a
// check made by a build that pinned nothing — and is refused for the same
// reason a release without a checksum is.
func vouched(rel Release) error {
	if len(releaseKeys) == 0 {
		return nil
	}
	if ring, err := releasesig.ParseKeyring(releaseKeys); err == nil {
		if _, ok := ring[rel.Signer]; ok {
			return nil
		}
	}
	return &SignatureError{Tag: rel.Version, Err: errors.New("was never checked against this build's release key")}
}
