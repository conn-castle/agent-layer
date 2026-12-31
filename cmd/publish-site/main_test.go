package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestValidateTagFormat(t *testing.T) {
	cases := []struct {
		name    string
		tag     string
		wantErr bool
	}{
		{"valid", "v1.2.3", false},
		{"invalid prerelease", "v1.2.3-rc.1", true},
		{"missing v", "1.2.3", true},
		{"missing patch", "v1.2", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTagFormat(tc.tag)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for %q", tc.tag)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.tag, err)
			}
		})
	}
}

func TestParseVersion(t *testing.T) {
	v, err := parseVersion("1.2.3-rc.1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v.major != 1 || v.minor != 2 || v.patch != 3 || v.prerelease != "rc.1" {
		t.Fatalf("unexpected version: %+v", v)
	}

	if _, err := parseVersion("1.2"); err == nil {
		t.Fatal("expected error for invalid version")
	}

	if _, err := parseVersion("a.b.c"); err == nil {
		t.Fatal("expected error for non-numeric version")
	}

	if _, err := parseVersion("1.2.3a"); err == nil {
		t.Fatal("expected error for version with invalid patch")
	}

	if _, err := parseVersion("1.2.3-rc/1"); err == nil {
		t.Fatal("expected error for prerelease with invalid character")
	}

	if _, err := parseVersion("1.2.3-rc..1"); err == nil {
		t.Fatal("expected error for prerelease with empty identifier")
	}
}

func TestNormalizeVersionsJSON(t *testing.T) {
	repo := t.TempDir()
	versionsPath := filepath.Join(repo, "versions.json")
	writeJSON(t, versionsPath, []string{
		"0.8.3", "0.8.7", "0.8.6", "0.8.5", "0.8.4", "0.8.2", "0.8.1", "0.8.0", "0.7.0", "0.6.1", "0.6.0", "0.8.7",
	})

	retained := []string{"0.8.7", "0.8.6", "0.8.5", "0.8.4", "0.7.0", "0.6.1"}
	dropped := []string{"0.8.3", "0.8.2", "0.8.1", "0.8.0", "0.6.0"}
	for _, v := range slices.Concat(retained, dropped) {
		writeFile(t, filepath.Join(repo, "versioned_docs", "version-"+v, "doc.mdx"), "x")
		writeFile(t, filepath.Join(repo, "versioned_sidebars", "version-"+v+"-sidebars.json"), "{}")
	}
	for _, v := range dropped {
		writeFile(t, filepath.Join(repo, "versioned_docs", "version-"+v, "old-only.mdx"), "x")
		writeFile(t, filepath.Join(repo, "versioned_docs", "version-"+v, "current-only.mdx"), "x")
	}
	writeFile(t, filepath.Join(repo, "docs", "doc.mdx"), "x")
	writeFile(t, filepath.Join(repo, "docs", "current-only.mdx"), "x")

	if err := normalizeVersionsJSON(repo); err != nil {
		t.Fatalf("normalize: %v", err)
	}

	if got := readJSON[[]string](t, versionsPath); !slices.Equal(got, retained) {
		t.Fatalf("unexpected order: %v", got)
	}

	for _, v := range dropped {
		if _, err := os.Stat(filepath.Join(repo, "versioned_docs", "version-"+v)); !os.IsNotExist(err) {
			t.Fatalf("expected dropped docs artifact removed for %s", v)
		}
		if _, err := os.Stat(filepath.Join(repo, "versioned_sidebars", "version-"+v+"-sidebars.json")); !os.IsNotExist(err) {
			t.Fatalf("expected dropped sidebar artifact removed for %s", v)
		}
	}

	for _, v := range retained {
		if _, err := os.Stat(filepath.Join(repo, "versioned_docs", "version-"+v)); err != nil {
			t.Fatalf("expected retained docs artifact for %s: %v", v, err)
		}
		if _, err := os.Stat(filepath.Join(repo, "versioned_sidebars", "version-"+v+"-sidebars.json")); err != nil {
			t.Fatalf("expected retained sidebar artifact for %s: %v", v, err)
		}
	}

	redirects := readJSON[[]redirectManifestEntry](t, filepath.Join(repo, redirectManifestName))
	wantRedirects := map[string]string{
		"/docs/0.6.0/current-only": "/docs/",
		"/docs/0.6.0/doc":          "/docs/doc",
		"/docs/0.6.0/old-only":     "/docs/",
		"/docs/0.8.0/current-only": "/docs/",
		"/docs/0.8.0/doc":          "/docs/doc",
		"/docs/0.8.0/old-only":     "/docs/",
		"/docs/0.8.1/current-only": "/docs/",
		"/docs/0.8.1/doc":          "/docs/doc",
		"/docs/0.8.1/old-only":     "/docs/",
		"/docs/0.8.2/current-only": "/docs/",
		"/docs/0.8.2/doc":          "/docs/doc",
		"/docs/0.8.2/old-only":     "/docs/",
		"/docs/0.8.3/current-only": "/docs/",
		"/docs/0.8.3/doc":          "/docs/doc",
		"/docs/0.8.3/old-only":     "/docs/",
	}
	if len(redirects) != len(wantRedirects) {
		t.Fatalf("got %d redirects, want %d: %#v", len(redirects), len(wantRedirects), redirects)
	}
	for _, redirect := range redirects {
		if got, ok := wantRedirects[redirect.From]; !ok || got != redirect.To {
			t.Fatalf("unexpected redirect entry: %#v", redirect)
		}
	}
}

func TestNormalizeVersionsJSON_EqualCoreStringTieBreak(t *testing.T) {
	for _, input := range []string{
		`["1.02.3", "1.2.3"]`,
		`["1.2.3", "1.02.3"]`,
	} {
		t.Run(input, func(t *testing.T) {
			repo := t.TempDir()
			versionsPath := filepath.Join(repo, "versions.json")
			writeFile(t, versionsPath, input)
			if err := normalizeVersionsJSON(repo); err != nil {
				t.Fatalf("normalize: %v", err)
			}
			if got := readJSON[[]string](t, versionsPath); !slices.Equal(got, []string{"1.2.3", "1.02.3"}) {
				t.Fatalf("expected equal-core releases in descending string order, got %v", got)
			}
		})
	}
}

func TestSelectRetainedVersions_SparseHistory(t *testing.T) {
	sorted := []string{"1.3.2", "1.3.1", "1.2.0", "1.1.5"}

	retained, dropped, err := selectRetainedVersions(sorted)
	if err != nil {
		t.Fatalf("selectRetainedVersions: %v", err)
	}

	if strings.Join(retained, ",") != strings.Join(sorted, ",") {
		t.Fatalf("unexpected retained versions: %v", retained)
	}
	if len(dropped) != 0 {
		t.Fatalf("expected no dropped versions, got %v", dropped)
	}
}

func TestSelectRetainedVersions_DropsPrereleases(t *testing.T) {
	sorted := []string{
		"1.5.2",
		"1.5.2-rc.2",
		"1.5.2-rc.1",
		"1.5.1",
		"1.5.0",
		"1.4.9",
		"1.3.8",
		"1.2.7",
	}

	retained, dropped, err := selectRetainedVersions(sorted)
	if err != nil {
		t.Fatalf("selectRetainedVersions: %v", err)
	}

	wantRetained := []string{"1.5.2", "1.5.1", "1.5.0", "1.4.9", "1.3.8", "1.2.7"}
	if strings.Join(retained, ",") != strings.Join(wantRetained, ",") {
		t.Fatalf("unexpected retained versions: %v", retained)
	}

	wantDropped := []string{"1.5.2-rc.2", "1.5.2-rc.1"}
	if strings.Join(dropped, ",") != strings.Join(wantDropped, ",") {
		t.Fatalf("unexpected dropped versions: %v", dropped)
	}
}

func TestNormalizeVersionsJSON_Idempotent(t *testing.T) {
	repo := t.TempDir()
	versionsPath := filepath.Join(repo, "versions.json")
	writeJSON(t, versionsPath, []string{"0.8.7", "0.8.6", "0.8.5", "0.8.4", "0.8.3", "0.7.0", "0.6.1"})
	for _, v := range []string{"0.8.7", "0.8.3"} {
		writeFile(t, filepath.Join(repo, "versioned_docs", "version-"+v, "doc.mdx"), "x")
		writeFile(t, filepath.Join(repo, "versioned_sidebars", "version-"+v+"-sidebars.json"), "{}")
	}

	if err := normalizeVersionsJSON(repo); err != nil {
		t.Fatalf("first normalize: %v", err)
	}
	firstOutput := readFile(t, versionsPath)

	if err := normalizeVersionsJSON(repo); err != nil {
		t.Fatalf("second normalize: %v", err)
	}
	if secondOutput := readFile(t, versionsPath); firstOutput != secondOutput {
		t.Fatalf("expected idempotent output; first=%q second=%q", firstOutput, secondOutput)
	}
	if _, err := os.Stat(filepath.Join(repo, "versioned_docs", "version-0.8.3")); !os.IsNotExist(err) {
		t.Fatalf("expected dropped docs artifact removed after rerun")
	}
	if _, err := os.Stat(filepath.Join(repo, "versioned_sidebars", "version-0.8.3-sidebars.json")); !os.IsNotExist(err) {
		t.Fatalf("expected dropped sidebar artifact removed after rerun")
	}
}

func TestDocSlugStopsAtWhitespaceDelimitedFrontMatterFence(t *testing.T) {
	data := []byte("---\ntitle: Guide\n--- \nslug: body-only-value\n")

	if got := docSlug("guide.mdx", data); got != "guide" {
		t.Fatalf("docSlug read body slug after front matter: got %q want %q", got, "guide")
	}
}

func TestPruneDroppedVersionArtifacts_RecordsRedirectsBeforeDeleting(t *testing.T) {
	repo := t.TempDir()
	latestDocs := filepath.Join(repo, "docs")
	writeFile(t, filepath.Join(latestDocs, "intro.mdx"), "---\nslug: /\n---\n")
	writeFile(t, filepath.Join(latestDocs, "nested", "keep.mdx"), "x")

	droppedDocs := filepath.Join(repo, "versioned_docs", "version-1.2.3")
	writeFile(t, filepath.Join(droppedDocs, "intro.mdx"), "---\nslug: /\n---\n")
	writeFile(t, filepath.Join(droppedDocs, "nested", "keep.mdx"), "x")
	writeFile(t, filepath.Join(droppedDocs, "gone.mdx"), "x")

	if err := pruneDroppedVersionArtifacts(repo, nil, []string{"1.2.3"}); err != nil {
		t.Fatalf("prune: %v", err)
	}

	if _, err := os.Stat(droppedDocs); !os.IsNotExist(err) {
		t.Fatalf("expected dropped docs removed")
	}

	got := readJSON[[]redirectManifestEntry](t, filepath.Join(repo, redirectManifestName))
	want := []redirectManifestEntry{
		{From: "/docs/1.2.3/", To: "/docs/"},
		{From: "/docs/1.2.3/gone", To: "/docs/"},
		{From: "/docs/1.2.3/nested/keep", To: "/docs/nested/keep"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got redirects %#v, want %#v", got, want)
	}
}

func TestPruneDroppedVersionArtifacts_UsesLatestRetainedVersionedDocs(t *testing.T) {
	repo := t.TempDir()
	for _, doc := range []string{
		"docs/intro.mdx",
		"docs/agent-dispatch.mdx",
		"versioned_docs/version-0.16.3/intro.mdx",
		"versioned_docs/version-0.0.0/intro.mdx",
		"versioned_docs/version-0.0.0/agent-dispatch.mdx",
	} {
		writeFile(t, filepath.Join(repo, doc), "x")
	}

	if err := pruneDroppedVersionArtifacts(repo, []string{"0.16.3"}, []string{"0.0.0"}); err != nil {
		t.Fatalf("prune: %v", err)
	}

	got := readJSON[[]redirectManifestEntry](t, filepath.Join(repo, redirectManifestName))
	want := []redirectManifestEntry{
		{From: "/docs/0.0.0/agent-dispatch", To: "/docs/"},
		{From: "/docs/0.0.0/intro", To: "/docs/intro"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got redirects %#v, want %#v", got, want)
	}
}

func TestPruneDroppedVersionArtifacts_ManifestWriteErrorSkipsPrune(t *testing.T) {
	repo := t.TempDir()
	droppedDocs := filepath.Join(repo, "versioned_docs", "version-1.2.3")
	writeFile(t, filepath.Join(droppedDocs, "doc.mdx"), "x")
	sidebarPath := filepath.Join(repo, "versioned_sidebars", "version-1.2.3-sidebars.json")
	writeFile(t, sidebarPath, "{}")

	withWriteFileError(t, filepath.Join(repo, redirectManifestName), os.ErrPermission)
	if err := pruneDroppedVersionArtifacts(repo, nil, []string{"1.2.3"}); err == nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected manifest write error, got %v", err)
	}

	if _, err := os.Stat(droppedDocs); err != nil {
		t.Fatalf("expected dropped docs to remain when manifest write fails, stat err=%v", err)
	}
	if _, err := os.Stat(sidebarPath); err != nil {
		t.Fatalf("expected dropped sidebar to remain when manifest write fails, stat err=%v", err)
	}
}

func TestNormalizeVersionsJSON_WritesBeforePrune(t *testing.T) {
	repo := t.TempDir()
	versionsPath := filepath.Join(repo, "versions.json")
	writeJSON(t, versionsPath, []string{"1.0.4", "1.0.3", "1.0.2", "1.0.1", "1.0.0"})
	if err := os.MkdirAll(filepath.Join(repo, "versioned_docs", "version-1.0.0"), 0o700); err != nil {
		t.Fatalf("mkdir dropped docs: %v", err)
	}
	// A non-empty directory at the sidebar path makes the prune fail.
	writeFile(t, filepath.Join(repo, "versioned_sidebars", "version-1.0.0-sidebars.json", "keep.txt"), "x")

	if err := normalizeVersionsJSON(repo); err == nil {
		t.Fatal("expected normalize error when prune fails")
	}

	if got := readJSON[[]string](t, versionsPath); !slices.Equal(got, []string{"1.0.4", "1.0.3", "1.0.2", "1.0.1"}) {
		t.Fatalf("expected versions.json to be written before prune, got %v", got)
	}
}

func TestNormalizeVersionsJSON_WriteErrorSkipsPrune(t *testing.T) {
	repo := t.TempDir()
	versionsPath := filepath.Join(repo, "versions.json")
	writeJSON(t, versionsPath, []string{"1.0.4", "1.0.3", "1.0.2", "1.0.1", "1.0.0"})
	droppedDocs := filepath.Join(repo, "versioned_docs", "version-1.0.0")
	if err := os.MkdirAll(droppedDocs, 0o700); err != nil {
		t.Fatalf("mkdir dropped docs: %v", err)
	}
	sidebarPath := filepath.Join(repo, "versioned_sidebars", "version-1.0.0-sidebars.json")
	writeFile(t, sidebarPath, "{}")

	withWriteFileError(t, versionsPath, os.ErrPermission)
	if err := normalizeVersionsJSON(repo); err == nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected write error, got %v", err)
	}

	if _, err := os.Stat(droppedDocs); err != nil {
		t.Fatalf("expected dropped docs to remain when write fails, stat err=%v", err)
	}
	if _, err := os.Stat(sidebarPath); err != nil {
		t.Fatalf("expected dropped sidebar to remain when write fails, stat err=%v", err)
	}
}

func TestEnsureIdempotentVersion(t *testing.T) {
	repo := t.TempDir()
	version := "1.2.3"
	versionedDocs := filepath.Join(repo, "versioned_docs", "version-"+version)
	writeFile(t, filepath.Join(versionedDocs, "doc.mdx"), "x")
	versionedSidebar := filepath.Join(repo, "versioned_sidebars", "version-"+version+"-sidebars.json")
	writeFile(t, versionedSidebar, "{}")
	versionsPath := filepath.Join(repo, "versions.json")
	writeJSON(t, versionsPath, []string{version, "0.1.0"})

	if err := ensureIdempotentVersion(repo, version); err != nil {
		t.Fatalf("ensure: %v", err)
	}

	if _, err := os.Stat(versionedDocs); !os.IsNotExist(err) {
		t.Fatalf("expected versioned docs removed")
	}
	if _, err := os.Stat(versionedSidebar); !os.IsNotExist(err) {
		t.Fatalf("expected versioned sidebar removed")
	}
	if got := readJSON[[]string](t, versionsPath); !slices.Equal(got, []string{"0.1.0"}) {
		t.Fatalf("unexpected versions: %v", got)
	}
}

func TestEnsureIdempotentVersion_NoVersionsJSON(t *testing.T) {
	repo := t.TempDir()
	version := "1.2.3"
	versionedDocs := filepath.Join(repo, "versioned_docs", "version-"+version)
	writeFile(t, filepath.Join(versionedDocs, "doc.mdx"), "x")

	if err := ensureIdempotentVersion(repo, version); err != nil {
		t.Fatalf("ensure: %v", err)
	}

	if _, err := os.Stat(versionedDocs); !os.IsNotExist(err) {
		t.Fatalf("expected versioned docs removed")
	}
}

func TestCopyTree(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	writeFile(t, filepath.Join(dst, "old.txt"), "old")
	writeFile(t, filepath.Join(src, "nested", "file.txt"), "hello")

	if err := copyTree(src, dst); err != nil {
		t.Fatalf("copyTree: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dst, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected old file to be removed")
	}
	if got := readFile(t, filepath.Join(dst, "nested", "file.txt")); got != "hello" {
		t.Fatalf("unexpected content: %q", got)
	}
}

func TestGenerateGuidePage_UsesFullCanonicalBodyAndHeader(t *testing.T) {
	repo := t.TempDir()
	sourceRel := filepath.Join("docs", "GUIDE.md")
	headerRel := filepath.Join("site", "best-practices", "guide.header.mdx")
	pagesDir := filepath.Join(repo, "out")
	if err := os.MkdirAll(pagesDir, 0o700); err != nil {
		t.Fatalf("mkdir generated pages dir: %v", err)
	}

	writeFile(t, filepath.Join(repo, sourceRel), `# Canonical Guide Title

This canonical preface is part of the public guide.

## First Section

Body text.

`+"```markdown"+`
## Not a Real Heading
`+"```"+`

## Use Live `+"`--help`"+` as the Command Reference

| Metric | Value |
| --- | --- |
| Budget | <5,000 tokens |
| Placeholder | `+"`<cli>`"+` |

More text.
`)
	writeFile(t, filepath.Join(repo, headerRel), `---
title: Public Guide
description: Public description.
keywords:
  - agent skills
image: /img/branding/logo.svg
---

# Public Guide

Public intro.
`)

	spec := guidePageSpec{
		sourceRelPath: sourceRel,
		headerRelPath: headerRel,
		outputName:    "guide.mdx",
	}
	if err := generateGuidePage(repo, pagesDir, spec); err != nil {
		t.Fatalf("generateGuidePage: %v", err)
	}

	got := readFile(t, filepath.Join(pagesDir, "guide.mdx"))
	for _, want := range []string{
		"---\ntitle: Public Guide",
		"# Public Guide",
		"This canonical preface is part of the public guide.",
		"## In This Guide",
		"- [First Section](#first-section)",
		"- [Use Live `--help` as the Command Reference](#use-live---help-as-the-command-reference)",
		"| Budget | &lt;5,000 tokens |",
		"| Placeholder | `<cli>` |",
		"```markdown\n## Not a Real Heading\n```",
		"Generated from the canonical source: [docs/GUIDE.md]",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected generated page to contain %q:\n%s", want, got)
		}
	}
	introIndex := strings.Index(got, "This canonical preface is part of the public guide.")
	tocIndex := strings.Index(got, "## In This Guide")
	firstSectionIndex := strings.Index(got, "## First Section")
	if introIndex < 0 || tocIndex < 0 || firstSectionIndex < 0 || introIndex > tocIndex || tocIndex > firstSectionIndex {
		t.Fatalf("expected canonical intro, guide table of contents, then first section:\n%s", got)
	}
	for _, unwanted := range []string{
		"# Canonical Guide Title",
		"- [Not a Real Heading]",
	} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("generated page contains unwanted content %q:\n%s", unwanted, got)
		}
	}
}

func TestGenerateGuidePage_NoLevelTwoHeadingsFails(t *testing.T) {
	repo := t.TempDir()
	sourceRel := filepath.Join("docs", "GUIDE.md")
	headerRel := filepath.Join("site", "best-practices", "guide.header.mdx")

	writeFile(t, filepath.Join(repo, sourceRel), "# Guide\n\nIntro only.\n")
	writeFile(t, filepath.Join(repo, headerRel), "# Public Guide\n")

	err := generateGuidePage(repo, filepath.Join(repo, "out"), guidePageSpec{
		sourceRelPath: sourceRel,
		headerRelPath: headerRel,
		outputName:    "guide.mdx",
	})
	if err == nil || !strings.Contains(err.Error(), "no level-2 headings found in guide body") {
		t.Fatalf("expected missing level-2 heading error, got %v", err)
	}
}

func TestCollectLevelTwoHeadings_DeduplicatesCollidingSlugs(t *testing.T) {
	// Two distinct H2 headings that slugify to the same base must get distinct
	// anchors (foo-bar, foo-bar-1, foo-bar-2), matching Docusaurus's
	// github-slugger output, so TOC links resolve to the right sections.
	body := "## Foo Bar\n\ntext\n\n## Foo  Bar\n\ntext\n\n## Foo Bar\n\ntext\n"
	headings := collectLevelTwoHeadings(body)
	if len(headings) != 3 {
		t.Fatalf("expected 3 headings, got %d", len(headings))
	}
	want := []string{"foo-bar", "foo-bar-1", "foo-bar-2"}
	seen := make(map[string]bool)
	for i, h := range headings {
		if h.slug != want[i] {
			t.Fatalf("heading %d slug = %q, want %q", i, h.slug, want[i])
		}
		if seen[h.slug] {
			t.Fatalf("duplicate slug emitted: %q", h.slug)
		}
		seen[h.slug] = true
	}

	toc, err := buildGuideTableOfContents(body)
	if err != nil {
		t.Fatalf("buildGuideTableOfContents: %v", err)
	}
	for _, slug := range want {
		if !strings.Contains(toc, "(#"+slug+")") {
			t.Fatalf("TOC missing anchor #%s:\n%s", slug, toc)
		}
	}
}

func TestCollectLevelTwoHeadings_SuffixCollisionResolved(t *testing.T) {
	// "## Foo", "## Foo", "## Foo-1": the second Foo claims "foo-1", and the
	// natural "foo-1" heading then needs "foo-1-1" to avoid a duplicate.
	// A count-only deduplicator would emit two "foo-1" slugs; the emitted-set
	// guard must resolve this.
	body := "## Foo\n\ntext\n\n## Foo\n\ntext\n\n## Foo-1\n\ntext\n"
	headings := collectLevelTwoHeadings(body)
	if len(headings) != 3 {
		t.Fatalf("expected 3 headings, got %d", len(headings))
	}
	want := []string{"foo", "foo-1", "foo-1-1"}
	seen := make(map[string]bool)
	for i, h := range headings {
		if h.slug != want[i] {
			t.Fatalf("heading %d slug = %q, want %q", i, h.slug, want[i])
		}
		if seen[h.slug] {
			t.Fatalf("duplicate slug emitted: %q", h.slug)
		}
		seen[h.slug] = true
	}
}

func TestPublishPages_StagesPagesAndGeneratesGuides(t *testing.T) {
	repoA := t.TempDir()
	repoB := setupRepoB(t)
	sitePages := filepath.Join(repoA, "site", "pages")
	if err := os.MkdirAll(sitePages, 0o700); err != nil {
		t.Fatalf("mkdir site pages: %v", err)
	}
	writeFile(t, filepath.Join(sitePages, "index.mdx"), "# Home\n")
	writeFile(t, filepath.Join(sitePages, "skill-design.mdx"), "stale manual copy\n")

	writeTestGuideInputs(t, repoA)

	err := publishPages(repoA, repoB)
	if err != nil {
		t.Fatalf("publishPages: %v", err)
	}

	if indexOut := readFile(t, filepath.Join(repoB, "src", "pages", "index.mdx")); indexOut != "# Home\n" {
		t.Fatalf("unexpected copied index: %q", indexOut)
	}

	got := readFile(t, filepath.Join(repoB, "src", "pages", "skill-design.mdx"))
	if !strings.Contains(got, "## Test Guide") {
		t.Fatalf("expected generated body, got:\n%s", got)
	}
	if strings.Contains(got, "stale manual copy") {
		t.Fatalf("expected generated page to replace stale manual copy:\n%s", got)
	}
}

func TestPublishDeepSWEPlanner_ReplacesOnlyOwnedStaticSubtree(t *testing.T) {
	repoA := t.TempDir()
	repoB := t.TempDir()
	writeFile(t, filepath.Join(repoA, "site", "static", "deepswe-planner", "app", "index.html"), "planner")
	writeFile(t, filepath.Join(repoB, "static", "deepswe-planner", "stale.txt"), "stale")
	writeFile(t, filepath.Join(repoB, "static", "img", "logo.svg"), "logo")

	if err := publishDeepSWEPlanner(repoA, repoB); err != nil {
		t.Fatalf("publishDeepSWEPlanner: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoB, "static", "deepswe-planner", "stale.txt")); !os.IsNotExist(err) {
		t.Fatalf("stale planner asset was not removed")
	}
	if planner := readFile(t, filepath.Join(repoB, "static", "deepswe-planner", "app", "index.html")); planner != "planner" {
		t.Fatalf("planner asset = %q", planner)
	}
	if _, err := os.Stat(filepath.Join(repoB, "static", "img", "logo.svg")); err != nil {
		t.Fatalf("unrelated static asset was changed: %v", err)
	}
}

func TestPublishAgentDiscoveryFiles_CopiesOnlyOwnedFiles(t *testing.T) {
	repoA := t.TempDir()
	repoB := t.TempDir()
	writeFile(t, filepath.Join(repoA, "site", "static", "llms.txt"), "# Agent Layer\n")
	writeFile(t, filepath.Join(repoB, "static", "robots.txt"), "User-agent: *\n")

	if err := publishAgentDiscoveryFiles(repoA, repoB); err != nil {
		t.Fatalf("publishAgentDiscoveryFiles: %v", err)
	}
	if contents := readFile(t, filepath.Join(repoB, "static", "llms.txt")); contents != "# Agent Layer\n" {
		t.Fatalf("llms.txt = %q", contents)
	}
	if _, err := os.Stat(filepath.Join(repoB, "static", "robots.txt")); err != nil {
		t.Fatalf("unrelated static asset was changed: %v", err)
	}
}

func TestPublishAgentDiscoveryFiles_RequiresRegularSource(t *testing.T) {
	repoA := t.TempDir()
	repoB := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoA, "site", "static", "llms.txt"), 0o700); err != nil {
		t.Fatalf("mkdir llms.txt: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repoB, "static"), 0o700); err != nil {
		t.Fatalf("mkdir static: %v", err)
	}

	if err := publishAgentDiscoveryFiles(repoA, repoB); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected regular-file error, got %v", err)
	}
}

func TestPublishAgentMarkdownDocs_ReplacesOwnedMirror(t *testing.T) {
	repoA := t.TempDir()
	repoB := t.TempDir()
	writeFile(t, filepath.Join(repoA, "site", "docs", "agent-dispatch.mdx"), "# Agent Dispatch\n")
	writeFile(t, filepath.Join(repoB, "static", "docs", "stale.md"), "stale")
	writeFile(t, filepath.Join(repoB, "static", "robots.txt"), "User-agent: *\n")

	if err := publishAgentMarkdownDocs(repoA, repoB); err != nil {
		t.Fatalf("publishAgentMarkdownDocs: %v", err)
	}
	if contents := readFile(t, filepath.Join(repoB, "static", "docs", "agent-dispatch.md")); contents != "# Agent Dispatch\n" {
		t.Fatalf("agent-dispatch.md = %q", contents)
	}
	if _, err := os.Stat(filepath.Join(repoB, "static", "docs", "stale.md")); !os.IsNotExist(err) {
		t.Fatalf("stale agent-readable doc was not removed")
	}
	if _, err := os.Stat(filepath.Join(repoB, "static", "robots.txt")); err != nil {
		t.Fatalf("unrelated static asset was changed: %v", err)
	}
}

func TestPublishAgentMarkdownDocs_PreservesSourceLinksInExport(t *testing.T) {
	repoA := t.TempDir()
	repoB := t.TempDir()
	source := "# Guide\n\n" +
		"[Init](./reference.mdx#init), [query](./reference.mdx?mode=plain#init), [existing](./plain.md#plain).\n" +
		"[nested](./nested/child.mdx), [parent](../overview.mdx#start), [titled](<./reference.mdx#init> \"Title\").\n" +
		"[ref][reference]\n\n[reference]: ./reference.mdx#init \"Reference\"\n" +
		"[external](https://example.com/reference.mdx#init), [route](/docs/reference), [anchor](#guide).\n" +
		"[asset](./example.mdx.png), [query only](./plain.md?file=reference.mdx), [hash only](./plain.md#reference.mdx).\n" +
		"`[example](./reference.mdx)` and ``[example](./reference.mdx) `literal` ``.\n" +
		"```markdown\n[example](./reference.mdx)\n```\n" +
		"~~~~markdown\n[example](./reference.mdx)\n~~~\n[still code](./reference.mdx)\n~~~~\n" +
		"    [indented code](./reference.mdx)\n" +
		"[after code](./reference.mdx#init)\n"
	want := "# Guide\n\n" +
		"[Init](./reference.md#init), [query](./reference.md?mode=plain#init), [existing](./plain.md#plain).\n" +
		"[nested](./nested/child.md), [parent](../overview.md#start), [titled](<./reference.md#init> \"Title\").\n" +
		"[ref][reference]\n\n[reference]: ./reference.md#init \"Reference\"\n" +
		"[external](https://example.com/reference.mdx#init), [route](/docs/reference), [anchor](#guide).\n" +
		"[asset](./example.mdx.png), [query only](./plain.md?file=reference.mdx), [hash only](./plain.md#reference.mdx).\n" +
		"`[example](./reference.mdx)` and ``[example](./reference.mdx) `literal` ``.\n" +
		"```markdown\n[example](./reference.mdx)\n```\n" +
		"~~~~markdown\n[example](./reference.mdx)\n~~~\n[still code](./reference.mdx)\n~~~~\n" +
		"    [indented code](./reference.mdx)\n" +
		"[after code](./reference.md#init)\n"
	for name, content := range map[string]string{
		"guide.mdx": source, "plain.md": "[Init](./reference.mdx#init)\n",
		"reference.mdx": "# Reference\n\n## Init\n", "overview.mdx": "# Overview\n",
		"nested/child.mdx": "[Parent](../reference.mdx#init)\n",
	} {
		writeFile(t, filepath.Join(repoA, "site", "docs", name), content)
	}
	if err := publishAgentMarkdownDocs(repoA, repoB); err != nil {
		t.Fatalf("publishAgentMarkdownDocs: %v", err)
	}
	for name, expected := range map[string]string{
		"guide.md": want, "plain.md": "[Init](./reference.md#init)\n",
		"nested/child.md": "[Parent](../reference.md#init)\n",
		"reference.md":    "# Reference\n\n## Init\n",
	} {
		if contents := readFile(t, filepath.Join(repoB, "static", "docs", name)); contents != expected {
			t.Fatalf("export %s = %q; want %q", name, contents, expected)
		}
	}
	if contents := readFile(t, filepath.Join(repoA, "site", "docs", "guide.mdx")); contents != source {
		t.Fatalf("canonical source changed: %q", contents)
	}
	if _, err := os.Stat(filepath.Join(repoB, "static", "docs", "reference.mdx")); !os.IsNotExist(err) {
		t.Fatalf("unrenamed export remains: %v", err)
	}
}

func TestPublishAgentMarkdownDocs_PreservesContainerCodeExamples(t *testing.T) {
	const source = "# Export\r\n\r\n" +
		"- ```markdown\r\n  [list code](./reference.mdx#init)\r\n  [fake]: ./reference.mdx\r\n  ```\r\n\r\n" +
		"> ```markdown\r\n> [quote code](./reference.mdx#init)\r\n> ```\r\n\r\n" +
		"> - ~~~~markdown\r\n>   [nested code](./reference.mdx)\r\n>   ~~~~\r\n\r\n" +
		"- Real [list link](./reference.mdx#init)\r\n" +
		"  continuation [link](./reference.mdx?mode=plain#init)\r\n\r\n" +
		"> Real [quote link](<./reference.mdx#init> 'Keep title')\r\n\r\n" +
		"[reference]: <./reference.mdx#init> \"Title\"\r\n[one][reference] and [two][reference]\r\n\r\n" +
		"`multi-line code\r\n[example](./reference.mdx)`\r\n\r\n" +
		"\\[literal](./reference.mdx) and [real](./reference.mdx#init)\r\n"
	const want = "# Export\r\n\r\n" +
		"- ```markdown\r\n  [list code](./reference.mdx#init)\r\n  [fake]: ./reference.mdx\r\n  ```\r\n\r\n" +
		"> ```markdown\r\n> [quote code](./reference.mdx#init)\r\n> ```\r\n\r\n" +
		"> - ~~~~markdown\r\n>   [nested code](./reference.mdx)\r\n>   ~~~~\r\n\r\n" +
		"- Real [list link](./reference.md#init)\r\n" +
		"  continuation [link](./reference.md?mode=plain#init)\r\n\r\n" +
		"> Real [quote link](<./reference.md#init> 'Keep title')\r\n\r\n" +
		"[reference]: <./reference.md#init> \"Title\"\r\n[one][reference] and [two][reference]\r\n\r\n" +
		"`multi-line code\r\n[example](./reference.mdx)`\r\n\r\n" +
		"\\[literal](./reference.mdx) and [real](./reference.md#init)\r\n"
	for _, tc := range []struct {
		name   string
		source string
		want   string
	}{
		{"mixed containers and CRLF", source, want},
		{"blockquote", "> ```markdown\n> [example](./reference.mdx)\n> ```\n\n> [real](./reference.mdx#init)\n", "> ```markdown\n> [example](./reference.mdx)\n> ```\n\n> [real](./reference.md#init)\n"},
		{"multiline code span", "`code\nstill code` [Reference](./reference.mdx)\n", "`code\nstill code` [Reference](./reference.md)\n"},
		{"list indentation", "- item\n    [Reference](./reference.mdx)\n\n    ```markdown\n    [example](./reference.mdx)\n    ```\n", "- item\n    [Reference](./reference.md)\n\n    ```markdown\n    [example](./reference.mdx)\n    ```\n"},
		{"HTML block", "<pre>\n[example](./reference.mdx)\n</pre>\n\n[real](./reference.mdx#init)\n", "<pre>\n[example](./reference.mdx)\n</pre>\n\n[real](./reference.md#init)\n"},
		{"table", "| Example | Link |\n| --- | --- |\n| `[example](./reference.mdx)` | [real](./reference.mdx#init) |\n", "| Example | Link |\n| --- | --- |\n| `[example](./reference.mdx)` | [real](./reference.md#init) |\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoA := t.TempDir()
			repoB := t.TempDir()
			writeFile(t, filepath.Join(repoA, "site", "docs", "guide.mdx"), tc.source)
			writeFile(t, filepath.Join(repoA, "site", "docs", "reference.mdx"), "# Reference\n\n## Init\n")
			if err := publishAgentMarkdownDocs(repoA, repoB); err != nil {
				t.Fatalf("publishAgentMarkdownDocs: %v", err)
			}
			if exported := readFile(t, filepath.Join(repoB, "static", "docs", "guide.md")); exported != tc.want {
				t.Fatalf("export changed code or non-destination bytes: got %q; want %q", exported, tc.want)
			}
			if original := readFile(t, filepath.Join(repoA, "site", "docs", "guide.mdx")); original != tc.source {
				t.Fatalf("canonical source changed: %q", original)
			}
		})
	}
}

func TestValidateRepoBRootErrors(t *testing.T) {
	if err := validateRepoBRoot(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected error for missing repo")
	}

	repo := t.TempDir()
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	if err := validateRepoBRoot(repo); err == nil {
		t.Fatal("expected error for missing .git")
	}

	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	if err := validateRepoBRoot(repo); err == nil {
		t.Fatal("expected error for missing required files")
	}

	for _, name := range []string{"package.json", "docusaurus.config.js", "sidebars.js"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte("{}"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o700); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := validateRepoBRoot(repo); err == nil {
		t.Fatal("expected error for missing src/pages")
	}
}

func TestRepoRoot(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "go.mod"), "module example.com/test")
	nested := filepath.Join(repo, "nested", "dir")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}

	testutil.WithWorkingDir(t, nested, func() {
		got, err := repoRoot()
		if err != nil {
			t.Fatalf("repoRoot: %v", err)
		}
		gotEval, err := filepath.EvalSymlinks(got)
		if err != nil {
			t.Fatalf("eval symlinks: %v", err)
		}
		repoEval, err := filepath.EvalSymlinks(repo)
		if err != nil {
			t.Fatalf("eval symlinks repo: %v", err)
		}
		if gotEval != repoEval {
			t.Fatalf("expected %q, got %q", repoEval, gotEval)
		}
	})
}

func TestNormalizeVersionsJSON_Missing(t *testing.T) {
	repo := t.TempDir()
	if err := normalizeVersionsJSON(repo); err == nil {
		t.Fatal("expected error for missing versions.json")
	}
}

func TestRun_RepoRootMissing(t *testing.T) {
	root := t.TempDir()
	testutil.WithWorkingDir(t, root, func() {
		setArgs(t, "--tag", "v0.1.0", "--repo-b-dir", "repo-b")
		if err := run(); err == nil || !strings.Contains(err.Error(), "failed to find repo root") {
			t.Fatalf("expected repo root error, got %v", err)
		}
	})
}

func TestRun_MissingRepoAInputs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		opts    repoAOptions
		wantErr string
	}{
		{"site pages", repoAOptions{withDocs: true, withChangelog: true}, "missing Repo A site pages dir"},
		{"site docs", repoAOptions{withPages: true, withChangelog: true}, "missing Repo A site docs dir"},
		{"changelog", repoAOptions{withPages: true, withDocs: true}, "missing Repo A changelog"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoA := setupRepoA(t, tc.opts)
			repoB := setupRepoB(t)

			testutil.WithWorkingDir(t, repoA, func() {
				setArgs(t, "--tag", "v0.1.0", "--repo-b-dir", repoB)
				if err := run(); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("run error = %v, want %q", err, tc.wantErr)
				}
			})
		})
	}
}

func TestRun_EnsureIdempotentVersionError(t *testing.T) {
	repoA := setupRepoA(t, repoAOptions{withPages: true, withDocs: true, withChangelog: true})
	repoB := setupRepoB(t)
	writeFile(t, filepath.Join(repoB, "versions.json"), "invalid-json")

	testutil.WithWorkingDir(t, repoA, func() {
		setArgs(t, "--tag", "v0.1.0", "--repo-b-dir", repoB)
		if err := run(); err == nil || !strings.Contains(err.Error(), "failed to ensure idempotent version") {
			t.Fatalf("expected idempotent error, got %v", err)
		}
	})
}

func TestRun_DocusaurusCommandError(t *testing.T) {
	repoA := setupRepoA(t, repoAOptions{withPages: true, withDocs: true, withChangelog: true})
	repoB := setupRepoB(t)
	withHelperCommand(t, "HELPER_FAIL=1")

	testutil.WithWorkingDir(t, repoA, func() {
		setArgs(t, "--tag", "v0.1.0", "--repo-b-dir", repoB)
		if err := run(); err == nil || !strings.Contains(err.Error(), "docusaurus docs:version failed") {
			t.Fatalf("expected docusaurus error, got %v", err)
		}
	})
}

func TestRun_DocusaurusTimeout(t *testing.T) {
	repoA := setupRepoA(t, repoAOptions{withPages: true, withDocs: true, withChangelog: true})
	repoB := setupRepoB(t)
	withHelperCommand(t, "HELPER_SLEEP=50ms")

	testutil.WithWorkingDir(t, repoA, func() {
		setArgs(t, "--tag", "v0.1.0", "--repo-b-dir", repoB, "--docusaurus-timeout", "1ms")
		if err := run(); err == nil || !strings.Contains(err.Error(), "exceeded timeout") {
			t.Fatalf("expected timeout error, got %v", err)
		}
	})
}

func TestParseVersion_InvalidMinor(t *testing.T) {
	if _, err := parseVersion("1.a.3"); err == nil {
		t.Fatal("expected error for invalid minor version")
	}
}

func TestNormalizeVersionsJSON_InvalidJSON(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "versions.json"), "not json")
	if err := normalizeVersionsJSON(repo); err == nil {
		t.Fatal("expected error for invalid json")
	}
}

func TestNormalizeVersionsJSON_StableVsPrerelease(t *testing.T) {
	repo := t.TempDir()
	versionsPath := filepath.Join(repo, "versions.json")
	writeJSON(t, versionsPath, []string{"1.0.0-rc.1", "1.0.0"})
	droppedDocs := filepath.Join(repo, "versioned_docs", "version-1.0.0-rc.1")
	if err := os.MkdirAll(droppedDocs, 0o700); err != nil {
		t.Fatalf("mkdir prerelease docs dir: %v", err)
	}
	droppedSidebar := filepath.Join(repo, "versioned_sidebars", "version-1.0.0-rc.1-sidebars.json")
	writeFile(t, droppedSidebar, "{}")

	if err := normalizeVersionsJSON(repo); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if got := readJSON[[]string](t, versionsPath); !slices.Equal(got, []string{"1.0.0"}) {
		t.Fatalf("expected only stable release retained, got %v", got)
	}
	if _, err := os.Stat(droppedDocs); !os.IsNotExist(err) {
		t.Fatalf("expected prerelease docs removed")
	}
	if _, err := os.Stat(droppedSidebar); !os.IsNotExist(err) {
		t.Fatalf("expected prerelease sidebar removed")
	}
}

func TestNormalizeVersionsJSON_PrereleaseOnly(t *testing.T) {
	repo := t.TempDir()
	writeJSON(t, filepath.Join(repo, "versions.json"), []string{"1.0.0-rc.1"})
	if err := normalizeVersionsJSON(repo); err == nil || !strings.Contains(err.Error(), "no stable releases") {
		t.Fatalf("expected no stable releases error, got %v", err)
	}
}

func TestNormalizeVersionsJSON_InvalidVersion(t *testing.T) {
	repo := t.TempDir()
	writeJSON(t, filepath.Join(repo, "versions.json"), []string{"1.0.0", "2.0.0", "1.0.1", "1.0.0-rc.1", "bad"})
	if err := normalizeVersionsJSON(repo); err == nil || !strings.Contains(err.Error(), "invalid version") {
		t.Fatalf("expected invalid version error, got %v", err)
	}
}

func TestNormalizeVersionsJSON_PrereleasePathTraversalRejected(t *testing.T) {
	repo := t.TempDir()
	versions := []string{"1.0.0", "1.0.0-../../../../outside"}
	versionsPath := filepath.Join(repo, "versions.json")
	writeJSON(t, versionsPath, versions)

	if err := normalizeVersionsJSON(repo); err == nil || !strings.Contains(err.Error(), "invalid prerelease") {
		t.Fatalf("expected invalid prerelease error, got %v", err)
	}

	if got := readJSON[[]string](t, versionsPath); !slices.Equal(got, versions) {
		t.Fatalf("expected versions.json unchanged on error, got %v", got)
	}
}

func TestRunRejectsInvalidPublicationTargetBeforeMutation(t *testing.T) {
	repoA := setupRepoA(t, repoAOptions{})
	repoB := t.TempDir()
	sentinel := filepath.Join(repoB, "do-not-touch.txt")
	writeFile(t, sentinel, "preserve")

	testutil.WithWorkingDir(t, repoA, func() {
		setArgs(t, "--tag", "v0.1.0", "--repo-b-dir", repoB)
		if err := run(); err == nil || !strings.Contains(err.Error(), "missing .git") {
			t.Fatalf("invalid publication target error = %v", err)
		}
	})
	if got := readFile(t, sentinel); got != "preserve" {
		t.Fatalf("invalid target was mutated: %q", got)
	}
}

func TestRunRejectsInvalidArguments(t *testing.T) {
	for _, test := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "missing repository", args: []string{"--tag", "v0.1.0"}, wantErr: "--repo-b-dir is required"},
		{name: "invalid timeout", args: []string{"--tag", "v0.1.0", "--repo-b-dir", ".", "--docusaurus-timeout", "0s"}, wantErr: "positive duration"},
		{name: "invalid stable tag", args: []string{"--tag", "v0.1.0-rc.1", "--repo-b-dir", "."}, wantErr: "invalid tag format"},
	} {
		t.Run(test.name, func(t *testing.T) {
			setArgs(t, test.args...)
			if err := run(); err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("run error = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func TestRun(t *testing.T) {
	repoA := setupRepoA(t, repoAOptions{withPages: true, withDocs: true, withChangelog: true})
	repoB := setupRepoB(t)
	withHelperCommand(t)

	testutil.WithWorkingDir(t, repoA, func() {
		setArgs(t, "--tag", "v0.1.0", "--repo-b-dir", repoB)
		if err := run(); err != nil {
			t.Fatalf("run failed: %v", err)
		}
	})

	if _, err := os.Stat(filepath.Join(repoB, "src", "pages", "index.mdx")); err != nil {
		t.Fatalf("expected pages copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoB, "CHANGELOG.md")); err != nil {
		t.Fatalf("expected changelog copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoB, "docs", "reference.mdx")); err != nil {
		t.Fatalf("expected reference doc: %v", err)
	}
}

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	args := os.Args
	idx := 0
	for i, arg := range args {
		if arg == "--" {
			idx = i + 1
			break
		}
	}
	if idx == 0 || idx >= len(args) {
		os.Exit(1)
	}

	cmd := args[idx]
	cmdArgs := args[idx+1:]
	if sleep := os.Getenv("HELPER_SLEEP"); sleep != "" {
		if duration, err := time.ParseDuration(sleep); err == nil {
			time.Sleep(duration)
		}
	}
	if os.Getenv("HELPER_FAIL") == "1" {
		os.Exit(1)
	}
	if cmd != "npx" {
		os.Exit(1)
	}
	if len(cmdArgs) < 2 || cmdArgs[0] != "docusaurus" || cmdArgs[1] != "docs:version" {
		os.Exit(1)
	}
	if len(cmdArgs) < 3 {
		os.Exit(1)
	}
	version := cmdArgs[2]

	data, err := json.Marshal([]string{version})
	if err != nil {
		os.Exit(1)
	}
	if err := os.WriteFile("versions.json", data, 0o644); err != nil { //nolint:gosec // test helper writing to CWD
		os.Exit(1)
	}
	os.Exit(0)
}

type repoAOptions struct {
	withPages     bool
	withDocs      bool
	withChangelog bool
}

func setupRepoA(t *testing.T, opts repoAOptions) string {
	t.Helper()
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "go.mod"), "module example.com/test")
	if opts.withPages {
		writeFile(t, filepath.Join(repo, "site", "pages", "index.mdx"), "# Home")
		writeFile(t, filepath.Join(repo, "site", "static", "deepswe-planner", "app", "index.html"), "planner")
		writeFile(t, filepath.Join(repo, "site", "static", "llms.txt"), "# Agent Layer\n")
	}
	if opts.withDocs {
		writeFile(t, filepath.Join(repo, "site", "docs", "reference.mdx"), "reference")
	}
	if opts.withPages && opts.withDocs {
		writeTestGuideInputs(t, repo)
	}
	if opts.withChangelog {
		writeFile(t, filepath.Join(repo, "CHANGELOG.md"), "# Changelog\n")
	}
	return repo
}

func writeTestGuideInputs(t *testing.T, repo string) {
	t.Helper()
	for _, spec := range defaultGuidePageSpecs {
		writeFile(t, filepath.Join(repo, spec.sourceRelPath), "# Source Guide\n\nCanonical intro.\n\n## Test Guide\n\nGenerated body.\n")
		writeFile(t, filepath.Join(repo, spec.headerRelPath), "# Test Guide\n\nPublic intro.\n")
	}
}

func setupRepoB(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	for _, name := range []string{"package.json", "docusaurus.config.js", "sidebars.js"} {
		writeFile(t, filepath.Join(repo, name), "{}")
	}
	for _, dir := range []string{".git", filepath.Join("src", "pages")} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	return repo
}

func writeFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test-controlled path.
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	writeFile(t, path, string(data))
}

func readJSON[T any](t *testing.T, path string) T {
	t.Helper()
	var value T
	if err := json.Unmarshal([]byte(readFile(t, path)), &value); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
	return value
}

func setArgs(t *testing.T, args ...string) {
	t.Helper()
	origArgs := os.Args
	origFlags := flag.CommandLine
	t.Cleanup(func() {
		os.Args = origArgs
		flag.CommandLine = origFlags
	})
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ContinueOnError)
	flag.CommandLine.SetOutput(io.Discard)
	os.Args = append([]string{origArgs[0]}, args...)
}

// resolveSymlinks returns both the original and symlink-resolved paths.
// On macOS, t.TempDir() returns /var/... while os.Getwd() returns /private/var/...;
// matching both ensures stubs work for direct calls and calls through run().
func resolveSymlinks(path string) (original, resolved string) {
	resolved = path
	if r, err := filepath.EvalSymlinks(path); err == nil {
		resolved = r
	}
	return path, resolved
}

func withWriteFileError(t *testing.T, path string, injectedErr error) {
	t.Helper()
	origPath, resolvedPath := resolveSymlinks(path)
	orig := osWriteFileFunc
	osWriteFileFunc = func(name string, data []byte, perm os.FileMode) error {
		if name == origPath || name == resolvedPath {
			return injectedErr
		}
		return orig(name, data, perm)
	}
	t.Cleanup(func() { osWriteFileFunc = orig })
}

func withHelperCommand(t *testing.T, extraEnv ...string) {
	t.Helper()
	orig := execCommandContext
	t.Cleanup(func() { execCommandContext = orig })
	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=TestHelperProcess", "--"}, append([]string{name}, args...)...)...) //nolint:gosec // standard test re-exec pattern
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1")
		cmd.Env = append(cmd.Env, extraEnv...)
		return cmd
	}
}
