package ui

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Tests never touch the user's real ZIP memory; the ones that exercise it
// point importedZipsPath at a temp file.
func init() { importedZipsPath = func() string { return "" } }

// withZipMemory points the imported-ZIP memory at a temp file for one test.
func withZipMemory(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "imported-zips.json")
	orig := importedZipsPath
	importedZipsPath = func() string { return p }
	t.Cleanup(func() { importedZipsPath = orig })
	return p
}

// TestRunImportSkipsAlreadyImportedZip is the OPT-09 guard: a ZIP filed in
// full with Delete source off is remembered, and the next import skips it
// without extracting anything. Negative controls: a changed ZIP, and any run
// with Delete source on, go through the normal path.
func TestRunImportSkipsAlreadyImportedZip(t *testing.T) {
	mtimeProber(t)
	memo := withZipMemory(t)

	src := t.TempDir()
	zipPath := filepath.Join(src, "takeout.zip")
	makeZip(t, zipPath, []zipEntry{{name: "a/IMG_1.jpg", body: "one", modified: zipAuditDay}})
	inbox, outbox := t.TempDir(), t.TempDir()
	cfg := Config{InboxDir: inbox, OutboxDir: outbox}

	v := &ImportView{}
	v.runImport(context.Background(), cfg, []string{src}, nil, false)
	if m := v.statMoved.Load(); m != 1 {
		t.Fatalf("first run moved %d, want 1", m)
	}
	if _, err := os.Stat(memo); err != nil {
		t.Fatalf("ZIP memory not written: %v", err)
	}

	// Second run: skipped before extraction — nothing is staged at all.
	stubSyncDir(t, func(string) error { return nil })
	v2 := &ImportView{}
	v2.runImport(context.Background(), cfg, []string{src}, nil, false)
	if m, s := v2.statMoved.Load(), v2.statSkipped.Load(); m != 0 || s != 1 {
		t.Errorf("second run moved=%d skipped=%d, want 0 and 1 (the ZIP)", m, s)
	}
	v2.log.drain()
	if !slices.ContainsFunc(v2.log.lines(), func(l string) bool { return strings.Contains(l, "already imported") }) {
		t.Errorf("no 'already imported' line in the log: %q", v2.log.lines())
	}
	if slices.ContainsFunc(v2.log.lines(), func(l string) bool { return strings.HasPrefix(l, "Extracting ") }) {
		t.Error("the remembered ZIP was extracted again")
	}

	// Negative control: with Delete source the ZIP is re-checked and removed.
	v3 := &ImportView{}
	v3.runImport(context.Background(), cfg, []string{src}, nil, true)
	if s := v3.statSkipped.Load(); s != 1 {
		t.Errorf("delete-source run skipped %d, want 1 (the entry, as a duplicate)", s)
	}
	if _, err := os.Stat(zipPath); !os.IsNotExist(err) {
		t.Errorf("ZIP still present after a Delete source run: %v", err)
	}

	// Negative control: a changed ZIP is imported again.
	makeZip(t, zipPath, []zipEntry{{name: "a/IMG_2.jpg", body: "two", modified: zipAuditDay}})
	v4 := &ImportView{}
	v4.runImport(context.Background(), cfg, []string{src}, nil, false)
	if m := v4.statMoved.Load(); m != 1 {
		t.Errorf("changed ZIP moved %d, want 1", m)
	}
	want := []string{"2024-03-05/IMG_1.jpg", "2024-03-05/IMG_2.jpg"}
	if got := outboxFiles(t, outbox); !slices.Equal(got, want) {
		t.Errorf("outbox = %v, want %v", got, want)
	}
}

// TestImportedZipsRoundTrip: the memory survives a save/load, and a ZIP that
// no longer exists is not recorded.
func TestImportedZipsRoundTrip(t *testing.T) {
	withZipMemory(t)
	m := loadImportedZips()
	if len(m) != 0 {
		t.Fatalf("fresh memory has %d records", len(m))
	}
	z := filepath.Join(t.TempDir(), "x.zip")
	makeZip(t, z, []zipEntry{{name: "x.jpg", body: "x", modified: zipAuditDay}})
	if !m.add(z, "/outbox", false) {
		t.Fatal("add of an existing ZIP returned false")
	}
	saveImportedZips(m)
	if _, ok := loadImportedZips().lookup(z, "/outbox"); !ok {
		t.Error("remembered ZIP not found after a reload")
	}
	if m.add(filepath.Join(filepath.Dir(z), "gone.zip"), "/outbox", false) {
		t.Error("add of a missing ZIP returned true")
	}
}

// TestRunImportForgetsZipWithErrors: a ZIP whose extraction failed part-way
// is not remembered, so the next run retries it.
func TestRunImportForgetsZipWithErrors(t *testing.T) {
	mtimeProber(t)
	withZipMemory(t)
	src := t.TempDir()
	zipPath := filepath.Join(src, "bad.zip")
	makeZip(t, zipPath, []zipEntry{
		{name: "one.jpg", body: "first-payload", modified: zipAuditDay},
		{name: "two.jpg", body: "second-payload", modified: zipAuditDay},
	})
	raw, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte("second-payload"), []byte("SECOND-payload"), 1)
	if err := os.WriteFile(zipPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	v := &ImportView{}
	outbox := t.TempDir()
	v.runImport(context.Background(), Config{InboxDir: t.TempDir(), OutboxDir: outbox}, []string{src}, nil, false)
	if _, ok := loadImportedZips().lookup(zipPath, outbox); ok {
		t.Error("a ZIP with a failed entry was remembered as imported")
	}
}
