package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// Inverter defaults applied to newly added devices.
const (
	// DefaultBatteryLowPct is the initial "battery low" threshold.
	DefaultBatteryLowPct = 30
	// DefaultOverheatTempC is the initial overheat threshold in °C.
	DefaultOverheatTempC = 65
	// DefaultUnitID is the Modbus slave id used by Deye inverters.
	DefaultUnitID uint8 = 1
	// DefaultInverterName is used when the user gives no name and the device
	// did not report a model.
	DefaultInverterName = "Inverter"
)

// probeDialTimeout bounds the TCP connect Probe uses to tell a host that does
// not answer from a device that accepted the connection but could not be
// identified.
const probeDialTimeout = 3 * time.Second

// Inverters manages configured inverters, their thresholds and alert
// toggles, and fronts the network scanner and the driver factory.
type Inverters struct {
	repos   *domain.Repositories
	scanner domain.Scanner
	open    domain.DriverFactory
	// now is overridable in tests.
	now func() time.Time
	// dial reports whether addr ("host:port") accepts a TCP connection; it
	// is dialTCP in production and overridable in tests.
	dial func(ctx context.Context, addr string) error
}

// NewInverters creates the Inverters service. scanner and open may be nil in
// deployments without inverter support; the corresponding methods then
// return domain.ErrFeatureDisabled.
func NewInverters(repos *domain.Repositories, scanner domain.Scanner, open domain.DriverFactory) *Inverters {
	return &Inverters{repos: repos, scanner: scanner, open: open, now: time.Now, dial: dialTCP}
}

// dialTCP connects to addr with probeDialTimeout and closes the connection
// at once; its only purpose is to learn whether something listens there.
func dialTCP(ctx context.Context, addr string) error {
	d := net.Dialer{Timeout: probeDialTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return conn.Close()
}

// List returns the user's inverters.
func (s *Inverters) List(ctx context.Context, userID int64) ([]*domain.Inverter, error) {
	invs, err := s.repos.Inverters.ListByUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list inverters of user %d: %w", userID, err)
	}
	return invs, nil
}

// Get returns the inverter when it belongs to the user; an inverter of
// another user is reported as domain.ErrNotFound so that ids cannot be
// enumerated through callback data.
func (s *Inverters) Get(ctx context.Context, userID, id int64) (*domain.Inverter, error) {
	inv, err := s.repos.Inverters.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load inverter %d: %w", id, err)
	}
	if inv.UserID != userID {
		return nil, fmt.Errorf("inverter %d of user %d: %w", id, userID, domain.ErrNotFound)
	}
	return inv, nil
}

// ErrInverterMoved: the device is an inverter already configured (the same
// logger or inverter serial) that turned up at another address, as a DHCP
// lease does; AddDiscovered moved that inverter there instead of adding
// another one, so its history, days and settings stay.
var ErrInverterMoved = errors.New("service: the inverter moved to another address")

// AddDiscovered stores a device found by the scanner (or a probed manual
// entry). Model, serial and rated power are copied from d.Info when the
// scanner managed to read them; the rated power is then marked as coming
// from the registers. Thresholds start at DefaultBatteryLowPct /
// DefaultOverheatTempC and the inverter is enabled. name "" defaults to the
// detected model or DefaultInverterName. A device that is an inverter of the
// user at another address moves it (the inverter returned with
// ErrInverterMoved).
func (s *Inverters) AddDiscovered(ctx context.Context, userID int64, d domain.DiscoveredDevice, name string) (*domain.Inverter, error) {
	if userID <= 0 {
		return nil, invalid(ReasonUser)
	}
	host, port, proto, serial, err := normaliseEndpoint(d.Host, d.Port, d.Protocol, d.LoggerSerial)
	if err != nil {
		return nil, err
	}
	if d.Info != nil && serial == 0 {
		serial = d.Info.LoggerSerial
	}
	if proto == domain.ProtocolSolarmanV5 && serial == 0 {
		return nil, invalid(ReasonLoggerSerial)
	}

	name = strings.TrimSpace(name)
	if name == "" {
		name = defaultInverterName(d.Info)
	}
	if utf8.RuneCountInString(name) > MaxNameLen {
		return nil, invalid(ReasonName)
	}

	// The (user, host, port) index is unique; report duplicates as a
	// validation error instead of a raw constraint violation.
	existing, err := s.List(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, e := range existing {
		if e.Host == host && e.Port == port {
			return nil, invalid(ReasonAlreadyExists)
		}
	}

	now := s.now()
	if e := sameDevice(existing, serial, d.Info); e != nil {
		return s.move(ctx, e, host, port, proto, serial, now)
	}
	inv := &domain.Inverter{
		UserID:        userID,
		Name:          name,
		Host:          host,
		Port:          port,
		Protocol:      proto,
		LoggerSerial:  serial,
		UnitID:        DefaultUnitID,
		BatteryLowPct: DefaultBatteryLowPct,
		OverheatTempC: DefaultOverheatTempC,
		Enabled:       true,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if d.Info != nil {
		inv.Model = strings.TrimSpace(d.Info.Model)
		inv.Serial = strings.TrimSpace(d.Info.Serial)
		if d.Info.RatedPowerW > 0 && d.Info.RatedPowerW <= MaxRatedPowerW {
			inv.RatedPowerW = d.Info.RatedPowerW
			inv.RatedPowerSource = domain.RatedPowerFromRegister
		}
	}
	if err := s.repos.Inverters.Create(ctx, inv); err != nil {
		return nil, fmt.Errorf("create inverter %s for user %d: %w", inv.Address(), userID, err)
	}
	journal.Record(ctx, s.repos.Journal, domain.JournalEntry{
		UserID: userID, InverterID: inv.ID, Category: domain.JournalDevice, Type: domain.EntryInverterAdded, OccurredAt: now,
		Details: map[string]any{"name": inv.Name, "address": inv.Address(), "protocol": string(inv.Protocol), "rated_power_w": inv.RatedPowerW},
	})
	slog.Info("service: inverter added",
		"user_id", userID, "inverter_id", inv.ID, "address", inv.Address(),
		"protocol", inv.Protocol, "rated_power_w", inv.RatedPowerW)
	return inv, nil
}

// defaultInverterName derives the label of an inverter the user did not name
// from the detected model, falling back to DefaultInverterName. Drivers may
// report models longer than MaxNameLen (the Deye driver appends the device
// type: "... single-phase hybrid [Single-Phase Hybrid Inverter]"), and a
// label the user never typed must not make the whole add fail. Such a model
// loses its trailing bracketed qualifier first and is then cut at the last
// word boundary that fits; Inverter.Model keeps the full string.
func defaultInverterName(info *domain.DeviceInfo) string {
	if info == nil {
		return DefaultInverterName
	}
	name := strings.TrimSpace(info.Model)
	if utf8.RuneCountInString(name) > MaxNameLen && strings.HasSuffix(name, "]") {
		if i := strings.LastIndex(name, " ["); i > 0 {
			name = strings.TrimSpace(name[:i])
		}
	}
	if utf8.RuneCountInString(name) > MaxNameLen {
		// One rune more than fits, so that a space right after the last
		// fitting character still counts as a word boundary.
		head := string([]rune(name)[:MaxNameLen+1])
		if i := strings.LastIndex(head, " "); i > 0 {
			name = head[:i]
		} else {
			name = string([]rune(name)[:MaxNameLen])
		}
		name = strings.TrimSpace(name)
	}
	if name == "" {
		return DefaultInverterName
	}
	return name
}

// AddManual probes a manually entered endpoint and, when it answers, stores
// it through AddDiscovered. port 0 selects the protocol's default port.
// Solarman V5 requires a non-zero logger serial. A host that does not accept
// the connection is refused with a domain.ErrDeviceUnreachable-wrapped error
// (see Probe) and nothing is stored. Identification failures after a
// successful connection (open port, unreadable registers) do not prevent
// adding the device: the wizard then asks the user for the rated power.
func (s *Inverters) AddManual(ctx context.Context, userID int64, host string, port int, proto domain.Protocol, loggerSerial uint32, name string) (*domain.Inverter, error) {
	if userID <= 0 {
		return nil, invalid(ReasonUser)
	}
	d, err := s.Probe(ctx, host, port, proto, loggerSerial)
	if err != nil {
		return nil, err
	}
	return s.AddDiscovered(ctx, userID, *d, name)
}

// Probe validates the endpoint and asks the scanner to identify it. The
// returned device always carries the requested host, port, protocol and
// logger serial even when the scanner left them empty.
//
// An endpoint that does not answer is reported as an error wrapping
// domain.ErrDeviceUnreachable (IsUnreachable). Scanners report
// identification failures in the device's Error field with a nil error, and
// that text does not say whether the host accepted the connection at all or
// answered with a Modbus exception; when the scanner could not identify the
// device Probe therefore checks with a plain TCP connect that something
// listens on host:port, so that a typo in the address is refused instead of
// stored. A device that accepts the connection but could not be identified
// is returned with Info == nil and Error set.
func (s *Inverters) Probe(ctx context.Context, host string, port int, proto domain.Protocol, loggerSerial uint32) (*domain.DiscoveredDevice, error) {
	host, port, proto, loggerSerial, err := normaliseEndpoint(host, port, proto, loggerSerial)
	if err != nil {
		return nil, err
	}
	if proto == domain.ProtocolSolarmanV5 && loggerSerial == 0 {
		return nil, invalid(ReasonLoggerSerial)
	}
	if s.scanner == nil {
		return nil, fmt.Errorf("probe %s:%d: scanner: %w", host, port, domain.ErrFeatureDisabled)
	}
	d, err := s.scanner.Probe(ctx, host, port, proto, loggerSerial)
	if err != nil {
		return nil, fmt.Errorf("probe %s:%d: %w", host, port, err)
	}
	if d == nil {
		return nil, fmt.Errorf("probe %s:%d: %w", host, port, domain.ErrDeviceUnreachable)
	}
	out := *d
	if out.Host == "" {
		out.Host = host
	}
	if out.Port == 0 {
		out.Port = port
	}
	if out.Protocol == "" {
		out.Protocol = proto
	}
	if out.LoggerSerial == 0 {
		out.LoggerSerial = loggerSerial
	}
	if out.Info == nil && out.Error != "" {
		if err := s.dial(ctx, net.JoinHostPort(out.Host, strconv.Itoa(out.Port))); err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return nil, cerr
			}
			return nil, fmt.Errorf("probe %s:%d: %s: %w", host, port, out.Error, domain.ErrDeviceUnreachable)
		}
	}
	return &out, nil
}

// Scan runs the network discovery and returns every candidate found. It
// blocks until the scan finishes; Telegram handlers call it from a goroutine.
func (s *Inverters) Scan(ctx context.Context) ([]domain.DiscoveredDevice, error) {
	if s.scanner == nil {
		return nil, fmt.Errorf("scan: scanner: %w", domain.ErrFeatureDisabled)
	}
	devs, err := s.scanner.Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("scan network: %w", err)
	}
	return devs, nil
}

// SetRatedPower stores a user-entered nominal power (watts) and marks its
// source as domain.RatedPowerFromUser.
func (s *Inverters) SetRatedPower(ctx context.Context, userID, id int64, watts int) error {
	if watts <= 0 || watts > MaxRatedPowerW {
		return invalid(ReasonRatedPower)
	}
	return s.update(ctx, userID, id, func(inv *domain.Inverter) {
		inv.RatedPowerW = watts
		inv.RatedPowerSource = domain.RatedPowerFromUser
	})
}

// SetBatteryThreshold stores the SOC percentage (1..99) below which the
// "battery low" alert fires.
func (s *Inverters) SetBatteryThreshold(ctx context.Context, userID, id int64, pct int) error {
	if pct < 1 || pct > 99 {
		return invalid(ReasonBatteryThreshold)
	}
	return s.update(ctx, userID, id, func(inv *domain.Inverter) { inv.BatteryLowPct = pct })
}

// SetOverheatTemp stores the overheat threshold in °C
// (MinOverheatTempC..MaxOverheatTempC).
func (s *Inverters) SetOverheatTemp(ctx context.Context, userID, id int64, c float64) error {
	if !finite(c) || c < MinOverheatTempC || c > MaxOverheatTempC {
		return invalid(ReasonOverheatTemp)
	}
	return s.update(ctx, userID, id, func(inv *domain.Inverter) { inv.OverheatTempC = c })
}

// SetMode stores what the inverter is for (domain.InverterMode). The caller
// reloads the monitor afterwards.
func (s *Inverters) SetMode(ctx context.Context, userID, id int64, mode domain.InverterMode) error {
	if !mode.Valid() {
		return invalid(ReasonInverterMode)
	}
	return s.update(ctx, userID, id, func(inv *domain.Inverter) { inv.Mode = mode })
}

// Rename changes the user-facing label (1..MaxNameLen characters).
func (s *Inverters) Rename(ctx context.Context, userID, id int64, name string) error {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > MaxNameLen {
		return invalid(ReasonName)
	}
	return s.update(ctx, userID, id, func(inv *domain.Inverter) { inv.Name = name })
}

// SetEnabled pauses or resumes monitoring of the inverter. The caller
// reloads the monitor afterwards.
func (s *Inverters) SetEnabled(ctx context.Context, userID, id int64, enabled bool) error {
	if err := s.update(ctx, userID, id, func(inv *domain.Inverter) { inv.Enabled = enabled }); err != nil {
		return err
	}
	entry := domain.EntryInverterDisabled
	if enabled {
		entry = domain.EntryInverterEnabled
	}
	journal.Record(ctx, s.repos.Journal, domain.JournalEntry{
		UserID: userID, InverterID: id, Category: domain.JournalDevice, Type: entry, OccurredAt: s.now(),
	})
	return nil
}

// SetGridTrace turns the records of the grid around its events on or off
// (Inverter.GridTrace). The caller reloads the monitor afterwards.
func (s *Inverters) SetGridTrace(ctx context.Context, userID, id int64, on bool) error {
	if err := s.update(ctx, userID, id, func(inv *domain.Inverter) { inv.GridTrace = on }); err != nil {
		return err
	}
	entry := domain.EntryGridTraceOff
	if on {
		entry = domain.EntryGridTraceOn
	}
	journal.Record(ctx, s.repos.Journal, domain.JournalEntry{
		UserID: userID, InverterID: id, Category: domain.JournalDevice, Type: entry, OccurredAt: s.now(),
	})
	return nil
}

// update loads the user's inverter, applies fn and persists it.
func (s *Inverters) update(ctx context.Context, userID, id int64, fn func(*domain.Inverter)) error {
	inv, err := s.Get(ctx, userID, id)
	if err != nil {
		return err
	}
	fn(inv)
	inv.UpdatedAt = s.now()
	if err := s.repos.Inverters.Update(ctx, inv); err != nil {
		return fmt.Errorf("update inverter %d: %w", id, err)
	}
	return nil
}

// Delete removes the inverter together with its alerts, state and telemetry;
// its entries in the event journal stay.
func (s *Inverters) Delete(ctx context.Context, userID, id int64) error {
	inv, err := s.Get(ctx, userID, id)
	if err != nil {
		return err
	}
	if err := s.repos.Inverters.Delete(ctx, userID, id); err != nil {
		return fmt.Errorf("delete inverter %d: %w", id, err)
	}
	slog.Info("service: inverter deleted", "user_id", userID, "inverter_id", id)
	// The inverter row is gone, so the entry names it in its details; the
	// journal history of the inverter stays.
	journal.Record(ctx, s.repos.Journal, domain.JournalEntry{
		UserID: userID, Category: domain.JournalDevice, Type: domain.EntryInverterRemoved, OccurredAt: s.now(),
		Details: map[string]any{"inverter_id": id, "name": inv.Name, "address": inv.Address()},
	})
	return nil
}

// Alerts returns the notification toggle for every event type in
// domain.AllEvents (missing rows count as enabled).
func (s *Inverters) Alerts(ctx context.Context, userID, id int64) (map[domain.EventType]bool, error) {
	if _, err := s.Get(ctx, userID, id); err != nil {
		return nil, err
	}
	stored, err := s.repos.Inverters.GetAlerts(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load alerts of inverter %d: %w", id, err)
	}
	out := domain.DefaultAlertSettings()
	for e, on := range stored {
		if e.Valid() {
			out[e] = on
		}
	}
	return out, nil
}

// ToggleAlert flips the toggle of one event and returns the new value.
func (s *Inverters) ToggleAlert(ctx context.Context, userID, id int64, e domain.EventType) (bool, error) {
	if !e.Valid() {
		return false, invalid(ReasonEvent)
	}
	alerts, err := s.Alerts(ctx, userID, id)
	if err != nil {
		return false, err
	}
	next := !alerts[e]
	if err := s.repos.Inverters.SetAlert(ctx, id, e, next); err != nil {
		return false, fmt.Errorf("set alert %s of inverter %d: %w", e, id, err)
	}
	return next, nil
}

// SetAlerts stores several toggles at once (the onboarding wizard's final
// step). Unknown event types are rejected with ReasonEvent.
func (s *Inverters) SetAlerts(ctx context.Context, userID, id int64, m map[domain.EventType]bool) error {
	for e := range m {
		if !e.Valid() {
			return invalid(ReasonEvent)
		}
	}
	if _, err := s.Get(ctx, userID, id); err != nil {
		return err
	}
	if len(m) == 0 {
		return nil
	}
	if err := s.repos.Inverters.SetAlerts(ctx, id, m); err != nil {
		return fmt.Errorf("set alerts of inverter %d: %w", id, err)
	}
	return nil
}

// ReadInfo opens a driver for the inverter, reads the static device
// information and closes the driver again.
func (s *Inverters) ReadInfo(ctx context.Context, inv *domain.Inverter) (*domain.DeviceInfo, error) {
	if inv == nil {
		return nil, invalid(ReasonUser)
	}
	var info *domain.DeviceInfo
	err := s.withDriver(ctx, inv, func(d domain.Driver) error {
		i, err := d.Info(ctx)
		if err != nil {
			return err
		}
		info = i
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read info of inverter %s: %w", inv.Address(), err)
	}
	if info == nil {
		return nil, fmt.Errorf("read info of inverter %s: driver returned no data: %w", inv.Address(), domain.ErrDeviceUnreachable)
	}
	return info, nil
}

// ReadTelemetry reads one live sample from the inverter (used for on-demand
// status when the monitor has no recent state).
func (s *Inverters) ReadTelemetry(ctx context.Context, inv *domain.Inverter) (*domain.Telemetry, error) {
	if inv == nil {
		return nil, invalid(ReasonUser)
	}
	var t *domain.Telemetry
	err := s.withDriver(ctx, inv, func(d domain.Driver) error {
		sample, err := d.Read(ctx)
		if err != nil {
			return err
		}
		t = sample
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read telemetry of inverter %s: %w", inv.Address(), err)
	}
	if t == nil {
		return nil, fmt.Errorf("read telemetry of inverter %s: driver returned no data: %w", inv.Address(), domain.ErrDeviceUnreachable)
	}
	return t, nil
}

// withDriver opens a driver, runs fn and always closes the driver. Close
// errors are logged, not returned, because the data was already read.
func (s *Inverters) withDriver(ctx context.Context, inv *domain.Inverter, fn func(domain.Driver) error) error {
	if s.open == nil {
		return fmt.Errorf("driver factory: %w", domain.ErrFeatureDisabled)
	}
	d, err := s.open(ctx, inv)
	if err != nil {
		return fmt.Errorf("open driver: %w", err)
	}
	defer func() {
		if cerr := d.Close(); cerr != nil {
			slog.Debug("service: close inverter driver", "address", inv.Address(), "err", cerr)
		}
	}()
	return fn(d)
}

// RefreshRatedPower re-reads the device information over a connection of its
// own and stores it through ApplyDeviceInfo. It returns the watts read (0
// when the device does not report the value; the stored setting is then left
// untouched).
//
// The read opens a second TCP session to the inverter, which some data
// loggers refuse while the monitor's poller holds the first one; callers
// that have the monitor available should obtain the DeviceInfo through it
// and call ApplyDeviceInfo, keeping RefreshRatedPower for inverters that are
// not monitored.
func (s *Inverters) RefreshRatedPower(ctx context.Context, userID, id int64) (int, error) {
	inv, err := s.Get(ctx, userID, id)
	if err != nil {
		return 0, err
	}
	info, err := s.ReadInfo(ctx, inv)
	if err != nil {
		return 0, err
	}
	return s.ApplyDeviceInfo(ctx, userID, id, info)
}

// ApplyDeviceInfo stores device information read elsewhere (by the monitor's
// poller, which already holds the connection to the inverter): when info
// reports a sane nominal power it is saved with source
// domain.RatedPowerFromRegister together with the model and serial when
// present. It returns the watts stored (0 when info carries no usable value;
// the inverter is then left untouched).
func (s *Inverters) ApplyDeviceInfo(ctx context.Context, userID, id int64, info *domain.DeviceInfo) (int, error) {
	if info == nil {
		return 0, invalid(ReasonUser)
	}
	if info.RatedPowerW <= 0 || info.RatedPowerW > MaxRatedPowerW {
		return 0, nil
	}
	err := s.update(ctx, userID, id, func(inv *domain.Inverter) {
		inv.RatedPowerW = info.RatedPowerW
		inv.RatedPowerSource = domain.RatedPowerFromRegister
		if info.Model != "" {
			inv.Model = strings.TrimSpace(info.Model)
		}
		if info.Serial != "" {
			inv.Serial = strings.TrimSpace(info.Serial)
		}
	})
	if err != nil {
		return 0, err
	}
	return info.RatedPowerW, nil
}

// normaliseEndpoint validates and canonicalises a host / port / protocol
// triple: the host is trimmed and must be an IP address or a host name
// without spaces or a port suffix; port 0 becomes the protocol's default;
// the protocol must be supported.
func normaliseEndpoint(host string, port int, proto domain.Protocol, loggerSerial uint32) (string, int, domain.Protocol, uint32, error) {
	host = strings.TrimSpace(host)
	if host == "" || strings.ContainsAny(host, " \t\r\n/:@") {
		return "", 0, "", 0, invalid(ReasonHost)
	}
	if ip := net.ParseIP(host); ip == nil {
		// Not an IP: accept a plausible DNS label chain only.
		for _, r := range host {
			ok := r == '.' || r == '-' || r == '_' ||
				(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
			if !ok {
				return "", 0, "", 0, invalid(ReasonHost)
			}
		}
	}
	if !proto.Valid() {
		return "", 0, "", 0, invalid(ReasonProtocol)
	}
	if port == 0 {
		port = proto.DefaultPort()
	}
	if port < 1 || port > 65535 {
		return "", 0, "", 0, invalid(ReasonPort)
	}
	return host, port, proto, loggerSerial, nil
}

// IsUnreachable reports whether err (from Probe, AddManual, ReadInfo, ...)
// means the device did not answer, as opposed to a validation or storage
// problem.
func IsUnreachable(err error) bool {
	return errors.Is(err, domain.ErrDeviceUnreachable)
}

// sameDevice finds the inverter that a device found is: the same logger
// serial, or the same inverter serial read from its registers.
func sameDevice(existing []*domain.Inverter, loggerSerial uint32, info *domain.DeviceInfo) *domain.Inverter {
	serial := ""
	if info != nil {
		serial = strings.TrimSpace(info.Serial)
	}
	for _, e := range existing {
		if (loggerSerial != 0 && e.LoggerSerial == loggerSerial) || (serial != "" && e.Serial == serial) {
			return e
		}
	}
	return nil
}

// move gives inverter e the address it turned up at and journals it.
func (s *Inverters) move(ctx context.Context, e *domain.Inverter, host string, port int, proto domain.Protocol, serial uint32, now time.Time) (*domain.Inverter, error) {
	from := e.Address()
	e.Host, e.Port, e.Protocol = host, port, proto
	if serial != 0 {
		e.LoggerSerial = serial
	}
	e.UpdatedAt = now
	if err := s.repos.Inverters.Update(ctx, e); err != nil {
		return nil, fmt.Errorf("move inverter %d to %s: %w", e.ID, e.Address(), err)
	}
	journal.Record(ctx, s.repos.Journal, domain.JournalEntry{
		UserID: e.UserID, InverterID: e.ID, Category: domain.JournalDevice, Type: domain.EntryInverterMoved, OccurredAt: now,
		Details: map[string]any{"from": from, "to": e.Address()},
	})
	slog.Info("service: inverter moved", "user_id", e.UserID, "inverter_id", e.ID, "from", from, "to", e.Address())
	return e, ErrInverterMoved
}
