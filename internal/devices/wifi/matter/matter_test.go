package matter

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

var _ devices.Driver = (*Driver)(nil)

func TestModel(t *testing.T) {
	tests := []struct{ vp, want string }{
		{"4447+8196", "Aqara (VID 0x115F) PID 0x2004"},
		{"65521+32768", "VID 0xFFF1 PID 0x8000"},
		{"4937", "Apple (VID 0x1349)"},
		{"", ""},
		{"x+1", ""},
		{"70000+1", ""},
	}
	for _, tt := range tests {
		if got := model(tt.vp); got != tt.want {
			t.Errorf("model(%q) = %q, want %q", tt.vp, got, tt.want)
		}
	}
}

func TestDiscover(t *testing.T) {
	a := netip.MustParseAddr("192.0.2.60")
	env := &devices.ScanEnv{Services: func(context.Context) []devices.Service {
		return []devices.Service{
			{Type: "_matterc._udp", Instance: "DD200C20D25AE5F7", Addr: a, Port: 5540,
				TXT: map[string]string{"D": "3840", "VP": "65521+32769", "CM": "1", "DT": "266", "DN": "Test plug"}},
			{Type: "_matter._tcp", Instance: "2906C908D115D362-8FC7772401CD96F8", Addr: a, Port: 5540,
				TXT: map[string]string{"SII": "5000", "SAI": "300", "T": "0"}},
			{Type: "_matter._tcp", Instance: "2906C908D115D362-8FC7772401CD96F8", Addr: a, Port: 5540},
			{Type: "_hap._tcp", Instance: "Bridge", Addr: a, Port: 51826},
		}
	}}
	found, err := New().Discover(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	want := []devices.Found{
		{Brand: "matter", ID: "DD200C20D25AE5F7", Addr: "192.0.2.60:5540", Model: "VID 0xFFF1 PID 0x8001", Name: "Test plug",
			Need: devices.NeedUnsupported, Why: devices.WhyMatter, Extra: map[string]string{"commissionable": "true", "device_type": "266"}},
		{Brand: "matter", ID: "2906C908D115D362-8FC7772401CD96F8", Addr: "192.0.2.60:5540",
			Need: devices.NeedUnsupported, Why: devices.WhyMatter, Extra: map[string]string{"commissionable": "false"}},
	}
	if fmt.Sprint(found) != fmt.Sprint(want) {
		t.Errorf("got %+v\nwant %+v", found, want)
	}
	if f, err := New().Discover(context.Background(), &devices.ScanEnv{}); f != nil || err != nil {
		t.Errorf("no services: %v %v", f, err)
	}
}

func TestUnsupported(t *testing.T) {
	d := New()
	if d.Brand() != devices.BrandMatter {
		t.Error(d.Brand())
	}
	if _, err := d.Probe(context.Background(), "192.0.2.60"); !errors.Is(err, devices.ErrNotThis) {
		t.Error(err)
	}
	if _, _, err := d.Read(context.Background(), &devices.Config{}, ""); !errors.Is(err, devices.ErrUnsupported) {
		t.Error(err)
	}
	if _, err := d.Act(context.Background(), &devices.Config{}, "", "turn_on", nil); !errors.Is(err, devices.ErrUnsupported) {
		t.Error(err)
	}
}
