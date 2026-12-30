#!/bin/sh
# Upload the iOS app to TestFlight, for internal testers only: archive a
# Release build of the current commit, and have it signed for App Store
# Connect and uploaded with the API key that ios/Local.xcconfig names
# (ASC_KEY_ID, ASC_ISSUER_ID), whose file is
# ~/.appstoreconnect/private_keys/AuthKey_<ASC_KEY_ID>.p8. The key needs the
# Admin role: Apple signs with a distribution certificate it keeps itself,
# and lets no lesser key use it. `make testflight` runs `make ios` first.
#
# With the argument `adhoc` (`make adhoc`), nothing is uploaded: the build is
# signed for the devices registered with the team, as ios/build/adhoc/gst.ipa,
# and handed to the command that ADHOC_PUBLISH in ios/Local.xcconfig names.
set -eu

mode=${1:-testflight}
case $mode in
testflight) method=app-store-connect destination=upload ;;
adhoc) method=release-testing destination=export ;;
*) echo "usage: ios/testflight.sh [adhoc]" >&2; exit 2 ;;
esac

cd "$(dirname "$0")/.."
out=ios/build/$mode

# What testers get must be a commit, which the last line names.
if [ -n "$(git status --porcelain)" ]; then
	echo "error: commit first: devices get a commit, and the tree has changes" >&2
	exit 1
fi

setting() { sed -n "s/^$1 *= *//p" ios/Local.xcconfig | tail -n 1; }
key=$(setting ASC_KEY_ID)
issuer=$(setting ASC_ISSUER_ID)
team=$(setting DEVELOPMENT_TEAM)
if [ -z "$key" ] || [ -z "$issuer" ] || [ -z "$team" ]; then
	echo "error: set DEVELOPMENT_TEAM, ASC_KEY_ID, and ASC_ISSUER_ID in ios/Local.xcconfig" >&2
	exit 1
fi
keyfile=$HOME/.appstoreconnect/private_keys/AuthKey_$key.p8
[ -f "$keyfile" ] || { echo "error: no API key at $keyfile" >&2; exit 1; }

# App Store Connect takes a build number once, and the same commit is
# uploaded again when its build is about to expire: the time always grows.
number=$(date -u +%Y%m%d%H%M)

rm -rf "$out"
mkdir -p "$out"
# Unsigned: signing here would take a development certificate, and a CI
# machine would make a new one in the account on every run.
xcodebuild -project ios/Gst.xcodeproj -scheme Gst -configuration Release \
	-destination 'generic/platform=iOS' -archivePath "$out/Gst.xcarchive" \
	-derivedDataPath ios/build/DerivedData COMPILER_INDEX_STORE_ENABLE=NO \
	CODE_SIGNING_ALLOWED=NO CURRENT_PROJECT_VERSION="$number" -quiet archive

# The export below signs for real, and takes the entitlements from the
# signature it finds: give each bundle one that belongs to nobody.
app=$out/Gst.xcarchive/Products/Applications/gst.app
group=$(plutil -extract GstAppGroup raw "$app/Info.plist")
# sign BUNDLE ENTITLEMENTS
sign() {
	sed "s/\$(GST_APP_GROUP)/$group/" "ios/build/$2" >"$out/$2"
	if grep -q '\$(' "$out/$2"; then
		echo "error: a variable in $2 that this script does not know" >&2
		exit 1
	fi
	codesign --force --sign - --generate-entitlement-der --entitlements "$out/$2" "$1"
}
sign "$app/PlugIns/Tunnel.appex" Tunnel.entitlements
sign "$app" App.entitlements

options=
if [ "$mode" = testflight ]; then
	options='<key>manageAppVersionAndBuildNumber</key><false/><key>testFlightInternalTestingOnly</key><true/>'
fi
cat >"$out/ExportOptions.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>method</key><string>$method</string>
	<key>destination</key><string>$destination</string>
	<key>teamID</key><string>$team</string>
	<key>signingStyle</key><string>automatic</string>
	$options
</dict>
</plist>
PLIST
xcodebuild -exportArchive -archivePath "$out/Gst.xcarchive" \
	-exportOptionsPlist "$out/ExportOptions.plist" -exportPath "$out" -allowProvisioningUpdates \
	-authenticationKeyPath "$keyfile" -authenticationKeyID "$key" -authenticationKeyIssuerID "$issuer"
if [ "$mode" = adhoc ]; then
	echo "built $out/gst.ipa: build $number ($(git rev-parse --short HEAD))"
	publish=$(setting ADHOC_PUBLISH)
	[ -z "$publish" ] || "$publish" "$out/gst.ipa"
	exit 0
fi
echo "uploaded build $number ($(git rev-parse --short HEAD)); App Store Connect processes it before TestFlight offers it"
