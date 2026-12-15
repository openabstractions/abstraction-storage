package storeconfig_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/openabstractions/abstraction-storage/go/storeconfig"
)

// TestSetupStoreDocumentBytesMatch090 pins the per-store document to the
// bytes 0.9.0's Setup wrote, which 0.9.0 and 0.9.0.4 read back.
func TestSetupStoreDocumentBytesMatch090(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	doc := storeconfig.SetupStoreDocument{ExtraRoots: []storeconfig.SetupStoreRoot{{
		Store: "oa-picture", Path: `C:\Users\p\AppData\Local\OpenAbstractions\pictures`, ExpectedFileKey: "volume:1/file:2",
		Files:  []storeconfig.PinnedFile{{Path: "flux/model.safetensors", Size: 7, SHA256: sha, Role: "weights"}, {Path: "flux/vae.safetensors", Size: 3, SHA256: sha}},
		Models: []storeconfig.PinnedModel{{Name: "flux", Files: []string{"flux/model.safetensors", "flux/vae.safetensors"}}},
	}}}
	got, err := doc.Encode()
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "extra_roots": [
    {
      "store": "oa-picture",
      "path": "C:\\Users\\p\\AppData\\Local\\OpenAbstractions\\pictures",
      "expected_file_key": "volume:1/file:2",
      "files": [
        {
          "path": "flux/model.safetensors",
          "size": 7,
          "sha256": "` + sha + `",
          "role": "weights"
        },
        {
          "path": "flux/vae.safetensors",
          "size": 3,
          "sha256": "` + sha + `"
        }
      ],
      "models": [
        {
          "name": "flux",
          "files": [
            "flux/model.safetensors",
            "flux/vae.safetensors"
          ]
        }
      ]
    }
  ]
}
`
	if string(got) != want {
		t.Fatalf("document\n%s\nwant\n%s", got, want)
	}
	folder := t.TempDir()
	quoted, _ := json.Marshal(folder)
	bare := storeconfig.SetupStoreDocument{ExtraRoots: []storeconfig.SetupStoreRoot{{Store: storeconfig.ChatStore("k"), Path: folder, ExpectedFileKey: "k"}}}
	got, err = bare.Encode()
	if err != nil || string(got) != "{\n  \"extra_roots\": [\n    {\n      \"store\": \""+storeconfig.ChatStore("k")+"\",\n      \"path\": "+string(quoted)+",\n      \"expected_file_key\": \"k\"\n    }\n  ]\n}\n" {
		t.Fatalf("chat document %q: %v", got, err)
	}
}

// TestSetupStoreDocumentRefusesWhat090Refused checks the catalogue rules the
// document carries.
func TestSetupStoreDocumentRefusesWhat090Refused(t *testing.T) {
	sha := strings.Repeat("0", 64)
	abs := t.TempDir()
	for name, root := range map[string]storeconfig.SetupStoreRoot{
		"store":    {Store: "oa-other", Path: abs, ExpectedFileKey: "k"},
		"relative": {Store: "oa-picture", Path: "m", ExpectedFileKey: "k"},
		"no key":   {Store: "oa-picture", Path: abs},
		"escape":   {Store: "oa-picture", Path: abs, ExpectedFileKey: "k", Files: []storeconfig.PinnedFile{{Path: "../x", Size: 1, SHA256: sha}}},
		"unpinned": {Store: "oa-picture", Path: abs, ExpectedFileKey: "k", Models: []storeconfig.PinnedModel{{Name: "x", Files: []string{"y"}}}},
	} {
		if _, err := (storeconfig.SetupStoreDocument{ExtraRoots: []storeconfig.SetupStoreRoot{root}}).Encode(); err == nil {
			t.Errorf("%s: encoded", name)
		}
	}
}
