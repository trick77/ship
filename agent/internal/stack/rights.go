package stack

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Input is one side of the comparison.
type Input struct {
	Config []byte   // the resolved config, all profiles
	Active []string // names of the services compose would start (config without --profile '*')
}

// Report is what a new compose file asks for.
type Report struct {
	Needs   []string // what the new file asks for beyond the old one, one line each: "service loom: cap_add"; sorted
	Refused []string // what a managed stack never may: "service x: build"; sorted
	// Paths are the paths below the stack's dir compose newly reads or mounts, those in Needs too: sources of binds, env
	// and label files, files of secrets and configs. The caller must still prove they hold no symlink component, an
	// approval is for the path as written. Absolute, sorted, unique.
	Paths []string
}

// freeKeys of a service may hold anything: they change what runs in the container, not what the container may do to
// the host. An allowlist: a key compose adds tomorrow needs approval.
var freeKeys = map[string]bool{
	"image": true, "command": true, "entrypoint": true, "environment": true, "healthcheck": true, "depends_on": true,
	"restart": true, "mem_limit": true, "mem_reservation": true, "memswap_limit": true, "cpus": true,
	"cpu_shares": true, "cpu_quota": true, "cpu_period": true, "pids_limit": true, "tmpfs": true, "shm_size": true,
	"init": true, "stop_signal": true, "stop_grace_period": true, "working_dir": true, "profiles": true,
}

// shrinkingLists may lose entries: less in the file is less on the host. No other key may join unless that holds for
// it: a dropped ulimit, sysctl or logging is docker's default, which may allow more.
var shrinkingLists = map[string]bool{
	"cap_add": true, "ports": true, "expose": true, "devices": true, "device_cgroup_rules": true, "extra_hosts": true,
	"secrets": true, "configs": true,
}

// droppable tells whether key may go as a whole: only from a value that shared something. Dropping `network_mode: none`,
// `ipc: private` or a sandboxed runtime ends an isolation, docker's default allows more.
func droppable(key string, was any) bool {
	v := str(was)
	switch key {
	case "privileged":
		return true
	case "network_mode", "pid", "ipc":
		return v == "host" || strings.HasPrefix(v, "service:") || strings.HasPrefix(v, "container:")
	case "userns_mode":
		return v == "host"
	}
	return false
}

// object is a decoded JSON object.
type object = map[string]any

// config is a resolved compose config. services holds all of them, whatever their profile.
type config struct {
	top      object
	services map[string]object
}

// Stack is where a compose project stands on the host.
type Stack struct {
	Project     string
	Dir         string // the working dir, absolute
	ComposeFile string // absolute
	// EnvFiles are the --env-file paths compose gets. They hold the stack's secrets as Dir's .env does.
	EnvFiles []string
}

type guard struct {
	old, next config
	project   string
	dir       string
	protected []string // the compose file, .env and the env files compose gets: no container may mount them, read-only neither
	writable  []mount  // every bind mounted read-write, in both configs
	readOnly  []string // sources old mounts read-only
	reads     []string // files compose itself reads for next: env and label files, files of secrets and configs
	report    Report
}

// mount is one read-write bind; service and index name its entry in next, service is "" for one of old's.
type mount struct {
	source  string
	service string
	index   int
}

// Rights lists what next asks for beyond old in the stack s.
func Rights(old, next Input, s Stack) (Report, error) {
	if !filepath.IsAbs(s.Dir) || !filepath.IsAbs(s.ComposeFile) {
		return Report{}, fmt.Errorf("stack: %q and %q must be absolute", s.Dir, s.ComposeFile)
	}
	g := &guard{project: s.Project, dir: filepath.Clean(s.Dir)}
	g.protected = []string{filepath.Clean(s.ComposeFile), filepath.Join(g.dir, ".env")}
	for _, f := range s.EnvFiles {
		g.protected = append(g.protected, g.abs(f))
	}
	var err error
	if g.old, err = decode(old.Config); err != nil {
		return Report{}, fmt.Errorf("old compose config: %w", err)
	}
	if g.next, err = decode(next.Config); err != nil {
		return Report{}, fmt.Errorf("new compose config: %w", err)
	}
	g.collectBinds()
	g.collectReads()
	for _, name := range next.Active {
		svc, ok := g.next.services[name]
		if !ok {
			return Report{}, fmt.Errorf("new compose config: no service %q", name)
		}
		// One a profile kept off did not run: what its text asks for was never granted.
		var base object
		if slices.Contains(old.Active, name) {
			base = g.old.services[name]
		}
		g.service(name, base, svc)
	}
	g.topLevel()
	for _, l := range []*[]string{&g.report.Needs, &g.report.Refused, &g.report.Paths} {
		slices.Sort(*l)
		*l = slices.Compact(*l)
	}
	return g.report, nil
}

// Unescape turns the `$$` of `docker compose config` back into `$`. Compose doubles every `$` of its output, keys
// included, so that it can be read as a compose file again; paths and labels must be compared as docker gets them.
func Unescape(config []byte) []byte { return bytes.ReplaceAll(config, []byte("$$"), []byte("$")) }

func decode(b []byte) (config, error) {
	d := json.NewDecoder(bytes.NewReader(Unescape(b)))
	d.UseNumber() // two large numbers must not become equal as float64
	var top object
	if err := d.Decode(&top); err != nil {
		return config{}, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return config{}, errors.New("text after the config")
	}
	if top == nil {
		return config{}, errors.New("not an object")
	}
	c := config{top: top, services: map[string]object{}}
	for _, k := range []string{"services", "networks", "volumes", "secrets", "configs"} {
		if _, ok := top[k].(object); !ok && top[k] != nil {
			return config{}, fmt.Errorf("%s: not an object", k)
		}
	}
	for name, v := range asObject(top["services"]) {
		svc, ok := v.(object)
		if !ok {
			return config{}, fmt.Errorf("service %s: not an object", name)
		}
		c.services[name] = svc
	}
	return c, nil
}

func (g *guard) need(format string, args ...any) {
	g.report.Needs = append(g.report.Needs, fmt.Sprintf(format, args...))
}

// newPath lists path for the caller's symlink check. One outside the stack's dir is the owner's explicit grant, links
// and all.
func (g *guard) newPath(path string) {
	if below(g.dir, path) {
		g.report.Paths = append(g.report.Paths, path)
	}
}

// device is the host path the volume definition def binds (`type: none, o: bind, device: /path`), empty without one.
func device(def any) string {
	d := str(asObject(asObject(def)["driver_opts"])["device"])
	if !filepath.IsAbs(d) {
		return "" // tmpfs, or an NFS export
	}
	return filepath.Clean(d)
}

// collectBinds takes in switched-off services too: one may have run before, or be started by hand.
func (g *guard) collectBinds() {
	add := func(c config, isNext bool) {
		for name, svc := range c.services {
			for i, v := range asList(svc["volumes"]) {
				e := asObject(v)
				source := ""
				switch e["type"] {
				case "bind":
					source = filepath.Clean(str(e["source"]))
				case "volume":
					source = device(asObject(c.top["volumes"])[str(e["source"])])
				}
				if source == "" {
					continue
				}
				if e["read_only"] == true {
					if !isNext {
						g.readOnly = append(g.readOnly, source)
					}
					continue
				}
				m := mount{source: source}
				if isNext {
					m.service, m.index = name, i
				}
				g.writable = append(g.writable, m)
			}
		}
	}
	add(g.old, false)
	add(g.next, true)
}

// collectReads takes in switched-off services too: compose reads their files once they are switched on.
func (g *guard) collectReads() {
	add := func(path string) {
		if path != "" {
			g.reads = append(g.reads, g.abs(path))
		}
	}
	for _, svc := range g.next.services {
		for _, key := range []string{"env_file", "label_file"} {
			for _, v := range asList(listed(svc[key])) {
				add(entryPath(v))
			}
		}
	}
	for _, kind := range []string{"secrets", "configs"} {
		for _, def := range asObject(g.next.top[kind]) {
			add(str(asObject(def)["file"]))
		}
	}
}

// abs is path cleaned, a relative one below the stack's dir.
func (g *guard) abs(path string) string {
	if path != "" && !filepath.IsAbs(path) {
		path = filepath.Join(g.dir, path)
	}
	return filepath.Clean(path)
}

// listed is an env_file or label_file as a list: a single file may stand there as a plain string.
func listed(v any) any {
	if s, ok := v.(string); ok {
		return []any{s}
	}
	return v
}

// entryPath is the path of one env_file or label_file entry, an object or a plain string.
func entryPath(entry any) string {
	if e, ok := entry.(object); ok {
		return str(e["path"])
	}
	return str(entry)
}

// service checks one service; base is nil for a new one.
func (g *guard) service(name string, base, svc object) {
	for _, key := range keys(base, svc) {
		was, is := base[key], svc[key]
		if freeKeys[key] {
			continue
		}
		ok := true
		switch key {
		case "build":
			if is != nil {
				g.report.Refused = append(g.report.Refused, fmt.Sprintf("service %s: build", name))
			}
		case "labels":
			g.labels(name, was, is)
		case "networks":
			g.networks(name, was, is, svc["network_mode"])
		case "volumes":
			g.volumes(name, was, is)
		case "env_file", "label_file":
			ok = g.files(listed(was), listed(is))
		case "pre_start", "post_start", "pre_stop":
			// Images are free here as in a service.
			ok = same(withoutImages(was), withoutImages(is))
		case "read_only":
			ok = is == true || was != true
		case "cap_drop":
			ok = same(was, is) || holdsAll(is, was)
		case "security_opt":
			ok = securityOpt(was, is)
		case "user":
			ok = user(was, is)
		default:
			ok = same(was, is) || shrinkingLists[key] && holdsAll(was, is) ||
				(is == nil || key == "privileged" && is == false) && droppable(key, was)
		}
		if !ok {
			g.need("service %s: %s", name, key)
		}
	}
}

// labels: Traefik's route traffic and hold its access rules, so one gone counts like one changed. Traefik reads them
// in any case.
func (g *guard) labels(name string, was, is any) {
	w, wok := was.(object)
	i, iok := is.(object)
	if was != nil && !wok || is != nil && !iok {
		if !same(was, is) {
			g.need("service %s: labels", name)
		}
		return
	}
	for _, k := range keys(w, i) {
		lower := strings.ToLower(k)
		if !strings.HasPrefix(lower, "traefik.") || lower == "traefik.enable" && i[k] == "false" {
			continue
		}
		if !same(w[k], i[k]) {
			g.need("service %s: label %s", name, k)
		}
	}
}

// withoutImages is a list of hooks, each without its image.
func withoutImages(hooks any) any {
	list, ok := hooks.([]any)
	if !ok {
		return hooks
	}
	out := make([]any, len(list))
	for i, h := range list {
		if e, ok := h.(object); ok {
			e = maps.Clone(e)
			delete(e, "image")
			h = e
		}
		out[i] = h
	}
	return out
}

// networks: mode is next's network_mode.
func (g *guard) networks(name string, was, is, mode any) {
	joined, ok := is.(object)
	if !ok && is != nil {
		g.need("service %s: networks", name)
		return
	}
	if len(joined) == 0 && (mode == nil || mode == "") {
		joined = object{"default": nil} // where compose puts a service that names none
	}
	base := asObject(was)
	// Only on internal networks so far: any other one is its way to the outside.
	confined := len(base) > 0
	for n := range base {
		confined = confined && g.old.internal(n)
	}
	defs := asObject(g.next.top["networks"])
	for n, is := range joined {
		def, defined := defs[n]
		was, on := base[n]
		// One it was on already that is internal no more: freeNetwork has it, as long as next defines it.
		leaves := confined && !g.next.internal(n) && (!on || !defined)
		// As with volumes, a top-level network that is merely unchanged is not enough: this service was not on it so far.
		if !leaves && (!defined && n == "default" || defined && g.plainNetwork(n, def)) {
			continue
		}
		// On a network others share, an alias or an address can take another container's place.
		if leaves || !on || !sameDef(was, is) {
			g.need("service %s: network %s", name, n)
		}
	}
}

// internal tells whether c defines network name as cut off from the outside.
func (c config) internal(name string) bool {
	return asObject(asObject(c.top["networks"])[name])["internal"] == true
}

func (g *guard) volumes(name string, was, is any) {
	list, ok := is.([]any)
	if !ok && !same(is, nil) {
		g.need("service %s: volumes", name)
		return
	}
	base := asList(was)
	for i, v := range list {
		e, ok := v.(object)
		if !ok {
			g.need("service %s: volumes", name)
			continue
		}
		if slices.ContainsFunc(base, func(b any) bool { return sameFields(asObject(b), e) }) {
			continue
		}
		source, target := str(e["source"]), str(e["target"])
		switch e["type"] {
		case "tmpfs":
			continue
		case "volume":
			// Without a source it is an anonymous volume, nothing any other container has. A top-level volume that is
			// merely unchanged is not enough: this service did not mount it so far.
			def, defined := asObject(g.next.top["volumes"])[source]
			if e["source"] == nil || defined && g.plainVolume(source, def) {
				continue
			}
			g.newPath(device(def))
		case "bind":
			g.newPath(filepath.Clean(source))
			if g.freeBind(name, i, e) {
				continue
			}
		}
		if source != "" {
			target = source + ":" + target
		}
		g.need("service %s: volume %s", name, target)
	}
}

// freeBind: a bind that reaches nothing but the stack's own files.
func (g *guard) freeBind(service string, index int, entry object) bool {
	source := filepath.Clean(str(entry["source"]))
	if !g.ownFile(source) || g.containerWrites(source, service, index) {
		return false
	}
	if entry["read_only"] == true {
		return true
	}
	// The container could swap a file compose reads for a symlink, which compose follows at the next deploy.
	if slices.ContainsFunc(g.reads, func(f string) bool { return f == source || below(source, f) }) {
		return false
	}
	// What was mounted read-only was meant to stay unwritten. A source the service already had read-write cannot get
	// here, containerWrites has it.
	return !slices.ContainsFunc(g.readOnly, func(ro string) bool { return overlap(ro, source) })
}

// containerWrites: a container can write to path, or to a parent or child of it. It could put a symlink there, and
// docker and compose follow it. The mount that is entry index of service in next is left out; index -1 is none.
func (g *guard) containerWrites(path, service string, index int) bool {
	return slices.ContainsFunc(g.writable, func(m mount) bool {
		return (m.service != service || m.index != index) && overlap(m.source, path)
	})
}

// overlap: the same path, or one inside the other.
func overlap(a, b string) bool {
	return a == b || below(a, b) || below(b, a)
}

// ownFile: strictly below the stack's dir, and neither one of the protected files, which hold the stack's secrets and
// rights, nor a parent of them.
func (g *guard) ownFile(path string) bool {
	return below(g.dir, path) && !slices.Contains(g.protected, path) && !g.holdsProtected(path)
}

// holdsProtected: path is a parent of a protected file.
func (g *guard) holdsProtected(path string) bool {
	return slices.ContainsFunc(g.protected, func(f string) bool { return below(path, f) })
}

// files checks an env_file or label_file.
func (g *guard) files(was, is any) bool {
	if same(is, nil) || holdsAll(was, is) {
		return true
	}
	list, ok := is.([]any)
	if !ok {
		return same(was, is)
	}
	free := true
	for _, v := range list {
		p := g.abs(entryPath(v))
		switch {
		case !below(g.dir, p):
			free = false
		case holdsAll(was, []any{v}):
		default:
			g.newPath(p)
			free = free && !g.holdsProtected(p) && !g.containerWrites(p, "", -1)
		}
	}
	return free
}

// securityOpt: no-new-privileges may come, not go; its spelling is free. Everything else stays as it was.
func securityOpt(was, is any) bool {
	split := func(v any) (rest []any, noNew, ok bool) {
		list, isList := v.([]any)
		for _, e := range list {
			switch e {
			case "no-new-privileges", "no-new-privileges=true", "no-new-privileges:true":
				noNew = true
			default:
				rest = append(rest, e)
			}
		}
		return rest, noNew, isList || v == nil
	}
	wasRest, wasNoNew, wok := split(was)
	isRest, isNoNew, iok := split(is)
	if !wok || !iok {
		return same(was, is)
	}
	return same(wasRest, isRest) && (isNoNew || !wasNoNew)
}

// user: absent means the image's own user, unknown here. So an explicit root is more than absent, and absent is more
// than an explicit non-root. The group must stay once a user is set: files and sockets of the host go by it as well,
// and without one it is the image's choice.
func user(was, is any) bool {
	absent := func(v any) bool { return v == nil || v == "" }
	zero := func(id string) bool {
		n, err := strconv.Atoi(id) // as docker reads it: 00 is root too
		return id == "root" || err == nil && n == 0
	}
	root := func(v any) bool {
		name, _, _ := strings.Cut(str(v), ":")
		return name == "" || zero(name)
	}
	group := func(v any) string {
		_, g, _ := strings.Cut(str(v), ":")
		if zero(g) {
			return "0"
		}
		return g
	}
	switch {
	case !absent(was) && group(was) != group(is):
		return false
	case absent(is):
		return absent(was) || root(was)
	case !root(is):
		return !absent(was) || group(is) != "0"
	default:
		return !absent(was) && root(was)
	}
}

func (g *guard) topLevel() {
	for _, key := range keys(g.old.top, g.next.top) {
		was, is := g.old.top[key], g.next.top[key]
		free := map[string]func(string, any) bool{
			"networks": g.freeNetwork, "volumes": g.freeVolume, "secrets": g.freeFile("secrets"), "configs": g.freeFile("configs"),
		}[key]
		switch {
		case key == "name" || key == "services" || strings.HasPrefix(key, "x-"):
		case free != nil:
			for name, def := range asObject(is) {
				if !free(name, def) {
					g.need("%s %s", strings.TrimSuffix(key, "s"), name)
				}
			}
		case !same(was, is):
			g.need("top-level key %s", key)
		}
	}
}

func (g *guard) freeNetwork(name string, def any) bool {
	if g.unchanged("networks", name, def) {
		return true
	}
	// No longer internal: its containers reach the outside, and the outside them.
	opened := g.old.internal(name) && !g.next.internal(name)
	return !opened && g.plainNetwork(name, def)
}

func (g *guard) freeVolume(name string, def any) bool {
	if g.unchanged("volumes", name, def) || g.plainVolume(name, def) {
		return true
	}
	g.newPath(device(def))
	return false
}

func (g *guard) freeFile(kind string) func(string, any) bool {
	return func(name string, def any) bool {
		if g.unchanged(kind, name, def) {
			return true
		}
		e := asObject(def)
		file := str(e["file"])
		path := filepath.Clean(file)
		g.newPath(path)
		return !external(e) && filepath.IsAbs(file) && g.ownFile(path) && !g.containerWrites(path, "", -1)
	}
}

func (g *guard) unchanged(kind, name string, def any) bool {
	was, ok := asObject(g.old.top[kind])[name]
	return ok && sameDef(was, def)
}

// plainNetwork: one of the stack's own on docker's default driver. A subnet can cover addresses of the host's network.
func (g *guard) plainNetwork(key string, def any) bool {
	return g.plain(key, def, "bridge", func(field string, v any) bool {
		switch field {
		case "internal":
			return true
		case "ipam":
			ipam, ok := v.(object)
			for f, v := range ipam {
				if !same(v, nil) && (f != "driver" || v != "" && v != "default") {
					return false
				}
			}
			return ok
		}
		return false
	})
}

// plainVolume: one of the stack's own on docker's default driver.
func (g *guard) plainVolume(key string, def any) bool {
	return g.plain(key, def, "local", func(string, any) bool { return false })
}

// plain: a network or volume of the stack's own with docker's default driver and labels, more tells about the other
// fields. An allowlist, a field compose adds tomorrow needs approval: driver_opts can bind any host path, another name
// can be another stack's.
func (g *guard) plain(key string, def any, driver string, more func(field string, v any) bool) bool {
	e, ok := def.(object)
	if !ok {
		return def == nil
	}
	for field, v := range e {
		free := false
		switch field {
		case "name":
			free = v == "" || v == g.project+"_"+key
		case "driver":
			free = v == "" || v == driver
		case "labels":
			free = true
		default:
			free = more(field, v)
		}
		if !free && !same(v, nil) {
			return false
		}
	}
	return true
}

func external(def object) bool {
	return def["external"] != nil && def["external"] != false
}

// same compares two JSON values; null, an empty list and an empty object are one, and equal to absent. A key inside
// an object counts even when it holds null: in one keyed by name (models: {llm: null}) the key is the grant.
func same(a, b any) bool {
	return reflect.DeepEqual(norm(a), norm(b))
}

func norm(v any) any {
	switch t := v.(type) {
	case []any:
		if len(t) == 0 {
			return nil
		}
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = norm(e)
		}
		return out
	case object:
		if len(t) == 0 {
			return nil
		}
		out := make(object, len(t))
		for k, e := range t {
			out[k] = norm(e)
		}
		return out
	}
	return v
}

// sameFields compares two objects whose keys are fixed fields: one holding null or nothing equals an absent one.
func sameFields(a, b object) bool {
	return !slices.ContainsFunc(keys(a, b), func(k string) bool { return !same(a[k], b[k]) })
}

// sameDef compares two definitions: objects by their fields, anything else as it stands.
func sameDef(a, b any) bool {
	x, xok := a.(object)
	y, yok := b.(object)
	if (xok || a == nil) && (yok || b == nil) {
		return sameFields(x, y)
	}
	return same(a, b)
}

// holdsAll tells whether list has every entry of want, both JSON lists or absent.
func holdsAll(list, want any) bool {
	l, lok := list.([]any)
	w, wok := want.([]any)
	if list != nil && !lok || want != nil && !wok {
		return false
	}
	return !slices.ContainsFunc(w, func(e any) bool {
		return !slices.ContainsFunc(l, func(h any) bool { return same(e, h) })
	})
}

// keys are the keys of both objects, each once, sorted.
func keys(a, b object) []string {
	var ks []string
	for k := range a {
		ks = append(ks, k)
	}
	for k := range b {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return slices.Compact(ks)
}

func asObject(v any) object {
	o, _ := v.(object)
	return o
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func str(v any) string {
	s, _ := v.(string)
	return s
}
