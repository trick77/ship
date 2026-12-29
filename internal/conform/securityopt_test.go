package conform

import (
	"slices"
	"strings"
	"testing"
)

// securityFindings runs the compose rule over a repo of files, each finding as "file: what".
func securityFindings(t *testing.T, files map[string]string) []string {
	t.Helper()
	r := newRepo(t, files)
	var got []string
	for _, f := range (&env{root: r.dir}).securityOpts().findings {
		got = append(got, f.file+": "+f.what)
	}
	return got
}

func TestSecurityOpts_whenColonSeparator_thenFound(t *testing.T) {
	const nnp = "no-new-privileges:true: use = as separator: no-new-privileges=true"
	for _, tc := range []struct{ name, file, body, want string }{
		{"list", "compose.yaml", "    security_opt:\n      - no-new-privileges:true\n", "line 2: " + nnp},
		{"flow", "compose.yaml", "    security_opt: [no-new-privileges:true]\n", "line 1: " + nnp},
		{"double quoted flow", "compose.yaml", `    security_opt: ["no-new-privileges:true"]`, "line 1: " + nnp},
		{"single quoted", "compose.yaml", "    security_opt:\n      - 'no-new-privileges:true' # why\n", "line 2: " + nnp},
		{"nested template", "deploy/agent/compose.yaml.tmpl", "{{ if .X }}\n  security_opt: [no-new-privileges:true]\n",
			"line 2: " + nnp},
		{"example", "compose.yaml.example", "  - no-new-privileges:true\r\n", "line 1: " + nnp},
		{"dotted name", "app/compose.ui.yaml", "  - no-new-privileges:true\n", "line 1: " + nnp},
		{"docker-compose yml", "docker-compose.yml", "  - no-new-privileges:true\n", "line 1: " + nnp},
		{"apparmor", "compose.yaml", "    security_opt:\n      - apparmor:unconfined\n",
			"line 2: apparmor:unconfined: use = as separator: apparmor=unconfined"},
		{"seccomp quoted, same column", "compose.yaml", "    security_opt:\n    # c\n\n    - \"seccomp:unconfined\"\n",
			"line 4: seccomp:unconfined: use = as separator: seccomp=unconfined"},
		{"label with a colon value", "compose.yaml", "    security_opt:\n      - label:type:foo_t\n",
			"line 2: label:type:foo_t: use = as separator: label=type:foo_t"},
		{"flow second element", "compose.yaml", `    security_opt: [label=disable, "label:disable"]`,
			"line 1: label:disable: use = as separator: label=disable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := securityFindings(t, map[string]string{tc.file: tc.body})
			if want := []string{tc.file + ": " + tc.want}; !slices.Equal(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

func TestSecurityOpts_whenTemplateActionSharesTheLine_thenFound(t *testing.T) {
	const file = "compose.yaml.tmpl"
	for _, tc := range []struct{ name, body, want string }{
		{"flow", "{{ if .Hardened }}    security_opt: [no-new-privileges:true]{{ end }}\n",
			"line 1: no-new-privileges:true: use = as separator: no-new-privileges=true"},
		{"block item", "    security_opt:\n{{ if .SELinux }}      - label:disable\n{{ end }}\n",
			"line 2: label:disable: use = as separator: label=disable"},
		{"block key", "{{- if .X }}    security_opt:{{ end }}\n      - apparmor:unconfined\n",
			"line 2: apparmor:unconfined: use = as separator: apparmor=unconfined"},
		{"value action", "    security_opt:\n      - label:{{ .Label }}\n", "line 2: label:{{: use = as separator: label={{"},
		{"pure action lines end no block", "    security_opt:\n{{ end }}\n  {{ .Extra }}\n      - seccomp:unconfined\n",
			"line 4: seccomp:unconfined: use = as separator: seccomp=unconfined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := securityFindings(t, map[string]string{file: tc.body})
			if want := []string{file + ": " + tc.want}; !slices.Equal(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

func TestSecurityOpts_whenFlowSpansLines_thenFound(t *testing.T) {
	want := []string{
		"compose.yaml: line 2: seccomp:unconfined: use = as separator: seccomp=unconfined",
		"compose.yaml: line 3: apparmor:unconfined: use = as separator: apparmor=unconfined",
	}
	for name, body := range map[string]string{
		"open on the key line": "    security_opt: [\n      \"seccomp:unconfined\",\n      apparmor:unconfined\n    ]\n" +
			"    x:\n      - label: x\n      label:y\n",
		"open below the key": "    security_opt:\n      [\"seccomp:unconfined\",\n      apparmor:unconfined]\n" +
			"      label:y\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got := securityFindings(t, map[string]string{"compose.yaml": body}); !slices.Equal(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

func TestSecurityOpts_whenNoColonOption_thenNothing(t *testing.T) {
	for name, body := range map[string]string{
		"equals":       "  security_opt: [no-new-privileges=true, seccomp=unconfined]\n  x:\n    - label=disable\n",
		"equals colon": "  security_opt:\n    - label=type:foo_t\n    - apparmor=unconfined\n",
		"no value":     "  security_opt:\n    - no-new-privileges\n",
		"comments":     "# - no-new-privileges:true\n  security_opt: # [apparmor:x]\n    - label=disable # was label:disable\n",
		"action line":  "{{ end }}\n",
		"multi-line flow": "  security_opt: [\n    \"seccomp=unconfined\",\n    label=type:foo_t\n  ]\n" +
			"  x:\n    - label: x\n    - label:y\n",
		"keys": "  labels:\n    - label: x\n  label: foo\n  seccomp: y\n",
		"labels": "  security_opt:\n    - label=disable\n  labels:\n    - label:foo\n" +
			"    - \"traefik.http.routers.a.rule=Host(`a`)\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got := securityFindings(t, map[string]string{"compose.yaml": body}); got != nil {
				t.Errorf("found %q", got)
			}
		})
	}
}

func TestSecurityOpts_whenNotAComposeFileOrIgnored_thenNothing(t *testing.T) {
	const bad = "  - no-new-privileges:true\n"
	got := securityFindings(t, map[string]string{
		"notes.yaml": bad, "mycompose.yaml": bad, "compose.yaml.bak": bad, "compose.md": bad,
		".gitignore": "local/\n", "local/compose.yaml": bad,
	})
	if got != nil {
		t.Errorf("found %q", got)
	}
}

func TestRun_whenColonSeparator_thenComposeFailsUnlessAllowed(t *testing.T) {
	r := app(t)
	r.write("deploy/compose.yaml", "services:\n  a:\n    security_opt: [no-new-privileges:true]\n")
	out, err := r.run(appShip)
	want := "FAIL compose: line 3: no-new-privileges:true: use = as separator: no-new-privileges=true " +
		"(deploy/compose.yaml)\n"
	if err == nil || !strings.Contains(out, want) {
		t.Errorf("no %q (%v):\n%s", want, err, out)
	}
	out, err = r.run(appShip + "allow:\n  - { rule: compose, path: deploy/compose.yaml, why: foreign }\n")
	if err != nil || !strings.Contains(out, "allowed compose: foreign\n") {
		t.Errorf("allowed: %v\n%s", err, out)
	}
}
