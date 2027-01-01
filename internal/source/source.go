// Package source finds and downloads images and update bundles from GitHub releases and builds.
package source

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/thin-edge/tedge-testbench/internal/cache"
)

// Kind is what to look for.
type Kind struct {
	name     string
	suffixes []string
}

var (
	// Image is an SD card image.
	Image = Kind{"image", []string{".wic.bz2", ".sdimg.bz2", ".img.xz", ".img.gz", ".img.bz2"}}
	// Bundle is an update bundle.
	Bundle = Kind{"bundle", []string{".raucb", ".mender", ".rugixb"}}
)

func (k Kind) matches(name string) bool {
	for _, s := range k.suffixes {
		if strings.HasSuffix(name, s) {
			return true
		}
	}
	return false
}

// Ref names a release or a build of a repository.
type Ref struct {
	Repo  string // owner/name
	Kind  string // release, pr, branch or run
	Value string // tag, number, name or id. Empty means the latest release.
}

var refPattern = regexp.MustCompile(`^([\w.-]+/[\w.-]+)@(release|pr|branch|run)(?::(.+))?$`)

// ParseRef reads OWNER/REPO@release[:TAG], @pr:NUMBER, @branch:NAME or @run:ID. ok is false if the
// text has another form and is meant as a file name.
func ParseRef(text string) (ref Ref, ok bool, err error) {
	m := refPattern.FindStringSubmatch(text)
	if m == nil {
		return Ref{}, false, nil
	}
	ref = Ref{Repo: m[1], Kind: m[2], Value: m[3]}
	if ref.Kind != "release" && ref.Value == "" {
		return Ref{}, true, fmt.Errorf("%q needs a value after %q", text, ref.Kind+":")
	}
	if ref.Kind == "pr" || ref.Kind == "run" {
		if _, err := strconv.ParseUint(ref.Value, 10, 64); err != nil {
			return Ref{}, true, fmt.Errorf("%q needs a number after %q", text, ref.Kind+":")
		}
	}
	return ref, true, nil
}

// GitHub downloads files. Release files of public repositories need no token, build artifacts do.
type GitHub struct {
	API   string
	Token string
	// Dir keeps the downloads, so that the same file is fetched only once.
	Dir string
	// Cache makes room before a download.
	Cache *cache.Cache
}

// NewGitHub takes the token from GH_TOKEN, GITHUB_TOKEN or the gh program.
func NewGitHub(dir string) *GitHub {
	g := &GitHub{API: "https://api.github.com", Dir: dir}
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if g.Token = os.Getenv(name); g.Token != "" {
			return g
		}
	}
	// Without gh or a login, public releases still work.
	if out, err := exec.Command("gh", "auth", "token").Output(); err == nil {
		g.Token = strings.TrimSpace(string(out))
	}
	return g
}

// Fetch returns the local path of the image or bundle of a variant. The variant is the part of the
// file or artifact name in front of the version, for example "tedge-raspios-arm64-tryboot".
func (g *GitHub) Fetch(ctx context.Context, ref Ref, kind Kind, variant string) (string, error) {
	if variant == "" {
		return "", errors.New("--variant is needed to choose a file from GitHub")
	}
	if ref.Kind == "release" {
		return g.fromRelease(ctx, ref, kind, variant)
	}
	runs, err := g.runs(ctx, ref)
	if err != nil {
		return "", err
	}
	for _, run := range runs {
		path, err := g.fromRun(ctx, ref.Repo, run, kind, variant)
		if err != nil || path != "" {
			return path, err
		}
	}
	hint := ""
	if ref.Kind == "pr" {
		hint = ". Only builds of its newest commit count; meta-tedge builds a pull request after a /test comment"
	}
	return "", fmt.Errorf("%s has no build of %s %s with a %s for %q%s", ref.Repo, ref.Kind, ref.Value, kind.name, variant, hint)
}

type asset struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// belongsTo tells "x-tryboot_1.0" from "x-tryboot-pi4_1.0".
func (a asset) belongsTo(variant string) bool {
	return a.Name == variant || strings.HasPrefix(a.Name, variant+"_")
}

func (g *GitHub) fromRelease(ctx context.Context, ref Ref, kind Kind, variant string) (string, error) {
	path := "/repos/" + ref.Repo + "/releases/latest"
	if ref.Value != "" {
		path = "/repos/" + ref.Repo + "/releases/tags/" + url.PathEscape(ref.Value)
	}
	var release struct {
		Tag    string  `json:"tag_name"`
		Assets []asset `json:"assets"`
	}
	if err := g.getJSON(ctx, path, &release); err != nil {
		return "", err
	}
	var found, all []asset
	for _, a := range release.Assets {
		if kind.matches(a.Name) {
			all = append(all, a)
			if a.belongsTo(variant) {
				found = append(found, a)
			}
		}
	}
	a, err := single(found, all, fmt.Sprintf("%s for %q in release %s of %s", kind.name, variant, release.Tag, ref.Repo))
	if err != nil {
		return "", err
	}
	dest := filepath.Join(g.Dir, ref.Repo, fmt.Sprintf("asset-%d", a.ID), filepath.Base(a.Name))
	if err := g.Cache.UseDownload(filepath.Dir(dest)); err != nil {
		return "", err
	}
	if info, err := os.Stat(dest); err == nil && info.Size() == a.Size {
		return dest, nil
	}
	g.Cache.MakeRoom(a.Size)
	log.Printf("github: downloading %s (%d MiB)", a.Name, a.Size>>20)
	return dest, g.download(ctx, fmt.Sprintf("/repos/%s/releases/assets/%d", ref.Repo, a.ID), "application/octet-stream", dest)
}

// single returns the only match, or an error that lists what there is to choose from.
func single(found, all []asset, what string) (asset, error) {
	if len(found) == 1 {
		return found[0], nil
	}
	list := all
	problem := "no "
	if len(found) > 1 {
		list, problem = found, "more than one "
	}
	names := make([]string, len(list))
	for i, a := range list {
		names[i] = a.Name
	}
	return asset{}, fmt.Errorf("%s%s, available: %s", problem, what, strings.Join(names, ", "))
}

var runURL = regexp.MustCompile(`/actions/runs/(\d+)`)

// runs lists the workflow runs of a ref, the best match first.
func (g *GitHub) runs(ctx context.Context, ref Ref) ([]int64, error) {
	repo := "/repos/" + ref.Repo
	var queries []string
	var ids []int64
	switch ref.Kind {
	case "run":
		id, err := strconv.ParseInt(ref.Value, 10, 64)
		return []int64{id}, err
	case "branch":
		// Pull request builds that meta-tedge starts with /test also run on the target branch. Builds
		// of what was pushed to the branch come first, so that those are not mistaken for it.
		branch := "branch=" + url.QueryEscape(ref.Value)
		queries = []string{branch + "&event=push", branch}
	case "pr":
		var pr struct {
			Head struct {
				SHA string `json:"sha"`
			} `json:"head"`
		}
		if err := g.getJSON(ctx, repo+"/pulls/"+ref.Value, &pr); err != nil {
			return nil, err
		}
		queries = []string{"head_sha=" + pr.Head.SHA}
		// The /test command of meta-tedge starts the build on the target branch. Only the commit
		// status, which links to the run, connects that build with the pull request.
		var statuses []struct {
			TargetURL string `json:"target_url"`
		}
		if err := g.getJSON(ctx, repo+"/commits/"+pr.Head.SHA+"/statuses?per_page=100", &statuses); err != nil {
			return nil, err
		}
		for _, s := range statuses {
			// A status may link anywhere, but the id is only ever looked up in this repository.
			if m := runURL.FindStringSubmatch(s.TargetURL); m != nil {
				id, err := strconv.ParseInt(m[1], 10, 64)
				if err == nil {
					ids = append(ids, id)
				}
			}
		}
	}
	for _, query := range queries {
		var list struct {
			Runs []struct {
				ID int64 `json:"id"`
			} `json:"workflow_runs"`
		}
		if err := g.getJSON(ctx, repo+"/actions/runs?per_page=30&"+query, &list); err != nil {
			return nil, err
		}
		for _, r := range list.Runs {
			ids = append(ids, r.ID)
		}
	}
	return ids, nil
}

// fromRun returns an empty path if the run has nothing for the variant.
func (g *GitHub) fromRun(ctx context.Context, repo string, run int64, kind Kind, variant string) (string, error) {
	var list struct {
		Artifacts []struct {
			asset
			// Artifacts name their size differently from release files.
			Size    int64 `json:"size_in_bytes"`
			Expired bool  `json:"expired"`
		} `json:"artifacts"`
	}
	if err := g.getJSON(ctx, fmt.Sprintf("/repos/%s/actions/runs/%d/artifacts?per_page=100", repo, run), &list); err != nil {
		return "", err
	}
	var exact, mixed []asset
	for _, a := range list.Artifacts {
		a.asset.Size = a.Size
		switch {
		case a.Expired || !a.belongsTo(variant):
		case kind.matches(a.Name):
			exact = append(exact, a.asset)
		case a.Name == variant:
			// meta-tedge puts image and bundle into one artifact.
			mixed = append(mixed, a.asset)
		}
	}
	found := append(exact, mixed...)
	if len(found) == 0 {
		return "", nil
	}
	a, err := single(found, nil, fmt.Sprintf("%s artifact for %q in run %d of %s", kind.name, variant, run, repo))
	if err != nil {
		return "", err
	}

	dir := filepath.Join(g.Dir, repo, fmt.Sprintf("artifact-%d", a.ID))
	if err := g.Cache.UseDownload(dir); err != nil {
		return "", err
	}
	archive := filepath.Join(dir, "artifact.zip")
	if _, err := os.Stat(archive); err != nil {
		g.Cache.MakeRoom(a.Size)
		log.Printf("github: downloading %s from run %d", a.Name, run)
		if err := g.download(ctx, fmt.Sprintf("/repos/%s/actions/artifacts/%d/zip", repo, a.ID), jsonType, archive); err != nil {
			return "", err
		}
	}
	return extract(archive, dir, kind, g.Cache)
}

// extract unpacks the only file of the kind. The name inside the archive decides nothing but the
// last part of the path, so an archive can't write outside of dir.
func extract(archive, dir string, kind Kind, c *cache.Cache) (string, error) {
	z, err := zip.OpenReader(archive)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", archive, err)
	}
	defer z.Close()
	var found *zip.File
	for _, f := range z.File {
		if !kind.matches(f.Name) {
			continue
		}
		if found != nil {
			return "", fmt.Errorf("%s has more than one %s: %s and %s", archive, kind.name, found.Name, f.Name)
		}
		found = f
	}
	if found == nil {
		return "", fmt.Errorf("%s has no %s", archive, kind.name)
	}
	name := filepath.Base(filepath.FromSlash(found.Name))
	if strings.Contains(name, "..") {
		return "", fmt.Errorf("%s has a file with the unsafe name %q", archive, found.Name)
	}
	dest := filepath.Join(dir, name)
	if info, err := os.Stat(dest); err == nil && uint64(info.Size()) == found.UncompressedSize64 {
		return dest, nil
	}
	c.MakeRoom(int64(found.UncompressedSize64))
	src, err := found.Open()
	if err != nil {
		return "", err
	}
	defer src.Close()
	return dest, save(dest, src)
}

const jsonType = "application/vnd.github+json"

func (g *GitHub) getJSON(ctx context.Context, path string, into any) error {
	body, err := g.get(ctx, path, jsonType)
	if err != nil {
		return err
	}
	defer body.Close()
	if err := json.NewDecoder(body).Decode(into); err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	return nil
}

func (g *GitHub) download(ctx context.Context, path, accept, dest string) error {
	body, err := g.get(ctx, path, accept)
	if err != nil {
		return err
	}
	defer body.Close()
	return save(dest, body)
}

// save gives the file its name only when it is complete.
func save(dest string, src io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	file, err := os.Create(dest + ".part")
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, src); err != nil {
		file.Close()
		return fmt.Errorf("save %s: %w", dest, err)
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(dest+".part", dest)
}

// get relies on net/http to drop the token when GitHub redirects to its storage.
func (g *GitHub) get(ctx context.Context, path, accept string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.API+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 300)) // only decorates the error
		hint := ""
		if g.Token == "" {
			hint = " (no GitHub token found, set GH_TOKEN or run \"gh auth login\")"
		}
		return nil, fmt.Errorf("GET %s: %s%s: %s", path, resp.Status, hint, strings.TrimSpace(string(detail)))
	}
	return resp.Body, nil
}
