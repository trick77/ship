package config

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

const assetHead = "assets:\n  - kind: freebsd-pkg\n"

// asset is ship.yaml with one valid freebsd-pkg entry plus extra, lines of the entry.
func asset(extra ...string) string {
	s := assetHead + "    comment: Guard\n    main: ./cmd/x\n    bin: /usr/local/sbin/x\n"
	for _, l := range extra {
		s += "    " + l + "\n"
	}
	return s
}

func TestAssets_whenFreeBSDPkg_thenParsedWithDefaults(t *testing.T) {
	c, err := Parse([]byte(`assets:
  - kind: freebsd-pkg
    name: homeguard
    comment: Network guard for OPNsense
    main: ./cmd/homeguard
    bin: /usr/local/sbin/homeguard
    files:
      - src: ./packaging/freebsd//rc.d/homeguard
        dst: /usr/local/etc/rc.d/homeguard
        mode: "0755"
      - src: packaging/freebsd/homeguard.conf
        dst: /usr/local/etc/homeguard.conf
      - src: packaging/freebsd/tool
        dst: /usr/local/bin/tool
        mode: 0755
    scripts:
      post-install: ./packaging/freebsd/post-install.sh
      pre-deinstall: packaging/x/../freebsd/pre-deinstall.sh
    message: ./packaging/freebsd/pkg-message
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Assets) != 1 {
		t.Fatalf("assets: %+v", c.Assets)
	}
	a := c.Assets[0]
	if a.Kind != KindFreeBSDPkg || a.Name != "homeguard" || a.Desc != "Network guard for OPNsense" ||
		a.Main != "./cmd/homeguard" || a.Bin != "/usr/local/sbin/homeguard" ||
		a.Message != "packaging/freebsd/pkg-message" {
		t.Errorf("asset: %+v", a)
	}
	files := []AssetFile{
		{Src: "packaging/freebsd/rc.d/homeguard", Dst: "/usr/local/etc/rc.d/homeguard", Mode: "0755"},
		{Src: "packaging/freebsd/homeguard.conf", Dst: "/usr/local/etc/homeguard.conf", Mode: "0644"},
		{Src: "packaging/freebsd/tool", Dst: "/usr/local/bin/tool", Mode: "0755"},
	}
	if !slices.Equal(a.Files, files) {
		t.Fatalf("files: %+v", a.Files)
	}
	if a.Files[0].Perm() != 0o755 || a.Files[1].Perm() != 0o644 {
		t.Errorf("perm: %o %o", a.Files[0].Perm(), a.Files[1].Perm())
	}
	if want := map[string]string{"post-install": "packaging/freebsd/post-install.sh",
		"pre-deinstall": "packaging/freebsd/pre-deinstall.sh"}; !maps.Equal(a.Scripts, want) {
		t.Errorf("scripts: %v", a.Scripts)
	}
}

func TestAssets_whenDescSet_thenKeptAsWritten(t *testing.T) {
	c, err := Parse([]byte(asset("desc: \"one\\n\\ttwo\"")))
	if err != nil || c.Assets[0].Desc != "one\n\ttwo" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestAssets_whenNone_thenEmpty(t *testing.T) {
	c, err := Parse([]byte("base: main\n"))
	if err != nil || len(c.Assets) != 0 {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestAssets_whenInvalid_thenRejectedNamingEntry(t *testing.T) {
	// entry is an asset of exactly these fields; kind is always there.
	entry := func(comment, main, bin string) string {
		return assetHead + "    comment: " + comment + "\n    main: " + main + "\n    bin: " + bin + "\n"
	}
	file := func(src, dst, mode string) string {
		return asset("files: [{src: " + src + ", dst: " + dst + ", mode: " + mode + "}]")
	}
	second := strings.TrimPrefix(asset(), "assets:\n")
	for name, tc := range map[string]struct{ in, want string }{
		"unknown kind":      {"assets: [{kind: deb}]\n", `assets[0]: kind "deb", want freebsd-pkg`},
		"no kind":           {"assets: [{}]\n", `assets[0]: kind ""`},
		"bad name":          {asset("name: Home Guard"), `assets[0]: name "Home Guard"`},
		"name dash first":   {asset("name: -x"), `assets[0]: name "-x"`},
		"no comment":        {entry(`""`, "./x", "/x"), `assets[0]: comment ""`},
		"comment lines":     {entry(`"a\nb"`, "./x", "/x"), `assets[0]: comment "a\nb"`},
		"comment newline":   {entry(`"a\n"`, "./x", "/x"), `assets[0]: comment "a\n"`},
		"desc control":      {asset(`desc: "a\0b"`), `assets[0]: desc "a\x00b"`},
		"no main":           {entry("a", `""`, "/x"), `assets[0]: main ""`},
		"main import path":  {entry("a", "cmd/x", "/x"), `assets[0]: main "cmd/x"`},
		"main outside":      {entry("a", "./../x", "/x"), `assets[0]: main "./../x"`},
		"main space":        {entry("a", "./a b", "/x"), `assets[0]: main "./a b"`},
		"no bin":            {entry("a", "./x", `""`), `assets[0]: bin ""`},
		"bin root":          {entry("a", "./x", "/"), `assets[0]: bin "/"`},
		"bin dir":           {entry("a", "./x", "/usr/sbin/"), `assets[0]: bin "/usr/sbin/"`},
		"bin dotdot":        {entry("a", "./x", "/usr/../x"), `assets[0]: bin "/usr/../x"`},
		"bin control":       {entry("a", "./x", `"/a\tb"`), `assets[0]: bin "/a\tb"`},
		"dst relative":      {file("a", "etc/a", `"0644"`), `assets[0].files[0]: dst "etc/a"`},
		"dst is bin":        {file("a", "/usr/local/sbin/x", `"0644"`), `dst "/usr/local/sbin/x" listed twice`},
		"dst twice":         {asset("files: [{src: a, dst: /a}, {src: b, dst: /a}]"), `assets[0].files[1]: dst "/a" listed twice`},
		"mode no zero":      {file("a", "/a", `"755"`), `assets[0].files[0]: mode "755"`},
		"mode number":       {file("a", "/a", "755"), `assets[0].files[0]: mode "755"`},
		"mode not octal":    {file("a", "/a", `"0855"`), `assets[0].files[0]: mode "0855"`},
		"src missing":       {asset("files: [{dst: /a}]"), `assets[0].files[0]: src ""`},
		"src outside":       {file("../x", "/a", `"0644"`), `assets[0].files[0]: src "../x"`},
		"src absolute":      {file("/etc/passwd", "/a", `"0644"`), `assets[0].files[0]: src "/etc/passwd"`},
		"script key":        {asset("scripts: {post-upgrade: a.sh}"), `assets[0].scripts: "post-upgrade"`},
		"script outside":    {asset("scripts: {post-install: ../a.sh}"), `assets[0].scripts: post-install "../a.sh"`},
		"message outside":   {asset("message: ../m"), `assets[0]: message "../m"`},
		"no name twice":     {asset() + second, `assets[1]: freebsd-pkg with name "" listed twice`},
		"name twice":        {asset("name: x") + second + "    name: x\n", `assets[1]: freebsd-pkg with name "x" listed twice`},
		"unknown key":       {asset("binary: x"), "field binary not found"},
		"unknown file key":  {asset("files: [{source: x}]"), "field source not found"},
		"second is invalid": {asset("name: x") + second + "    name: X\n", `assets[1]: name "X"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.in))
			if err == nil || !strings.HasPrefix(err.Error(), File+": ") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want %s", err, tc.want)
			}
		})
	}
}

func TestAssets_whenTwoNames_thenBothKept(t *testing.T) {
	c, err := Parse([]byte(asset() + strings.TrimPrefix(asset("name: y"), "assets:\n")))
	if err != nil || len(c.Assets) != 2 {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestAsset_whenGoBuild_thenStampedFreeBSDBuild(t *testing.T) {
	args, env := Asset{Main: "./cmd/x"}.GoBuild("1.2.3", "/tmp/a b/x")
	if want := []string{"build", "-trimpath", "-ldflags",
		"-s -w -X github.com/trick77/ship/kit/version.Version=1.2.3", "-o", "/tmp/a b/x", "./cmd/x"}; !slices.Equal(args, want) {
		t.Errorf("args: %q", args)
	}
	if want := []string{"GOOS=freebsd", "GOARCH=amd64", "CGO_ENABLED=0"}; !slices.Equal(env, want) {
		t.Errorf("env: %q", env)
	}
}

func TestAssets_whenNamed_thenPkgAndFileName(t *testing.T) {
	for _, tc := range []struct{ name, repo, pkg string }{
		{"", "trick77/homeguard", "homeguard"},
		{"", "trick77/HomeGuard", "homeguard"},
		{"guard", "trick77/homeguard", "guard"},
		{"guard", "o/Bad Name", "guard"},
		{"", "o/Bad Name", ""},
		{"", "", ""},
	} {
		a := Asset{Name: tc.name}
		pkg, err := a.PkgName(tc.repo)
		file, ferr := a.FileName(tc.repo)
		if tc.pkg == "" {
			if err == nil || ferr == nil {
				t.Errorf("%+v: got %q %q, want errors", tc, pkg, file)
			}
			continue
		}
		if err != nil || ferr != nil || pkg != tc.pkg || file != tc.pkg+"-freebsd-amd64.pkg" {
			t.Errorf("%+v: got %q %v, %q %v", tc, pkg, err, file, ferr)
		}
	}
}
