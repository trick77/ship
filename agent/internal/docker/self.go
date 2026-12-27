package docker

import (
	"path"
	"regexp"
	"strings"
)

var containerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// SelfID is the id of the container whose /proc/self/mountinfo this is, "" when it names none. The hostname is no
// proof of it: an updater that recreates a container from its old config (Watchtower) hands the new one the old id as
// hostname. Docker mounts these three files from the container's own directory, <data root>/containers/<id>/; a data
// root on a mount of its own shortens the path, so only the directory's name counts. In another container's network
// (network_mode: container:x) the files, and so the id, are that container's: the caller must check.
func SelfID(mountinfo string) string {
	for line := range strings.Lines(mountinfo) {
		f := strings.Fields(line) // 3: the source path within its filesystem, 4: the mount point
		if len(f) < 5 {
			continue
		}
		switch f[4] {
		case "/etc/hostname", "/etc/hosts", "/etc/resolv.conf":
			if id := path.Base(path.Dir(f[3])); containerID.MatchString(id) {
				return id
			}
		}
	}
	return ""
}
