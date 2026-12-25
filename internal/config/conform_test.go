package config

import "testing"

func TestParse_whenAllowAndVisibility_thenMatched(t *testing.T) {
	c, err := Parse([]byte("visibility: private\nallow:\n  - { rule: distroless, image: -agent, why: smartctl needs root }\n" +
		"  - { rule: scaffold, path: ui/eslint.config.js, why: own rule }\n  - { rule: golangci, why: legacy }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Visibility != "private" {
		t.Errorf("visibility %q", c.Visibility)
	}
	agent, own := "-agent", ""
	if a, ok := c.Allowed("distroless", &agent, "Containerfile"); !ok || a.Why != "smartctl needs root" {
		t.Errorf("agent: %+v %v", a, ok)
	}
	if _, ok := c.Allowed("distroless", &own, "Containerfile"); ok {
		t.Error("own image allowed")
	}
	if _, ok := c.Allowed("distroless", nil, "Containerfile"); ok {
		t.Error("no image allowed by an image entry")
	}
	if _, ok := c.Allowed("scaffold", nil, "Makefile"); ok {
		t.Error("other path allowed")
	}
	if _, ok := c.Allowed("scaffold", nil, "ui/eslint.config.js"); !ok {
		t.Error("path entry")
	}
	if _, ok := c.Allowed("golangci", nil, "x/.golangci.yaml"); !ok {
		t.Error("rule-wide entry")
	}
}

// An allow path is cleaned as the findings name files: ./Makefile and Makefile/ excuse Makefile.
func TestParse_whenAllowPathUnclean_thenCleaned(t *testing.T) {
	for _, p := range []string{"./Makefile", "Makefile/", "x/../Makefile"} {
		c, err := Parse([]byte("allow:\n  - { rule: scaffold, path: " + p + ", why: own }\n"))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if _, ok := c.Allowed("scaffold", nil, "Makefile"); !ok {
			t.Errorf("%s: Makefile not allowed (path %q)", p, c.Allow[0].Path)
		}
	}
}

// Findings on an image carry its containerfile as configured: an allow path must match it however either is spelled.
func TestParse_whenContainerfileUnclean_thenCleaned(t *testing.T) {
	for _, p := range []string{"./docker/Containerfile", "docker//Containerfile", "x/../docker/Containerfile"} {
		c, err := Parse([]byte("images:\n  - { containerfile: " + p + " }\n" +
			"allow:\n  - { rule: distroless, path: docker/Containerfile, why: own }\n"))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if f := c.Images[0].Containerfile; f != "docker/Containerfile" {
			t.Errorf("%s: containerfile %q", p, f)
		}
		if _, ok := c.Allowed("distroless", &c.Images[0].Suffix, c.Images[0].Containerfile); !ok {
			t.Errorf("%s: not allowed", p)
		}
	}
}

func TestParse_whenAllowWithoutWhyOrBadVisibility_thenError(t *testing.T) {
	for _, s := range []string{"allow:\n  - { rule: scaffold }\n", "allow:\n  - { why: x }\n", "visibility: internal\n",
		"allow:\n  - { rule: scaffold, why: \"  \" }\n", "allow:\n  - { rule: scaffold, path: ../x, why: y }\n",
		"allow:\n  - { rule: scaffold, path: /etc/x, why: y }\n", "allow:\n  - { rule: scaffold, path: ./, why: y }\n"} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}
