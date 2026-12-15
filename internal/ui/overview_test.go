package ui

import (
	"testing"

	"github.com/projectbluefin/bluefin-report/internal/snapshot"
)

// copyFactTooltip names the copy button for a system-detail field. It must read
// as a plain instruction to someone who is not a developer, not a field code.
func TestCopyFactTooltip(t *testing.T) {
	for _, tc := range []struct{ title, want string }{
		{"Version", "Copy Version"},
		{"Kernel", "Copy Kernel"},
		{"Image ref", "Copy Image ref"},
	} {
		if got := copyFactTooltip(tc.title); got != tc.want {
			t.Errorf("copyFactTooltip(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}
}

// The Journal socket is root:systemd-journal, so a normal user always gets
// permission denied. That is expected and must not count as a problem, while
// other unreachable sources still do.
func TestJournalPermissionDeniedIsNotAProblem(t *testing.T) {
	journal := "Unable to connect to /run/systemd/report/io.systemd.Journal: Permission denied"
	other := "Unable to connect to /run/systemd/report/io.systemd.Manager: Connection refused"
	if !journalPermissionDenied(journal) {
		t.Errorf("journalPermissionDenied(%q) = false, want true", journal)
	}
	if journalPermissionDenied(other) {
		t.Errorf("journalPermissionDenied(%q) = true, want false", other)
	}
	if n := problemCount(snapshot.Summary{Warnings: []string{journal}, Unreachable: []string{journal}}); n != 0 {
		t.Errorf("problemCount with only the Journal refusal = %d, want 0", n)
	}
	if n := problemCount(snapshot.Summary{Warnings: []string{journal, other}, FailedUnits: []string{"system: a.service"}}); n != 2 {
		t.Errorf("problemCount = %d, want 2", n)
	}
}
