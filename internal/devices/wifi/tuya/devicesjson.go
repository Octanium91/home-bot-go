package tuya

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// Import is a device of tinytuya's devices.json.
type Import struct {
	Found   devices.Found
	Key     string          // the local key
	Mapping json.RawMessage // the data points ("mapping" of devices.json), may be nil
}

// deviceEntry is a device as tinytuya's wizard writes it.
type deviceEntry struct {
	Name        string          `json:"name"`
	ID          string          `json:"id"`
	Key         string          `json:"key"`
	Category    string          `json:"category"`
	ProductName string          `json:"product_name"`
	ProductID   string          `json:"product_id"`
	IP          string          `json:"ip"`
	LastIP      string          `json:"last_ip"`
	Version     json.RawMessage `json:"version"`
	Mapping     json.RawMessage `json:"mapping"`
	Sub         bool            `json:"sub"`
}

// ParseDevicesJSON reads tinytuya's devices.json: an array of devices, or
// an object with one under "devices". A device without an id is skipped. A
// sub-device of a gateway (Zigbee, BLE) is found but unsupported: it is
// reached through its gateway, which the driver does not do.
func ParseDevicesJSON(data []byte) ([]Import, error) {
	data = bytes.TrimPrefix(bytes.TrimSpace(data), []byte("\xef\xbb\xbf"))
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		var wrapped struct {
			Devices []json.RawMessage `json:"devices"`
		}
		if err2 := json.Unmarshal(data, &wrapped); err2 != nil || wrapped.Devices == nil {
			return nil, fmt.Errorf("tuya: not a devices.json: %w", err)
		}
		raw = wrapped.Devices
	}
	var out []Import
	for _, r := range raw {
		var e deviceEntry
		if err := json.Unmarshal(r, &e); err != nil {
			continue
		}
		e.ID = strings.TrimSpace(e.ID)
		if e.ID == "" {
			continue
		}
		f := devices.Found{
			Brand:   devices.BrandTuya,
			ID:      e.ID,
			Addr:    strings.TrimSpace(e.IP),
			Model:   strings.TrimSpace(e.ProductName),
			Name:    strings.TrimSpace(e.Name),
			Version: jsonVersion(e.Version),
			Need:    devices.NeedNone,
		}
		if f.Addr == "" {
			f.Addr = strings.TrimSpace(e.LastIP)
		}
		if f.Model == "" {
			f.Model = strings.TrimSpace(e.ProductID)
		}
		extra := map[string]string{}
		if e.Category != "" {
			extra[extraCategory] = e.Category
		}
		if e.ProductID != "" {
			extra[extraProduct] = e.ProductID
		}
		if len(extra) > 0 {
			f.Extra = extra
		}
		switch {
		case e.Sub:
			f.Need, f.Why = devices.NeedUnsupported, devices.WhyTuyaProtocol
		case f.Version != "" && !supported(f.Version):
			f.Need, f.Why = devices.NeedUnsupported, devices.WhyTuyaProtocol
		}
		imp := Import{Found: f, Key: e.Key}
		if m := bytes.TrimSpace(e.Mapping); len(m) > 0 && !bytes.Equal(m, []byte("null")) && !bytes.Equal(m, []byte("{}")) {
			imp.Mapping = json.RawMessage(bytes.Clone(m))
		}
		out = append(out, imp)
	}
	if out == nil && len(raw) > 0 {
		return nil, errors.New("tuya: no device with an id in devices.json")
	}
	return out, nil
}

// jsonVersion reads a version written as "3.3" or 3.3; "" when there is
// none.
func jsonVersion(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		var f float64
		if json.Unmarshal(raw, &f) != nil {
			return ""
		}
		s = strconv.FormatFloat(f, 'f', -1, 64)
	}
	s = strings.TrimSpace(s)
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
		return strconv.FormatFloat(f, 'f', 1, 64)
	}
	return ""
}
