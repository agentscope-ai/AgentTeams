package main

import (
	"flag"
	"slices"
	"testing"
)

func TestExcludeProjectsFlag(t *testing.T) {
	fs := flag.NewFlagSet("project-acl-migrate", flag.ContinueOnError)
	var got stringListFlag
	fs.Var(&got, "exclude-projects", "")
	if err := fs.Parse([]string{
		"-exclude-projects", " uid1, uid2 ",
		"-exclude-projects", "uid3,uid1,",
	}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if want := []string{"uid1", "uid2", "uid3"}; !slices.Equal([]string(got), want) {
		t.Fatalf("exclusions = %v, want %v", []string(got), want)
	}
	if got.String() != "uid1,uid2,uid3" {
		t.Fatalf("String() = %q", got.String())
	}
}
