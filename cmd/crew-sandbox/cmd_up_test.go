package main

import (
	"strings"
	"testing"
)

// The size flags are creation-time: asking up/run for sizes the existing guest
// does not have is refused with the remedy, and asking for the sizes it has is
// a repeat that starts it.
func TestUpRefusesSizesAnExistingGuestDoesNotHave(t *testing.T) {
	fakeLimactl(t, "")
	for _, args := range [][]string{
		{"up", "--cpus", "8"},
		{"up", "--memory", "8GiB"},
		{"up", "--disk", "40GiB"},
		{"run", "--cpus", "8", "--", "true"},
	} {
		err := run(args)
		if err == nil {
			t.Fatalf("%v succeeded, want refusal", args)
		}
		if !strings.Contains(err.Error(), "destroy then up") {
			t.Fatalf("%v: error does not name the remedy: %v", args, err)
		}
	}
	if err := run([]string{"up", "--cpus", "4", "--memory", "6GiB", "--disk", "30GiB"}); err != nil {
		t.Fatalf("up at the guest's own sizes: %v", err)
	}
	if err := run([]string{"up", "--memory", "lots"}); err == nil {
		t.Fatal("up accepted a memory that is not a size")
	}
	if err := run([]string{"up", "--cpus", "0"}); err == nil {
		t.Fatal("up accepted zero cpus")
	}
}
