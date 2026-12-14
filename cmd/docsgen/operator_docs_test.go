package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/cli"
)

func TestSpecCurrentSourceLinks(t *testing.T) {
	root := filepath.Join("..", "..")
	body, err := os.ReadFile(filepath.Join(root, "SPEC.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, sourceMap, found := strings.Cut(string(body), "## Critical files (current implementation)")
	if !found {
		t.Fatal("source map heading is missing")
	}
	links := regexp.MustCompile(`\[[^\]]+\]\(([^ )#]+)\)`).FindAllStringSubmatch(sourceMap, -1)
	if len(links) == 0 {
		t.Fatal("the current implementation source map should link to repository paths")
	}
	for _, link := range links {
		if _, err := os.Stat(filepath.Join(root, link[1])); err != nil {
			t.Errorf("source map link %q: %v", link[1], err)
		}
	}
}

func TestScrubGuideUsesPublicFlags(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", "docs", "how-to", "operating", "scrub-and-heal.md"))
	if err != nil {
		t.Fatal(err)
	}
	command, _, err := cli.NewRoot().Find([]string{"repair", "scrub"})
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(body), "\\\n", " ")
	examples := regexp.MustCompile(`(?m)^pg_hardstorage repair scrub [^\n]*`).FindAllString(text, -1)
	if len(examples) == 0 {
		t.Fatal("no repair scrub examples found")
	}
	flags := regexp.MustCompile(`--([a-z][a-z0-9-]*)`)
	for _, example := range examples {
		for _, match := range flags.FindAllStringSubmatch(example, -1) {
			f := command.Flags().Lookup(match[1])
			if f == nil || f.Hidden {
				t.Errorf("repair scrub example uses non-public flag %s", match[0])
			}
		}
	}
}
