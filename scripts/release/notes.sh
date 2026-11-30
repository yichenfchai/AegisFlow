#!/usr/bin/env bash
# Release-notes extraction and release-identity check for one version.
#
# Usage: scripts/release/notes.sh vX.Y.Z
#
# Verifies that the requested tag
#   * is a plain SemVer tag (v<major>.<minor>.<patch>, no pre-release suffix),
#   * matches the repository root VERSION file, and
#   * has a non-empty "## [X.Y.Z]" section in CHANGELOG.md,
# then prints that changelog section on stdout (nothing else) so the release
# workflow can use it as the GitHub Release body. A mismatch is a hard failure:
# a release must never be built from a tree whose VERSION/CHANGELOG disagree
# with the tag (see RELEASING.md).
set -euo pipefail

usage() {
	printf 'usage: %s vX.Y.Z\n' "$0" >&2
	exit 2
}

if [ "$#" -ne 1 ] || [ -z "$1" ]; then
	usage
fi
tag="$1"

# Plain SemVer only: pre-release/build suffixes are rejected rather than
# silently producing Linux-style version strings in URLs and file names.
if ! printf '%s' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; then
	printf 'error: release tag %q must match vX.Y.Z (SemVer, no pre-release suffix)\n' "$tag" >&2
	exit 1
fi
version="${tag#v}"

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
version_file="$repo_root/VERSION"
changelog_file="$repo_root/CHANGELOG.md"

if [ ! -f "$version_file" ]; then
	printf 'error: %s is missing; bump it in the release PR before tagging\n' "$version_file" >&2
	exit 1
fi
if [ ! -f "$changelog_file" ]; then
	printf 'error: %s is missing\n' "$changelog_file" >&2
	exit 1
fi

# Tolerate only surrounding whitespace in VERSION (trailing newline included).
file_version="$(tr -d '[:space:]' <"$version_file")"
if [ "$file_version" != "$version" ]; then
	printf 'error: VERSION is %q but the release tag is %q; bump VERSION in a PR first\n' \
		"$file_version" "$tag" >&2
	exit 1
fi

# Extract the section header "## [X.Y.Z]" (optionally followed by " - date")
# up to the next "## " header. Trailing blank lines are trimmed so the release
# body does not end with a run of empty lines.
notes="$(awk -v want="## [$version]" '
	index($0, want) == 1 { inside = 1; next }
	inside && /^## / { exit }
	inside { print }
' "$changelog_file" | awk '
	{ lines[NR] = $0 }
	END {
		first = 1
		last = NR
		while (first <= last && lines[first] ~ /^[[:space:]]*$/) first++
		while (last >= first && lines[last] ~ /^[[:space:]]*$/) last--
		for (i = first; i <= last; i++) print lines[i]
	}')"

if [ -z "$(printf '%s' "$notes" | tr -d '[:space:]')" ]; then
	printf 'error: CHANGELOG.md has no non-empty "## [%s]" section; document the release before tagging\n' \
		"$version" >&2
	exit 1
fi

printf '%s\n' "$notes"
