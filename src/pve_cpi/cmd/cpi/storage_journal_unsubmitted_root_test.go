package main

import (
	"bytes"
	"strings"
	"testing"
)

// TestStorageJournalCleanupHelpNamesUnsubmittedRoot keeps the cleanup help
// describing the form that settles a root clone or import PVE never answered
// with a task, with no flag of its own.
func TestStorageJournalCleanupHelpNamesUnsubmittedRoot(t *testing.T) {
	var out, stderr bytes.Buffer
	if code := runStorageJournal([]string{"cleanup", "--help"}, &out, &stderr, runOptions{}); code != 0 {
		t.Fatalf("cleanup --help = %d", code)
	}
	help := stderr.String()
	for _, want := range []string{
		"root clone or import that PVE never answered with a task",
		"15 minutes",
		"every node's active task list is empty",
	} {
		if !strings.Contains(help, want) {
			t.Fatalf("cleanup help lacks %q:\n%s", want, help)
		}
	}
}
