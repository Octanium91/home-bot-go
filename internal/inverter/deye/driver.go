package deye

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/protocol"
)

// Driver reads a Deye inverter through a protocol.Transport and implements
// domain.Driver.
//
// The register profile is chosen lazily on first use: a model hint can force
// it (see ProfileByHint); otherwise holding register 0 (device type) is read
// and matched against Profile.DeviceTypeCodes, falling back to
// DefaultProfile for unknown codes. Calls are serialised with a mutex.
type Driver struct {
	t      protocol.Transport
	unitID uint8
	hint   string
	log    *slog.Logger

	mu      sync.Mutex
	profile *Profile
	// deviceType is the raw register-0 value read during detection.
	deviceType uint16
}

// Compile-time check that Driver satisfies domain.Driver.
var (
	_ domain.Driver     = (*Driver)(nil)
	_ domain.FastReader = (*Driver)(nil)
)

// NewDriver creates a driver over t for Modbus unit unitID (0 is replaced by
// 1). hint is the inverter model string, if known; it may force a profile.
func NewDriver(t protocol.Transport, unitID uint8, hint string) *Driver {
	if unitID == 0 {
		unitID = 1
	}
	return &Driver{
		t:      t,
		unitID: unitID,
		hint:   hint,
		log:    slog.Default().With("component", "deye", "unit", unitID),
	}
}

// Profile returns the profile in use, or nil before the first successful
// detection.
func (d *Driver) Profile() *Profile {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.profile
}

// UseProfile forces a profile, skipping detection.
func (d *Driver) UseProfile(p *Profile) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.profile = p
}

// Close implements domain.Driver.
func (d *Driver) Close() error { return d.t.Close() }

// wrap converts transport errors: Modbus exceptions are reported as-is
// (the device answered), everything else is a connectivity problem and is
// tagged with domain.ErrDeviceUnreachable.
func wrap(op string, err error) error {
	var exc *protocol.ExceptionError
	if errors.As(err, &exc) {
		return fmt.Errorf("deye: %s: %w", op, err)
	}
	return fmt.Errorf("%w: deye: %s: %w", domain.ErrDeviceUnreachable, op, err)
}

// detect picks the profile. Must be called with mu held.
func (d *Driver) detect(ctx context.Context) (*Profile, error) {
	if d.profile != nil {
		return d.profile, nil
	}
	if p := ProfileByHint(d.hint); p != nil {
		d.log.Debug("profile forced by hint", "hint", d.hint, "profile", p.Name)
		d.profile = p
		return p, nil
	}
	regs, err := d.t.ReadRegisters(ctx, d.unitID, protocol.FCReadHolding, 0, 1)
	if err != nil {
		return nil, wrap("read device type", err)
	}
	d.deviceType = regs[0]
	p := ProfileByDeviceType(regs[0])
	if p == nil {
		p = DefaultProfile
		d.log.Warn("unknown device type, using default profile", "device_type", fmt.Sprintf("0x%04X", regs[0]), "profile", p.Name)
	} else {
		d.log.Info("detected inverter profile", "device_type", fmt.Sprintf("0x%04X", regs[0]), "profile", p.Name)
	}
	d.profile = p
	return p, nil
}

// readBlocks reads the given blocks into one register map.
func (d *Driver) readBlocks(ctx context.Context, p *Profile, blocks []Block) (map[uint16]uint16, error) {
	regs := make(map[uint16]uint16, p.Registers())
	for _, b := range blocks {
		vals, err := d.t.ReadRegisters(ctx, d.unitID, p.FC, b.Start, b.Count)
		if err != nil {
			return nil, wrap(fmt.Sprintf("read block %d+%d", b.Start, b.Count), err)
		}
		for i, v := range vals {
			regs[b.Start+uint16(i)] = v
		}
	}
	return regs, nil
}

// Read implements domain.Driver: it reads every block of the profile and
// decodes the snapshot.
func (d *Driver) Read(ctx context.Context) (*domain.Telemetry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p, err := d.detect(ctx)
	if err != nil {
		return nil, err
	}
	regs, err := d.readBlocks(ctx, p, p.Blocks)
	if err != nil {
		return nil, err
	}
	t, err := Decode(p, regs, time.Now())
	if err != nil {
		return nil, err
	}
	return t, nil
}

// ReadFast implements domain.FastReader: one short request (Profile.Fast)
// decoded like a full read; what it does not cover stays zero.
func (d *Driver) ReadFast(ctx context.Context) (*domain.Telemetry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p, err := d.detect(ctx)
	if err != nil {
		return nil, err
	}
	if len(p.Fast) == 0 {
		return nil, fmt.Errorf("deye: profile %s has no light read", p.Name)
	}
	regs, err := d.readBlocks(ctx, p, p.Fast)
	if err != nil {
		return nil, err
	}
	return Decode(p, regs, time.Now())
}

// Info implements domain.Driver: it reads the identification block and
// returns serial, model and rated power. Protocol/host fields are left for
// the caller, which knows the connection parameters.
func (d *Driver) Info(ctx context.Context) (*domain.DeviceInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p, err := d.detect(ctx)
	if err != nil {
		return nil, err
	}
	regs, err := d.readBlocks(ctx, p, p.Blocks[:1])
	if err != nil {
		return nil, err
	}
	info := &domain.DeviceInfo{
		Serial: DecodeSerial(regs, p.Map.SerialAddr, p.Map.SerialCount),
		Model:  p.Model,
	}
	if f, ok := p.Field(p.Map.DeviceType); ok {
		if _, raw, ok := fieldValue(f, regs); ok {
			d.deviceType = uint16(raw)
			info.Model = fmt.Sprintf("%s [%s]", p.Model, DeviceTypeName(uint16(raw)))
		}
	}
	// The raw register value is logged so that a firmware using other units
	// than the profile documents can be diagnosed from the logs: the decoded
	// value alone looks fine when it is off by exactly a factor of ten.
	if watts, raw, ok := p.ratedPower(regs); ok {
		info.RatedPowerW = watts
		f, _ := p.Field(p.Map.RatedPower)
		minW, maxW := p.RatedPowerBounds()
		if watts == 0 {
			d.log.Warn("rated power register implausible, the wizard will ask the user",
				"profile", p.Name, "register", f.Addr, "raw", raw, "scale", f.Scale, "min_w", minW, "max_w", maxW)
		} else {
			d.log.Info("rated power read from registers",
				"profile", p.Name, "register", f.Addr, "raw", raw, "scale", f.Scale, "rated_power_w", watts)
		}
	}
	return info, nil
}
