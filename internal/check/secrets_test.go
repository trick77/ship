package check

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trick77/ship/internal/gitx"
)

// key builds a key-shaped string at run time: a literal one would trip ship's own scan.
func key(prefix string) string { return prefix + strings.Repeat("Ab3", 8) }

func TestSecretIn(t *testing.T) {
	for line, hit := range map[string]bool{
		"api_key = \"" + key("sk-") + "\"":               true,
		"token: " + key("tp-"):                           true,
		key("ghp_") + strings.Repeat("x", 12):            true,
		"AKIA" + strings.Repeat("Q", 16):                 true,
		"XAI_KEY=xai-" + strings.Repeat("Ab3", 27):       true,
		"model: xai-grok-4-fast-reasoning":               false,
		"route \"xai-chat-completions\"":                 false,
		"  -----BEGIN RSA " + "PRIVATE KEY-----":         true, // a YAML block scalar
		"-----BEGIN PGP " + "PRIVATE KEY BLOCK-----":     true,
		"-----BEGIN " + "PRIVATE KEY-----":               true,
		"-----BEGIN EC " + "PRIVATE KEY-----":            true,
		"-----BEGIN OPENSSH " + "PRIVATE KEY-----\r":     true,
		"s := \"-----BEGIN " + "PRIVATE KEY-----\\n\"":   false, // a fixture's string, not a key file
		"-----BEGIN PUBLIC KEY-----":                     false,
		"-----BEGIN CERTIFICATE-----":                    false,
		"slack: xoxb-" + "123456789012-" + key(""):       true,
		"SLACK_BOT_TOKEN=xoxb-your-bot-token":            false,
		"AIza" + strings.Repeat("Ab3_-", 7):              true,
		"AIza is how a Google key starts":                false,
		"bot" + "123456789:AA" + strings.Repeat("x", 33): true,
		"1234567:AA" + strings.Repeat("x", 33):           false, // a bot id has 8 digits or more
		"123456789:AA" + strings.Repeat("x", 20):         false, // the secret part is 35 long
		"12:34:AA at 2026-12-25T08:15:38Z":               false,
		"use an sk- key, see docs":                       false,
		"http-" + strings.Repeat("handler-", 4):          false, // no word boundary before tp-
		"disk-" + strings.Repeat("encryption-", 3):       false,
		"k := \"" + key("sk-") + "\" // " + AllowSecret:  false,
	} {
		if got := secretIn(line) != ""; got != hit {
			t.Errorf("%q: hit %v", line, got)
		}
	}
	if m := secretIn(key("sk-")); m != "sk-Ab3…" {
		t.Errorf("not redacted: %q", m)
	}
}

func TestSecrets_whenClean_thenPass(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	if err := os.WriteFile(filepath.Join(dir, ".env.example"), []byte("KEY=\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin.dat"), []byte("\x00"+key("sk-")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("lib", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := (runner{root: dir, c: c}).secrets(); err != nil {
		t.Fatal(err)
	}
}

func TestSecrets_whenKeyInTree_thenFail(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("x\nkey "+key("sk-")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := (runner{root: dir, c: c}).secrets()
	if err == nil || !strings.Contains(err.Error(), "notes.md:2: sk-Ab3…") || strings.Contains(err.Error(), key("sk-")) {
		t.Fatalf("err = %v", err)
	}
}

func TestSecrets_whenEnvTracked_thenFail(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	if err := os.WriteFile(filepath.Join(dir, "lib", ".env"), []byte("A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := (runner{root: dir, c: c}).secrets(); err == nil || !strings.Contains(err.Error(), "lib/.env: .env in the tree") {
		t.Fatalf("err = %v", err)
	}
}

// A key added in one commit and removed in the next is clean at the tip, but the push still carries it.
func TestSecrets_whenKeyOnlyInHistory_thenFail(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	git := func(args ...string) {
		t.Helper()
		if _, err := gitx.Git(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(dir, "lib", "k.go")
	if err := os.WriteFile(p, []byte("package lib\n\nconst k = \""+key("sk-")+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "lib: k\n\nupstream said: "+key("tp-"))
	git("rm", "-q", "lib/k.go", ".env")
	git("commit", "-q", "-m", "lib: drop k")
	err := (runner{root: dir, c: c}).secrets()
	if err == nil {
		t.Fatal("key in history passed")
	}
	for _, want := range []string{"lib/k.go: sk-Ab3…", "commit message:3: tp-Ab3…", ".env: a commit not yet on origin adds .env"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

// git C-quotes such a name unless asked for NULs; two commits, so a separator between them would show.
func TestSecrets_whenEnvInQuotedDirOnlyInHistory_thenFail(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	for _, p := range []string{`we"ird/.env`, "lib/.env"} {
		writeFile(t, dir, p, "A=1\n")
		docGit(t, dir, "add", "-A")
		docGit(t, dir, "commit", "-q", "-m", "lib: env")
	}
	docGit(t, dir, "rm", "-q", "-r", `we"ird`, "lib/.env")
	docGit(t, dir, "commit", "-q", "-m", "lib: drop env")
	err := (runner{root: dir, c: c}).secrets()
	for _, want := range []string{"\n  we\"ird/.env: a commit", "\n  lib/.env: a commit"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

// Stricter than the tree scan on purpose (TestSecrets_whenClean's bin.dat passes): what is pushed stays in history.
func TestSecrets_whenBinaryCommitted_thenHistoryScanStillFails(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	writeFile(t, dir, "bin.dat", "\x00"+key("sk-"))
	docGit(t, dir, "add", "-A")
	docGit(t, dir, "commit", "-q", "-m", "lib: bin")
	err := (runner{root: dir, c: c}).secrets()
	if err == nil || !strings.Contains(err.Error(), "bin.dat: sk-Ab3…") || !strings.Contains(err.Error(), "1 secret-shaped") {
		t.Fatalf("err = %v", err)
	}
}

// The PEM header is anchored to its line: an added line must reach the pattern without its diff marker.
func TestScanPatch_whenKeyFileAdded_thenHit(t *testing.T) {
	patch := "commit abc\n--- /dev/null\n+++ b/k.pem\n@@ -0,0 +1,2 @@\n+-----BEGIN " + "PRIVATE KEY-----\n+MIIE\n"
	hits, err := scanPatch(patch)
	if err != nil || len(hits) != 1 || !strings.HasPrefix(hits[0], "commit abc k.pem: -----B") {
		t.Fatalf("hits: %v err %v", hits, err)
	}
}

// .gitattributes must not hide a line from the history scan: -diff and binary print no patch, a textconv another text.
func TestSecrets_whenAttributesHideDiff_thenStillCaught(t *testing.T) {
	for _, attr := range []string{"-diff", "binary", "diff=blank"} {
		t.Run(attr, func(t *testing.T) {
			dir, c := fixture(t, "", "mode: set\n", "")
			docGit(t, dir, "config", "diff.blank.textconv", "true")
			writeFile(t, dir, ".gitattributes", "*.lock "+attr+"\n")
			writeFile(t, dir, "a.lock", "k "+key("sk-")+"\n")
			docGit(t, dir, "add", "-A")
			docGit(t, dir, "commit", "-q", "-m", "lock: add")
			docGit(t, dir, "rm", "-q", "a.lock")
			docGit(t, dir, "commit", "-q", "-m", "lock: drop")
			err := (runner{root: dir, c: c}).secrets()
			if err == nil || !strings.Contains(err.Error(), "a.lock: sk-Ab3…") {
				t.Fatalf("key in history passed: %v", err)
			}
		})
	}
}

func TestScanPatch_whenAddedLineLooksLikeHeader_thenScanned(t *testing.T) {
	patch := "commit abc\n--- a/x\n+++ b/x\n@@ -1,0 +1,2 @@\n+++ " + key("sk-") + "\n+ok\n"
	hits, err := scanPatch(patch)
	if err != nil || len(hits) != 1 || !strings.HasPrefix(hits[0], "commit abc x: sk-") {
		t.Fatalf("hits: %v err %v", hits, err)
	}
}

// With -U0 a removed "-- a" right before an added "++ <key>" prints as "--- a" / "+++ <key>": a file header by its
// text, a hunk body by its counts.
func TestScanPatch_whenRemovedAndAddedLineLookLikeHeaders_thenScanned(t *testing.T) {
	patch := "commit abc\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n--- a\n+++ " + key("sk-") + "\ncommit def\n--- a/y\n+++ b/y\n" +
		"@@ -0,0 +1 @@\n+" + key("tp-") + "\n"
	hits, err := scanPatch(patch)
	if err != nil || len(hits) != 2 || !strings.HasPrefix(hits[0], "commit abc x: sk-") ||
		!strings.HasPrefix(hits[1], "commit def y: tp-") {
		t.Fatalf("hits: %v err %v", hits, err)
	}
	if _, err := scanPatch("commit abc\n--- a/x\n+++ b/x\n@@ bad\n"); err == nil {
		t.Fatal("bad hunk accepted")
	}
}

// The same through git: the commit removing "-- a" and adding "++ <key>" on line 1.
func TestSecrets_whenAddedLineFollowsRemovedDashes_thenCaught(t *testing.T) {
	dir, c := fixture(t, "", "mode: set\n", "")
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("-- a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.Git(dir, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.Git(dir, "commit", "-q", "-m", "notes: add"); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.Git(dir, "update-ref", "refs/remotes/origin/master", "HEAD"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("++ "+key("sk-")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.Git(dir, "commit", "-qam", "notes: key"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("clean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.Git(dir, "commit", "-qam", "notes: clean"); err != nil {
		t.Fatal(err)
	}
	err := (runner{root: dir, c: c}).secrets()
	if err == nil || !strings.Contains(err.Error(), "notes.txt: sk-") {
		t.Fatalf("key after a removed -- line passed: %v", err)
	}
}
