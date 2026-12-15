package modelfiles

import (
	"context"
	"encoding/json"
	"net"
	"sync"
	"testing"

	"github.com/openabstractions/abstraction-identity/listen"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// Against an inventory of an earlier runtime, which answers unknown_method
// to ReportDamage, a damage report runs the earlier way once for its path.
func TestDamageReportRunsTheEarlierWayOnceOnUnknownMethod(t *testing.T) {
	transport := listen.FrameClient{Endpoint: "fixture-inventory", Dialer: func(context.Context, string) (net.Conn, error) {
		caller, server := net.Pipe()
		go func() {
			defer server.Close()
			frame, err := listen.ReadFrameFrom(server, 0)
			if err != nil {
				t.Error(err)
				return
			}
			var request struct {
				Service string `json:"service"`
				Method  string `json:"method"`
			}
			if err := json.Unmarshal(frame, &request); err != nil {
				t.Error(err)
				return
			}
			reply, err := json.Marshal(map[string]any{"version": 1, "service": request.Service, "method": request.Method, "ok": false,
				"payload": map[string]string{"code": "unknown_method", "message": ""}})
			if err != nil {
				t.Error(err)
				return
			}
			if err := listen.WriteFrameTo(server, reply, 0); err != nil {
				t.Error(err)
			}
		}()
		return caller, nil
	}}
	inventory := api.NewInventoryClient(transport)
	var mu sync.Mutex
	var earlier []string
	logged := make(chan struct{}, 1)
	report := DamageReports(t.Context(), func() (*api.InventoryClient, error) { return inventory, nil },
		func(path string) {
			mu.Lock()
			earlier = append(earlier, path)
			mu.Unlock()
		},
		func(string, ...any) { logged <- struct{}{} })
	report("model.gguf", "0000000000000000000000000000000000000000000000000000000000000000")
	select {
	case <-logged:
	case <-t.Context().Done():
		t.Fatal("the report never finished")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(earlier) != 1 || earlier[0] != "model.gguf" {
		t.Fatalf("the earlier way ran for %v, want once for model.gguf", earlier)
	}
}
