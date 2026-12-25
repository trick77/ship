package conform

import (
	"strings"
	"testing"
)

const (
	cachedPackagesFinding = " fetches packages in a layer the build cache keeps"
	allowDistroless       = "allow:\n  - { rule: distroless, image: \"\", why: needs a userland }\n"
	keyedUpgrade          = "RUN echo \"packages: ${VERSION}\" && apt-get update && apt-get upgrade -y\n"
)

// debianRuntime swaps the fixture's distroless final stage for one of the given base and instructions.
func debianRuntime(r *repo, base, instrs string) {
	r.edit("Containerfile", "FROM gcr.io/distroless/static-debian13:nonroot\n",
		base+instrs+"USER 65532:65532\n")
}

// The release build is cached: a package layer without the version in it carries an old release's fixes.
func TestContainerfile_whenPackageLayerNotKeyedByVersion_thenFails(t *testing.T) {
	for _, tc := range []struct{ name, base, instrs, want string }{
		{"no arg", "FROM debian:13-slim\n",
			"RUN apt-get update \\\n && apt-get upgrade -y \\\n && rm -rf /var/lib/apt/lists/*\n",
			"stage 3: RUN apt-get update  && apt-get upgrade -y  &…"},
		{"arg unreferenced", "FROM debian:13-slim\n", "ARG VERSION=dev\nRUN apt-get update && apt-get upgrade -y\n",
			"stage 3: RUN apt-get update && apt-get upgrade -y"},
		// The build stage's ARG does not reach this stage: ${VERSION} is empty here.
		{"reference without the stage's arg", "FROM debian:13-slim\n", keyedUpgrade, "stage 3: RUN echo"},
		{"arg after the run", "FROM debian:13-slim\n", keyedUpgrade + "ARG VERSION=dev\n", "stage 3: RUN echo"},
		{"apk", "FROM alpine:3.24\n", "ARG VERSION=dev\nRUN apk add --no-cache git\n", "stage 3: RUN apk add --no-cache git"},
		{"second run unkeyed", "FROM debian:13-slim\n", "ARG VERSION=dev\n" + keyedUpgrade + "RUN apt-get install -y git\n",
			"stage 3: RUN apt-get install -y git"},
		{"other variable", "FROM debian:13-slim\n", "ARG VERSION=dev\nRUN echo $VERSIONS && apt-get update\n",
			"stage 3: RUN echo $VERSIONS"},
		{"options before the subcommand", "FROM debian:13-slim\n",
			"RUN DEBIAN_FRONTEND=noninteractive apt-get -o Dpkg::Options::=--force-confold upgrade -y\n",
			"stage 3: RUN DEBIAN_FRONTEND"},
		{"by path", "FROM alpine:3.24\n", "RUN /sbin/apk upgrade --no-cache\n", "stage 3: RUN /sbin/apk upgrade"},
		{"sh -c", "FROM debian:13-slim\n", "RUN sh -c 'apt-get update && apt-get upgrade -y'\n", "stage 3: RUN sh -c"},
		{"heredoc", "FROM debian:13-slim\n", "RUN <<EOF\napt-get update\napt-get upgrade -y\nEOF\n",
			"stage 3: RUN <<EOF ; apt-get update ; apt-get upgrade"},
		// The final stage's rootfs is its parent stage's, and the finding names that stage.
		{"parent stage", "FROM debian:13-slim AS base\nRUN apt-get update && apt-get upgrade -y\n\nFROM base\n", "",
			"stage base: RUN apt-get update && apt-get upgrade -y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := app(t)
			debianRuntime(r, tc.base, tc.instrs)
			out, err := r.run(appShip + allowDistroless)
			if err == nil || !strings.Contains(out, `FAIL containerfile: image "": `+tc.want) ||
				!strings.Contains(out, cachedPackagesFinding) {
				t.Errorf("%v\n%s", err, out)
			}
			if strings.Count(out, cachedPackagesFinding) != 1 {
				t.Errorf("want the one finding, the -ui image's stages fetch no packages:\n%s", out)
			}
		})
	}
}

func TestContainerfile_whenPackageLayerKeyedOrAbsent_thenOK(t *testing.T) {
	for _, tc := range []struct{ name, base, instrs string }{
		{"keyed", "FROM debian:13-slim\n", "ARG VERSION=dev\nRUN echo \"packages: ${VERSION}\" \\\n" +
			" && apt-get update && apt-get upgrade -y \\\n && rm -rf /var/lib/apt/lists/*\n"},
		{"keyed without braces", "FROM alpine:3.24\n", "ARG VERSION=dev\nRUN echo $VERSION && apk upgrade --no-cache\n"},
		{"keyed by an expansion", "FROM alpine:3.24\n", "ARG VERSION\nRUN echo ${VERSION:-dev} && apk upgrade --no-cache\n"},
		{"arg among several", "FROM debian:13-slim\n", "ARG TARGETARCH VERSION=dev\n" + keyedUpgrade},
		{"keyed heredoc", "FROM debian:13-slim\n",
			"ARG VERSION=dev\nRUN <<-'EOF'\n\techo \"packages: ${VERSION}\"\n\tapt-get update\n\tEOF\n"},
		// A stage has the ARGs of the stage it is FROM.
		{"arg from the parent stage", "FROM debian:13-slim AS base\nARG VERSION=dev\n" + keyedUpgrade + "\nFROM base\n",
			"RUN echo \"more: ${VERSION}\" && apt-get install -y git\n"},
		// A path naming a package manager runs none, and neither removes nor cleans fetch anything.
		{"nothing fetched", "FROM debian:13-slim\n", "RUN rm -rf /var/lib/apt/lists/* /var/cache/apt\n" +
			"RUN dpkg --purge apt apt-utils && apt-get clean\nRUN echo \"apt is removed\" && pip install x\n"},
		// Only its artifacts reach the image.
		{"copied-from stage", "FROM debian:13-slim AS tools\nRUN apt-get update && apt-get install -y curl\n\n" +
			"FROM debian:13-slim\n", "COPY --from=tools /usr/bin/curl /usr/bin/curl\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := app(t)
			debianRuntime(r, tc.base, tc.instrs)
			out, err := r.run(appShip + allowDistroless)
			if err != nil || !strings.Contains(out, "ok containerfile\n") {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
}

// A heredoc's body is its RUN's: a go build in one is the stage's build, and what follows the terminator is parsed
// as instructions again.
func TestParseContainerfile_whenHeredoc_thenBodyJoinsTheRun(t *testing.T) {
	_, stages := parseContainerfile([]byte("FROM a:1\nRUN <<EOF\ngo build ./...\necho $((1<<3))\nEOF\nUSER 65532\n" +
		"RUN cat <<<\"x\"\nUSER 0\n"))
	if len(stages) != 1 || len(stages[0].instrs) != 4 {
		t.Fatalf("stages %+v", stages)
	}
	in := stages[0].instrs
	if in[0].args != "<<EOF ; go build ./... ; echo $((1<<3))" || in[1].cmd != "USER" || in[2].args != `cat <<<"x"` ||
		in[3].args != "0" {
		t.Errorf("instrs %+v", in)
	}
}

// A COPY or ADD heredoc's body is a file's content: a "user nginx;" in it must not pass for a USER.
func TestParseContainerfile_whenCopyHeredoc_thenBodyIsNoInstruction(t *testing.T) {
	for _, tc := range []struct{ cmd, open, end string }{
		{"COPY", "<<EOF", "EOF"}, {"ADD", "<<-'EOF'", "EOF"}, {"COPY", "<<nginx-1.conf", "nginx-1.conf"}, {"COPY", "<<.env", ".env"},
	} {
		_, stages := parseContainerfile([]byte("FROM a:1\n" + tc.cmd + " " + tc.open +
			" /etc/nginx/\nuser nginx;\nFROM b:1\n" + tc.end + "\nEXPOSE 80\n"))
		if len(stages) != 1 || len(stages[0].instrs) != 2 {
			t.Fatalf("%+v: stages %+v", tc, stages)
		}
		in := stages[0].instrs
		if in[0].cmd != tc.cmd || in[0].args != tc.open+" /etc/nginx/" || in[1].cmd != "EXPOSE" {
			t.Errorf("%+v: instrs %+v", tc, in)
		}
	}
}
