package conform

import (
	"strings"
	"testing"
)

const (
	fromBuilder = "FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build\n"
	fromGolang  = "FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS base\n"
)

// The stage running go build has the ARGs of the stages it is FROM, however far up.
func TestContainerfile_whenVersionArgInAncestorStage_thenOK(t *testing.T) {
	for _, tc := range []struct{ name, from string }{
		{"parent", fromGolang + "ARG VERSION=dev\n\nFROM base AS build\n"},
		{"grandparent", fromGolang + "ARG VERSION=dev\n\nFROM base AS deps\nRUN go version\n\nFROM deps AS build\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := app(t)
			r.edit("Containerfile", "ARG VERSION=dev\n", "")
			r.edit("Containerfile", fromBuilder, tc.from)
			if out, err := r.run(appShip); err != nil || !strings.Contains(out, "ok containerfile\n") {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
}

// Only FROM hands ARGs on: another stage's, copied from or not, is not the build's.
func TestContainerfile_whenVersionArgInUnrelatedStage_thenFails(t *testing.T) {
	r := app(t)
	r.edit("Containerfile", "ARG VERSION=dev\n", "")
	r.edit("Containerfile", "WORKDIR /ui\n", "ARG VERSION=dev\nWORKDIR /ui\n")
	out, err := r.run(appShip)
	if err == nil || !strings.Contains(out, `FAIL containerfile: image "": no ARG VERSION in the stage running go build`) {
		t.Errorf("%v\n%s", err, out)
	}
}
