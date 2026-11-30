package host

import (
	"testing"

	"outboard/internal/mac"
	"outboard/manifests"
)

func TestPinsOverlay(t *testing.T) {
	root := mac.Root{Dir: t.TempDir()}
	embedded := manifests.Versions()
	want := embedded.Brew["mise"]
	if want == "" {
		t.Fatal("mise is not pinned in versions.json")
	}
	if got := pins(root).Brew["mise"]; got != want {
		t.Fatalf("no overlay: got %s, want %s", got, want)
	}
	// A host-validated upgrade overrides the pin it replaced...
	writeOverlay(root, map[string]pinOverlay{"mise": {Version: "9999.1.1", Replaces: want, Kind: "brew"}})
	if got := pins(root).Brew["mise"]; got != "9999.1.1" {
		t.Fatalf("overlay not applied: got %s", got)
	}
	// ...but not once a release embeds a different pin.
	writeOverlay(root, map[string]pinOverlay{"mise": {Version: "9999.1.1", Replaces: "0.0.1", Kind: "brew"}})
	if got := pins(root).Brew["mise"]; got != want {
		t.Fatalf("stale overlay applied: got %s", got)
	}
}

func TestRank(t *testing.T) {
	if !(rank(Fail) > rank(Warn) && rank(Warn) > rank(OK) && rank(Manual) == rank(Warn)) {
		t.Fatal("rank order")
	}
}
