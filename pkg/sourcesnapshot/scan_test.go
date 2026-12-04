package sourcesnapshot

import (
	"context"
	"path/filepath"
	"testing"
)

func TestCaptureScanPinsExplicitRevisionAndAppliesBothIgnorePolicies(t *testing.T) {
	dir, base := sourceRepo(t)
	sourceFile(t, dir, "src/a.go", "registered\n")
	sourceFile(t, dir, "src/private.go", "eligible only without policy\n")
	sourceFile(t, dir, ".doomerignore", "src/private.go\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "pinned target")
	pinned := git(t, dir, "rev-parse", "HEAD")
	sourceFile(t, dir, ".doomerignore", "deleted.go\n")
	sourceFile(t, dir, "src/a.go", "dirty bytes\n")
	sourceFile(t, dir, "src/untracked.go", "local\n")
	s, err := CaptureScan(context.Background(), ScanOptions{Path: filepath.Join(dir, "src"), Scope: "auto", Base: base, Head: pinned, Includes: []string{"src/**/*.go"}})
	if err != nil {
		t.Fatal(err)
	}
	if s.Scope != "diff" || s.Head != pinned || s.Manifest.BaseRef != base ||
		len(s.Manifest.Target) != 1 || s.Manifest.Target[0].Path != "src/a.go" ||
		string(s.Manifest.Blobs[s.Manifest.Target[0].Hash]) != "registered\n" {
		t.Fatalf("unexpected committed scan: %+v", s)
	}
}

func TestCaptureScanAutoDoesNotUseUpstreamAsDirtyBaseline(t *testing.T) {
	dir, _ := sourceRepo(t)
	sourceFile(t, dir, "code.go", "already committed\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "branch commit")
	head := git(t, dir, "rev-parse", "HEAD")
	sourceFile(t, dir, "code.go", "workspace edit\n")
	s, err := CaptureScan(context.Background(), ScanOptions{Path: dir, Scope: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Scope != "diff" || s.Manifest.BaseRef != head || s.Head != "WORKTREE" {
		t.Fatalf("wrong local baseline: %+v", s)
	}
}

func TestExcludedWorktreeEditDoesNotWidenAutoScan(t *testing.T) {
	dir, _ := sourceRepo(t)
	sourceFile(t, dir, ".doomerignore", "excluded.txt\n")
	sourceFile(t, dir, "excluded.txt", "private original\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "excluded source")
	options := ScanOptions{Path: dir, Scope: "auto"}
	before, err := CaptureScan(context.Background(), options)
	if err != nil || before.Scope != "tree" {
		t.Fatalf("clean capture: %s %v", before.Scope, err)
	}
	sourceFile(t, dir, "excluded.txt", "private modified\n")
	after, err := CaptureScan(context.Background(), options)
	if err != nil || after.Scope != "diff" {
		t.Fatalf("excluded edit widened scan: %s %v", after.Scope, err)
	}
	for _, entry := range after.Manifest.Target {
		if entry.Path == "excluded.txt" {
			t.Fatal("excluded content entered the scan")
		}
	}
}
