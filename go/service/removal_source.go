package service

import (
	"crypto/hmac"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
	"time"

	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	contentdigest "github.com/openabstractions/abstraction-storage/go/digest"
)

// RemovalNeedsAdministrator is a private catalogue status for a proved file
// whose native deletion access was refused.
const RemovalNeedsAdministrator = "needs administrator"

// RemovalInventoryGuarantee distinguishes the private operator catalogue from
// declared provider sources. Its admission remains at the receiving service.
const RemovalInventoryGuarantee = "openabstractions.storage.removal-inventory"

// removalSource exposes a bounded native-store listing to the bound operator
// over the existing InventorySource codec. Public Inventory uses its own
// unchanged designated source list.
type removalSource struct{ removalReceiver }

// access is the operator's read admission: listing candidates and usage
// removes nothing and asks nothing (STO-W16).
func (s removalSource) access() string {
	o := s.removal.options
	read := o.Read
	if read == nil {
		read = o.Gate
	}
	if status := decide(s.ctx, s.scope, read, s.peer, RemovalAccount); status != "" {
		return status
	}
	return decide(s.ctx, s.scope, read, s.peer, "store:"+s.removal.store.Name())
}

func (s removalSource) sourceStore() api.Store {
	return api.Store{Name: s.removal.store.Name(), Program: "openabstractions", Locator: s.removal.store.Name(),
		Rule: "committed runtime content", Present: true, Errors: []api.StoreError{}, Placement: api.PlacementLocal}
}

func (s removalSource) Describe() (api.SourceDescription, error) {
	out := api.SourceDescription{Stores: []api.Store{}, Schemes: []string{}, Capabilities: []string{}}
	switch s.access() {
	case "":
		out.Outcome = api.SourceDescriptionOutcomeDescribed
		out.Name = s.removal.store.Name()
		out.Stores = append(out.Stores, s.sourceStore())
		if s.removal.options.Models != nil {
			out.Stores = append(out.Stores, s.modelStore())
		}
		out.Capabilities = []string{"snapshot", "verify"}
	case "unavailable":
		out.Outcome = api.SourceDescriptionOutcomeUnavailable
	default:
		out.Outcome = api.SourceDescriptionOutcomeForbidden
	}
	return out, nil
}

func removalSourcePage(outcome api.SourcePageOutcome) api.SourcePage {
	return api.SourcePage{Outcome: outcome, Stores: []api.Store{}, Manifests: []api.ManifestHolders{},
		Objects: []api.ObjectHolders{}, Dangling: []api.Dangling{}, Changes: []api.SourceChange{}}
}

func removalSourceObject(name, digest string, size int64, modified time.Time) api.ObjectHolders {
	return api.ObjectHolders{Store: name, Holds: []api.Hold{}, Object: api.Object{
		Locator: digest, Digest: digest, Size: size, Evidence: api.EvidenceNamed, Modified: modified.Format(time.RFC3339Nano),
	}}
}

func (s removalSource) Snapshot(continuation string, limit int64) (api.SourcePage, error) {
	if len(continuation) > 160 || limit < 1 || limit > MaxInventoryPage {
		return removalSourcePage(api.SourcePageOutcomeInvalid), nil
	}
	switch s.access() {
	case "forbidden":
		return removalSourcePage(api.SourcePageOutcomeForbidden), nil
	case "unavailable":
		return removalSourcePage(api.SourcePageOutcomeUnavailable), nil
	}
	after, valid := s.readCursor(continuation)
	if !valid {
		return removalSourcePage(api.SourcePageOutcomeInvalid), nil
	}
	refs, err := s.removal.store.List(MaxInventoryRecords)
	if err != nil {
		return removalSourcePage(api.SourcePageOutcomeUnavailable), nil
	}
	listed := make([]listedRemoval, 0, len(refs))
	for _, ref := range refs {
		listed = append(listed, listedRemoval{store: s.removal.store.Name(), digest: ref.Digest, size: ref.Size})
	}
	models := map[string]StoredModel{}
	if m := s.removal.options.Models; m != nil {
		objects, err := m.List(s.ctx)
		if err != nil {
			return removalSourcePage(api.SourcePageOutcomeUnavailable), nil
		}
		for _, o := range objects {
			if !contentdigest.Valid(o.Digest) || o.Bytes < 0 || len(listed) >= MaxInventoryRecords {
				continue
			}
			models[o.Digest] = o
			listed = append(listed, listedRemoval{store: m.Name(), digest: o.Digest, size: o.Bytes, model: true})
		}
	}
	sort.Slice(listed, func(i, j int) bool { return listed[i].before(listed[j]) })
	if after.digest != "" {
		first := sort.Search(len(listed), func(i int) bool { return after.before(listed[i]) })
		listed = listed[first:]
	}
	page := removalSourcePage(api.SourcePageOutcomePage)
	page.Stores = append(page.Stores, s.sourceStore())
	if s.removal.options.Models != nil {
		page.Stores = append(page.Stores, s.modelStore())
	}
	page.Complete = len(listed) <= int(limit)
	listed = listed[:min(len(listed), int(limit))]
	if !page.Complete {
		page.Continuation = s.cursor(listed[len(listed)-1])
	}
	for _, item := range listed {
		if item.model {
			o := models[item.digest]
			object := removalSourceObject(item.store, item.digest, o.Bytes, o.Modified)
			object.Object.Locator = modelLocator(item.store, item.digest, o.FileName)
			page.Objects = append(page.Objects, object)
			continue
		}
		proof, err := s.removal.store.ObserveRemoval(s.ctx, item.digest)
		if err != nil {
			return removalSourcePage(api.SourcePageOutcomeUnavailable), nil
		}
		page.Objects = append(page.Objects, removalSourceObject(item.store, item.digest, proof.Size(), proof.Modified()))
	}
	return page, nil
}

// listedRemoval is one row of the operator's catalogue, largest first.
type listedRemoval struct {
	store, digest string
	size          int64
	model         bool
}

func (a listedRemoval) before(b listedRemoval) bool {
	if a.size != b.size {
		return a.size > b.size
	}
	if a.digest != b.digest {
		return a.digest < b.digest
	}
	return !a.model && b.model
}

func (s removalSource) cursor(after listedRemoval) string {
	kind := "c"
	if after.model {
		kind = "m"
	}
	body := strconv.FormatInt(after.size, 10) + "." + after.digest + "." + kind
	return body + "." + hex.EncodeToString(s.cursorMAC(body))
}

func (s removalSource) cursorMAC(body string) []byte {
	return s.removal.signTicket("inventory\x00" + s.scope + "\x00" + body)
}

func (s removalSource) readCursor(raw string) (listedRemoval, bool) {
	if raw == "" {
		return listedRemoval{}, true
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 4 || !contentdigest.Valid(parts[1]) || parts[2] != "c" && parts[2] != "m" || len(parts[3]) != 64 {
		return listedRemoval{}, false
	}
	size, err := strconv.ParseInt(parts[0], 10, 64)
	mac, macErr := hex.DecodeString(parts[3])
	if err != nil || size < 0 || macErr != nil || !hmac.Equal(mac, s.cursorMAC(strings.Join(parts[:3], "."))) {
		return listedRemoval{}, false
	}
	return listedRemoval{digest: parts[1], size: size, model: parts[2] == "m"}, true
}

// Verify offers a candidate only after the same two-observation, hold, lease
// and sharing checks as Remove. It never marks the file for deletion.
func (s removalSource) Verify(target string) (api.SourcePage, error) {
	if digest, ok := s.removal.modelTarget(target); ok {
		return s.verifyModel(digest)
	}
	if !contentdigest.Valid(target) {
		return removalSourcePage(api.SourcePageOutcomeInvalid), nil
	}
	var eligible removalEligibility
	result, err := s.checkFor(target, false, removalTicket{}, &eligible)
	if err != nil {
		return removalSourcePage(api.SourcePageOutcomeUnavailable), err
	}
	switch result.Outcome {
	case api.RemoveOutcomeForbidden:
		page := removalSourcePage(api.SourcePageOutcomeForbidden)
		if eligible.needsAdmin {
			store := s.sourceStore()
			store.Rule = RemovalNeedsAdministrator
			page.Stores = append(page.Stores, store)
		}
		return page, nil
	case api.RemoveOutcomeRemoved:
		if eligible.proof == (storage.RemovalProof{}) {
			return removalSourcePage(api.SourcePageOutcomeUnavailable), nil
		}
		page := removalSourcePage(api.SourcePageOutcomePage)
		page.Stores = append(page.Stores, s.sourceStore())
		object := removalSourceObject(s.removal.store.Name(), target, eligible.proof.Size(), eligible.proof.Modified())
		if s.removal.options.InlineAnswer != nil {
			ticket, err := s.issueTicket(target, eligible.proof.Binding())
			if err != nil {
				return removalSourcePage(api.SourcePageOutcomeUnavailable), err
			}
			object.Object.Locator = ticket
		}
		page.Objects = append(page.Objects, object)
		page.Complete = true
		return page, nil
	default:
		return removalSourcePage(api.SourcePageOutcomeUnavailable), nil
	}
}

func (s removalSource) Observe(string, int64, int64) (api.SourcePage, error) {
	return removalSourcePage(api.SourcePageOutcomeUnavailable), nil
}

// The provider-shaped read path has no destructive authority.
func (s removalSource) Remove(string) (api.RemoveResult, error) {
	return api.RemoveResult{Outcome: api.RemoveOutcomeUnsupported, Holders: []api.Holder{}}, nil
}

// Recheck answers a page and hashes nothing: this store's objects were
// hashed as they were written and are named by their digests.
func (s removalSource) Recheck(digest, target string) (api.SourcePage, error) {
	if !contentdigest.Valid(digest) {
		return removalSourcePage(api.SourcePageOutcomeInvalid), nil
	}
	page := removalSourcePage(api.SourcePageOutcomePage)
	page.Complete = true
	return page, nil
}
