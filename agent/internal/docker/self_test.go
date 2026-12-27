package docker

import (
	"strings"
	"testing"
)

func TestSelfID(t *testing.T) {
	id, other := strings.Repeat("7a18", 16), strings.Repeat("2cad", 16)
	line := func(root, mountPoint string) string {
		return "612 598 254:1 " + root + " " + mountPoint + " rw,relatime - ext4 /dev/vda1 rw\n"
	}
	const overlay = "598 420 0:52 / / ro,relatime master:1 - overlay overlay rw\n"
	cases := []struct{ name, in, want string }{
		{"docker's default", overlay + line("/var/lib/docker/containers/"+id+"/resolv.conf", "/etc/resolv.conf"), id},
		{"another data root", line("/mnt/data/docker/containers/"+id+"/hostname", "/etc/hostname"), id},
		{"containers on its own mount", line("/"+id+"/hosts", "/etc/hosts"), id},
		{"another mount's path", line("/var/lib/docker/containers/"+other+"/hostname", "/mnt/hostname") +
			line("/var/lib/docker/containers/"+id+"/hostname", "/etc/hostname"), id},
		{"hosts replaced by a bind mount", line("/srv/stacks/agent/hosts", "/etc/hosts") +
			line("/var/lib/docker/containers/"+id+"/hostname", "/etc/hostname"), id},
		{"short id", line("/var/lib/docker/containers/"+id[:12]+"/hostname", "/etc/hostname"), ""},
		{"not hex", line("/var/lib/docker/containers/"+strings.Repeat("z", 64)+"/hostname", "/etc/hostname"), ""},
		{"no container", overlay, ""},
		{"cut line", "612 598 254:1\n", ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SelfID(tc.in); got != tc.want {
				t.Errorf("SelfID = %q, want %q", got, tc.want)
			}
		})
	}
}
