package modelpack

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeConditions are injected readings of power and core load.
type fakeConditions struct {
	battery    bool
	busy       float64
	batteryErr error
	busyErr    error
	busyReads  int
}

func (f *fakeConditions) OnBattery() (bool, error) { return f.battery, f.batteryErr }

func (f *fakeConditions) CoresBusy(context.Context, time.Duration, time.Duration) (float64, error) {
	f.busyReads++
	return f.busy, f.busyErr
}

// logLines collects a DeviceChoice's log.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logLines) has(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.lines {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// policyFill loads an admitted package of exp-fixed3-v1 units through
// FillAdmitted, the load path, with choice deciding the decoder, and checks
// the section's bytes after its proof.
func policyFill(t *testing.T, choice *DeviceChoice) FillReport {
	t.Helper()
	src, tensors := fusedObject()
	path := fixedArchive(t, src, tensors)
	recs, adm := records(t), admissions(t)
	digest := digestOf(src)
	got, err := Admit(context.Background(), adm, recs, path, AdmitOptions{Object: digest})
	if err != nil {
		t.Fatal(err)
	}
	var r FillReport
	var rel releases
	s, err := FillAdmitted(context.Background(), adm, recs, got.Archive, digest, FillOptions{Workers: 4, Choice: choice, Report: &r, Release: rel.release})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Prove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sectionBytes(t, s), src) {
		t.Fatal("the section differs from the object")
	}
	if rel.n.Load() != 1 {
		t.Fatalf("release called %d times", rel.n.Load())
	}
	return r
}

// Rulings 2026-11-22 §2, INF-MP14: the CPU decodes by default; the device
// decodes on battery and while other programs keep the cores busy. Every
// decision is logged with its reason.
func TestDecodePolicyChoosesTheDevice(t *testing.T) {
	policy := DecodePolicyFor("default")
	for _, c := range []struct {
		name   string
		cond   fakeConditions
		device string
		reason string
	}{
		{"battery", fakeConditions{battery: true}, DecodeDevice, "on battery"},
		{"busy cores", fakeConditions{busy: 0.8}, DecodeDevice, "keep 80% of core time busy"},
		{"idle on mains", fakeConditions{busy: 0.1}, DecodeCPU, "on mains power with 10% of core time busy"},
		{"power unknown, idle", fakeConditions{batteryErr: errors.New("no reading"), busy: 0.1}, DecodeCPU, "on mains power with 10%"},
		{"load unknown", fakeConditions{busyErr: errors.New("no reading")}, DecodeCPU, "core load unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dev := newFakeDevice(8, 2)
			var logs logLines
			cond := c.cond
			r := policyFill(t, &DeviceChoice{Policy: policy, Device: dev, Conditions: &cond, Logf: logs.logf})
			if r.Decision.Chosen != c.device || !strings.Contains(r.Decision.Reason, c.reason) {
				t.Fatalf("decision %+v", r.Decision)
			}
			if !logs.has("decode policy: " + c.device + " decodes this fill: " + r.Decision.Reason) {
				t.Fatalf("the decision was not logged: %q", logs.lines)
			}
			onDevice := r.DeviceUnits > 0 && r.CPUUnits == 0
			if onDevice != (c.device == DecodeDevice) || (c.device == DecodeCPU && (dev.decodes.Load() != 0 || r.DeviceUnits != 0)) || dev.busy.Load() {
				t.Fatalf("report %+v, device decodes %d, busy %v", r, dev.decodes.Load(), dev.busy.Load())
			}
			if (c.cond.batteryErr != nil && !logs.has("power source is unknown")) || (c.cond.busyErr != nil && !logs.has("core load is unknown")) {
				t.Fatalf("a failed reading was not logged: %q", logs.lines)
			}
			if c.name == "battery" && cond.busyReads != 0 {
				t.Fatal("core load was measured on battery")
			}
		})
	}
}

// INF-MP14, INF-MP10: a device the policy chose that fails hands the fill
// to the CPU; the fill is proven and the failure logged.
func TestDecodePolicyDeviceFailureFallsBackToTheCPU(t *testing.T) {
	dev := newFakeDevice(8, 2)
	dev.failAt = 1
	var logs logLines
	r := policyFill(t, &DeviceChoice{Policy: DecodePolicyFor("default"), Device: dev, Conditions: &fakeConditions{battery: true}, Logf: logs.logf})
	if r.Decision.Chosen != DecodeDevice || r.DeviceErr == nil || r.CPUUnits == 0 || r.DeviceUnits != 0 {
		t.Fatalf("report %+v", r)
	}
	if !logs.has("the device failed a batch") {
		t.Fatalf("the failure was not logged: %q", logs.lines)
	}
	// The failed device refuses work; the next fill's decision says so.
	r = policyFill(t, &DeviceChoice{Policy: DecodePolicyFor("default"), Device: dev, Conditions: &fakeConditions{battery: true}, Logf: logs.logf})
	if r.Decision.Chosen != DecodeCPU || !strings.Contains(r.Decision.Reason, "refuses work") || r.DeviceUnits != 0 {
		t.Fatalf("after the failure: report %+v", r)
	}
}

// INF-MP14: with no device, a device another fill holds, or a policy that
// uses none for load, the CPU decodes, and each decision says why. A
// machine with no NPU reads no conditions.
func TestDecodePolicyCPUReasons(t *testing.T) {
	var logs logLines
	cond := &fakeConditions{battery: true, busy: 1}
	r := policyFill(t, &DeviceChoice{Policy: DecodePolicyFor("default"), Missing: errors.New("npudecode: no NPU"), Conditions: cond, Logf: logs.logf})
	if r.Decision.Chosen != DecodeCPU || r.Decision.Reason != "no device: npudecode: no NPU" || cond.busyReads != 0 {
		t.Fatalf("no device: %+v, %d reads", r.Decision, cond.busyReads)
	}

	dev := newFakeDevice(8, 2)
	dev.TryAcquire()
	r = policyFill(t, &DeviceChoice{Policy: DecodePolicyFor("default"), Device: dev, Conditions: &fakeConditions{battery: true}, Logf: logs.logf})
	dev.Done()
	if r.Decision.Chosen != DecodeCPU || !r.Busy || r.DeviceUnits != 0 || !logs.has("another fill holds the device") {
		t.Fatalf("held device: %+v", r)
	}

	off := DecodePolicyFor("default")
	off.DeviceWhenCoresBusy, off.DeviceOnBattery = 0, false
	cond = &fakeConditions{battery: true, busy: 1}
	r = policyFill(t, &DeviceChoice{Policy: off, Device: newFakeDevice(8, 2), Conditions: cond, Logf: logs.logf})
	if r.Decision.Chosen != DecodeCPU || r.DeviceUnits != 0 || cond.busyReads != 0 {
		t.Fatalf("policy without a device: %+v", r)
	}
}

// The same decision runs on FillZipWith, the fill of a package OA records.
func TestDecodePolicyOnFillZipWith(t *testing.T) {
	src, tensors := fusedObject()
	path := fixedArchive(t, src, tensors)
	dev := newFakeDevice(8, 2)
	var logs logLines
	var r FillReport
	s, err := FillZipWith(context.Background(), records(t), path, digestOf(src), FillOptions{Workers: 4, Report: &r,
		Choice: &DeviceChoice{Policy: DecodePolicyFor("default"), Device: dev, Conditions: &fakeConditions{busy: 0.9}, Logf: logs.logf}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if r.Decision.Chosen != DecodeDevice || r.DeviceUnits == 0 || !logs.has("device decodes this fill") {
		t.Fatalf("report %+v", r)
	}
}

// The policy is data: decodepolicy.json parses within bounds, an unknown
// profile takes the default, and data out of bounds is refused.
func TestDecodePolicyData(t *testing.T) {
	p := DecodePolicyFor("no-such-profile")
	if p != decodePolicies()["default"] || !p.DeviceOnBattery || p.DeviceWhenCoresBusy <= 0 {
		t.Fatalf("default policy %+v", p)
	}
	for _, bad := range []string{
		`{}`,
		`{"default":{"device_when_cores_busy":1.5,"load_window_ms":100,"load_reading_max_age_ms":1000}}`,
		`{"default":{"load_window_ms":0,"load_reading_max_age_ms":1000}}`,
		`{"default":{"load_window_ms":100,"load_reading_max_age_ms":50}}`,
	} {
		if _, err := ParseDecodePolicies([]byte(bad)); err == nil {
			t.Errorf("%s parsed", bad)
		}
	}
}

// SystemConditions reads this machine through resource's platform binding:
// a share of core time within bounds, measured over the window.
func TestSystemConditionsReadTheMachine(t *testing.T) {
	c := SystemConditions()
	if _, err := c.OnBattery(); err != nil {
		t.Logf("power source: %v", err)
	}
	start := time.Now()
	busy, err := c.CoresBusy(context.Background(), 20*time.Millisecond, time.Second)
	if err != nil || busy < 0 || busy > 1 || time.Since(start) < 20*time.Millisecond {
		t.Fatalf("cores busy %v, %v after %v", busy, err, time.Since(start))
	}
	// A reading within the age limit is the next window's start.
	time.Sleep(25 * time.Millisecond)
	start = time.Now()
	if _, err := c.CoresBusy(context.Background(), 20*time.Millisecond, time.Second); err != nil || time.Since(start) >= 20*time.Millisecond {
		t.Fatalf("the earlier reading was not reused: %v after %v", err, time.Since(start))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.CoresBusy(ctx, time.Second, 2*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled measure: %v", err)
	}
}
