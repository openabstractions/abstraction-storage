package modelfiles

import (
	"context"
	"errors"

	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// DamageReports is the Disproved callback of a provider that read a model
// file whose bytes did not hash to its pinned SHA-256 digest, given in hex.
// Each report goes to inventory@1 ReportDamage on its own goroutine, so a
// running answer never waits for it; the inventory's owner hashes the file
// again and decides. inventory is resolved at each report. Against a
// runtime that answers unknown_method, earlier, when set, runs for the
// path, and one log line is written. No file is changed or removed here.
func DamageReports(ctx context.Context, inventory func() (*api.InventoryClient, error), earlier func(path string), logf func(string, ...any)) func(path, digest string) {
	return func(path, digest string) {
		if digest == "" {
			logf("storage: %s did not match its pin, and no pinned digest is known to report", path)
			return
		}
		go func() {
			if inventory == nil {
				logf("storage: %s did not match sha256:%s; no inventory is reachable to report it", path, digest)
				return
			}
			c, err := inventory()
			if err == nil {
				var report api.DamageReport
				report, err = c.WithContext(ctx).ReportDamage("sha256:"+digest, "")
				if err == nil {
					if outcome := report.Outcome; outcome != api.DamageReportOutcomeAccepted {
						logf("storage: the inventory answered %s to the report that %s did not match sha256:%s", outcome, path, digest)
					}
					return
				}
			}
			var service *api.ServiceError
			if errors.As(err, &service) && service.Code == api.ServiceErrorCodeUnknownMethod {
				if earlier != nil {
					earlier(path)
				}
				logf("storage: the runtime is of an earlier version and takes no damage report for %s", path)
				return
			}
			logf("storage: the report that %s did not match sha256:%s was not delivered: %v", path, digest, err)
		}()
	}
}
