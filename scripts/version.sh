#!/bin/sh
# Prints the build version. A dirty tree gets a hash of its sources so
# that two different dirty builds never share a version (the Mac installs one
# binary per version and would otherwise keep running a stale one).
cd "$(dirname "$0")/.." || exit 1
v=$(git describe --tags --always --dirty 2>/dev/null || echo v0.0.0-dev)
case "$v" in
*-dirty)
	h=$(find app cmd internal skills -type f | sort | xargs cat go.mod | shasum | cut -c1-8)
	echo "$v.$h"
	;;
*) echo "$v" ;;
esac
