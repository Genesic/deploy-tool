package deploy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Local is this machine's repository and Go toolchain.
type Local interface {
	Fetch() error
	Rev(ref string) (string, error)
	Status() (string, error)
	// Source returns the commit sha, for a migration.
	Source(sha string) (Source, error)
	// Build tests the tree of sha and returns what a deploy puts on the server.
	Build(sha string) ([]File, error)
}

type git struct {
	cfg *Config
	out io.Writer
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// Local git replace refs must not change what HEAD, status or a blob means.
func gitCommand(args ...string) *exec.Cmd {
	return exec.Command("git", append([]string{"--no-replace-objects"}, args...)...)
}

func (git) cmd(args ...string) (string, error) {
	out, err := gitCommand(args...).Output()
	if err != nil {
		return "", fmt.Errorf("git %s: exit %d", args[0], exitCode(err))
	}
	return strings.TrimSpace(string(out)), nil
}

// An explicit refspec, so a narrowed remote.origin.fetch cannot leave origin/<Branch> stale.
func (g git) Fetch() error {
	_, err := g.cmd("fetch", "--quiet", "origin", "+refs/heads/"+g.cfg.Branch+":"+g.cfg.originRef())
	return err
}

func (g git) Rev(ref string) (string, error) {
	return g.cmd("rev-parse", "--verify", ref+"^{commit}")
}

// Status also lists files whose changes git status hides (skip-worktree, assume-unchanged, sparse).
func (g git) Status() (string, error) {
	status, err := g.cmd("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return "", err
	}
	flags, err := g.cmd("ls-files", "-v", ":/")
	if err != nil {
		return "", err
	}
	var hidden []string
	for line := range lines(flags) {
		if !strings.HasPrefix(line, "H ") {
			hidden = append(hidden, line)
		}
	}
	return strings.TrimSpace(status + "\n" + strings.Join(hidden, "\n")), nil
}

// commitFiles reads blobs straight from the object store: unlike git archive or a
// checkout, no export-ignore, eol conversion or filter from local config applies.
func commitFiles(sha string) ([]File, error) {
	list, err := gitCommand("ls-tree", "-r", "-z", "--full-tree", sha).Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-tree: exit %d", exitCode(err))
	}
	var files []File
	var ids bytes.Buffer
	for _, entry := range strings.Split(strings.TrimSuffix(string(list), "\x00"), "\x00") {
		meta, name, ok := strings.Cut(entry, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("git ls-tree: bad entry %q", entry)
		}
		if f[1] != "blob" || (f[0] != "100644" && f[0] != "100755") {
			return nil, fmt.Errorf("%s: 不支援的 git 項目（%s %s），例如 symlink", name, f[0], f[1])
		}
		files = append(files, File{Path: name, Exec: f[0] == "100755"})
		ids.WriteString(f[2] + "\n")
	}
	cmd := gitCommand("cat-file", "--batch")
	cmd.Stdin = &ids
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git cat-file: exit %d", exitCode(err))
	}
	for i := range files {
		header, rest, ok := bytes.Cut(out, []byte("\n"))
		h := strings.Fields(string(header))
		if !ok || len(h) != 3 || h[1] != "blob" {
			return nil, fmt.Errorf("git cat-file: bad header %q", header)
		}
		n, err := strconv.Atoi(h[2])
		if err != nil || len(rest) < n+1 {
			return nil, fmt.Errorf("git cat-file: bad size %q", header)
		}
		files[i].Data, out = rest[:n], rest[n+1:]
	}
	return files, nil
}

// configOf picks the files the server reads. A path that may not be written on
// the server is an error, not skipped: the server would silently differ.
func (c *Config) configOf(files []File) ([]File, error) {
	var out []File
	for _, f := range files {
		if !c.isConfig(f.Path) {
			continue
		}
		if !c.managed(f.Path) {
			return nil, fmt.Errorf("%s 在這個 commit 裡，但它是伺服器自己的檔案或路徑有特殊字元，不能部署", f.Path)
		}
		f.Data = bytes.Clone(f.Data) // do not keep the whole commit in memory
		out = append(out, f)
	}
	return out, nil
}

func (g git) Source(sha string) (Source, error) {
	files, err := commitFiles(sha)
	build := func(dirs ...string) ([]File, error) {
		src, err := exportTemp(files)
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.RemoveAll(src) }()
		return g.compile(src, sha, dirs)
	}
	return Source{SHA: sha, Files: files, Build: build}, err
}

func exportTemp(files []File) (string, error) {
	dir, err := os.MkdirTemp("", "deploy-src-")
	if err != nil {
		return "", err
	}
	if err := export(files, dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func export(files []File, dir string) error {
	for _, f := range files {
		if !filepath.IsLocal(f.Path) {
			return fmt.Errorf("bad path %q", f.Path)
		}
		p := filepath.Join(dir, f.Path)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if f.Exec {
			mode = 0o700
		}
		if err := os.WriteFile(p, f.Data, mode); err != nil {
			return err
		}
	}
	return nil
}

// goEnv drops settings that could change the build. An empty GOFLAGS does not
// override `go env -w GOFLAGS=...`; only skipping the file does.
func goEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GOFLAGS", "GOENV", "GOWORK", "MAKEFLAGS", "MFLAGS", "GOOS", "GOARCH", "CGO_ENABLED", "GOAMD64", "GOEXPERIMENT":
			continue
		}
		env = append(env, kv)
	}
	return append(append(env, "GOENV=off", "GOWORK=off"), extra...)
}

func (g git) run(dir string, env []string, name string, args ...string) error {
	_, _ = fmt.Fprintf(g.out, "%s %s\n", name, strings.Join(args, " "))
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, env, g.out, g.out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: exit %d", strings.Join(append([]string{name}, args[:min(1, len(args))]...), " "), exitCode(err))
	}
	return nil
}

// Build works in an export of the commit, so tests and build never see the
// working tree.
func (g git) Build(sha string) ([]File, error) {
	files, err := commitFiles(sha)
	if err != nil {
		return nil, err
	}
	config, err := g.cfg.configOf(files)
	if err != nil {
		return nil, err
	}
	// Without it, a deploy would only fail after the files were replaced.
	if !slices.ContainsFunc(config, func(f File) bool { return f.Path == installUnits }) {
		return nil, fmt.Errorf("這個 commit 沒有 %s，不部署", installUnits)
	}
	src, err := exportTemp(files)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(src) }()
	if err := g.run(src, goEnv(), g.cfg.Test[0], g.cfg.Test[1:]...); err != nil {
		return nil, fmt.Errorf("測試沒過，不部署：%v", err)
	}
	built, err := g.compile(src, sha, g.cfg.Binaries)
	for i := range built {
		built[i].Path = bin(built[i].Path)
	}
	return append(config, built...), err
}

// compile builds main packages for the server and checks that each binary
// carries sha. go build names a binary after its directory and silently keeps
// one of two with the same name, so those are built apart. Upper and lower case
// count as the same: they are one file on some disks.
func (g git) compile(src, sha string, dirs []string) ([]File, error) {
	var names []string
	var batches [][]string
	for _, dir := range dirs {
		name := g.cfg.binName(dir)
		if slices.Contains(names, name) {
			return nil, fmt.Errorf("有兩個執行檔叫 %s，用 BinaryNames 取不同的名稱", name)
		}
		names = append(names, name)
		i := slices.IndexFunc(batches, func(batch []string) bool {
			return !slices.ContainsFunc(batch, func(other string) bool { return strings.EqualFold(path.Base(other), path.Base(dir)) })
		})
		if i < 0 {
			i, batches = len(batches), append(batches, nil)
		}
		batches[i] = append(batches[i], dir)
	}
	out, err := os.MkdirTemp("", "deploy-bin-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(out) }()
	built := map[string][]byte{}
	for i, batch := range batches {
		to := filepath.Join(out, strconv.Itoa(i))
		args := []string{"build", "-trimpath", "-ldflags", "-s -w -X " + stampVar + "=" + marker + sha, "-o", to + "/"}
		for _, dir := range batch {
			args = append(args, "./"+dir)
		}
		if err := g.run(src, goEnv("GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0"), "go", args...); err != nil {
			return nil, err
		}
		for _, dir := range batch {
			if built[dir], err = os.ReadFile(filepath.Join(to, path.Base(dir))); err != nil {
				return nil, err
			}
		}
	}
	var files []File
	for i, dir := range dirs {
		name, b := names[i], built[dir]
		if got, err := commitOf(string(b)); err != nil || got != sha {
			return nil, fmt.Errorf("%s 編出來的 commit 標記是 %q，不是 %s（main 要用到 %s 的 Commit）", name, got, short(sha), buildinfoPkg)
		}
		files = append(files, File{Path: name, Exec: true, Data: b})
	}
	return files, nil
}
