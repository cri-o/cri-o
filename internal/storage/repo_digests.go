package storage

import (
	"go.podman.io/image/v5/docker/reference"
	"go.podman.io/image/v5/pkg/shortnames"
)

// PreferRequestedRepoDigest returns repoDigests with the entry matching
// userSpecifiedImage moved to the front: an exact repo@digest match if there
// is one, otherwise the first entry from the same repository. The input is
// returned unchanged if nothing matches, or if userSpecifiedImage is a short
// name, which CRI-O may have resolved through any search registry or alias.
//
// A deduplicated image can carry names from several repositories, and
// RepoDigests is sorted alphabetically. Without this, the first entry, which
// ends up in the container's imageRef, may name a repository the user never
// asked for. The digest part stays best effort: if several manifests of the
// same image were pulled from one repository, any of them may be picked.
func PreferRequestedRepoDigest(repoDigests []string, userSpecifiedImage string) []string {
	if len(repoDigests) < 2 || userSpecifiedImage == "" ||
		shortnames.IsShortName(userSpecifiedImage) {
		return repoDigests
	}

	requested, err := reference.ParseNormalizedNamed(userSpecifiedImage)
	if err != nil {
		return repoDigests
	}

	// Compare the digest on its own, so that name:tag@digest also matches.
	requestedCanonical, isCanonical := requested.(reference.Canonical)

	best := -1

	for i, repoDigest := range repoDigests {
		named, err := reference.ParseNormalizedNamed(repoDigest)
		if err != nil || named.Name() != requested.Name() {
			continue
		}

		if canonical, ok := named.(reference.Canonical); ok && isCanonical &&
			canonical.Digest() == requestedCanonical.Digest() {
			best = i

			break
		}

		if best == -1 {
			best = i
		}
	}

	if best <= 0 {
		return repoDigests
	}

	res := make([]string, 0, len(repoDigests))
	res = append(res, repoDigests[best])
	res = append(res, repoDigests[:best]...)

	return append(res, repoDigests[best+1:]...)
}
