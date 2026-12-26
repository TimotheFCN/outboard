// Package app embeds the sources of Outboard.app, the one signed app that
// holds macOS's permissions, and of the virtual display it runs. Setup
// compiles them on the Mac.
package app

import _ "embed"

//go:embed native/agent.m
var Agent []byte

//go:embed native/vdisplay.m
var Display []byte
