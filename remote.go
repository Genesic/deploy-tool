package deploy

import (
	"archive/tar"
	"bufio"
	"cmp"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type proc struct {
	Name     string // the unit, without .service
	PID      int    // 0 when it does not run
	Status   string // systemd's SubState ("running", "auto-restart", "failed", ...), or "not-found"
	Enabled  string // systemd's UnitFileState: "enabled", "disabled", ... or "" when it is not installed
	Restarts int    // automatic restarts by Restart=; a restart by hand sets it back to 0
}

// digest identifies a file's content and executable bit.
type digest struct {
	sum  string
	exec bool
}

// deployed is the content of deployedList: every file deploys have put
// on the server, with the sha256 of its content. A line is the path and its
// sums, apart by spaces. While files are being replaced, and after that was
// interrupted, a path has several sums: any of them may be on the disk. A path
// without a sum comes from an older tool.
//
// It is the only state kept on the server, and only Swap writes it: what is on
// it and not in the new commit gets deleted.
type deployed map[string][]string

// swap is one replacement of files: Put come from the upload, Delete go away.
type swap struct {
	Put, Delete []string
	Before      deployed          // deployedList until now
	After       deployed          // every file of the new commit
	Live        map[string]digest // what the checks found on the server
	Blocking    []string          // what they found in the way; all of it is in Delete
}

// paths is every path the swap touches.
func (s swap) paths() []string { return slices.Concat(s.Put, s.Delete) }

// listed is every path of the old and the new list.
func (s swap) listed() []string {
	all := maps.Clone(s.Before)
	all.add(s.After)
	return slices.Sorted(maps.Keys(all))
}

// Remote is the server. Paths are relative to Base.
type Remote interface {
	Procs() ([]proc, error)
	Exe(pid int) (path, commit string, err error)
	Commits(paths []string) (map[string]string, error) // leaves out missing files; "" is unknown
	Missing(paths []string) ([]string, error)
	EmptyKeys(files []EnvFile) ([]string, error) // "<file> <key>" for each key without a value
	Deployed() (deployed, error)
	Blocking(paths []string) ([]string, error) // what is on the server in place of these files or their directories
	Links(paths []string) ([]string, error)    // which of these files and the directories above them are links
	Read(step, script string) (string, error)
	Digests(paths []string) (map[string]digest, error) // leaves out missing files
	Ping(port int, path string) (int, error)
	NginxTest() error
	Timers() ([]timer, error) // one for each of Config.Timers, in that order

	// Lock returns errLocked while another deploy holds it. The calls below
	// change nothing once it is lost.
	Lock() (release func(), err error)
	Upload(files []File) error
	Swap(s swap) error // errChanged when the server is no longer as in s.Live and s.Blocking, or errLockLost; then nothing changed
	Restart() error
	NginxReload() error
	Accept() error // what is in place is good, and nginx runs with it: forget the previous version
	Previous() (previous, error)
	Restore(prev previous, s swap) error // errors like Swap; leaves prev for Accept
	Migrate(m *Migration, files []File) error
}

const markerGrep = "grep -aoE '" + marker + "[0-9a-f]{40}'"

var markerRe = regexp.MustCompile(marker + `([0-9a-f]{40})`)

// commitOf reads a binary or markerGrep output: one marker, none (unknown) or several (error).
func commitOf(s string) (string, error) {
	var shas []string
	for _, m := range markerRe.FindAllStringSubmatch(s, -1) {
		if !slices.Contains(shas, m[1]) {
			shas = append(shas, m[1])
		}
	}
	switch len(shas) {
	case 0:
		return "", nil
	case 1:
		return shas[0], nil
	}
	return "", fmt.Errorf("binary has %d different commit markers", len(shas))
}

// host runs shell scripts in cfg.Base. command is ssh, or a local shell in tests.
type host struct {
	cfg     *Config
	command command
	dryRun  bool
	out     io.Writer
	holder  int // the process on the server that holds the lock; 0 without one
}

// command prepares a script that reads stdin; nil is empty.
type command func(script string, stdin io.Reader) *exec.Cmd

// sshCommand shares one connection. Its socket must be where no other user can
// put one first, and the name short: macOS limits the path to 104 bytes.
func sshCommand(target string) command {
	return shellCommand("ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15",
		"-o", "ControlMaster=auto", "-o", "ControlPath=~/.ssh/deploy-%C", "-o", "ControlPersist=60", target)
}

// shellCommand runs scripts with argv, which takes one as its last argument.
// Linux limits an argument to 128 KiB and scripts grow with the number of
// files, so a script goes over stdin unless it needs that itself. The braces
// make the shell read all of it first: one that was cut off does nothing.
func shellCommand(argv ...string) command {
	return func(script string, stdin io.Reader) *exec.Cmd {
		if stdin == nil {
			script, stdin = "bash --norc", strings.NewReader("{\n"+script+"\n}\n")
		}
		cmd := exec.Command(argv[0], append(slices.Clone(argv[1:]), script)...)
		cmd.Stdin = stdin
		return cmd
	}
}

func (h host) cd() string { return "cd '" + strings.ReplaceAll(h.cfg.Base, "'", `'\''`) + "'" }

// enter is cd for the first contact with a server: it ends with noBaseExit, and
// noBase as the only output, when that fails.
func (h host) enter() string {
	return fmt.Sprintf("%s 2>/dev/null || { echo %s; exit %d; }\n", h.cd(), noBase, noBaseExit)
}

const (
	noBase     = "deploy-no-base"
	noBaseExit = 78
)

func (h host) errNoBase() error {
	return fmt.Errorf("伺服器上沒有 Base %s（或不是目錄、沒有權限進去）：第一次部署的準備見 %s", h.cfg.Base, h.cfg.Doc)
}

// Read never prints remote output, so a failing command cannot leak what it read.
func (h host) Read(step, script string) (string, error) {
	out, err := h.command(h.enter()+script, nil).Output()
	if err != nil {
		if exitCode(err) == noBaseExit && string(out) == noBase+"\n" {
			return "", h.errNoBase()
		}
		return "", stepError{step, exitCode(err)}
	}
	return string(out), nil
}

type stepError struct {
	step string
	code int
}

func (e stepError) Error() string { return fmt.Sprintf("%s: exit %d", e.step, e.code) }

// change refuses to run without the lock: its connection may have ended while
// others still work, and then someone else can hold it. It also refuses when
// binDir is a link: the directories it empties there would be someone else's.
func (h host) change(step, script string, stdin io.Reader) error {
	if h.dryRun {
		_, _ = fmt.Fprintf(h.out, "[dry-run] %s\n", step)
		return nil
	}
	if h.holder == 0 {
		return errLockLost
	}
	held := fmt.Sprintf("kill -0 %d 2>/dev/null || { echo '%v'; exit %d; }\n", h.holder, errLockLost, lockLostExit)
	linked := fmt.Sprintf("links=$(%s)\ntest -z \"$links\" || { echo '是連結：' $links; exit %d; }\n", linksScript([]string{binDir}), changedExit)
	cmd := h.command("set -eu; umask 022; "+h.cd()+"\n"+held+linked+script, stdin)
	cmd.Stdout, cmd.Stderr = h.out, h.out
	if err := cmd.Run(); err != nil {
		return stepError{step, exitCode(err)}
	}
	return nil
}

func (h host) Procs() ([]proc, error) {
	out, err := h.Read("systemctl show", "systemctl show -p Id,LoadState,UnitFileState,SubState,MainPID,NRestarts "+strings.Join(h.cfg.units(), " "))
	if err != nil {
		return nil, err
	}
	return parseProcs(out)
}

// showBlocks reads systemctl show: one block of key=value lines per unit,
// blocks apart by empty lines. systemd picks the order of the keys.
func showBlocks(out string) []map[string]string {
	blocks := []map[string]string{{}}
	for line := range strings.Lines(strings.TrimSpace(out)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		if last := blocks[len(blocks)-1]; k != "" {
			last[k] = v
		} else if len(last) > 0 {
			blocks = append(blocks, map[string]string{})
		}
	}
	return blocks
}

func parseProcs(out string) ([]proc, error) {
	var procs []proc
	for _, kv := range showBlocks(out) {
		pid, err1 := strconv.Atoi(kv["MainPID"])
		restarts, err2 := strconv.Atoi(kv["NRestarts"])
		name, ok := strings.CutSuffix(kv["Id"], ".service")
		if !ok || err1 != nil || err2 != nil || kv["SubState"] == "" {
			return nil, errors.New("systemctl show: cannot parse output")
		}
		p := proc{Name: name, PID: pid, Status: kv["SubState"], Enabled: kv["UnitFileState"], Restarts: restarts}
		if kv["LoadState"] == "not-found" {
			p.Status = "not-found"
		}
		procs = append(procs, p)
	}
	return procs, nil
}

// timer is a systemd timer and the unit it triggers. What systemd does not say is "".
type timer struct {
	Name      string // without .timer
	Load      string // LoadState: "loaded", "not-found", ...
	Enabled   string // like proc.Enabled
	Active    string // ActiveState: "active" while it waits for its next time
	Last      string // when it last triggered, in the server's words
	Triggers  string // the unit it starts, with .service
	Triggered struct {
		Load, Active, Result, Status string
		Started                      string // since the server was started
	}
}

// Timers prints one block for each timer. The keys of the unit it triggers get
// a prefix.
func (h host) Timers() ([]timer, error) {
	out, err := h.Read("systemctl show timers", fmt.Sprintf(`for t in %s; do
echo "Timer=$t"
show=$(systemctl show -p LoadState,UnitFileState,ActiveState,LastTriggerUSec,Unit "$t.timer") || exit 1
echo "$show"
unit=$(echo "$show" | sed -n 's/^Unit=//p')
if [ -n "$unit" ]; then
	show=$(systemctl show -p LoadState,ActiveState,Result,ExecMainStatus,ExecMainStartTimestamp -- "$unit") || exit 1
	echo "$show" | sed 's/^/Triggered/'
fi
echo
done`, strings.Join(h.cfg.Timers, " ")))
	if err != nil {
		return nil, err
	}
	return parseTimers(out, h.cfg.Timers)
}

func parseTimers(out string, names []string) ([]timer, error) {
	when := func(s string) string { // older versions of systemd say n/a
		if s == "n/a" {
			return ""
		}
		return s
	}
	blocks := showBlocks(out)
	if len(blocks) != len(names) {
		return nil, errors.New("systemctl show timers: cannot parse output")
	}
	var timers []timer
	for i, kv := range blocks {
		t := timer{Name: kv["Timer"], Load: kv["LoadState"], Enabled: kv["UnitFileState"], Active: kv["ActiveState"],
			Last: when(kv["LastTriggerUSec"]), Triggers: kv["Unit"]}
		u := &t.Triggered
		u.Load, u.Active, u.Result = kv["TriggeredLoadState"], kv["TriggeredActiveState"], kv["TriggeredResult"]
		u.Status, u.Started = kv["TriggeredExecMainStatus"], when(kv["TriggeredExecMainStartTimestamp"])
		if t.Name != names[i] || t.Load == "" || t.Active == "" || t.Triggers != "" && (u.Load == "" || u.Active == "") {
			return nil, errors.New("systemctl show timers: cannot parse output")
		}
		timers = append(timers, t)
	}
	return timers, nil
}

// problem is why no deploy may go on next to t; "" when it runs as it should.
func (t timer) problem() string {
	if t.Load == "not-found" {
		return "沒有安裝（not-found）"
	}
	var problems []string
	if t.Enabled != "enabled" {
		problems = append(problems, cmp.Or(t.Enabled, "不是 enabled（"+t.Load+"）"))
	}
	if t.Active != "active" {
		problems = append(problems, "沒在執行（"+t.Active+"）")
	}
	return strings.Join(problems, "、")
}

// result is how the last run of what t triggers went, and whether that is fine.
func (t timer) result() (string, bool) {
	switch u := t.Triggered; {
	case t.Triggers == "":
		return "-", true // problem says why
	case u.Load != "loaded":
		return u.Load, false
	case u.Result != "" && u.Result != "success":
		if u.Status != "" && u.Status != "0" {
			return u.Result + "（status " + u.Status + "）", false
		}
		return u.Result, false
	case u.Active != "inactive":
		return u.Active, true
	case u.Started == "": // then success is only the default
		return "開機後還沒跑過", true
	default:
		return u.Result, true
	}
}

func (h host) Exe(pid int) (string, string, error) {
	out, err := h.Read("read /proc/<pid>/exe", fmt.Sprintf("readlink /proc/%d/exe && { %s /proc/%d/exe | sort -u; true; }", pid, markerGrep, pid))
	if err != nil {
		return "", "", err
	}
	path, rest, _ := strings.Cut(out, "\n")
	commit, err := commitOf(rest)
	return strings.TrimSuffix(path, " (deleted)"), commit, err
}

func (h host) Commits(paths []string) (map[string]string, error) {
	out, err := h.Read("read commits", fmt.Sprintf(`for p in %s; do test -f "$p" && echo "$p" $(%s "$p" | sort -u); done; true`, strings.Join(paths, " "), markerGrep))
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for line := range strings.Lines(out) {
		p, markers, _ := strings.Cut(strings.TrimSpace(line), " ")
		if m[p], err = commitOf(markers); err != nil {
			return nil, fmt.Errorf("%s: %v", p, err)
		}
	}
	return m, nil
}

func (h host) Missing(paths []string) ([]string, error) {
	out, err := h.Read("look for files", fmt.Sprintf(`for p in %s; do test -f "$p" || echo "$p"; done`, strings.Join(paths, " ")))
	return strings.Fields(out), err
}

// EmptyKeys knows lines like KEY=value and export KEY=value; the last one counts.
func (h host) EmptyKeys(files []EnvFile) ([]string, error) {
	var b strings.Builder
	b.WriteString(`has() {
v=$(sed -n "s/^\(export  *\)\{0,1\}$2=//p" "$1" | tail -n 1 | sed "s/^''\([[:space:]]\)/\1/" | sed 's/^""\([[:space:]]\)/\1/; s/^[[:space:]][[:space:]]*#.*//; s/^[[:space:]]*//; s/[[:space:]]*$//')
case $v in ''|'""'|"''") echo "$1 $2";; esac
}
`)
	for _, f := range files {
		fmt.Fprintf(&b, "test -r %s || exit 1\n", f.Path)
		for _, k := range f.Keys {
			fmt.Fprintf(&b, "has %s %s\n", f.Path, k)
		}
	}
	out, err := h.Read("look for settings", b.String())
	return slices.Collect(lines(out)), err
}

func lines(out string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for line := range strings.Lines(out) {
			if !yield(strings.TrimSuffix(line, "\n")) {
				return
			}
		}
	}
}

var sumRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (h host) Deployed() (deployed, error) {
	out, err := h.Read("read "+deployedList, "cat "+deployedList)
	if err != nil {
		return nil, err
	}
	m := deployed{}
	for line := range lines(out) {
		p, rest, _ := strings.Cut(line, " ")
		if !h.cfg.managed(p) {
			return nil, fmt.Errorf("%s 裡有不能管理的路徑 %q（以前部署過、現在不要的檔，要列在 Retired）", deployedList, p)
		}
		sums := strings.Fields(rest)
		if slices.ContainsFunc(sums, func(s string) bool { return !sumRe.MatchString(s) }) {
			return nil, fmt.Errorf("%s 裡 %s 的雜湊格式不對", deployedList, p)
		}
		m.add(deployed{p: sums})
	}
	return m, nil
}

func (m deployed) add(other deployed) {
	for p, sums := range other {
		all := slices.Concat(m[p], sums)
		slices.Sort(all)
		m[p] = slices.Compact(all)
	}
}

func (h host) Links(paths []string) ([]string, error) {
	out, err := h.Read("look for links", linksScript(paths))
	return slices.Collect(lines(out)), err
}

// linksScript prints each path that is a link and each link above one, sorted.
func linksScript(paths []string) string {
	return fmt.Sprintf(`for p in %s; do
while [ "$p" != . ]; do
	if [ -L "$p" ]; then echo "$p"; fi
	case $p in (*/*) p=${p%%/*};; (*) p=.;; esac
done
done | LC_ALL=C sort -u`, strings.Join(paths, " "))
}

func (h host) Blocking(paths []string) ([]string, error) {
	out, err := h.Read("look for files in the way", blockingScript(paths))
	return slices.Collect(lines(out)), err
}

// blockingScript prints each thing in the way once, sorted.
func blockingScript(paths []string) string {
	return fmt.Sprintf(`found=$(for p in %s; do
d=$p
while case $d in (*/*) d=${d%%/*};; (*) false;; esac; do
	if [ -e "$d" ] && [ ! -d "$d" ]; then echo "$d"; fi
done
if [ -d "$p" ]; then find "$p" ! -type d || exit 1
elif [ -e "$p" ] && [ ! -f "$p" ]; then echo "$p"
fi
done) || exit 1
if [ -n "$found" ]; then echo "$found" | LC_ALL=C sort -u; fi`, strings.Join(paths, " "))
}

func (h host) Digests(paths []string) (map[string]digest, error) {
	out, err := h.Read("read checksums", fmt.Sprintf(`for p in %s; do if [ -f "$p" ]; then x=-; if [ -x "$p" ]; then x=x; fi; s=$(sha256sum <"$p") || exit 1; echo "${s%%%% *} $x $p"; fi; done`, strings.Join(paths, " ")))
	if err != nil {
		return nil, err
	}
	m := map[string]digest{}
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) != 3 || !sumRe.MatchString(f[0]) {
			return nil, errors.New("read checksums: cannot parse output")
		}
		m[f[2]] = digest{sum: f[0], exec: f[1] == "x"}
	}
	return m, nil
}

func (h host) Ping(port int, path string) (int, error) {
	out, err := h.Read("GET "+path, fmt.Sprintf("code=$(curl -s -o /dev/null -w '%%{http_code}' --max-time 5 http://127.0.0.1:%d%s) || code=0; echo $code", port, path))
	if err != nil {
		return 0, err
	}
	code, _ := strconv.Atoi(strings.TrimSpace(out))
	return code, nil
}

// NginxTest reports what nginx says: its messages name files and lines, not secrets.
func (h host) NginxTest() error {
	if out, err := h.command(h.cd()+" && {\n"+h.cfg.NginxTest+"\n} 2>&1", nil).Output(); err != nil {
		return fmt.Errorf("nginx 測試沒過（%s：exit %d）：\n%s", h.cfg.NginxTest, exitCode(err), strings.TrimSpace(string(out)))
	}
	return nil
}

func (h host) NginxReload() error {
	return h.change("nginx reload："+h.cfg.NginxReload, h.cfg.NginxReload, nil)
}

var (
	errLocked   = errors.New("另一次部署正在進行，等它結束再跑")
	errLockLost = errors.New("部署的鎖斷了，可能有別人在部署")
)

const (
	lockedExit   = 75
	lockLostExit = 77
)

// Lock keeps other deploys out until release. flock holds Base on the
// server for as long as this ssh session is open, so an
// interrupted deploy leaves no lock behind.
func (h *host) Lock() (func(), error) {
	if h.dryRun {
		return func() {}, nil
	}
	r, stdin := io.Pipe()
	// The parent of sh is flock itself.
	cmd := h.command(fmt.Sprintf(`%sexec flock -n -o -E %d . sh -c 'echo $PPID && exec cat >/dev/null'`, h.enter(), lockedExit), r)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	if pid, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && pid > 0 {
		h.holder = pid
		return func() {
			h.holder = 0
			_ = stdin.Close()
			_ = cmd.Wait()
		}, nil
	}
	_ = stdin.Close()
	switch code := exitCode(cmd.Wait()); {
	case code == lockedExit:
		return nil, errLocked
	case code == noBaseExit && line == noBase+"\n":
		return nil, h.errNoBase()
	default:
		return nil, fmt.Errorf("lock the server: exit %d", code)
	}
}

// Upload puts files in the stage directory. Nothing in use changes.
func (h host) Upload(files []File) error {
	return h.send(fmt.Sprintf("上傳 %d 個檔到 %s", len(files), stageDir), stageDir, files, "", "")
}

// send unpacks files into a fresh dir, between the scripts before and after.
func (h host) send(step, dir string, files []File, before, after string) error {
	r, w := io.Pipe()
	defer func() { _ = r.Close() }()
	go func() { w.CloseWithError(writeTar(w, files)) }()
	return h.change(step, fmt.Sprintf("%[2]s\nrm -rf %[1]s; mkdir -p %[1]s; tar -xzmpf - -C %[1]s\n%[3]s", dir, before, after), r)
}

func writeTar(w io.Writer, files []File) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	now := time.Now()
	for _, f := range files {
		hdr := &tar.Header{Name: f.Path, Mode: 0o644, Size: int64(len(f.Data)), ModTime: now}
		if f.Exec {
			hdr.Mode = 0o755
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := tw.Write(f.Data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

var errChanged = errors.New("設定檔在檢查之後又被改了")

const changedExit = 76

// Swap moves the uploaded files into place, each with one rename, so nginx or
// systemd never read half a file. The list holds old and new files and sums
// while it runs: after an interruption, the next deploy still knows them all.
func (h host) Swap(s swap) error {
	for _, p := range slices.Concat(s.Put, s.Delete, slices.Collect(maps.Keys(s.Before)), slices.Collect(maps.Keys(s.After))) {
		if !h.cfg.managed(p) {
			return fmt.Errorf("refusing remote path %q", p)
		}
	}
	var b strings.Builder

	// Uploading takes a while: look again that nobody edited a config file. This
	// is for all of them, also those that stay as they are or were not there.
	b.WriteString(h.sameScript(s.listed(), func(p string) string {
		if l, ok := s.Live[p]; ok {
			return l.sum
		}
		return "-"
	}))
	b.WriteString(againScript(blockingScript(s.paths()), s.Blocking))
	b.WriteString(stopScript("rm -rf " + stageDir))
	b.WriteString(saveScript(s.paths()))

	list := func(m deployed) {
		b.WriteString(`printf '%s\n'`)
		for _, p := range slices.Sorted(maps.Keys(m)) {
			fmt.Fprintf(&b, " '%s'", strings.Join(append([]string{p}, m[p]...), " "))
		}
		// No uploaded file has a name with a dot in front.
		fmt.Fprintf(&b, " >%[1]s/.list; mv -f %[1]s/.list %[2]s\n", stageDir, deployedList)
	}
	both := maps.Clone(s.Before)
	both.add(s.After)
	list(both)
	// Deletes first: a file may become a directory, or the other way round.
	for _, p := range s.Delete {
		b.WriteString(removeScript(p))
	}
	for _, p := range s.Put {
		b.WriteString(moveScript(stageDir+"/"+p, p))
	}
	list(s.After)
	fmt.Fprintf(&b, "rm -rf %s\n", stageDir)
	return swapError(h.change("換檔", b.String(), nil))
}

func swapError(err error) error {
	if se := (stepError{}); errors.As(err, &se) {
		switch se.code {
		case changedExit:
			return errChanged
		case lockLostExit:
			return errLockLost
		}
	}
	return err
}

// sameScript collects in $changed the config files whose sum is not want ("-"
// for none), and every link.
func (h host) sameScript(paths []string, want func(p string) string) string {
	var b strings.Builder
	b.WriteString("changed=\n")
	b.WriteString(`same() { s=-; if test -f "$1"; then s=$(sha256sum <"$1"); s=${s%% *}; fi; test "$s" = "$2" || changed="$changed $1"; }` + "\n")
	for _, p := range paths {
		if !h.cfg.isBin(p) {
			fmt.Fprintf(&b, "same %s %s\n", p, want(p))
		}
	}
	b.WriteString(againScript(linksScript(append(slices.Clone(paths), deployedList)), nil))
	return b.String()
}

// againScript adds to $changed when script no longer prints found.
func againScript(script string, found []string) string {
	return fmt.Sprintf("now=$(\n%s\n)\ntest \"$now\" = '%s' || changed=\"$changed \"$(echo \"$now\" | tr '\\n' ' ')\n", script, strings.Join(found, "\n"))
}

// stopScript cleans up and ends when something is in $changed.
func stopScript(cleanUp string) string {
	return fmt.Sprintf(`if test -n "$changed"; then echo "剛被改過：$changed"; %s; exit %d; fi`+"\n", cleanUp, changedExit)
}

// previous is what prevDir holds: how the files that deploys replaced since the
// last good version were in it. Swap adds a path only the first time, so after
// interrupted deploys it is still the version that passed the checks, never a
// mix. It also tells whether nginx may run with other files than those in place.
// Only Accept takes it away: once a deploy passes the checks, or once the files
// are back and nginx has read them.
type previous struct {
	Files  []string // kept in prevDir/files
	Absent []string // not there in that version
}

// saveScript copies what is at paths to prevDir, before anything is replaced.
func saveScript(paths []string) string {
	return fmt.Sprintf(`prev=%s
mkdir -p $prev/files; touch $prev/absent
if ! test -f $prev/list; then cp -p %s $prev/.tmp; mv -f $prev/.tmp $prev/list; fi
for p in %s; do
if test -f "$prev/files/$p" || grep -qxF -e "$p" $prev/absent; then continue; fi
if test -f "$p"; then
	case $p in (*/*) mkdir -p "$prev/files/${p%%/*}";; esac
	cp -p "$p" $prev/.tmp; mv -f $prev/.tmp "$prev/files/$p"
else echo "$p" >>$prev/absent
fi
done
`, prevDir, deployedList, strings.Join(paths, " "))
}

// dropPrevious takes prevDir away with one rename: a part of it must not pass for a version.
const dropPrevious = "rm -rf " + stageDir + "; mv " + prevDir + " " + stageDir + "; rm -rf " + stageDir + "\n"

// Accept makes the version that is in place the last good one.
func (h host) Accept() error { return h.change("清掉前一版", dropPrevious, nil) }

func (h host) Previous() (previous, error) {
	out, err := h.Read("read "+prevDir, "cd "+prevDir+" && sed 's/^/- /' absent && cd files && find . -type f | sed 's#^[.]/#+ #'")
	var prev previous
	for line := range lines(out) {
		if p, ok := strings.CutPrefix(line, "+ "); ok {
			prev.Files = append(prev.Files, p)
		} else {
			prev.Absent = append(prev.Absent, strings.TrimPrefix(line, "- "))
		}
	}
	slices.Sort(prev.Files)
	return prev, err
}

// Restore puts prev back in place of what s brought. Like Swap, it changes
// nothing when somebody edited one of the files meanwhile, replaces each file
// with one rename, and keeps both versions in the list until it is done. prevDir
// stays, now equal to what is in place.
func (h host) Restore(prev previous, s swap) error {
	paths := slices.Concat(prev.Files, prev.Absent)
	for _, p := range paths {
		if !h.cfg.managed(p) {
			return fmt.Errorf("refusing remote path %q", p)
		}
	}
	var b strings.Builder
	b.WriteString(h.sameScript(paths, func(p string) string {
		if sums := s.After[p]; sums != nil {
			return sums[0]
		}
		return "-"
	}))
	b.WriteString(stopScript(":"))
	fmt.Fprintf(&b, "cat %[1]s %[2]s/list >%[2]s/.tmp; mv -f %[2]s/.tmp %[1]s\n", deployedList, prevDir)
	for _, p := range prev.Absent {
		b.WriteString(removeScript(p))
	}
	for _, p := range prev.Files {
		fmt.Fprintf(&b, "cp -p %[1]s/files/%[2]s %[1]s/.tmp\n", prevDir, p)
		b.WriteString(moveScript(prevDir+"/.tmp", p))
	}
	fmt.Fprintf(&b, "cp -p %[2]s/list %[2]s/.tmp; mv -f %[2]s/.tmp %[1]s\n", deployedList, prevDir)
	return swapError(h.change("換回前一版", b.String(), nil))
}

func removeScript(p string) string {
	script := fmt.Sprintf("rm -f %s\n", p)
	if dir := path.Dir(p); dir != "." {
		script += fmt.Sprintf("rmdir -p %s 2>/dev/null || true\n", dir)
	}
	return script
}

// moveScript puts the file from at p. An interrupted swap may have left empty
// directories there.
func moveScript(from, p string) string {
	return fmt.Sprintf("if test -d %[1]s; then find %[1]s -type d -empty -delete; fi\nmkdir -p %[2]s\ntest ! -d %[1]s; mv -f %[3]s %[1]s\n", p, path.Dir(p), from)
}

// Migrate runs m.Script with files in a directory that is gone afterwards,
// whether it worked or not. Only a killed shell can leave it behind; the next
// run clears it.
func (h host) Migrate(m *Migration, files []File) error {
	return h.send("套用 migrations（在暫存目錄 "+migrateDir+"，結束就刪）", migrateDir, files,
		fmt.Sprintf("trap 'rm -rf %s' EXIT; trap 'exit 1' HUP INT TERM", migrateDir),
		"dir="+migrateDir+"\n(\n"+m.Script+"\n)") // in a subshell: a cd in Script must not mislead the trap
}

// Restart installs the units of this commit (installUnits starts nothing), then
// restarts the services. Whether they start at boot is a person's decision.
func (h host) Restart() error {
	units := h.cfg.units()
	return h.change("裝 systemd unit，重啟 "+strings.Join(units, "、"),
		fmt.Sprintf("sudo -n bash %s\nsudo -n systemctl restart %s", installUnits, strings.Join(units, " ")), nil)
}
