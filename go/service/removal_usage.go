package service

import (
	"encoding/hex"

	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

func hexMAC(mac []byte) string { return hex.EncodeToString(mac) }

// Usage answers content-remover@1 Usage: each program's share of the
// runtime's content under the operator's read admission (STO-W16). It reads
// and asks nothing more.
func (c removalReceiver) Usage() (api.StoreUsageResult, error) {
	switch (removalSource{c}).access() {
	case "":
	case "unavailable":
		return api.StoreUsageResult{Outcome: api.StoreUsageOutcomeUnavailable}, nil
	default:
		return api.StoreUsageResult{Outcome: api.StoreUsageOutcomeForbidden}, nil
	}
	if c.writers == nil {
		return api.StoreUsageResult{Outcome: api.StoreUsageOutcomeUnavailable}, nil
	}
	usage, ok := c.writers.storeUsage(c.ctx, c.removal.store.List)
	if !ok {
		return api.StoreUsageResult{Outcome: api.StoreUsageOutcomeUnavailable}, nil
	}
	return api.StoreUsageResult{Outcome: api.StoreUsageOutcomeAvailable, Usage: &usage}, nil
}
