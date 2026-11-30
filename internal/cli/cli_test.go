package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPatchManifest(t *testing.T) {
	p := filepath.Join(t.TempDir(), "versions.json")
	in := "{\n  \"_comment\": \"keep me\",\n  \"brew\": {\n    \"pueue\": \"4.0.5\",\n    \"mise\": \"2026.11.14\"\n  }\n}\n"
	os.WriteFile(p, []byte(in), 0o644)
	if err := patchManifest(p, "mise", "2026.11.14", "2026.11.15"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	want := "{\n  \"_comment\": \"keep me\",\n  \"brew\": {\n    \"pueue\": \"4.0.5\",\n    \"mise\": \"2026.11.15\"\n  }\n}\n"
	if string(b) != want {
		t.Fatalf("got\n%s", b)
	}
	if err := patchManifest(p, "mise", "2026.11.14", "x"); err == nil {
		t.Fatal("expected an error when the old pin is absent")
	}
}
