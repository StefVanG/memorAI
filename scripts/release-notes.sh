#!/bin/sh
# Release notes for a version tag: the CHANGELOG section's lines —
# the lines after the "## <tag>" heading, up to the next "## "
# heading (a "### " subheading does not end the section). A tag with
# no section fails: a release without notes is a mistake.
#
#   scripts/release-notes.sh <tag> <changelog>

set -eu

if [ $# -ne 2 ]; then
  echo "usage: release-notes.sh <tag> <changelog>" >&2
  exit 2
fi

tag=$1
changelog=$2

if [ ! -f "$changelog" ]; then
  echo "release-notes: no such file: $changelog" >&2
  exit 1
fi

awk -v tag="$tag" -v file="$changelog" '
  !found {
    prefix = "## " tag
    if (index($0, prefix) == 1) {
      rest = substr($0, length(prefix) + 1)
      # The tag is a whole word: "## v0.1.0" must not match the tag
      # v0.1, nor "## v0.1.0-x" the tag v0.1.0.
      if (rest == "" || substr(rest, 1, 1) == " ") {
        found = 1
      }
    }
    next
  }
  index($0, "## ") == 1 { exit }
  { print }
  END {
    if (!found) {
      printf "release-notes: no \"## %s\" section in %s\n", tag, file > "/dev/stderr"
      exit 1
    }
  }
' "$changelog"
