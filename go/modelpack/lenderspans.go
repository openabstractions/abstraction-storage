package modelpack

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// OpenLenderRecords opens the span records a lender reads and writes: the
// spans folder of the model store under root when root is set, so the
// store's owner reads every proof the lender writes, also when the lender
// starts first; the spans folder under state otherwise. Records an earlier
// build wrote under state that the store lacks are copied into the store's
// folder in the background. A load never waits for
// that copy, which ends with ctx: a record not copied yet is proven again by the load that
// reads it. The old records stay where they are.
func OpenLenderRecords(ctx context.Context, root, state string, logf func(string, ...any)) (*modelfiles.SpanRecords, error) {
	own := filepath.Join(state, "spans")
	if root == "" {
		return modelfiles.OpenSpanRecords(own)
	}
	f := Folders(filepath.Clean(root))
	records, err := modelfiles.OpenSpanRecords(f.Spans)
	if err != nil {
		return nil, err
	}
	if st, err := os.Lstat(own); err == nil && st.IsDir() {
		go adoptSpanRecords(ctx, own, records, logf)
	}
	return records, nil
}

// adoptSpanRecords copies each record under dir that into lacks into into.
// A record into holds stays as it is: its bindings are newer than any the
// state folder kept.
func adoptSpanRecords(ctx context.Context, dir string, into *modelfiles.SpanRecords, logf func(string, ...any)) {
	old, err := modelfiles.OpenSpanRecords(dir)
	if err != nil {
		return
	}
	names, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return
	}
	copied := 0
	for _, name := range names {
		digest := "sha256:" + strings.TrimSuffix(filepath.Base(name), ".json")
		rec, ok := old.Lookup(digest)
		if !ok {
			continue
		}
		if _, ok := into.Lookup(digest); ok {
			continue
		}
		if err := into.Put(ctx, rec); err != nil {
			if logf != nil {
				logf("modelpack: the span record of %s stays in %s: %v", digest, dir, err)
			}
			continue
		}
		copied++
	}
	if copied > 0 && logf != nil {
		logf("modelpack: %d span records from %s are in the model store", copied, dir)
	}
}
