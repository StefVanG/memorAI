#!/bin/sh
# Prints the Homebrew formula for a version tag to stdout, ready for
# the tap's Library/Formula/memorai.rb. The sums file is a release's
# SHA256SUMS; any of the four tarballs missing from it fails the
# script. The formula downloads the release tarballs, so installing
# needs no Go.
#
#   scripts/brew-formula.sh <tag> <SHA256SUMS>

set -eu

if [ $# -ne 2 ]; then
  echo "usage: brew-formula.sh <tag> <SHA256SUMS>" >&2
  exit 2
fi

tag=$1
sums=$2

if [ ! -f "$sums" ]; then
  echo "brew-formula: no such file: $sums" >&2
  exit 1
fi

# The tag and the sums go into Ruby source: accept only a release
# tag and 64-hex digests, never arbitrary text.
if ! printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$'; then
  echo "brew-formula: not a release tag: $tag" >&2
  exit 1
fi

ver=${tag#v}
base="https://github.com/StefVanG/memorAI/releases/download"

# get_sum <tarball file name>: the checksum the sums file holds for
# it, or a failure naming the missing tarball.
get_sum() {
  sum=$(awk -v name="$1" '$2 == name { print $1; exit }' "$sums")
  if [ -z "$sum" ]; then
    echo "brew-formula: $sums has no checksum for $1" >&2
    exit 1
  fi
  if ! printf '%s\n' "$sum" | grep -Eq '^[0-9a-f]{64}$'; then
    echo "brew-formula: $sums has no valid sha256 for $1" >&2
    exit 1
  fi
  printf '%s\n' "$sum"
}

darwin_arm64=$(get_sum "memorai_${ver}_darwin_arm64.tar.gz")
darwin_amd64=$(get_sum "memorai_${ver}_darwin_amd64.tar.gz")
linux_arm64=$(get_sum "memorai_${ver}_linux_arm64.tar.gz")
linux_amd64=$(get_sum "memorai_${ver}_linux_amd64.tar.gz")

cat <<EOF
class Memorai < Formula
  desc "Local memory for coding agents that you govern"
  homepage "https://github.com/StefVanG/memorAI"
  version "${ver}"
  license "AGPL-3.0-or-later"

  on_macos do
    on_arm do
      url "${base}/${tag}/memorai_${ver}_darwin_arm64.tar.gz"
      sha256 "${darwin_arm64}"
    end
    on_intel do
      url "${base}/${tag}/memorai_${ver}_darwin_amd64.tar.gz"
      sha256 "${darwin_amd64}"
    end
  end

  on_linux do
    on_arm do
      url "${base}/${tag}/memorai_${ver}_linux_arm64.tar.gz"
      sha256 "${linux_arm64}"
    end
    on_intel do
      url "${base}/${tag}/memorai_${ver}_linux_amd64.tar.gz"
      sha256 "${linux_amd64}"
    end
  end

  def install
    bin.install "memorai"
  end

  test do
    ENV["MEMORAI_HOME"] = (testpath/"mh").to_s
    # On a terminal init asks which folders hold your repos; brew test
    # may run on one, so stdin is empty and init takes the defaults.
    shell_output("#{bin}/memorai init </dev/null")
    assert_path_exists testpath/"mh/config.json"
    assert_match version.to_s, shell_output("#{bin}/memorai version")
  end
end
EOF
