package source

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thin-edge/tedge-testbench/internal/cache"
)

func TestParseRef(t *testing.T) {
	for text, want := range map[string]Ref{
		"a/b@release":         {"a/b", "release", ""},
		"a/b@release:1.0":     {"a/b", "release", "1.0"},
		"a/b@pr:12":           {"a/b", "pr", "12"},
		"a/b@branch:feat/x-y": {"a/b", "branch", "feat/x-y"},
		"a/b@run:99":          {"a/b", "run", "99"},
	} {
		if got, ok, err := ParseRef(text); got != want || !ok || err != nil {
			t.Errorf("%s = %+v, %v, %v", text, got, ok, err)
		}
	}
	for _, file := range []string{"image.img.xz", "build/a@b.img", "/tmp/a/b.wic"} {
		if _, ok, err := ParseRef(file); ok || err != nil {
			t.Errorf("%s was not taken as a file: %v", file, err)
		}
	}
	for _, bad := range []string{"a/b@pr", "a/b@pr:x", "a/b@branch"} {
		if _, _, err := ParseRef(bad); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

func zipped(t *testing.T, files ...string) string {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for _, name := range files {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(w, "content of ", name)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// github answers the given paths, including the query, and counts the requests.
func github(t *testing.T, answers map[string]string) (*GitHub, map[string]int) {
	t.Helper()
	seen := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen[r.URL.String()]++
		answer, ok := answers[strings.TrimPrefix(r.URL.String(), "/repos/o/r")]
		if !ok {
			t.Logf("unexpected request %s", r.URL)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, answer)
	}))
	t.Cleanup(srv.Close)
	return &GitHub{API: srv.URL, Dir: t.TempDir()}, seen
}

func fetch(t *testing.T, g *GitHub, ref Ref, kind Kind, variant string) (string, error) {
	t.Helper()
	ref.Repo = "o/r"
	path, err := g.Fetch(context.Background(), ref, kind, variant)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data), nil
}

func TestReleaseAssetOfExactVariant(t *testing.T) {
	g, seen := github(t, map[string]string{
		"/releases/latest": `{"tag_name":"1","assets":[
			{"id":1,"name":"x-tryboot-pi4_1.img.xz","size":3},
			{"id":2,"name":"x-tryboot_1.img.xz","size":4},
			{"id":3,"name":"x-tryboot_1.rugixb","size":6},
			{"id":4,"name":"x-tryboot_1.sbom.txt","size":1}]}`,
		"/releases/assets/2": "disk",
		"/releases/assets/3": "bundle",
	})
	for range 2 {
		if got, err := fetch(t, g, Ref{Kind: "release"}, Image, "x-tryboot"); err != nil || got != "disk" {
			t.Errorf("image = %q, %v", got, err)
		}
	}
	if n := seen["/repos/o/r/releases/assets/2"]; n != 1 {
		t.Errorf("downloaded %d times, want 1", n)
	}
	if got, err := fetch(t, g, Ref{Kind: "release"}, Bundle, "x-tryboot"); err != nil || got != "bundle" {
		t.Errorf("bundle = %q, %v", got, err)
	}
	if _, err := fetch(t, g, Ref{Kind: "release"}, Image, "y"); err == nil || !strings.Contains(err.Error(), "x-tryboot_1.img.xz") {
		t.Errorf("err = %v, want the available images", err)
	}
}

// tedge-rugix-image: a build runs on the pull request, with one artifact for each file.
func TestPullRequestWithSeparateArtifacts(t *testing.T) {
	g, _ := github(t, map[string]string{
		"/pulls/5":                                `{"head":{"sha":"abc"}}`,
		"/commits/abc/statuses?per_page=100":      `[]`,
		"/actions/runs?per_page=30&head_sha=abc":  `{"workflow_runs":[{"id":20},{"id":10}]}`,
		"/actions/runs/20/artifacts?per_page=100": `{"artifacts":[]}`,
		"/actions/runs/10/artifacts?per_page=100": `{"artifacts":[
			{"id":1,"name":"x_1.img.xz"},{"id":2,"name":"x_1.rugixb"},{"id":3,"name":"x_1.sbom.txt"}]}`,
		"/actions/artifacts/2/zip": zipped(t, "x_1.rugixb"),
	})
	if got, err := fetch(t, g, Ref{Kind: "pr", Value: "5"}, Bundle, "x"); err != nil || got != "content of x_1.rugixb" {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestMakesRoomForAnArtifactBeforeTheDownload(t *testing.T) {
	g, _ := github(t, map[string]string{
		"/actions/runs/10/artifacts?per_page=100": `{"artifacts":[{"id":2,"name":"x_1.rugixb","size_in_bytes":600}]}`,
	})
	g.Cache = &cache.Cache{Downloads: g.Dir, Images: t.TempDir(), Max: 1000}
	old := filepath.Join(g.Dir, "o", "r", "asset-1")
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "x_0.rugixb"), make([]byte, 500), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fetch(t, g, Ref{Kind: "run", Value: "10"}, Bundle, "x"); err == nil {
		t.Fatal("the download should have failed")
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("the old download is still there")
	}
}

// meta-tedge: a comment starts the build on the target branch, and one artifact holds all files.
func TestPullRequestFoundThroughCommitStatus(t *testing.T) {
	g, _ := github(t, map[string]string{
		"/pulls/5":                                `{"head":{"sha":"abc"}}`,
		"/commits/abc/statuses?per_page=100":      `[{"target_url":"https://github.com/o/r/actions/runs/30"},{"target_url":null}]`,
		"/actions/runs?per_page=30&head_sha=abc":  `{"workflow_runs":[]}`,
		"/actions/runs/30/artifacts?per_page=100": `{"artifacts":[{"id":1,"name":"core_armv7"},{"id":2,"name":"core_armv8"}]}`,
		"/actions/artifacts/2/zip":                zipped(t, "../core.wic.bz2", "core.raucb", "core.manifest"),
	})
	if got, err := fetch(t, g, Ref{Kind: "pr", Value: "5"}, Image, "core_armv8"); err != nil || got != "content of ../core.wic.bz2" {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestBranchPrefersPushedCommits(t *testing.T) {
	artifacts := `{"artifacts":[{"id":%d,"name":"x_1.rugixb"}]}`
	g, _ := github(t, map[string]string{
		"/actions/runs?per_page=30&branch=main&event=push": `{"workflow_runs":[{"id":10}]}`,
		"/actions/runs?per_page=30&branch=main":            `{"workflow_runs":[{"id":20},{"id":10}]}`,
		"/actions/runs/10/artifacts?per_page=100":          fmt.Sprintf(artifacts, 1),
		"/actions/runs/20/artifacts?per_page=100":          fmt.Sprintf(artifacts, 2),
		"/actions/artifacts/1/zip":                         zipped(t, "pushed.rugixb"),
		"/actions/artifacts/2/zip":                         zipped(t, "pull-request.rugixb"),
	})
	if got, err := fetch(t, g, Ref{Kind: "branch", Value: "main"}, Bundle, "x"); err != nil || got != "content of pushed.rugixb" {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestExpiredBuildIsNoBuild(t *testing.T) {
	g, _ := github(t, map[string]string{
		"/actions/runs/10/artifacts?per_page=100": `{"artifacts":[{"id":1,"name":"x_1.rugixb","expired":true}]}`,
	})
	if _, err := fetch(t, g, Ref{Kind: "run", Value: "10"}, Bundle, "x"); err == nil || !strings.Contains(err.Error(), "has no build") {
		t.Errorf("err = %v", err)
	}
}

func TestRefusesAnUnsafeNameInAnArchive(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "artifact.zip")
	if err := os.WriteFile(archive, []byte(zipped(t, "dir/..x.rugixb")), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := extract(archive, t.TempDir(), Bundle, nil); err == nil || !strings.Contains(err.Error(), "unsafe name") {
		t.Errorf("err = %v", err)
	}
}
