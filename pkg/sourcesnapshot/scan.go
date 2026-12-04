package sourcesnapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// ScanOptions selects the immutable source and limits which paths are retained.
type ScanOptions struct {
	Path, Scope, Base, Head string
	Includes                []string
}

type ScanSnapshot struct {
	Manifest                      Manifest
	Scope, Root, Head, Repository string
	Skipped                       map[string]string
	ExcludedByIncludes            int
}

func CaptureScan(ctx context.Context, opts ScanOptions) (ScanSnapshot, error) {
	switch opts.Scope {
	case "", "auto", "tree", "diff":
	default:
		return ScanSnapshot{}, fmt.Errorf("--scope must be auto, diff, or tree")
	}
	if opts.Scope == "tree" && opts.Base != "" {
		return ScanSnapshot{}, fmt.Errorf("--base cannot be used with --scope tree")
	}
	for _, pattern := range opts.Includes {
		if pattern == "" || len(pattern) > 1024 || strings.HasPrefix(pattern, "/") {
			return ScanSnapshot{}, fmt.Errorf("--include must be a repository-relative glob")
		}
		if _, err := path.Match(pattern, ""); err != nil {
			return ScanSnapshot{}, fmt.Errorf("invalid --include glob %q", pattern)
		}
	}
	result, err := CaptureWorktree(ctx, CaptureOptions{Path: opts.Path, Base: opts.Base, Workspace: true, scan: &opts})
	if err != nil {
		return ScanSnapshot{}, err
	}
	snapshot := *result.scan
	if err := snapshot.Manifest.validate(true); err != nil && !errors.Is(err, ErrNoChanges) {
		return ScanSnapshot{}, err
	}
	return snapshot, nil
}

// A committed target is read with Git object plumbing and never checked out.
func (g gitReader) captureScanRevision(opts ScanOptions, current string) (Capture, error) {
	head, err := g.commit(opts.Head)
	if err != nil {
		return Capture{}, fmt.Errorf("cannot resolve --head %q to a local commit", opts.Head)
	}
	var base string
	if opts.Base != "" {
		base, err = g.baseline(opts.Base, head)
	} else if opts.Scope == "diff" {
		if current == "" {
			return Capture{}, fmt.Errorf("--scope diff with --head requires a baseline")
		}
		base = current
	}
	if err != nil {
		return Capture{}, err
	}
	target, err := g.treeEntries(head)
	if err != nil {
		return Capture{}, err
	}
	var baseline []gitTreeEntry
	if base != "" {
		baseline, err = g.treeEntries(base)
		if err != nil {
			return Capture{}, err
		}
	}
	root, err := os.OpenRoot(g.dir)
	if err != nil {
		return Capture{}, err
	}
	defer root.Close()
	policy, err := readIgnorePolicy(root)
	if err != nil {
		return Capture{}, err
	}
	names := append(treePaths(baseline), treePaths(target)...)
	excluded, err := g.ignoredPaths(policy, names)
	if err != nil {
		return Capture{}, err
	}
	for _, entry := range target {
		if entry.path != ignoreFileName || entry.mode != "100644" && entry.mode != "100755" {
			continue
		}
		blobs := map[string][]byte{}
		policies, err := g.readTreeEntries([]gitTreeEntry{entry}, blobs, map[string]string{}, MaxFileBytes)
		if err != nil {
			return Capture{}, err
		}
		if len(policies) != 1 {
			return Capture{}, fmt.Errorf("cannot read the selected revision's %s", ignoreFileName)
		}
		fromRevision, err := g.ignoredPaths(blobs[policies[0].Hash], names)
		if err != nil {
			return Capture{}, err
		}
		for name, reason := range fromRevision {
			excluded[name] = reason
		}
		break
	}
	limit, err := reviewFileLimit(true)
	if err != nil {
		return Capture{}, err
	}
	m := Manifest{Version: 1, Scope: "branch", BaseRef: base, HeadRef: head, Blobs: map[string][]byte{}}
	m.Base, err = g.readTreeEntries(baseline, m.Blobs, excluded, limit)
	if err != nil {
		return Capture{}, err
	}
	m.Target, err = g.readTreeEntries(target, m.Blobs, excluded, limit)
	if err != nil {
		return Capture{}, err
	}
	return g.scanSnapshot(m, opts, head, false, excluded), nil
}

func (g gitReader) scanSnapshot(m Manifest, opts ScanOptions, head string, dirty bool, skipped map[string]string) Capture {
	scope := opts.Scope
	if scope == "" || scope == "auto" {
		scope = "tree"
		if opts.Base != "" || dirty {
			scope = "diff"
		}
	}
	if scope == "tree" {
		m.Base, m.BaseRef = []Entry{}, ""
	}
	selection := map[string]string{}
	if len(opts.Includes) != 0 {
		for _, tree := range [][]Entry{m.Base, m.Target} {
			for _, entry := range tree {
				if !scanIncludes(opts.Includes, entry.Path) {
					selection[entry.Path] = "outside include patterns"
				}
			}
		}
	}
	pruneExcluded(&m, selection)
	repository := LocalRepositoryIdentifier(g.dir)
	if remote, err := g.text("config", "--get", "remote.origin.url"); err == nil {
		if identity := repositoryIdentity(remote); identity != "" {
			repository = identity
		}
	}
	return Capture{scan: &ScanSnapshot{Manifest: m, Scope: scope, Root: g.dir, Head: head, Repository: repository, Skipped: skipped, ExcludedByIncludes: len(selection)}}
}

func scanIncludes(patterns []string, name string) bool {
	parts := strings.Split(name, "/")
	for _, pattern := range patterns {
		if scanGlob(strings.Split(pattern, "/"), parts) {
			return true
		}
	}
	return false
}

func scanGlob(pattern, name []string) bool {
	// A ** can consume zero or more components. Reuse intermediate results
	// when a glob contains several consecutive or overlapping ** segments.
	matches := make([]bool, len(name)+1)
	matches[0] = true
	for _, component := range pattern {
		if component == "**" {
			for i := 1; i < len(matches); i++ {
				matches[i] = matches[i] || matches[i-1]
			}
			continue
		}
		for i := len(name); i > 0; i-- {
			matched, _ := path.Match(component, name[i-1])
			matches[i] = matches[i-1] && matched
		}
		matches[0] = false
	}
	return matches[len(name)]
}

// Ignored content remains outside the snapshot. Compare tracked excluded files
// locally so ambiguous state never widens an auto scan to the whole tree.
func matchesExcludedScanFile(root *os.Root, name string, expected gitTreeEntry) bool {
	if expected.oid == "" {
		return false
	}
	name = filepath.FromSlash(name)
	before, err := worktreePathInfo(root, name)
	if err != nil || !before.Mode().IsRegular() || before.Size() > 32<<20 {
		return false
	}
	if runtime.GOOS != "windows" && (before.Mode().Perm()&0111 != 0) != (expected.mode == "100755") {
		return false
	}
	file, err := root.Open(name)
	if err != nil {
		return false
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) || !opened.Mode().IsRegular() {
		return false
	}
	digest := gitBlobHasher(opened.Size(), len(expected.oid))
	n, err := io.Copy(digest, io.LimitReader(file, opened.Size()+1))
	if err != nil || n != opened.Size() {
		return false
	}
	after, err := file.Stat()
	return err == nil && after.Size() == opened.Size() && after.ModTime().Equal(opened.ModTime()) &&
		after.Mode() == opened.Mode() && fmt.Sprintf("%x", digest.Sum(nil)) == expected.oid
}
