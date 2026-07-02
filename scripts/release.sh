#!/usr/bin/env bash
# Release anywhered: cross-compile binaries, tag, GitHub release, bump the tap.
#   scripts/release.sh            # auto-bump patch
#   scripts/release.sh 0.2.0
set -euo pipefail
cd "$(dirname "$0")/.."
REPO="liliang-cn/anywhered"; TAP="liliang-cn/homebrew-anywhere"
if [ "$#" -ge 1 ]; then VER="${1#v}"; else
  last=$(git tag --list 'v*' | sort -V | tail -1); IFS=. read -r a b c <<<"${last#v}"; VER="$a.$b.$((c+1))"; fi
TAG="v$VER"; echo "▶ anywhered $TAG"
[ -z "$(git status --porcelain)" ] || { echo "✗ tree not clean"; exit 1; }
OUT="$(mktemp -d)"
for pair in "darwin arm64" "darwin amd64" "linux arm64" "linux amd64"; do
  read -r os arch <<<"$pair"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "-s -w" -o "$OUT/anywhered" ./cmd/anywhered
  tar -C "$OUT" -czf "$OUT/anywhered-$VER-$os-$arch.tar.gz" anywhered; rm -f "$OUT/anywhered"
done
git tag "$TAG" -m "anywhered $VER"; git push origin HEAD --tags
gh release create "$TAG" --repo "$REPO" --title "anywhered $VER" \
  --notes "Daemon for the Anywhere app. Prebuilt macOS/Linux (arm64/amd64)." "$OUT"/anywhered-"$VER"-*.tar.gz
sha(){ shasum -a 256 "$OUT/anywhered-$VER-$1-$2.tar.gz" | awk '{print $1}'; }
dl(){ echo "https://github.com/$REPO/releases/download/$TAG/anywhered-$VER-$1-$2.tar.gz"; }
F="$(mktemp)"; cat > "$F" <<RB
class Anywhered < Formula
  desc "Daemon that runs and controls AI coding agents for the Anywhere app"
  homepage "https://github.com/$REPO"
  version "$VER"
  license "MIT"
  on_macos do
    on_arm do
      url "$(dl darwin arm64)"
      sha256 "$(sha darwin arm64)"
    end
    on_intel do
      url "$(dl darwin amd64)"
      sha256 "$(sha darwin amd64)"
    end
  end
  on_linux do
    on_arm do
      url "$(dl linux arm64)"
      sha256 "$(sha linux arm64)"
    end
    on_intel do
      url "$(dl linux amd64)"
      sha256 "$(sha linux amd64)"
    end
  end
  def install
    bin.install "anywhered"
  end
  test do
    assert_match "anywhere", shell_output("#{bin}/anywhered pair 2>&1")
  end
end
RB
cursha=$(gh api "repos/$TAP/contents/Formula/anywhered.rb" --jq '.sha')
gh api -X PUT "repos/$TAP/contents/Formula/anywhered.rb" -f message="anywhered $VER" \
  -f content="$(base64 -i "$F")" -f sha="$cursha" >/dev/null
echo "✓ anywhered $VER released — brew upgrade anywhered"
