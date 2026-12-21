package docker

import "testing"

func TestRepo(t *testing.T) {
	const dg = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, c := range []struct{ ref, want string }{
		{"nginx", "nginx"},
		{"nginx:1", "nginx"},
		{"nginx" + dg, "nginx"},
		{"nginx:1" + dg, "nginx"},
		{"library/nginx", "nginx"},
		{"docker.io/nginx:1", "nginx"},
		{"docker.io/library/nginx:1", "nginx"},
		{"docker.io/library/nginx" + dg, "nginx"},
		{"index.docker.io/library/nginx:1", "nginx"},
		{"docker.io/user/app:2", "user/app"},
		{"user/app", "user/app"},
		{"ghcr.io/o/r", "ghcr.io/o/r"},
		{"ghcr.io/o/r:v1.2.3", "ghcr.io/o/r"},
		{"ghcr.io/o/r:v1" + dg, "ghcr.io/o/r"},
		{"host:5000/r", "host:5000/r"},
		{"host:5000/r:1", "host:5000/r"},
		{"host:5000/r" + dg, "host:5000/r"},
		{"host:5000/r:1" + dg, "host:5000/r"},
	} {
		if got := Repo(c.ref); got != c.want {
			t.Errorf("Repo(%q) = %q, want %q", c.ref, got, c.want)
		}
	}
}
