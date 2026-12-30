#!/usr/bin/env bash
# Releases a version of the thyra CLI: `just release 0.1.0`.
#
# It tags main's head thyra/v<version>, signed with your git signing key (GnuPG or SSH,
# as git is set up), and pushes main and the tag. The tag's message holds the release
# notes: the commits since the last release, grouped by their conventional-commit type,
# opened in your editor to tidy first. CI (.github/workflows/thyra.yaml) then tests it, on VMs too, and
# builds the binaries for Linux and macOS, and makes the GitHub release from the notes,
# with the binaries and their SHA256SUMS attached.
#
# The tag is thyra/v<version>, not v<version>, because the Go module is in thyra/: that
# is the tag Go looks for. Nothing in the repository holds the version, so there is
# nothing to bump: the build takes it from the tag.
set -euo pipefail

die() { echo "$*" >&2; exit 1; }

version=${1:?usage: just release <version>, e.g. just release 0.1.0}
version=${version#thyra/}
version=${version#v}
tag="thyra/v$version"

[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] \
  || die "not a version: $version (want e.g. 0.1.0, or 0.1.0-rc.1 for a pre-release)"
[[ "$(git branch --show-current)" == main ]] || die "check out main first"
[[ -z "$(git status --porcelain)" ]] || die "commit or stash your changes first"

echo "Fetching main and the tags from origin..."
git fetch --quiet --tags origin main
git merge-base --is-ancestor origin/main HEAD || die "main is behind origin/main: git pull first"
! git rev-parse --quiet --verify "refs/tags/$tag" > /dev/null || die "$tag already exists"

previous=$(git describe --tags --abbrev=0 --match 'thyra/v*' 2> /dev/null || true)
if [[ -n "$previous" && "$(git rev-parse "$previous^{commit}")" == "$(git rev-parse HEAD)" ]]; then
  die "nothing to release: HEAD is $previous"
fi

# The notes: what changed since the last release, oldest first, grouped by the commits'
# conventional-commit types: "feat(hardware): report" becomes "- **hardware**: report"
# under Features, and the rest keep their type, as "- docs: ...".
notes=$(mktemp)
trap 'rm -f "$notes"' EXIT
breaking=() features=() fixes=() other=()
re='^([a-z]+)(\(([^)]*)\))?(!)?: (.*)$'
while IFS= read -r subject; do
  [[ -n "$subject" ]] || continue
  if [[ "$subject" =~ $re ]]; then
    type=${BASH_REMATCH[1]} scope=${BASH_REMATCH[3]} bang=${BASH_REMATCH[4]}
    line="- ${scope:+**$scope**: }${BASH_REMATCH[5]}"
  else
    type="" bang="" line="- $subject"
  fi
  if [[ -n "$bang" ]]; then breaking+=("$line")
  elif [[ "$type" == feat ]]; then features+=("$line")
  elif [[ "$type" == fix ]]; then fixes+=("$line")
  else other+=("- $subject") # docs, ci, build, ...: the type says what kind
  fi
done < <(git log --reverse --no-merges --format=%s ${previous:+"$previous.."}HEAD)
section() {
  local title=$1
  shift
  [[ $# -gt 0 ]] || return 0
  printf '### %s\n\n' "$title"
  printf '%s\n' "$@"
  echo
}
{
  echo "Thyra $version"
  echo
  echo "## Changes${previous:+ since ${previous#thyra/}}"
  echo
  section "Breaking changes" ${breaking[@]+"${breaking[@]}"}
  section "Features" ${features[@]+"${features[@]}"}
  section "Fixes" ${fixes[@]+"${fixes[@]}"}
  section "Other changes" ${other[@]+"${other[@]}"}
} > "$notes"
# Without the blank lines at the end, which the tag would keep.
printf '%s\n' "$(cat "$notes")" > "$notes.tmp" && mv "$notes.tmp" "$notes"

# --edit opens the notes to tidy; --cleanup=verbatim keeps the headings, which start with
# the # git would otherwise take for a comment. Signing asks for your key's passphrase.
echo "Opening the release notes in your editor; save and close to sign the tag."
git tag --sign --edit --cleanup=verbatim --file "$notes" "$tag"
git --no-pager log --oneline --decorate -1
echo
read -rp "Push main and $tag to origin? [y/N] " answer
repo=$(git remote get-url origin | sed -E 's#^(ssh://)?(git@github\.com[:/]|https://github\.com/)##; s#\.git$##')
if [[ "$answer" == [yY] ]]; then
  git push --atomic origin main "$tag"
  echo "CI now tests and builds it, and publishes the release with the binaries. That takes about 40 minutes,"
  echo "unless this commit has already passed everything on VMs:"
  echo "  https://github.com/$repo/actions/workflows/thyra.yaml"
  echo "  https://github.com/$repo/releases/tag/$tag (once CI is done)"
else
  echo "Not pushed. Later: git push --atomic origin main $tag"
  echo "Or drop the tag: git tag -d $tag"
fi
