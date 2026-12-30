package stack

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const (
	testDir     = "/srv/stacks/p"
	testCompose = testDir + "/compose.yaml"
)

var testStack = Stack{Project: "p", Dir: testDir, ComposeFile: testCompose}

func rights(t *testing.T, old, next Input) Report {
	t.Helper()
	r, err := Rights(old, next, testStack)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func check(t *testing.T, got, want Report) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("report\n got %+v\nwant %+v", got, want)
	}
}

// oneService is a config with the service a holding body, and top as further top-level keys.
func oneService(body, top string) Input {
	if top != "" {
		top = "," + top
	}
	return Input{Config: []byte(`{"name":"p","services":{"a":{` + body + `}}` + top + `}`), Active: []string{"a"}}
}

func TestRights_service(t *testing.T) {
	needs := func(what ...string) Report {
		var r Report
		for _, w := range what {
			r.Needs = append(r.Needs, "service a: "+w)
		}
		return r
	}
	for _, tt := range []struct {
		name, old, next string
		want            Report
	}{
		{"free keys", `"image":"x:1","command":null`, `"image":"y:2","command":["a"],"entrypoint":["b"],"environment":{"A":"1"},` +
			`"healthcheck":{"test":["CMD","x"]},"depends_on":{"b":{}},"restart":"always","mem_limit":"1","mem_reservation":"1",` +
			`"memswap_limit":"1","cpus":1,"cpu_shares":1,"cpu_quota":"1","cpu_period":"1","pids_limit":9,"tmpfs":["/tmp"],` +
			`"shm_size":"1","init":true,"stop_signal":"INT","stop_grace_period":"1s","working_dir":"/","profiles":["x"]`, Report{}},

		{"cap_add new", ``, `"cap_add":["NET_ADMIN","SYS_ADMIN"]`, needs("cap_add")},
		{"cap_add kept", `"cap_add":["NET_ADMIN"]`, `"cap_add":["NET_ADMIN"]`, Report{}},
		{"cap_add grown", `"cap_add":["NET_ADMIN"]`, `"cap_add":["NET_ADMIN","SYS_ADMIN"]`, needs("cap_add")},
		{"privileged kept", `"privileged":true`, `"privileged":true`, Report{}},
		{"privileged new", ``, `"privileged":true`, needs("privileged")},
		{"cap_add entry dropped", `"cap_add":["NET_ADMIN","SYS_ADMIN"]`, `"cap_add":["SYS_ADMIN"]`, Report{}},
		{"cap_add gone", `"cap_add":["NET_ADMIN"]`, ``, Report{}},
		{"cap_add replaced", `"cap_add":["NET_ADMIN"]`, `"cap_add":["SYS_ADMIN"]`, needs("cap_add")},
		{"cap_add no list", `"cap_add":["NET_ADMIN"]`, `"cap_add":"NET_ADMIN"`, needs("cap_add")},
		{"privileged dropped", `"privileged":true`, ``, Report{}},
		{"privileged false", `"privileged":true`, `"privileged":false`, Report{}},
		{"port dropped", `"ports":[{"target":80,"published":"80"},{"target":81}]`, `"ports":[{"published":"80","target":80}]`, Report{}},
		{"port added", `"ports":[{"target":80}]`, `"ports":[{"target":80},{"target":81}]`, needs("ports")},
		{"port changed", `"ports":[{"target":80,"host_ip":"127.0.0.1"}]`, `"ports":[{"target":80}]`, needs("ports")},
		{"other lists shrunk", `"expose":["1","2"],"devices":[{"source":"/dev/kvm"}],"device_cgroup_rules":["a"],` +
			`"extra_hosts":["a=1","b=2"],"secrets":[{"source":"s"}],"configs":[{"source":"c"}]`,
			`"expose":["2"],"extra_hosts":["b=2"]`, Report{}},
		{"network_mode host dropped", `"network_mode":"host"`, ``, Report{}},
		{"network_mode changed", `"network_mode":"service:b"`, `"network_mode":"host"`, needs("network_mode")},
		{"network_mode none dropped", `"network_mode":"none"`, ``, needs("network_mode")},
		{"other modes dropped", `"pid":"host","ipc":"host","userns_mode":"host"`, ``, Report{}},
		{"another container's modes dropped", `"network_mode":"service:b","pid":"container:x","ipc":"service:b"`, ``, Report{}},
		{"isolating modes dropped", `"ipc":"private","pid":"private","userns_mode":"service:b","cgroup_parent":"x","runtime":"runsc"`, ``,
			needs("cgroup_parent", "ipc", "pid", "runtime", "userns_mode")},
		{"mode to false", `"network_mode":"host"`, `"network_mode":false`, needs("network_mode")},
		{"ulimits dropped", `"ulimits":{"nofile":1024}`, ``, needs("ulimits")},
		{"other key gone", `"dns":["1.1.1.1"]`, ``, needs("dns")},
		{"several keys", ``, `"pid":"host","network_mode":"host","devices":[{"source":"/dev/kvm"}]`,
			needs("devices", "network_mode", "pid")},
		{"unknown key", ``, `"warp_drive":1`, needs("warp_drive")},
		{"null and empty are absent", ``, `"ports":null,"cap_add":[],"deploy":{}`, Report{}},
		{"a named grant holding null", `"models":{"a":null}`, `"models":{"a":null,"b":null}`, needs("models")},
		{"large numbers", `"oom_x":9007199254740992`, `"oom_x":9007199254740993`, needs("oom_x")},

		{"build", ``, `"build":{"context":"/srv/stacks/p"}`, Report{Refused: []string{"service a: build"}}},
		{"build unchanged", `"build":{"context":"."}`, `"build":{"context":"."}`, Report{Refused: []string{"service a: build"}}},
		{"build gone", `"build":{"context":"."}`, `"image":"x"`, Report{}},

		{"label", `"labels":{"x":"1"}`, `"labels":{"y":"2"}`, Report{}},
		{"traefik label kept", `"labels":{"traefik.a":"1"}`, `"labels":{"traefik.a":"1","y":"2"}`, Report{}},
		{"traefik label changed", `"labels":{"traefik.a":"1"}`, `"labels":{"traefik.a":"2"}`, needs("label traefik.a")},
		{"traefik label new", ``, `"labels":{"traefik.a":"1"}`, needs("label traefik.a")},
		{"traefik label gone", `"labels":{"traefik.a":"1"}`, `"labels":{}`, needs("label traefik.a")},
		{"traefik label in another case", ``, `"labels":{"Traefik.a":"1"}`, needs("label Traefik.a")},
		{"traefik off", `"labels":{"traefik.enable":"true"}`, `"labels":{"traefik.enable":"false"}`, Report{}},
		{"traefik on", `"labels":{"traefik.enable":"false"}`, `"labels":{"traefik.enable":"true"}`, needs("label traefik.enable")},

		{"env_file inside", ``, `"env_file":[{"path":"/srv/stacks/p/.env"},{"path":"b.env","required":false}]`,
			Report{Paths: []string{testDir + "/.env", testDir + "/b.env"}}},
		{"env_file kept", `"env_file":[{"path":"a.env"}]`, `"env_file":[{"path":"a.env"},{"path":"b.env"}]`,
			Report{Paths: []string{testDir + "/b.env"}}},
		{"env_file outside", ``, `"env_file":[{"path":"/etc/shadow"}]`, needs("env_file")},
		{"env_file climbing out", ``, `"env_file":[{"path":"/srv/stacks/p/../q/.env"}]`, needs("env_file")},
		{"env_file relative climbing out", ``, `"env_file":[{"path":"../q/.env"}]`, needs("env_file")},
		{"env_file outside kept", `"env_file":[{"path":"/etc/a"},{"path":"/etc/b"}]`, `"env_file":[{"path":"/etc/b"}]`, Report{}},
		{"env_file outside plus another", `"env_file":[{"path":"/etc/a"}]`, `"env_file":[{"path":"/etc/a"},{"path":"/etc/b"}]`, needs("env_file")},

		{"read_only on", ``, `"read_only":true`, Report{}},
		{"read_only off", `"read_only":true`, ``, needs("read_only")},
		{"read_only false", `"read_only":true`, `"read_only":false`, needs("read_only")},
		{"cap_drop more", `"cap_drop":["A"]`, `"cap_drop":["B","A"]`, Report{}},
		{"cap_drop less", `"cap_drop":["A","B"]`, `"cap_drop":["A"]`, needs("cap_drop")},
		{"cap_drop gone", `"cap_drop":["ALL"]`, ``, needs("cap_drop")},
		{"no-new-privileges =", ``, `"security_opt":["no-new-privileges=true"]`, Report{}},
		{"no-new-privileges :", ``, `"security_opt":["no-new-privileges:true"]`, Report{}},
		{"no-new-privileges bare", ``, `"security_opt":["no-new-privileges"]`, Report{}},
		{"no-new-privileges respelled", `"security_opt":["no-new-privileges:true"]`, `"security_opt":["no-new-privileges=true"]`, Report{}},
		{"no-new-privileges gone", `"security_opt":["no-new-privileges:true"]`, ``, needs("security_opt")},
		{"no-new-privileges false", ``, `"security_opt":["no-new-privileges=false"]`, needs("security_opt")},
		{"security_opt other new", ``, `"security_opt":["seccomp=unconfined"]`, needs("security_opt")},
		{"security_opt other kept", `"security_opt":["label=x"]`, `"security_opt":["no-new-privileges","label=x"]`, Report{}},

		{"user set", ``, `"user":"65532:65532"`, Report{}},
		{"user root to non-root", `"user":"0:0"`, `"user":"65532"`, Report{}},
		{"user non-root to another", `"user":"1"`, `"user":"2"`, Report{}},
		{"user gone", `"user":"65532"`, ``, needs("user")},
		{"user to 0", `"user":"65532"`, `"user":"0"`, needs("user")},
		{"user to root", `"user":"65532"`, `"user":"root:x"`, needs("user")},
		{"user to 00", `"user":"65532"`, `"user":"00"`, needs("user")},
		{"user to a group only", `"user":"65532"`, `"user":":1"`, needs("user")},
		{"user the image's to root", ``, `"user":"0"`, needs("user")},
		{"user root kept", `"user":"0"`, `"user":"root"`, Report{}},
		{"user root to the image's", `"user":"0"`, ``, Report{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check(t, rights(t, oneService(tt.old, ""), oneService(tt.next, "")), tt.want)
		})
	}
}

func TestRights_binds(t *testing.T) {
	bind := func(source, target, more string) string {
		return fmt.Sprintf(`{"type":"bind","source":%q,"target":%q,"bind":{}%s}`, source, target, more)
	}
	const ro = `,"read_only":true`
	needs := func(what string) Report { return Report{Needs: []string{"service a: volume " + what}} }
	data := testDir + "/data"
	for _, tt := range []struct {
		name, old, next string
		want            Report
	}{
		{"below dir", "", bind(data, "/d", ""), Report{Paths: []string{data}}},
		{"below dir read-only", "", bind(data+"/", "/d", ro), Report{Paths: []string{data}}},
		{"$ in the name", "", bind(testDir+"/data/a$$b", "/d", ""), Report{Paths: []string{testDir + "/data/a$b"}}},
		{"inside a writable one with $", bind(data+"$$", "/d", ""), bind(data+"$$/x", "/x", ro), needs(data + "$/x:/x")},
		{"kept", bind("/var/run/docker.sock", "/s", ""), bind("/var/run/docker.sock", "/s", ""), Report{}},
		{"docker socket", "", bind("/var/run/docker.sock", "/s", ro), needs("/var/run/docker.sock:/s")},
		{"sibling with dir's prefix", "", bind(testDir+"x", "/d", ro), needs(testDir + "x:/d")},
		{"climbing out", "", bind(testDir+"/../q", "/d", ro), needs(testDir + "/../q:/d")},
		{"dir itself", "", bind(testDir, "/d", ro), needs(testDir + ":/d")},
		{".env", "", bind(testDir+"/.env", "/e", ro), needs(testDir + "/.env:/e")},
		{"compose file", "", bind(testCompose, "/c", ro), needs(testCompose + ":/c")},
		{"inside a writable one", bind(data, "/d", ""), bind(data, "/d", "") + "," + bind(data+"/x", "/x", ro), needs(data + "/x:/x")},
		{"inside one writable until now", bind(data, "/d", ""), bind(data+"/x", "/x", ro), needs(data + "/x:/x")},
		{"parent of a writable one", bind(data+"/x", "/x", ""), bind(data+"/x", "/x", "") + "," + bind(data, "/d", ro), needs(data + ":/d")},
		{"a writable one again", bind(data, "/d", ""), bind(data, "/d", "") + "," + bind(data, "/e", ro), needs(data + ":/e")},
		{"inside a read-only one", bind(data, "/d", ro), bind(data, "/d", ro) + "," + bind(data+"/x", "/x", ro), Report{Paths: []string{data + "/x"}}},
		{"beside a writable one", bind(data, "/d", ""), bind(data, "/d", "") + "," + bind(data+"2", "/x", ro), Report{Paths: []string{data + "2"}}},
		{"read-only to writable", bind(data, "/d", ro), bind(data, "/d", ""), needs(data + ":/d")},
		{"read-only to writable elsewhere", bind(data, "/d", ro), bind(data, "/e", ""), needs(data + ":/e")},
		{"writable inside a read-only one", bind(data, "/d", ro), bind(data, "/d", ro) + "," + bind(data+"/x", "/x", ""), needs(data + "/x:/x")},
		{"writable parent of a read-only one", bind(data+"/x", "/x", ro), bind(data, "/d", ""), needs(data + ":/d")},
		{"writable beside a read-only one", bind(data, "/d", ro), bind(data, "/d", ro) + "," + bind(data+"2", "/x", ""), Report{Paths: []string{data + "2"}}},
		{"gone", bind("/etc", "/d", ""), "", Report{}},
		{"unknown type", "", `{"type":"npipe","source":"x","target":"/x"}`, needs("x:/x")},
		{"tmpfs", "", `{"type":"tmpfs","target":"/x"}`, Report{}},
		{"anonymous volume", "", `{"type":"volume","target":"/x","volume":{}}`, Report{}},
		{"undefined volume", "", `{"type":"volume","source":"v","target":"/x"}`, needs("v:/x")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := rights(t, oneService(`"volumes":[`+tt.old+`]`, ""), oneService(`"volumes":[`+tt.next+`]`, ""))
			check(t, got, tt.want)
		})
	}
}

func TestRights_bindInsideAnotherServicesWritableOne(t *testing.T) {
	other := `"b":{"volumes":[{"type":"bind","source":"/srv/stacks/p/data","target":"/data"}]}`
	old := Input{Config: []byte(`{"services":{` + other + `}}`)}
	next := Input{
		Config: []byte(`{"services":{` + other + `,"a":{"volumes":[
			{"type":"bind","source":"/srv/stacks/p/data/x","target":"/x","read_only":true}]}}}`),
		Active: []string{"a"}, // b switched off counts all the same
	}
	check(t, rights(t, old, next), Report{Needs: []string{"service a: volume /srv/stacks/p/data/x:/x"}})
}

// The other service's mount counts, not only the changed service's own.
func TestRights_writableInsideAnotherServicesReadOnlyOne(t *testing.T) {
	const other = `"b":{"volumes":[{"type":"bind","source":"/srv/stacks/p/data","target":"/data","read_only":true}]}`
	old := Input{Config: []byte(`{"services":{` + other + `}}`)}
	next := Input{
		Config: []byte(`{"services":{` + other + `,"a":{"volumes":[
			{"type":"bind","source":"/srv/stacks/p/data/x","target":"/x"}]}}}`),
		Active: []string{"a"},
	}
	check(t, rights(t, old, next), Report{Needs: []string{"service a: volume /srv/stacks/p/data/x:/x"}})
}

// Files compose reads itself, beside a bind of data mounted read-write.
func TestRights_filesAContainerWrites(t *testing.T) {
	const data = `"volumes":[{"type":"bind","source":"/srv/stacks/p/data","target":"/d"}]`
	for _, tt := range []struct {
		name, oldBody, body, top string
		want                     Report
	}{
		{"env_file inside", data, data + `,"env_file":[{"path":"data/x.env"}]`, ``, Report{Needs: []string{"service a: env_file"}}},
		{"env_file inside one writable until now", data, `"env_file":[{"path":"data/x.env"}]`, ``, Report{Needs: []string{"service a: env_file"}}},
		{"env_file inside kept", data + `,"env_file":[{"path":"data/x.env"}]`, data + `,"env_file":[{"path":"data/x.env"},{"path":"b.env"}]`, ``,
			Report{Paths: []string{testDir + "/b.env"}}},
		{"env_file beside", data, data + `,"env_file":[{"path":"x.env"}]`, ``, Report{Paths: []string{testDir + "/x.env"}}},
		{"secret inside", data, data, `"secrets":{"s":{"file":"/srv/stacks/p/data/s"}}`, Report{Needs: []string{"secret s"}}},
		{"secret beside", data, data, `"secrets":{"s":{"file":"/srv/stacks/p/s"}}`, Report{Paths: []string{testDir + "/s"}}},
		{"config inside", data, data, `"configs":{"c":{"file":"/srv/stacks/p/data/c"}}`, Report{Needs: []string{"config c"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check(t, rights(t, oneService(tt.oldBody, ""), oneService(tt.body, tt.top)), tt.want)
		})
	}
}

// The other way round: a new bind over files compose already reads.
func TestRights_bindOverFilesComposeReads(t *testing.T) {
	const (
		envFile = `"env_file":[{"path":"/srv/stacks/p/conf/x.env"}]`
		relEnv  = `"env_file":["conf/x.env"]`
		secret  = `"secrets":{"s":{"file":"/srv/stacks/p/conf/s"}}`
		config  = `"configs":{"c":{"file":"/srv/stacks/p/conf/c"}}`
	)
	needs := func(source string) Report { return Report{Needs: []string{"service a: volume " + source + ":/d"}} }
	conf := testDir + "/conf"
	for _, tt := range []struct {
		name, source, more string
		other, top         string // the body of the switched-off service b, and top-level keys; in old and next
		want               Report
	}{
		{"parent of an env_file", conf, "", envFile, `"x-a":1`, needs(conf)},
		{"parent of a relative env_file", conf, "", relEnv, `"x-a":1`, needs(conf)},
		{"an env_file itself", conf + "/x.env", "", envFile, `"x-a":1`, needs(conf + "/x.env")},
		{"parent of an env_file, read-only", conf, `,"read_only":true`, envFile, `"x-a":1`, Report{Paths: []string{conf}}},
		{"beside an env_file", conf + "/x", "", envFile, `"x-a":1`, Report{Paths: []string{conf + "/x"}}},
		{"parent of a secret", conf, "", ``, secret, needs(conf)},
		{"a secret itself", conf + "/s", "", ``, secret, needs(conf + "/s")},
		{"beside a secret", conf + "/s2", "", ``, secret, Report{Paths: []string{conf + "/s2"}}},
		{"parent of a config", conf, "", ``, config, needs(conf)},
		{"beside a config", conf + "2", "", ``, config, Report{Paths: []string{conf + "2"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := func(volumes string) Input {
				return Input{
					Config: fmt.Appendf(nil, `{"services":{"a":{"volumes":[%s]},"b":{%s}},%s}`, volumes, tt.other, tt.top),
					Active: []string{"a"},
				}
			}
			bind := fmt.Sprintf(`{"type":"bind","source":%q,"target":"/d"%s}`, tt.source, tt.more)
			check(t, rights(t, in(""), in(bind)), tt.want)
			check(t, rights(t, in(bind), in(bind)), Report{}) // kept
		})
	}
}

// The compose file may lie deeper than the stack's dir.
func TestRights_parentOfComposeFile(t *testing.T) {
	const compose = testDir + "/conf/app/compose.yaml"
	for _, tt := range []struct {
		name, body, top string
		want            Report
	}{
		{"bind", `"volumes":[{"type":"bind","source":"/srv/stacks/p/conf","target":"/c"}]`, ``,
			Report{Needs: []string{"service a: volume /srv/stacks/p/conf:/c"}}},
		{"bind read-only", `"volumes":[{"type":"bind","source":"/srv/stacks/p/conf/app","target":"/c","read_only":true}]`, ``,
			Report{Needs: []string{"service a: volume /srv/stacks/p/conf/app:/c"}}},
		{"bind beside", `"volumes":[{"type":"bind","source":"/srv/stacks/p/conf/app2","target":"/c"}]`, ``,
			Report{Paths: []string{testDir + "/conf/app2"}}},
		{"env_file", `"env_file":[{"path":"conf"}]`, ``, Report{Needs: []string{"service a: env_file"}}},
		{"secret", ``, `"secrets":{"s":{"file":"/srv/stacks/p/conf"}}`, Report{Needs: []string{"secret s"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Rights(oneService(``, ""), oneService(tt.body, tt.top), Stack{Project: "p", Dir: testDir, ComposeFile: compose})
			if err != nil {
				t.Fatal(err)
			}
			check(t, got, tt.want)
		})
	}
}

// The --env-file paths compose gets are protected as .env is.
func TestRights_envFiles(t *testing.T) {
	bind := func(source, more string) string {
		return fmt.Sprintf(`"volumes":[{"type":"bind","source":%q,"target":"/x"%s}]`, source, more)
	}
	needs := func(source string) Report { return Report{Needs: []string{"service a: volume " + source + ":/x"}} }
	const ro = `,"read_only":true`
	for _, tt := range []struct {
		name, body, top string
		want            Report
	}{
		{"itself", bind(testDir+"/prod.env", ""), ``, needs(testDir + "/prod.env")},
		{"itself read-only", bind(testDir+"/prod.env", ro), ``, needs(testDir + "/prod.env")},
		{"parent", bind(testDir+"/env", ro), ``, needs(testDir + "/env")},
		{".env still", bind(testDir+"/.env", ro), ``, needs(testDir + "/.env")},
		{"beside", bind(testDir+"/env2", ro), ``, Report{Paths: []string{testDir + "/env2"}}},
		{"secret", ``, `"secrets":{"s":{"file":"/srv/stacks/p/prod.env"}}`, Report{Needs: []string{"secret s"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := testStack
			s.EnvFiles = []string{testDir + "/prod.env", testDir + "/env/more.env"}
			got, err := Rights(oneService(``, ""), oneService(tt.body, tt.top), s)
			if err != nil {
				t.Fatal(err)
			}
			check(t, got, tt.want)
		})
	}
}

func TestRights_topLevel(t *testing.T) {
	const (
		onN  = `"networks":{"n":null}`
		volV = `"volumes":[{"type":"volume","source":"v","target":"/v"}]`
	)
	needs := func(what ...string) Report { return Report{Needs: what} }
	for _, tt := range []struct {
		name, oldBody, oldTop, body, top string
		want                             Report
	}{
		{"own network", ``, ``, onN, `"networks":{"n":{"name":"p_n","ipam":{}}}`, Report{}},
		{"own network, bridge", ``, ``, onN, `"networks":{"n":{"driver":"bridge"}}`, Report{}},
		{"default network", ``, ``, `"networks":{"default":null}`, ``, Report{}},
		{"undefined network", ``, ``, onN, ``, needs("service a: network n")},
		{"new external network", ``, ``, onN, `"networks":{"n":{"external":true}}`, needs("network n", "service a: network n")},
		{"external network joined", ``, `"networks":{"n":{"external":true}}`, onN, `"networks":{"n":{"external":true}}`,
			needs("service a: network n")},
		{"external network kept", `"networks":{"n":{"aliases":["x"]}}`, `"networks":{"n":{"external":true}}`,
			`"networks":{"n":{"aliases":["x"],"driver_opts":null}}`, `"networks":{"n":{"external":true,"ipam":{}}}`, Report{}},
		{"alias on an external network", onN, `"networks":{"n":{"external":true}}`, `"networks":{"n":{"aliases":["x"]}}`,
			`"networks":{"n":{"external":true}}`, needs("service a: network n")},
		{"address on an external network", `"networks":{"n":{"ipv4_address":"10.0.0.2"}}`, `"networks":{"n":{"external":true}}`,
			`"networks":{"n":{"ipv4_address":"10.0.0.3"}}`, `"networks":{"n":{"external":true}}`, needs("service a: network n")},
		{"alias on an own network", onN, `"networks":{"n":{}}`, `"networks":{"n":{"aliases":["x"],"priority":1}}`,
			`"networks":{"n":{}}`, Report{}},
		{"own network, internal and labelled", ``, ``, onN,
			`"networks":{"n":{"name":"p_n","driver":"","internal":true,"labels":{"a":"b"},"ipam":{"driver":"default","config":[]}}}`, Report{}},
		{"network turned internal", onN, `"networks":{"n":{}}`, onN, `"networks":{"n":{"internal":true}}`, Report{}},
		{"network internal no more", onN, `"networks":{"n":{"internal":true}}`, onN, `"networks":{"n":{}}`, needs("network n")},
		{"network internal false", onN, `"networks":{"n":{"internal":true}}`, onN, `"networks":{"n":{"internal":false}}`, needs("network n")},
		{"network subnet", onN, `"networks":{"n":{}}`, onN, `"networks":{"n":{"ipam":{"config":[{"subnet":"10.0.0.0/8"}]}}}`, needs("network n")},
		{"network subnet kept", onN, `"networks":{"n":{"ipam":{"config":[{"subnet":"10.0.0.0/8"}]}}}`, onN,
			`"networks":{"n":{"ipam":{"config":[{"subnet":"10.0.0.0/8"}]}}}`, Report{}},
		{"network ipam driver", ``, ``, ``, `"networks":{"n":{"ipam":{"driver":"x"}}}`, needs("network n")},
		{"network ipam options", ``, ``, ``, `"networks":{"n":{"ipam":{"options":{"a":"b"}}}}`, needs("network n")},
		{"network unknown field", ``, ``, ``, `"networks":{"n":{"attachable":true}}`, needs("network n")},
		{"volume labels", ``, ``, volV, `"volumes":{"v":{"labels":{"a":"b"}}}`, Report{}},
		{"volume unknown field", ``, ``, ``, `"volumes":{"v":{"internal":true}}`, needs("volume v")},
		{"network turned external", onN, `"networks":{"n":{}}`, onN, `"networks":{"n":{"external":true}}`, needs("network n")},
		{"network driver", ``, ``, ``, `"networks":{"n":{"driver":"macvlan"}}`, needs("network n")},
		{"network driver_opts", ``, ``, ``, `"networks":{"n":{"driver_opts":{"x":"y"}}}`, needs("network n")},
		{"network of another name", ``, ``, ``, `"networks":{"n":{"name":"q_n"}}`, needs("network n")},
		{"network of another name kept", ``, `"networks":{"n":{"name":"q_n"}}`, ``, `"networks":{"n":{"name":"q_n"}}`, Report{}},
		{"own network joined", ``, `"networks":{"n":{"name":"p_n"}}`, onN, `"networks":{"n":{"name":"p_n"}}`, Report{}},
		{"network of another name joined", ``, `"networks":{"n":{"name":"q_n"}}`, onN, `"networks":{"n":{"name":"q_n"}}`,
			needs("service a: network n")},
		{"network of another name, still on it", onN, `"networks":{"n":{"name":"q_n"}}`, onN, `"networks":{"n":{"name":"q_n"}}`, Report{}},
		{"driver network joined", ``, `"networks":{"n":{"driver":"macvlan"}}`, onN, `"networks":{"n":{"driver":"macvlan"}}`,
			needs("service a: network n")},
		{"driver_opts network joined", ``, `"networks":{"n":{"driver_opts":{"x":"y"}}}`, onN, `"networks":{"n":{"driver_opts":{"x":"y"}}}`,
			needs("service a: network n")},
		{"own default network joined", ``, `"networks":{"default":{"name":"p_default"}}`, `"networks":{"default":null}`,
			`"networks":{"default":{"name":"p_default"}}`, Report{}},
		{"default network of another name joined", ``, `"networks":{"default":{"name":"q"}}`, `"networks":{"default":null}`,
			`"networks":{"default":{"name":"q"}}`, needs("service a: network default")},
		{"network gone", ``, `"networks":{"n":{"external":true}}`, ``, ``, Report{}},

		{"own volume", ``, ``, volV, `"volumes":{"v":{"name":"p_v"}}`, Report{}},
		{"own volume, local", ``, ``, volV, `"volumes":{"v":{"driver":"local"}}`, Report{}},
		{"external volume", ``, ``, volV, `"volumes":{"v":{"external":true}}`, needs("service a: volume v:/v", "volume v")},
		{"external volume kept", volV, `"volumes":{"v":{"external":true}}`, volV, `"volumes":{"v":{"external":true}}`, Report{}},
		{"volume without a name", ``, ``, volV, `"volumes":{"v":{"name":""}}`, Report{}},
		{"volume of another name", ``, ``, volV, `"volumes":{"v":{"name":"q_v"}}`, needs("service a: volume v:/v", "volume v")},
		{"external volume newly mounted", ``, `"volumes":{"v":{"external":true}}`, volV, `"volumes":{"v":{"external":true}}`,
			needs("service a: volume v:/v")},
		{"driver_opts volume newly mounted", ``, `"volumes":{"v":{"driver_opts":{"device":"/"}}}`, volV,
			`"volumes":{"v":{"driver_opts":{"device":"/"}}}`, needs("service a: volume v:/v")},
		{"own volume newly mounted", ``, `"volumes":{"v":{"name":"p_v"}}`, volV, `"volumes":{"v":{"name":"p_v"}}`, Report{}},
		{"volume driver", ``, ``, ``, `"volumes":{"v":{"driver":"nfs"}}`, needs("volume v")},
		{"volume driver_opts", volV, `"volumes":{"v":{}}`, volV, `"volumes":{"v":{"driver_opts":{"device":"/"}}}`, needs("volume v")},

		{"secret inside", ``, ``, ``, `"secrets":{"s":{"file":"/srv/stacks/p/s"}}`, Report{Paths: []string{testDir + "/s"}}},
		{"secret outside", ``, ``, ``, `"secrets":{"s":{"file":"/etc/shadow"}}`, needs("secret s")},
		{"secret .env", ``, ``, ``, `"secrets":{"s":{"file":"/srv/stacks/p/.env"}}`, needs("secret s")},
		{"secret from the environment", ``, ``, ``, `"secrets":{"s":{"environment":"X"}}`, needs("secret s")},
		{"secret kept", ``, `"secrets":{"s":{"file":"/etc/s"}}`, ``, `"secrets":{"s":{"file":"/etc/s"}}`, Report{}},
		{"config inside", ``, ``, ``, `"configs":{"c":{"file":"/srv/stacks/p/c"}}`, Report{Paths: []string{testDir + "/c"}}},
		{"config is the compose file", ``, ``, ``, `"configs":{"c":{"file":"/srv/stacks/p/compose.yaml"}}`, needs("config c")},
		{"config content", ``, ``, ``, `"configs":{"c":{"content":"x"}}`, needs("config c")},

		{"x- key", ``, ``, ``, `"x-any":1`, Report{}},
		{"unknown key", ``, ``, ``, `"models":{"m":null}`, needs("top-level key models")},
		{"unknown key kept", ``, `"models":{"m":{"model":"x"}}`, ``, `"models":{"m":{"model":"x"}}`, Report{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check(t, rights(t, oneService(tt.oldBody, tt.oldTop), oneService(tt.body, tt.top)), tt.want)
		})
	}
}

func TestRights_active(t *testing.T) {
	const cfg = `{"services":{"a":{"image":"x"},"b":{"image":"y","privileged":true,"profiles":["z"]}}}`
	in := func(active ...string) Input { return Input{Config: []byte(cfg), Active: active} }
	needs := Report{Needs: []string{"service b: privileged"}}
	check(t, rights(t, in("a"), in("a")), Report{})
	check(t, rights(t, in("a", "b"), in("a", "b")), Report{})
	check(t, rights(t, in("a"), in("a", "b")), needs) // switched on: its rights were never granted
	check(t, rights(t, Input{Config: []byte(`{}`)}, in("b", "b")), needs)
}

func TestRights_errors(t *testing.T) {
	good := oneService(`"image":"x"`, "")
	for name, bad := range map[string]Input{
		"empty":                  {},
		"cut off":                {Config: []byte(`{"services":`)},
		"text after":             {Config: []byte(`{} {}`)},
		"null":                   {Config: []byte(`null`)},
		"list":                   {Config: []byte(`[]`)},
		"services is a list":     {Config: []byte(`{"services":[]}`)},
		"service is null":        {Config: []byte(`{"services":{"a":null}}`)},
		"volumes is a string":    {Config: []byte(`{"volumes":"x"}`)},
		"unknown active service": {Config: []byte(`{"services":{}}`), Active: []string{"a"}},
	} {
		if _, err := Rights(good, bad, testStack); err == nil {
			t.Errorf("next %s: no error", name)
		}
		if name == "unknown active service" {
			continue // in old it only means there is no baseline
		}
		if _, err := Rights(bad, good, testStack); err == nil {
			t.Errorf("old %s: no error", name)
		}
	}
	if _, err := Rights(good, good, Stack{Project: "p", Dir: "p", ComposeFile: testCompose}); err == nil {
		t.Error("relative dir: no error")
	}
}

// TestRights_loom: a release of a real-size stack that only adds a plain sidecar needs nothing.
func TestRights_loom(t *testing.T) {
	services := []string{`"loom":{"image":"ghcr.io/trick77/loom:1.0.0","user":"65532:65532","read_only":true,
		"cap_drop":["ALL"],"security_opt":["no-new-privileges=true"],"env_file":[{"path":"/srv/stacks/p/.env"}],
		"labels":{"ship.deploy":"true","traefik.enable":"true","traefik.http.routers.loom.rule":"Host(` + "`x`" + `)"},
		"networks":{"default":null,"traefik":null},
		"volumes":[{"type":"bind","source":"/srv/stacks/p/data","target":"/data","bind":{}}]}`,
		`"vpn":{"image":"vpn:1","cap_add":["NET_ADMIN"],"networks":{"default":null}}`}
	active := []string{"loom", "vpn"}
	for i := range 10 {
		name := fmt.Sprintf("side%d", i)
		active = append(active, name)
		services = append(services, fmt.Sprintf(`%q:{"image":"ghcr.io/trick77/loom-%s:1.0.0","networks":{"default":null},
			"volumes":[{"type":"bind","source":"/srv/stacks/p/data/%s","target":"/data","bind":{}}]}`, name, name, name))
	}
	cfg := func(services []string) []byte {
		return []byte(`{"name":"p","services":{` + strings.Join(services, ",") + `},"networks":{
			"default":{"name":"p_default","ipam":{}},"traefik":{"name":"traefik","ipam":{},"external":true}}}`)
	}
	old := Input{Config: cfg(services), Active: active}
	check(t, rights(t, old, old), Report{})
	next := Input{
		Config: cfg(append(services, `"new":{"image":"ghcr.io/trick77/loom-new:1.0.0","command":null,"restart":"always",
			"networks":{"default":null}}`)),
		Active: append(active, "new"),
	}
	check(t, rights(t, old, next), Report{})
}
