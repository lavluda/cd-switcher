#!/usr/bin/env bash
# Build, sign, notarize and publish the macOS release on this Mac.
#
# Usage: scripts/release-macos.sh vX.Y.Z [--no-upload]
#
# Builds the tagged commit in a temporary worktree (local changes are never
# shipped), then uploads cd-switcher-darwin-universal.dmg to the GitHub release
# and bumps the cask in lavluda/homebrew-tap. --no-upload stops after the dmg.
#
# Apple credentials come from ~/.dbhome/apple.env (shared with DBHome; override
# with CDS_APPLE_ENV_FILE): APPLE_SIGNING_IDENTITY (Developer ID Application),
# APPLE_ID, APPLE_PASSWORD (app-specific password), APPLE_TEAM_ID.
set -euo pipefail

TAG="${1:-}"
UPLOAD=1
[ "${2:-}" = "--no-upload" ] && UPLOAD=0
[[ "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+ ]] || { echo "usage: $0 vX.Y.Z [--no-upload]" >&2; exit 2; }
[ "$(uname -s)" = Darwin ] || { echo "run this on macOS" >&2; exit 1; }

ENV_FILE="${CDS_APPLE_ENV_FILE:-$HOME/.dbhome/apple.env}"
# shellcheck disable=SC1090
[ -f "$ENV_FILE" ] && source "$ENV_FILE"
for v in APPLE_SIGNING_IDENTITY APPLE_ID APPLE_PASSWORD APPLE_TEAM_ID; do
  [ -n "${!v:-}" ] || { echo "$v is not set (expected in $ENV_FILE)" >&2; exit 1; }
done

REPO="$(cd "$(dirname "$0")/.." && pwd)"
git -C "$REPO" fetch --tags --quiet origin
git -C "$REPO" rev-parse -q --verify "refs/tags/$TAG" >/dev/null || { echo "tag $TAG not found" >&2; exit 1; }

WORK="$(mktemp -d)"
cleanup() { git -C "$REPO" worktree remove --force "$WORK/src" 2>/dev/null || true; rm -rf "$WORK"; }
trap cleanup EXIT
git -C "$REPO" worktree add --detach --quiet "$WORK/src" "refs/tags/$TAG"
cd "$WORK/src"

# Without this, cgo objects target the build host's macOS and the app refuses
# to launch on anything older. Matches LSMinimumSystemVersion below.
export MACOSX_DEPLOYMENT_TARGET=11.0 CGO_ENABLED=1
CGO_CFLAGS="-arch arm64" CGO_LDFLAGS="-arch arm64" GOARCH=arm64 \
  go build -trimpath -ldflags "-s -w -X main.version=$TAG" -o cd-switcher-arm64 .
CGO_CFLAGS="-arch x86_64" CGO_LDFLAGS="-arch x86_64" GOARCH=amd64 \
  go build -trimpath -ldflags "-s -w -X main.version=$TAG" -o cd-switcher-amd64 .
lipo -create -output cd-switcher cd-switcher-arm64 cd-switcher-amd64
lipo -info cd-switcher

go run ./cmd/genicon icon.png
mkdir icon.iconset
gen() { sips -z "$1" "$1" icon.png --out "icon.iconset/$2" >/dev/null 2>&1; }
gen 16 icon_16x16.png;     gen 32 icon_16x16@2x.png
gen 32 icon_32x32.png;     gen 64 icon_32x32@2x.png
gen 128 icon_128x128.png;  gen 256 icon_128x128@2x.png
gen 256 icon_256x256.png;  gen 512 icon_256x256@2x.png
gen 512 icon_512x512.png;  gen 1024 icon_512x512@2x.png
iconutil -c icns icon.iconset -o icon.icns

APP="CD-Switcher.app"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
cp cd-switcher "$APP/Contents/MacOS/cd-switcher"
cp icon.icns "$APP/Contents/Resources/icon.icns"
cat > "$APP/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleName</key><string>CD-Switcher</string>
  <key>CFBundleDisplayName</key><string>CD-Switcher</string>
  <key>CFBundleIdentifier</key><string>com.lavluda.cd-switcher</string>
  <key>CFBundleExecutable</key><string>cd-switcher</string>
  <key>CFBundleIconFile</key><string>icon</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>$TAG</string>
  <key>CFBundleVersion</key><string>$TAG</string>
  <key>LSMinimumSystemVersion</key><string>11.0</string>
  <key>LSUIElement</key><true/>
  <key>CFBundleURLTypes</key><array><dict>
    <key>CFBundleURLName</key><string>com.lavluda.cd-switcher</string>
    <key>CFBundleURLSchemes</key><array><string>cdswitcher</string></array>
  </dict></array>
  <key>NSHighResolutionCapable</key><true/>
</dict></plist>
PLIST
plutil -lint "$APP/Contents/Info.plist"

codesign --force --options runtime --timestamp --sign "$APPLE_SIGNING_IDENTITY" "$APP/Contents/MacOS/cd-switcher"
codesign --force --options runtime --timestamp --sign "$APPLE_SIGNING_IDENTITY" "$APP"
codesign --verify --strict --verbose=2 "$APP"

DMG="cd-switcher-darwin-universal.dmg"
mkdir dmgroot
cp -R "$APP" dmgroot/
ln -s /Applications dmgroot/Applications
hdiutil create -volname "CD-Switcher" -srcfolder dmgroot -ov -format UDZO "$DMG"
codesign --force --timestamp --sign "$APPLE_SIGNING_IDENTITY" "$DMG"

xcrun notarytool submit "$DMG" --apple-id "$APPLE_ID" --password "$APPLE_PASSWORD" \
  --team-id "$APPLE_TEAM_ID" --wait --output-format json | tee notary.json
grep -q '"status" *: *"Accepted"' notary.json || { echo "notarization was not accepted" >&2; exit 1; }
xcrun stapler staple "$DMG"
spctl --assess --type open --context context:primary-signature --verbose=2 "$DMG"

OUT="$REPO/dist"
mkdir -p "$OUT"
cp "$DMG" "$OUT/"
echo "Built $OUT/$DMG"
[ "$UPLOAD" = 1 ] || exit 0

gh release upload "$TAG" "$OUT/$DMG" --clobber -R lavluda/cd-switcher

version="${TAG#v}"
sha=$(shasum -a 256 "$OUT/$DMG" | awk '{print $1}')
gh repo clone lavluda/homebrew-tap "$WORK/tap" -- --depth 1 --quiet
cask="$WORK/tap/Casks/cd-switcher.rb"
sed -i '' "s/^  version \".*\"/  version \"${version}\"/" "$cask"
sed -i '' "s/^  sha256 \".*\"/  sha256 \"${sha}\"/" "$cask"
git -C "$WORK/tap" add Casks/cd-switcher.rb
if git -C "$WORK/tap" diff --cached --quiet; then
  echo "Homebrew cask already at $TAG"
else
  git -C "$WORK/tap" -c user.name="S M Ibrahim" -c user.email="smibrahim@gmail.com" \
    commit --quiet -m "Brew cask update for cd-switcher version ${TAG}"
  git -C "$WORK/tap" push --quiet origin HEAD
  echo "Homebrew cask updated to $TAG"
fi
