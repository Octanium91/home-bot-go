package tuya

import (
	"reflect"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// devicesJSON is shaped as tinytuya's wizard writes devices.json (ids and
// keys made up).
const devicesJSON = `[
    {
        "name": "Kitchen plug",
        "id": "bf00000000000000aaaa",
        "key": "0123456789abcdef",
        "mac": "aa:bb:cc:dd:ee:ff",
        "uuid": "u1",
        "category": "cz",
        "product_name": "Smart Plug",
        "product_id": "pid1",
        "biz_type": 18,
        "model": "",
        "sub": false,
        "icon": "https://images.tuyaeu.com/x.png",
        "mapping": {
            "1": {"code": "switch_1", "type": "Boolean", "values": {}},
            "19": {"code": "cur_power", "type": "Integer", "values": {"unit": "W", "min": 0, "max": 80000, "scale": 1, "step": 1}}
        },
        "ip": "192.168.1.20",
        "version": "3.4"
    },
    {
        "name": "Lamp",
        "id": "bf00000000000000bbbb",
        "key": "fedcba9876543210",
        "category": "dj",
        "product_id": "pid2",
        "mapping": null,
        "last_ip": "192.168.1.21",
        "version": 3.3
    },
    {
        "name": "Door sensor",
        "id": "bf00000000000000cccc",
        "key": "fedcba9876543210",
        "category": "mcs",
        "product_name": "Door",
        "sub": true,
        "parent": "bf00000000000000dddd",
        "node_id": "a4c1"
    },
    {"name": "Old", "id": "bf00000000000000eeee", "key": "k", "ip": "", "version": "3.6"},
    {"name": "no id"}
]`

func TestParseDevicesJSON(t *testing.T) {
	got, err := ParseDevicesJSON([]byte(devicesJSON))
	if err != nil {
		t.Fatal(err)
	}
	want := []Import{
		{Found: devices.Found{Brand: "tuya", ID: "bf00000000000000aaaa", Addr: "192.168.1.20", Model: "Smart Plug", Name: "Kitchen plug",
			Version: "3.4", Extra: map[string]string{"category": "cz", "product_id": "pid1"}}, Key: "0123456789abcdef"},
		{Found: devices.Found{Brand: "tuya", ID: "bf00000000000000bbbb", Addr: "192.168.1.21", Model: "pid2", Name: "Lamp",
			Version: "3.3", Extra: map[string]string{"category": "dj", "product_id": "pid2"}}, Key: "fedcba9876543210"},
		{Found: devices.Found{Brand: "tuya", ID: "bf00000000000000cccc", Model: "Door", Name: "Door sensor",
			Need: devices.NeedUnsupported, Why: devices.WhyTuyaProtocol, Extra: map[string]string{"category": "mcs"}}, Key: "fedcba9876543210"},
		{Found: devices.Found{Brand: "tuya", ID: "bf00000000000000eeee", Name: "Old", Version: "3.6",
			Need: devices.NeedUnsupported, Why: devices.WhyTuyaProtocol}, Key: "k"},
	}
	if len(got) != len(want) {
		t.Fatalf("%d devices: %+v", len(got), got)
	}
	for i := range want {
		if !reflect.DeepEqual(got[i].Found, want[i].Found) || got[i].Key != want[i].Key {
			t.Errorf("device %d = %+v", i, got[i])
		}
	}
	if len(parseMapping(got[0].Mapping)) != 2 || got[1].Mapping != nil {
		t.Errorf("mappings: %s / %s", got[0].Mapping, got[1].Mapping)
	}

	// The {"devices": [...]} form tinytuya also reads.
	wrapped, err := ParseDevicesJSON([]byte(`{"devices": [{"id": "x1", "key": "k", "version": "3.5"}]}`))
	if err != nil || len(wrapped) != 1 || wrapped[0].Found.Version != "3.5" {
		t.Errorf("wrapped: %+v, %v", wrapped, err)
	}
	for _, bad := range []string{"", "{}", "nonsense", `[{"name": "no id"}]`} {
		if _, err := ParseDevicesJSON([]byte(bad)); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
	if got, err := ParseDevicesJSON([]byte("[]")); err != nil || len(got) != 0 {
		t.Errorf("empty list: %v, %v", got, err)
	}
}
