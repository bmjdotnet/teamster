package main

import (
	"reflect"
	"testing"
)

func TestInstallRemoteArgvPassesWindowsFlagsThrough(t *testing.T) {
	args := []string{"bj@win", "--target-os", "windows", "--remote-basedir", `C:\teamster`, "--dry-run"}
	got := installRemoteArgv("/b/lib/scripts/install-remote.sh", args)
	want := append([]string{"bash", "/b/lib/scripts/install-remote.sh"}, args...)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("argv = %v, want %v", got, want)
	}
}

func TestInstallRemoteArgvBundleNeedsNoTarget(t *testing.T) {
	got := installRemoteArgv("s.sh", []string{"--emit-bundle", "out.zip"})
	want := []string{"bash", "s.sh", "--emit-bundle", "out.zip"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("argv = %v, want %v", got, want)
	}
}
