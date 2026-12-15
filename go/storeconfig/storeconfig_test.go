package storeconfig_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/openabstractions/abstraction-storage/go/storeconfig"
)

// TestStoreSettingsKeepTheirSavedNames pins the names 0.9.0 and 0.9.0.4 wrote
// into saved settings and manifests.
func TestStoreSettingsKeepTheirSavedNames(t *testing.T) {
	if storeconfig.StoreRootsKey != "storage.local_store_roots" || storeconfig.SetupPictureStore != "oa-picture" {
		t.Fatal(storeconfig.StoreRootsKey, storeconfig.SetupPictureStore)
	}
	if !slices.Equal(storeconfig.ConfigKeys(), []string{"storage.local_store_roots"}) {
		t.Fatal(storeconfig.ConfigKeys())
	}
	want := []string{"weights", "projector", "weights.config", "template", "vae", "text_encoder", "audio_vae", "upscaler"}
	if !slices.Equal(storeconfig.LentRoles, want) {
		t.Fatal(storeconfig.LentRoles)
	}
}

// TestDigestRecordStaysWhereEarlierReleasesWroteIt checks the digest record
// path 0.9.0 and 0.9.0.4 wrote on each system.
func TestDigestRecordStaysWhereEarlierReleasesWroteIt(t *testing.T) {
	env := func(k string) string { return map[string]string{"LOCALAPPDATA": `C:\Users\p\AppData\Local`}[k] }
	cases := map[string]string{
		"windows": filepath.Join(`C:\Users\p\AppData\Local`, "OpenAbstractions", "providers", "inventoryd", "digests.json"),
		"darwin":  filepath.Join("/home/p", "Library", "Application Support", "OpenAbstractions", "providers", "inventoryd", "digests.json"),
		"linux":   filepath.Join("/home/p", ".local", "share", "OpenAbstractions", "providers", "inventoryd", "digests.json"),
	}
	for goos, want := range cases {
		if got := storeconfig.DigestRecordPath(goos, "/home/p", env); got != want {
			t.Errorf("%s: %q, wanted %q", goos, got, want)
		}
	}
}
