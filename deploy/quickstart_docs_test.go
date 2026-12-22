package deploy_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The quickstart's commands are pasted into a terminal. zsh, typed into,
// doesn't take `#` as a comment, so a trailing comment becomes arguments
// (LOOM-2687: the README left LOOMUX_VERSION empty); and every command
// must name the same release.
func TestQuickstartCommandsPasteCleanly(t *testing.T) {
	block := regexp.MustCompile("(?ms)^[ \t]*```sh\n(.*?)^[ \t]*```")
	// Any word that starts with `#`, quoted or not: none is needed here.
	comment := regexp.MustCompile(`(^|[ \t])#`)
	pin := regexp.MustCompile(`(?:LOOMUX_VERSION=|ghcr\.io/loomux/server:)(\d+\.\d+\.\d+)`)

	versions := map[string]string{}
	for _, path := range []string{"../README.md", "../docs/quickstart.md"} {
		doc, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		blocks := block.FindAllStringSubmatch(string(doc), -1)
		if len(blocks) == 0 {
			t.Fatalf("%s: no sh blocks found", path)
		}
		pinned := false
		for _, b := range blocks {
			for _, line := range strings.Split(b[1], "\n") {
				if comment.MatchString(line) {
					t.Errorf("%s: comment in a command block, which zsh runs as arguments: %q", path, line)
				}
				for _, m := range pin.FindAllStringSubmatch(line, -1) {
					versions[m[1]] = path
					pinned = true
				}
			}
		}
		if !pinned {
			t.Errorf("%s: no command names a release", path)
		}
	}
	if len(versions) != 1 {
		t.Errorf("the quickstart's commands name %d releases, want one: %v", len(versions), versions)
	}
}
