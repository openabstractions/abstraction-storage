package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

type recheckingSource struct {
	fakeSource
	rechecks int
}

func (r *recheckingSource) Recheck(string, string) (api.SourcePage, error) {
	r.rechecks++
	return sourcePage(nil, nil, nil, nil, ""), nil
}

// A damage report from a caller the inventory gate refuses reads not_found
// before any source hears it.
func TestADamageReportPassesTheInventoryGateFirst(t *testing.T) {
	source := &recheckingSource{}
	refuse := func(context.Context, *identity.Peer, string) error { return errors.New("not admitted") }
	c := receiverWith(permit, refuse, DesignatedSource{Program: "/bin/inventoryd", Stores: []string{"lmstudio"}, Reader: source})
	report, err := c.ReportDamage("sha256:"+strings.Repeat("a", 64), "")
	if err != nil || report.Outcome != api.DamageReportOutcomeNotFound {
		t.Fatalf("a refused caller's report: %+v %v", report, err)
	}
	if source.rechecks != 0 {
		t.Fatalf("a refused report reached the source %d times", source.rechecks)
	}
}
