package main

import (
	"flag"
	"reflect"
	"testing"
)

func TestParseInterspersedFlags(t *testing.T) {
	var title string
	var force bool
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.StringVar(&title, "title", "", "")
	fs.BoolVar(&force, "force", false, "")

	// Flags after positional argument (as documented in README.md).
	err := parseInterspersedFlags(fs, []string{"book.epub", "--title", "Dune", "--force"})
	if err != nil {
		t.Fatalf("parseInterspersedFlags failed: %v", err)
	}
	if title != "Dune" || !force {
		t.Fatalf("title=%q force=%v, want Dune/true", title, force)
	}
	if got := fs.Args(); !reflect.DeepEqual(got, []string{"book.epub"}) {
		t.Fatalf("args = %v, want [book.epub]", got)
	}

	// Respects "--" end-of-flags delimiter.
	title, force = "", false
	fs2 := flag.NewFlagSet("test2", flag.ContinueOnError)
	fs2.StringVar(&title, "title", "", "")
	fs2.BoolVar(&force, "force", false, "")
	err = parseInterspersedFlags(fs2, []string{"--title=Ok", "--", "--not-a-flag.epub"})
	if err != nil {
		t.Fatalf("parseInterspersedFlags with -- failed: %v", err)
	}
	if title != "Ok" || !reflect.DeepEqual(fs2.Args(), []string{"--not-a-flag.epub"}) {
		t.Fatalf("title=%q args=%v", title, fs2.Args())
	}
}
