// Package manifests embeds the host manifests so `setup` and `doctor` ship
// inside the single outboard binary.
package manifests

import (
	_ "embed"
	"encoding/json"
)

//go:embed Brewfile
var Brewfile []byte

//go:embed versions.json
var versionsJSON []byte

// Pinned is versions.json: what outboard was validated with. doctor
// reports drift; nothing ever upgrades automatically.
type Pinned struct {
	Brew       map[string]string `json:"brew"`
	NPM        map[string]string `json:"npm"`
	Xcode      string            `json:"xcode"`
	TCCHolders []string          `json:"tcc_holders"`
}

func Versions() Pinned {
	var p Pinned
	if err := json.Unmarshal(versionsJSON, &p); err != nil {
		panic("manifests/versions.json: " + err.Error())
	}
	return p
}
