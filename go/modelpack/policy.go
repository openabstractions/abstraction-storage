package modelpack

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/openabstractions/abstraction-resource/go/platform"
)

// The words of DeviceDecision.Chosen.
const (
	DecodeCPU    = "cpu"
	DecodeDevice = "device"
)

//go:embed decodepolicy.json
var decodePolicyJSON []byte

// DecodePolicy is residency's choice of decoder for one fill as data
// (rulings 2026-11-22 §2, Decoding devices; INF-MP14): the CPU by default,
// a FixedDevice such as the NPU while the machine is on battery or other
// programs keep the cores busy. decodepolicy.json holds the policies by
// profile name; a host's engine profile names one, and "default" serves
// every other.
type DecodePolicy struct {
	// DeviceOnBattery: the device decodes while the machine is on battery.
	DeviceOnBattery bool `json:"device_on_battery"`
	// DeviceWhenCoresBusy is the share of core time, above zero and at
	// most 1, that other programs keep busy at which the device decodes.
	// Zero never chooses the device for load.
	DeviceWhenCoresBusy float64 `json:"device_when_cores_busy"`
	// LoadWindowMS is the shortest window core load is measured over, and
	// LoadReadingMaxAgeMS the oldest earlier reading a decision measures
	// from; past it the decision takes a fresh window.
	LoadWindowMS        int `json:"load_window_ms"`
	LoadReadingMaxAgeMS int `json:"load_reading_max_age_ms"`
}

// check refuses a policy outside its bounds.
func (p DecodePolicy) check() error {
	if p.DeviceWhenCoresBusy < 0 || p.DeviceWhenCoresBusy > 1 || p.LoadWindowMS < 1 || p.LoadWindowMS > 10_000 ||
		p.LoadReadingMaxAgeMS < p.LoadWindowMS || p.LoadReadingMaxAgeMS > 600_000 {
		return fmt.Errorf("modelpack: decode policy %+v is out of bounds", p)
	}
	return nil
}

// ParseDecodePolicies reads policies by profile name, as decodepolicy.json
// holds them. It refuses data with no "default" policy or a policy out of
// bounds.
func ParseDecodePolicies(b []byte) (map[string]DecodePolicy, error) {
	var ps map[string]DecodePolicy
	if err := json.Unmarshal(b, &ps); err != nil {
		return nil, fmt.Errorf("modelpack: decode policies: %w", err)
	}
	if _, ok := ps["default"]; !ok {
		return nil, fmt.Errorf("modelpack: decode policies have no default")
	}
	for name, p := range ps {
		if err := p.check(); err != nil {
			return nil, fmt.Errorf("%w (%q)", err, name)
		}
	}
	return ps, nil
}

var decodePolicies = sync.OnceValue(func() map[string]DecodePolicy {
	ps, err := ParseDecodePolicies(decodePolicyJSON)
	if err != nil {
		panic(err)
	}
	return ps
})

// DecodePolicyFor is the policy decodepolicy.json holds for profile, or its
// default policy when it names no such profile.
func DecodePolicyFor(profile string) DecodePolicy {
	if p, ok := decodePolicies()[profile]; ok {
		return p
	}
	return decodePolicies()["default"]
}

// Conditions are the machine's readings a DeviceChoice decides on. A test
// injects its own.
type Conditions interface {
	// OnBattery reports whether the machine runs from its battery.
	OnBattery() (bool, error)
	// CoresBusy is the share of core time, from 0 to 1, that programs
	// other than this one keep busy, over at least window, from a reading
	// at most maxAge old.
	CoresBusy(ctx context.Context, window, maxAge time.Duration) (float64, error)
}

// systemConditions reads resource's platform binding.
type systemConditions struct {
	mu   sync.Mutex
	last platform.CPUTimes
	at   time.Time
}

// SystemConditions reads the power source and core load through resource's
// platform binding (GetSystemPowerStatus, GetSystemTimes and
// GetProcessTimes on Windows). Elsewhere both readings fail, and a
// DeviceChoice decodes on the CPU and logs why.
func SystemConditions() Conditions { return &systemConditions{} }

func (*systemConditions) OnBattery() (bool, error) {
	p, err := platform.ReadPower()
	return p.OnBattery, err
}

func (s *systemConditions) CoresBusy(ctx context.Context, window, maxAge time.Duration) (float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now, err := platform.ReadCPUTimes()
	if err != nil {
		return 0, err
	}
	at := time.Now()
	if age := at.Sub(s.at); s.at.IsZero() || age < window || age > maxAge {
		earlier := now
		t := time.NewTimer(window)
		select {
		case <-ctx.Done():
			t.Stop()
			return 0, ctx.Err()
		case <-t.C:
		}
		if now, err = platform.ReadCPUTimes(); err != nil {
			return 0, err
		}
		s.last, at = earlier, time.Now()
	}
	share, ok := now.OthersBusy(s.last)
	s.last, s.at = now, at
	if !ok {
		return 0, fmt.Errorf("modelpack: no core time passed between two readings")
	}
	return share, nil
}

// DeviceChoice decides, for each fill that holds units a device can take,
// whether Device or the CPU decodes them, by Policy and the machine's
// Conditions. Every decision is logged with its reason. A reading that
// fails counts as mains power and idle cores, and is logged.
type DeviceChoice struct {
	Policy DecodePolicy
	// Device is the opened device, nil when the machine has none; Missing
	// is why, for the log.
	Device  FixedDevice
	Missing error
	// Conditions are the readings; nil is SystemConditions.
	Conditions Conditions
	// Logf receives each decision and device failure; nil is log.Printf.
	Logf func(format string, args ...any)

	once sync.Once
	cond Conditions
}

// DeviceDecision is how a fill chose its decoder.
type DeviceDecision struct {
	// Chosen is DecodeCPU or DecodeDevice; Reason says why.
	Chosen, Reason string
	// OnBattery, and CoresBusy, the share of core time other programs
	// kept busy, -1 when not read.
	OnBattery bool
	CoresBusy float64
}

func (c *DeviceChoice) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (c *DeviceChoice) conditions() Conditions {
	c.once.Do(func() {
		c.cond = c.Conditions
		if c.cond == nil {
			c.cond = SystemConditions()
		}
	})
	return c.cond
}

// decide chooses the decoder of one fill. units reports whether the file
// holds units a device can take.
func (c *DeviceChoice) decide(ctx context.Context, units bool) DeviceDecision {
	d := DeviceDecision{Chosen: DecodeCPU, CoresBusy: -1}
	p := c.Policy
	switch {
	case !units:
		d.Reason = "the file holds no exp-fixed3-v1 unit a device takes"
	case c.Device == nil && c.Missing != nil:
		d.Reason = fmt.Sprintf("no device: %v", c.Missing)
	case c.Device == nil:
		d.Reason = "no device"
	case c.Device.Err() != nil:
		d.Reason = fmt.Sprintf("the device refuses work: %v", c.Device.Err())
	default:
		cond := c.conditions()
		battery, err := cond.OnBattery()
		if err != nil {
			c.logf("modelpack: decode policy: the power source is unknown (%v); counting it as mains", err)
			battery = false
		}
		d.OnBattery = battery
		if battery && p.DeviceOnBattery {
			d.Chosen, d.Reason = DecodeDevice, "on battery"
			break
		}
		if p.DeviceWhenCoresBusy <= 0 {
			d.Reason = "on mains power; the policy uses no device for core load"
			break
		}
		window := time.Duration(p.LoadWindowMS) * time.Millisecond
		busy, err := cond.CoresBusy(ctx, window, time.Duration(p.LoadReadingMaxAgeMS)*time.Millisecond)
		if err != nil {
			c.logf("modelpack: decode policy: core load is unknown (%v); counting the cores as idle", err)
			d.Reason = "on mains power, core load unknown"
			break
		}
		d.CoresBusy = busy
		if busy >= p.DeviceWhenCoresBusy {
			d.Chosen, d.Reason = DecodeDevice, fmt.Sprintf("other programs keep %.0f%% of core time busy, at least %.0f%%", 100*busy, 100*p.DeviceWhenCoresBusy)
			break
		}
		d.Reason = fmt.Sprintf("on mains power with %.0f%% of core time busy, below %.0f%%", 100*busy, 100*p.DeviceWhenCoresBusy)
	}
	c.logf("modelpack: decode policy: %s decodes this fill: %s", d.Chosen, d.Reason)
	return d
}

// pickDevice is a fill's decoder of exp-fixed3-v1 units: o.Choice's
// decision when set, else o.Device. It returns the device, claimed, or nil
// for the CPU, and fills report's Decision and Busy.
func pickDevice(ctx context.Context, o FillOptions, chunks []ChunkEntry, report *FillReport) FixedDevice {
	units := false
	for i := range chunks {
		if deviceUnit(&chunks[i]) {
			units = true
			break
		}
	}
	dev := o.Device
	if c := o.Choice; c != nil {
		report.Decision = c.decide(ctx, units)
		dev = nil
		if report.Decision.Chosen == DecodeDevice {
			dev = c.Device
		}
	}
	if dev == nil || !units || dev.Err() != nil {
		return nil
	}
	if !dev.TryAcquire() {
		report.Busy = true
		if o.Choice != nil {
			report.Decision.Chosen, report.Decision.Reason = DecodeCPU, "another fill holds the device"
			o.Choice.logf("modelpack: decode policy: cpu decodes this fill: another fill holds the device")
		}
		return nil
	}
	return dev
}

// fillLogf is where a fill logs its device's failure: o.Choice's log when
// set, else log.Printf.
func fillLogf(o FillOptions) func(string, ...any) {
	if o.Choice != nil {
		return o.Choice.logf
	}
	return log.Printf
}
