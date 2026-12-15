package storeconfig_test

import (
	"strings"
	"testing"

	"github.com/openabstractions/abstraction-storage/go/storeconfig"
)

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
