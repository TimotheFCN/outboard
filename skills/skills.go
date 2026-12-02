// Package skills embeds the agent skills in this directory, so `outboard
// setup` can install them for agent sessions on the Mac itself. Linux
// environments link them from a copy (docs/t3-code.md).
package skills

import "embed"

// FS holds <skill>/SKILL.md and its scripts.
//
//go:embed */*
var FS embed.FS
