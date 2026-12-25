package config

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func loadAllow(v string) (Config, error) {
	return load(map[string]string{"BACKEND_DEPLOY_TOKEN": tok, "BACKEND_STACKS_DIR": "/srv/stacks", "BACKEND_ALLOW_FROM": v})
}

func TestAllowFrom(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     []string
	}{
		{"unset", "", nil},
		{"blank", "  ", nil},
		{"addresses", "203.0.113.9, 2001:db8::1", []string{"203.0.113.9/32", "2001:db8::1/128"}},
		{"networks", "203.0.113.9/24,2001:db8::1/64", []string{"203.0.113.0/24", "2001:db8::/64"}},
		{"mapped address", "::ffff:203.0.113.9", []string{"203.0.113.9/32"}},
		{"trailing comma", "203.0.113.9,", []string{"203.0.113.9/32"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := loadAllow(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			var want []netip.Prefix
			for _, s := range tc.want {
				want = append(want, netip.MustParsePrefix(s))
			}
			if !slices.Equal(c.AllowFrom, want) {
				t.Fatalf("got %v, want %v", c.AllowFrom, want)
			}
		})
	}
}

func TestAllowFromFaults(t *testing.T) {
	for in, want := range map[string]string{
		"flow.example.org":         `BACKEND_ALLOW_FROM: "flow.example.org" is not an address or a CIDR network`,
		"203.0.113.9,10.0.0.0/33":  `BACKEND_ALLOW_FROM: "10.0.0.0/33" is not an address or a CIDR network`,
		"::ffff:203.0.113.0/120":   `BACKEND_ALLOW_FROM: "::ffff:203.0.113.0/120" is not an address or a CIDR network`,
		"203.0.113.9,fe80::1%eth0": `BACKEND_ALLOW_FROM: "fe80::1%eth0" is not an address or a CIDR network`,
		" , ":                      `BACKEND_ALLOW_FROM: names no address`,
	} {
		if _, err := loadAllow(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", in, err, want)
		}
	}
}
