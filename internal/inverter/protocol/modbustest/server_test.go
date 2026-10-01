package modbustest

import (
	"context"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/inverter/protocol"
)

func TestHelpersAndAddress(t *testing.T) {
	srv := Start(t, map[uint16]uint16{1: 1})
	if srv.Host() != "127.0.0.1" || srv.Port() == 0 || srv.Serial() != 0 {
		t.Fatalf("host=%q port=%d serial=%d", srv.Host(), srv.Port(), srv.Serial())
	}
	srv.SetString(3, "2306012345")
	srv.SetU32(20, 120000)
	srv.SetI16(190, -1500)
	srv.SetAll(map[uint16]uint16{184: 78})

	tr := protocol.NewModbusTCP(srv.Addr(), time.Second)
	defer tr.Close()
	regs, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 3, 5)
	if err != nil {
		t.Fatal(err)
	}
	if regs[0] != 0x3233 || regs[4] != 0x3435 {
		t.Fatalf("serial regs = %04X", regs)
	}
	regs, err = tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 20, 2)
	if err != nil {
		t.Fatal(err)
	}
	if regs[0] != uint16(120000&0xFFFF) || regs[1] != uint16(120000>>16) {
		t.Fatalf("u32 regs = %v", regs)
	}
	if v, ok := srv.Get(190); !ok || int16(v) != -1500 {
		t.Fatalf("Get(190) = %d, %v", v, ok)
	}
	if v, _ := srv.Get(184); v != 78 {
		t.Fatalf("Get(184) = %d", v)
	}
	srv.Delete(184)
	if _, ok := srv.Get(184); ok {
		t.Fatal("Delete did not unmap the register")
	}
	// Unmapped registers read as 0 unless strict.
	regs, err = tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 184, 1)
	if err != nil || regs[0] != 0 {
		t.Fatalf("lenient read: %v %v", regs, err)
	}
	// Bad function codes yield exception 1.
	if _, err := tr.ReadRegisters(context.Background(), 1, 0x10, 0, 1); err == nil {
		t.Fatal("unsupported function should fail")
	}
	// Close is idempotent and also runs from t.Cleanup.
	srv.Close()
	srv.Close()
}

func TestNewServerShortcuts(t *testing.T) {
	addr := NewServer(t, map[uint16]uint16{0: 3})
	tr := protocol.NewModbusTCP(addr, time.Second)
	defer tr.Close()
	if regs, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadInput, 0, 1); err != nil || regs[0] != 3 {
		t.Fatalf("tcp: %v %v", regs, err)
	}

	saddr := NewSolarmanServer(t, 77, map[uint16]uint16{0: 5})
	st := protocol.NewSolarmanV5(saddr, 77, time.Second)
	defer st.Close()
	if regs, err := st.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 1); err != nil || regs[0] != 5 {
		t.Fatalf("solarman: %v %v", regs, err)
	}
}
