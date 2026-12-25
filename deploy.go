package deploy

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

type deployer struct {
	cfg    *Config
	local  Local
	remote Remote
	out    io.Writer
	dryRun bool
	sleep  func(time.Duration)
}

func (d *deployer) logf(format string, a ...any) {
	_, _ = fmt.Fprintf(d.out, format+"\n", a...)
}

func short(sha string) string {
	switch {
	case sha == "":
		return "unknown"
	case len(sha) > 12:
		return sha[:12]
	}
	return sha
}

// origin asks the remote repository for the newest commit of the branch.
func (d *deployer) origin() (string, error) {
	if err := d.local.Fetch(); err != nil {
		return "", err
	}
	return d.local.Rev(d.cfg.originRef())
}

// checkLocal returns the commit to deploy: HEAD, which must be origin/<Branch>.
func (d *deployer) checkLocal() (string, error) {
	origin, err := d.origin()
	if err != nil {
		return "", err
	}
	head, err := d.local.Rev("HEAD")
	if err != nil {
		return "", err
	}
	if head != origin {
		return "", fmt.Errorf("HEAD %s ≠ origin/%s %s：先 push 或 pull，讓兩者一致", short(head), d.cfg.Branch, short(origin))
	}
	status, err := d.local.Status()
	if err != nil {
		return "", err
	}
	if status != "" {
		return "", fmt.Errorf("工作樹不乾淨（含 untracked、skip-worktree／assume-unchanged／sparse）：\n%s", status)
	}
	return head, nil
}

// Deploy puts the last good version back when a check fails after the files
// were replaced. An interrupted swap is left for the next deploy to finish.
func (d *deployer) Deploy() error {
	sha, err := d.checkLocal()
	if err != nil {
		return err
	}
	files, err := d.local.Build(sha)
	if err != nil {
		return err
	}
	release, err := d.lock(sha)
	if err != nil {
		return err
	}
	defer release()

	d.logf("檢查伺服器（唯讀）")
	s, err := d.plan(files)
	if err != nil {
		return err
	}
	if err := d.nginxTest(); err != nil {
		// A bad file from an earlier deploy stays on the server: let its repair through.
		if !d.cfg.touchesNginx(s.paths()) {
			return fmt.Errorf("換檔前 %v\n這一版沒有改 %s，修不好它。伺服器沒有任何改動", err, d.cfg.NginxDir)
		}
		d.logf("換檔前 %v\n這一版有改 %s，繼續部署，換檔後再檢查一次", err, d.cfg.NginxDir)
	}

	d.logf("換檔：更新 %d 個、刪除 %d 個", len(s.Put), len(s.Delete))
	names := d.cfg.units()
	if d.dryRun {
		for _, p := range s.Delete {
			d.logf("[dry-run] 刪除 %s", p)
		}
		for _, p := range s.Put {
			d.logf("[dry-run] 換成新版 %s", p)
		}
		d.remind(s.paths())
		if d.cfg.BeforeSwap != nil {
			d.logf("[dry-run] 換檔前會執行專案的 BeforeSwap")
		}
		d.logf("[dry-run] 裝 systemd unit，重啟 %s，然後檢查", strings.Join(names, "、"))
		if d.cfg.NginxReload != "" {
			d.logf("[dry-run] 上次成功的部署之後 %s 有變動，就執行 %s", d.cfg.NginxDir, d.cfg.NginxReload)
		}
		if d.cfg.AfterRestart != nil {
			d.logf("[dry-run] 服務檢查通過後會執行專案的 AfterRestart")
		}
		return nil
	}

	if d.cfg.BeforeSwap != nil {
		d.logf("執行專案的 BeforeSwap")
		src, err := d.local.Source(sha)
		if err == nil {
			err = d.cfg.BeforeSwap(src, d.remote)
		}
		if err != nil {
			return fmt.Errorf("BeforeSwap 失敗：%v\n換檔前停下，伺服器沒有任何改動", err)
		}
	}
	changed := slices.DeleteFunc(slices.Clone(files), func(f File) bool { return !slices.Contains(s.Put, f.Path) })
	if err := d.remote.Upload(changed); err != nil {
		return fmt.Errorf("%v（還沒換檔，線上不受影響）", err)
	}
	// Before the swap: after an interrupted one, the rerun no longer sees what changed.
	d.remind(s.paths())
	if err := d.remote.Swap(s); errors.Is(err, errChanged) || errors.Is(err, errLockLost) {
		return fmt.Errorf("%v，換檔前停下，沒有任何改動：重跑會重新檢查", err)
	} else if err != nil {
		return d.failed(fmt.Errorf("%v（可能只換了一部分，服務還沒重啟；直接重跑會接著做完）", err))
	}
	d.logf("裝 systemd unit、重啟 %s", strings.Join(names, "、"))
	if err := d.activate(sha); err != nil {
		return d.rollback(s, err)
	}
	if err := d.remote.Accept(); err != nil {
		return fmt.Errorf("新版 %s 正常，但清不掉 %s：%v\n請重跑一次，否則下次部署失敗時會換回更早的版本", short(sha), prevDir, err)
	}
	d.logf("✅ 正在跑 %s", short(sha))
	return nil
}

// activate starts the files that Swap put in place and checks them.
func (d *deployer) activate(sha string) error {
	if err := d.nginxTest(); err != nil {
		return err
	}
	if err := d.remote.Restart(); err != nil {
		return err
	}
	want := map[string]string{}
	for _, svc := range d.cfg.Services {
		want[svc.Bin] = sha
	}
	if err := d.probe(d.cfg.Services, want); err != nil {
		return err
	}
	if d.cfg.NginxReload != "" {
		prev, err := d.remote.Previous()
		if err != nil {
			return err
		}
		if err := d.reloadNginx(prev); err != nil {
			return err
		}
	}
	if d.cfg.AfterRestart != nil {
		d.logf("執行專案的 AfterRestart")
		if err := d.cfg.AfterRestart(sha, d.remote); err != nil {
			return fmt.Errorf("AfterRestart 失敗：%v", err)
		}
	}
	return nil
}

// needsReload: an nginx file was touched since the last good version. That can
// have been an interrupted deploy, whether it got to the reload or not.
func (d *deployer) needsReload(prev previous) bool {
	return d.cfg.NginxReload != "" && d.cfg.touchesNginx(slices.Concat(prev.Files, prev.Absent))
}

// reloadNginx tests again right before: a while has passed since the last time.
func (d *deployer) reloadNginx(prev previous) error {
	if !d.needsReload(prev) {
		return nil
	}
	if err := d.remote.NginxTest(); err != nil {
		return err
	}
	d.logf("nginx reload")
	return d.remote.NginxReload()
}

// rollback puts the last good version back after cause. s is the swap that
// brought the new one. It always returns an error: the deploy did fail.
func (d *deployer) rollback(s swap, cause error) error {
	prev, err := d.remote.Previous()
	if err != nil {
		return d.failed(fmt.Errorf("%v\n讀不到前一版：%v", cause, err))
	}
	had := func(p string) bool {
		_, live := s.Live[p]
		return slices.Contains(prev.Files, p) || live && !slices.Contains(prev.Absent, p)
	}
	// A service that this deploy brings has nothing to go back to.
	services := slices.DeleteFunc(slices.Clone(d.cfg.Services), func(svc Service) bool { return !had(bin(svc.Bin)) })
	switch {
	case len(prev.Files)+len(prev.Absent) == 0:
		return d.failed(fmt.Errorf("%v\n這次沒有換任何檔案，沒有前一版可以換回", cause))
	case len(services) == 0 || !had(installUnits):
		if d.needsReload(prev) {
			cause = fmt.Errorf("%v\nnginx 可能還沒載入 %s 的新檔案，下次部署會 reload", cause, d.cfg.NginxDir)
		}
		return d.failed(fmt.Errorf("%v\n伺服器上沒有完整的前一版可以換回", cause))
	}

	d.logf("❌ %v\n換回前一版。失敗時的狀態：", cause)
	if _, err := d.table(); err != nil {
		d.logf("有些狀態查不到：%v", err)
	}
	if err := d.remote.Restore(prev, s); err != nil {
		return d.failed(fmt.Errorf("%v\n換回前一版時停下：%v", cause, err))
	}
	d.logf("檔案已換回，前面 👉 的提醒不用做；已經做了的要再做一次")

	var paths []string
	for _, svc := range services {
		paths = append(paths, bin(svc.Bin))
	}
	nginxErr := d.nginxTest()
	restartErr := d.remote.Restart()
	if nginxErr == nil {
		nginxErr = d.reloadNginx(prev)
	}
	errs := []error{nginxErr, restartErr}
	// Without the reload that is due, prevDir stays: the next deploy makes up for it.
	if nginxErr == nil || !d.needsReload(prev) {
		errs = append(errs, d.remote.Accept())
	}
	commits, err := d.remote.Commits(paths)
	if errs = append(errs, err); err == nil {
		want := map[string]string{}
		for _, svc := range services {
			want[svc.Bin] = commits[bin(svc.Bin)]
		}
		errs = append(errs, d.probe(services, want))
	}
	_, tableErr := d.table()
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%v\n檔案已換回前一版，但它也有問題，要由人處理：\n%v\n見 %s", cause, err, d.cfg.Doc)
	}
	if tableErr != nil {
		d.logf("有些狀態查不到：%v", tableErr)
	}
	checked := ""
	if d.cfg.AfterRestart != nil {
		checked = "（只做了服務檢查，沒有對它執行 AfterRestart）"
	}
	return fmt.Errorf("%v\n部署失敗，已換回前一版，服務正常"+checked+"。資料庫不會跟著還原。修好後 push 再部署，見 %s", cause, d.cfg.Doc)
}

// lock keeps other deploys out, then looks at the branch again: building
// takes minutes, and someone may have deployed a newer one meanwhile.
func (d *deployer) lock(sha string) (func(), error) {
	release, err := d.remote.Lock()
	if err != nil {
		return nil, err
	}
	origin, err := d.origin()
	if err == nil && origin != sha {
		err = fmt.Errorf("origin/%s 已經前進到 %s，不部署 %s：先 pull 再重跑", d.cfg.Branch, short(origin), short(sha))
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// nginxTest does nothing for a project without nginx files.
func (d *deployer) nginxTest() error {
	if d.cfg.NginxDir == "" {
		return nil
	}
	return d.remote.NginxTest()
}

// Migrate runs the project's migration of origin/<Branch>. It touches nothing a
// deploy manages, so it can run before the deploy that needs the new schema.
func (d *deployer) Migrate(args []string) error {
	m := d.cfg.Migration
	sha, err := d.checkLocal()
	if err != nil {
		return err
	}
	src, err := d.local.Source(sha)
	if err != nil {
		return err
	}
	files, err := m.Files(src, args)
	if err != nil {
		return err
	}
	for _, f := range files {
		if !cleanPath(f.Path) {
			return fmt.Errorf("migration 的檔案路徑 %q 有特殊字元", f.Path)
		}
	}
	release, err := d.lock(sha)
	if err != nil {
		return err
	}
	defer release()
	if err := d.checkEnv(m.envFiles()); err != nil {
		return err
	}
	if err := d.remote.Migrate(m, files); err != nil {
		return err
	}
	if !d.dryRun {
		d.logf("✅ 已套用 %s 的 migrations", short(sha))
	}
	return nil
}

func (d *deployer) failed(cause error) error {
	d.logf("部署後的狀態：")
	if _, err := d.table(); err != nil {
		d.logf("有些狀態查不到：%v", err)
	}
	return fmt.Errorf("%v\n伺服器維持現狀，沒有換回舊版。修好後 push 再部署，見 %s", cause, d.cfg.Doc)
}

// checkEnv makes sure the server has its settings. It names files and keys, never values.
func (d *deployer) checkEnv(files []EnvFile) error {
	var paths []string
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	if err := d.checkExist(paths); err != nil {
		return err
	}
	empty, err := d.remote.EmptyKeys(files)
	if err != nil {
		return err
	}
	if len(empty) > 0 {
		return fmt.Errorf("伺服器的設定缺少（或沒有值）：\n  %s\n見 %s", strings.Join(empty, "\n  "), d.cfg.Doc)
	}
	return nil
}

func (d *deployer) checkExist(paths []string) error {
	missing, err := d.remote.Missing(paths)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("伺服器缺少 %s：第一次部署的準備見 %s", strings.Join(missing, "、"), d.cfg.Doc)
	}
	return nil
}

// checkEnabled refuses to deploy next to a service that systemd does not start
// at boot, or a timer that does not run: a person enables them, once.
func (d *deployer) checkEnabled() error {
	procs, err := d.remote.Procs()
	if err != nil {
		return err
	}
	var bad []string
	for _, unit := range d.cfg.units() {
		if p := findProc(procs, unit); p.Enabled != "enabled" {
			state := p.Enabled
			if state == "" {
				state = "沒有安裝（" + p.Status + "）"
			}
			bad = append(bad, unit+"："+state)
		}
	}
	var errs []error
	if len(bad) > 0 {
		errs = append(errs, fmt.Errorf("有 systemd unit 不是 enabled，不部署：\n  %s\n部署工具不改啟用狀態，要由人在伺服器上 systemctl enable，見 %s", strings.Join(bad, "\n  "), d.cfg.Doc))
	}
	timers, err := d.timers()
	errs = append(errs, err)
	bad = nil
	for _, t := range timers {
		if problem := t.problem(); problem != "" {
			bad = append(bad, t.Name+".timer："+problem)
		}
	}
	if len(bad) > 0 {
		errs = append(errs, fmt.Errorf("有 systemd timer 沒有啟用或沒在執行，不部署：\n  %s\n部署工具不改啟用狀態，要由人在伺服器上 systemctl enable --now，見 %s", strings.Join(bad, "\n  "), d.cfg.Doc))
	}
	return errors.Join(errs...)
}

// timers does not contact the server for a project without any.
func (d *deployer) timers() ([]timer, error) {
	if len(d.cfg.Timers) == 0 {
		return nil, nil
	}
	return d.remote.Timers()
}

// plan compares the commit with the server and makes sure it can be deployed.
// It only reads.
func (d *deployer) plan(files []File) (swap, error) {
	if err := d.checkExist([]string{deployedList}); err != nil {
		return swap{}, err
	}
	if err := d.checkEnv(d.cfg.EnvFiles); err != nil {
		return swap{}, err
	}
	if err := d.checkEnabled(); err != nil {
		return swap{}, err
	}
	if d.cfg.Check != nil {
		if err := d.cfg.Check(d.remote); err != nil {
			return swap{}, err
		}
	}
	s := swap{After: deployed{}}
	var err error
	if s.Before, err = d.remote.Deployed(); err != nil {
		return swap{}, err
	}
	for _, f := range files {
		sum := sha256.Sum256(f.Data)
		s.After[f.Path] = []string{hex.EncodeToString(sum[:])}
	}
	paths := s.listed()
	if s.Live, err = d.remote.Digests(paths); err != nil {
		return swap{}, err
	}
	for _, f := range files {
		if s.Live[f.Path] != (digest{s.After[f.Path][0], f.Exec}) {
			s.Put = append(s.Put, f.Path)
		}
	}
	slices.Sort(s.Put)
	for _, p := range paths {
		if _, exists := s.Live[p]; exists && s.After[p] == nil {
			s.Delete = append(s.Delete, p)
		}
	}
	if s.Blocking, err = d.remote.Blocking(s.paths()); err != nil {
		return swap{}, err
	}
	return s, d.checkUntouched(s)
}

// checkUntouched stops before a deploy would lose something a person or a
// program changed on the server. A config file is untouched when its content is
// what a deploy put there, or already what this one brings. Binaries carry
// their commit and are always replaced.
func (d *deployer) checkUntouched(s swap) error {
	var changed, unknown []string
	for _, p := range s.paths() {
		l, exists := s.Live[p]
		switch {
		case !exists || d.cfg.isBin(p) || slices.Contains(s.Before[p], l.sum) || slices.Contains(s.After[p], l.sum):
		case len(s.Before[p]) > 0:
			changed = append(changed, p)
		default:
			unknown = append(unknown, p)
		}
	}
	blocking := slices.DeleteFunc(slices.Clone(s.Blocking), func(p string) bool { return slices.Contains(s.Delete, p) })

	// Behind a link is another file: one that a deploy must not touch, or one it
	// has under another name. So there are none, for any path and any reason.
	links, err := d.remote.Links(append(s.listed(), deployedList))
	if err != nil {
		return err
	}

	var msg strings.Builder
	list := func(title string, paths []string) {
		if len(paths) > 0 {
			fmt.Fprintf(&msg, "\n%s：\n  %s", title, strings.Join(paths, "\n  "))
		}
	}
	list("在伺服器上被改過", changed)
	list("跟新版不同，而 "+deployedList+" 沒有它的雜湊，不知道有沒有被改過", unknown)
	list("擋住檔案的位置，不是部署放的", blocking)
	list("是連結，部署只處理一般的檔案和目錄", links)
	if msg.Len() == 0 {
		return nil
	}
	return fmt.Errorf("伺服器上有檔案要先由人處理，換檔前停下，沒有任何改動：%s\n要保留伺服器上的內容就 commit 回 repo 再部署；其他情況見 %s", msg.String(), d.cfg.Doc)
}

// remind lists what a deploy leaves to a person, for the files that changed.
func (d *deployer) remind(changed []string) {
	for _, r := range d.cfg.Reminders {
		if slices.ContainsFunc(changed, func(p string) bool { return hasPrefix(p, r.Prefixes) }) {
			d.logf("👉 %s", r.Text)
		}
	}
}

const (
	pingTries  = 20
	pingEvery  = 500 * time.Millisecond
	stableTime = 30 * time.Second
)

// probe checks services, whose commits should be want (by Bin), and reports all that fail: the health path answers 200,
// then no restart for a while, then the running commit.
func (d *deployer) probe(services []Service, want map[string]string) error {
	var errs []error
	for _, svc := range services {
		if err := d.ping(svc); err != nil {
			errs = append(errs, err)
		}
	}
	before, err := d.remote.Procs()
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	d.sleep(stableTime)
	after, err := d.remote.Procs()
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, svc := range services {
		if err := d.stable(svc, findProc(before, svc.Unit), findProc(after, svc.Unit), want[svc.Bin]); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (d *deployer) ping(svc Service) error {
	for try := 1; ; try++ {
		code, err := d.remote.Ping(svc.Port, svc.Path)
		if err != nil {
			return err
		}
		if code == 200 {
			return nil
		}
		if try == pingTries {
			return fmt.Errorf("%s：%s 回 %d（0 是連不上）", svc.Unit, svc.Path, code)
		}
		d.sleep(pingEvery)
	}
}

func (d *deployer) stable(svc Service, before, after proc, want string) error {
	if after.Status != "running" || after.PID <= 0 {
		return fmt.Errorf("%s：systemd 狀態是 %q", svc.Unit, after.Status)
	}
	if after.PID != before.PID || after.Restarts != before.Restarts {
		return fmt.Errorf("%s：一直重啟（%d 秒內 restart %d→%d）", svc.Unit, int(stableTime.Seconds()), before.Restarts, after.Restarts)
	}
	exe, commit, err := d.remote.Exe(after.PID)
	if err != nil {
		return fmt.Errorf("%s：%v", svc.Unit, err)
	}
	if !strings.HasSuffix(exe, "/"+bin(svc.Bin)) || commit != want {
		return fmt.Errorf("%s：正在跑 %s（%s），不是 %s", svc.Unit, short(commit), exe, short(want))
	}
	return nil
}

func findProc(procs []proc, name string) proc {
	if i := slices.IndexFunc(procs, func(p proc) bool { return p.Name == name }); i >= 0 {
		return procs[i]
	}
	return proc{Name: name, Status: "systemctl show 沒有回這個 unit"}
}

// Status shows what runs and what is on disk, and the timers; "!" marks what is
// wrong. It returns an error for that, too, after everything is printed.
func (d *deployer) Status() error {
	marked, tableErr := d.table()
	timersMarked, timersErr := d.timerTable()
	errs := []error{tableErr, timersErr}
	if marked || timersMarked {
		errs = append(errs, errors.New("有標「!」的項目不正常"))
	}
	if origin, err := d.origin(); err != nil {
		errs = append(errs, err)
	} else {
		d.logf("origin/%s=%s", d.cfg.Branch, short(origin))
	}
	return joinOnce(errs)
}

// joinOnce names a problem once when several queries met it.
func joinOnce(errs []error) error {
	var once []error
	for _, err := range errs {
		if err != nil && !slices.ContainsFunc(once, func(e error) bool { return e.Error() == err.Error() }) {
			once = append(once, err)
		}
	}
	return errors.Join(once...)
}

func (d *deployer) timerTable() (marked bool, err error) {
	timers, err := d.timers()
	if err != nil {
		for _, name := range d.cfg.Timers {
			d.logf("! %s.timer ?", name)
		}
		return true, err
	}
	for _, t := range timers {
		state, mark := t.problem(), " "
		result, ok := t.result()
		if state != "" || !ok {
			mark, marked = "!", true
		}
		d.logf("%s %s.timer %s 上次觸發=%s %s 上次結果=%s", mark, t.Name, cmp.Or(state, t.Enabled+" "+t.Active),
			cmp.Or(t.Last, "還沒觸發過"), cmp.Or(t.Triggers, "-"), result)
	}
	return marked, nil
}

// table prints every row even when a query fails: "?" is what could not be read.
func (d *deployer) table() (marked bool, err error) {
	procs, procsErr := d.remote.Procs()
	var names, paths []string
	width := 12
	for _, dir := range d.cfg.Binaries {
		names = append(names, d.cfg.binName(dir))
	}
	slices.Sort(names)
	for _, name := range names {
		paths = append(paths, bin(name))
		width = max(width, len(name))
	}
	commits, commitsErr := d.remote.Commits(paths)
	errs := []error{procsErr, commitsErr}
	for _, name := range names {
		disk := "missing"
		if c, ok := commits[bin(name)]; ok {
			disk = short(c)
		} else if commitsErr != nil {
			disk = "?"
		}
		i := slices.IndexFunc(d.cfg.Services, func(s Service) bool { return s.Bin == name })
		if i < 0 {
			d.logf("  %-*s disk=%s", width, name, disk)
			continue
		}
		p, mark, running := findProc(procs, d.cfg.Services[i].Unit), " ", "-"
		if procsErr != nil {
			p.Status, running = "?", "?"
		} else if p.PID > 0 {
			if _, commit, err := d.remote.Exe(p.PID); err != nil {
				errs = append(errs, fmt.Errorf("%s：%v", p.Name, err))
				running = "?"
			} else {
				running = short(commit)
			}
		}
		if running != disk || running == "?" {
			mark, marked = "!", true
		}
		d.logf("%s %-*s disk=%-12s running=%-12s %s", mark, width, name, disk, running, p.Status)
	}
	return marked, joinOnce(errs)
}
