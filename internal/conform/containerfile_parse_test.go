package conform

import (
	"slices"
	"strings"
	"testing"
)

// Docker skips an empty line inside a continued instruction (with a warning): the RUN goes on after it.
func TestParseContainerfile_whenBlankLineInContinuation_thenOneInstruction(t *testing.T) {
	_, stages := parseContainerfile([]byte("FROM a:1\nRUN go build \\\n\n  \\\n   \n  -trimpath ./cmd/app\n\nUSER 65532\n"))
	if len(stages) != 1 || len(stages[0].instrs) != 2 {
		t.Fatalf("stages %+v", stages)
	}
	if in := stages[0].instrs; strings.Join(strings.Fields(in[0].args), " ") != "go build -trimpath ./cmd/app" ||
		in[1].cmd != "USER" {
		t.Errorf("instrs %+v", in)
	}
}

// Any whitespace ends the keyword. A USER<TAB>root missed would pass an image running as root.
func TestParseContainerfile_whenTabAfterKeyword_thenParsed(t *testing.T) {
	_, stages := parseContainerfile([]byte("FROM\tgolang:1.27-alpine AS build\nFROM \tb:nonroot\nUSER\troot\nCMD\n"))
	if len(stages) != 2 || stages[0].name != "build" || stages[0].base != "golang:1.27-alpine" || stages[1].base != "b:nonroot" {
		t.Fatalf("stages %+v", stages)
	}
	if !slices.Equal(stages[1].instrs, []instr{{"USER", "root"}, {"CMD", ""}}) || nonRoot(stages, 1) {
		t.Errorf("instrs %+v, nonRoot %v", stages[1].instrs, nonRoot(stages, 1))
	}
}

// Docker reads a heredoc only where a word starts with it: a shift by a variable swallows no lines.
func TestParseContainerfile_whenShiftByVariable_thenNoHeredoc(t *testing.T) {
	_, stages := parseContainerfile([]byte("FROM a:1\nRUN echo $((1<<BITS))\nUSER 65532\nFROM b:1\n" +
		"RUN 3<<A cat <<'B' <<-\"C\"\na\nA\nb\nB\nc\nC\nUSER 0\n"))
	if len(stages) != 2 || len(stages[0].instrs) != 2 || len(stages[1].instrs) != 2 {
		t.Fatalf("stages %+v", stages)
	}
	if got := stages[1].instrs[0].args; got != `3<<A cat <<'B' <<-"C" ; a ; b ; c` {
		t.Errorf("three heredocs: %q", got)
	}
}

// A stage a RUN mounts is one the image is built from.
func TestClosure_whenRunMountsStage_thenFollowed(t *testing.T) {
	_, stages := parseContainerfile([]byte("FROM a:1 AS build\nFROM a:1 AS cache\nFROM a:1 AS unused\nFROM a:1 AS final\n" +
		"RUN --network=none --mount=type=bind,from=build,target=/b --mount=type=cache,target=/c,from=1 cp /b/app /app\n" +
		"RUN echo --mount=type=bind,from=unused\n"))
	if got := closure(stages, 3); !slices.Equal(got, []int{0, 1, 3}) {
		t.Errorf("closure = %v, want [0 1 3]", got)
	}
}

func TestNonRoot_whenBaseTag_thenByName(t *testing.T) {
	for base, want := range map[string]bool{
		"gcr.io/distroless/static-debian13:nonroot":                 true,
		"gcr.io/distroless/static-debian13:nonroot-arm64":           true,
		"gcr.io/distroless/static-debian13:debug-nonroot":           true,
		"gcr.io/distroless/static-debian13:debug-nonroot-arm64":     true,
		"gcr.io/distroless/static-debian13:debug-nonroot@sha256:ab": true,
		"gcr.io/distroless/static-debian13:debug":                   false,
		"gcr.io/distroless/static-debian13:latest":                  false,
		"example.com/nonroot:1":                                     false,
		"example.com/app:nonrooted":                                 false,
	} {
		if got := nonRoot([]stage{{base: base}}, 0); got != want {
			t.Errorf("%s: %v, want %v", base, got, want)
		}
	}
}
