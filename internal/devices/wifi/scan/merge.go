package scan

import (
	"cmp"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// merge de-duplicates what the drivers found and sorts it:
//   - an entry without an ID gets its Addr as the ID;
//   - entries of the same brand and ID become one, each field taken from
//     the first entry that has it (Extra is merged key by key the same way);
//   - a device that needs a token is dropped when another brand's device at
//     the same host needs nothing or a password (a Yeelight bulb also
//     answers Xiaomi's miIO hello);
//   - the rest are sorted by the order of devices.Brands (unknown brands
//     last), then by address in numeric order.
func merge(found []devices.Found) []devices.Found {
	type key struct{ brand, id string }
	index := make(map[key]int)
	var out []devices.Found
	for _, f := range found {
		if f.ID == "" {
			f.ID = f.Addr
		}
		k := key{f.Brand, f.ID}
		if i, ok := index[k]; ok {
			mergeInto(&out[i], f)
			continue
		}
		f.Extra = maps.Clone(f.Extra)
		index[k] = len(out)
		out = append(out, f)
	}

	open := make(map[string]bool) // hosts with a device that needs no token
	for _, f := range out {
		if h := hostOf(f.Addr); h != "" && (f.Need == devices.NeedNone || f.Need == devices.NeedPassword) {
			open[h] = true
		}
	}
	out = slices.DeleteFunc(out, func(f devices.Found) bool {
		return f.Need == devices.NeedToken && open[hostOf(f.Addr)]
	})

	slices.SortStableFunc(out, compareFound)
	return out
}

// mergeInto fills the empty fields of dst from src.
func mergeInto(dst *devices.Found, src devices.Found) {
	fill := func(d *string, s string) {
		if *d == "" {
			*d = s
		}
	}
	fill(&dst.Addr, src.Addr)
	fill(&dst.Model, src.Model)
	fill(&dst.Name, src.Name)
	fill(&dst.Version, src.Version)
	fill(&dst.Why, src.Why)
	if dst.Need == devices.NeedNone {
		dst.Need = src.Need
	}
	for k, v := range src.Extra {
		if dst.Extra == nil {
			dst.Extra = make(map[string]string)
		}
		if _, ok := dst.Extra[k]; !ok {
			dst.Extra[k] = v
		}
	}
}

// compareFound orders by brand, then address, then ID.
func compareFound(a, b devices.Found) int {
	if c := cmp.Compare(brandRank(a.Brand), brandRank(b.Brand)); c != 0 {
		return c
	}
	if c := strings.Compare(a.Brand, b.Brand); c != 0 {
		return c
	}
	if c := compareAddr(a.Addr, b.Addr); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

// brandRank is the place of a brand in devices.Brands, after them when it
// is not there.
func brandRank(brand string) int {
	if i := slices.Index(devices.Brands, brand); i >= 0 {
		return i
	}
	return len(devices.Brands)
}

// compareAddr orders "host" or "host:port" addresses: IP addresses in
// numeric order before host names, then by port.
func compareAddr(a, b string) int {
	ia, pa := splitAddr(a)
	ib, pb := splitAddr(b)
	switch {
	case ia.IsValid() && !ib.IsValid():
		return -1
	case !ia.IsValid() && ib.IsValid():
		return 1
	case ia.IsValid():
		if c := ia.Compare(ib); c != 0 {
			return c
		}
		return cmp.Compare(pa, pb)
	}
	return strings.Compare(a, b)
}

// splitAddr parses "ip" or "ip:port"; the Addr is invalid for a host name.
func splitAddr(s string) (netip.Addr, int) {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap(), int(ap.Port())
	}
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Unmap(), 0
	}
	return netip.Addr{}, 0
}

// hostOf returns the host of "host" or "host:port", lower-cased.
func hostOf(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		addr = h
	}
	return strings.ToLower(addr)
}
