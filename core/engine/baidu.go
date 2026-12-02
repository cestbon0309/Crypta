package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Baidu is where the BaiduPCS-Go program is and the account it logs in with.
type Baidu struct {
	Bin string
	// Home holds one BaiduPCS-Go settings folder per job, so that jobs do
	// not share the working directory BaiduPCS-Go saves a share link to.
	Home string
	// Cookies of a pan.baidu.com session, or its BDUSS and STOKEN.
	Cookies, BDUSS, SToken string
	// Proxy and MaxParallel are BaiduPCS-Go's proxy and max_parallel
	// settings; empty and 0 keep its defaults.
	Proxy       string
	MaxParallel int
	// Poll is the time between two looks at an offline download and Wait
	// how long one may take.
	Poll, Wait time.Duration
}

// Phases of a Baidu job before its files are downloaded to the server.
const (
	PhaseSaving  = "saving"  // the share link is being saved to the netdisk
	PhaseOffline = "offline" // Baidu is fetching the link to the netdisk
)

// Values of Transfer.Baidu, in the order a job goes through them.
const (
	baiduDirMade   = "dir"
	baiduTaskAdded = "task:" // followed by the id of the offline download
	baiduSaved     = "saved" // the files are in the netdisk folder; ":" and the id of the offline download may follow
)

const baiduPartial = ".BaiduPCS-Go-downloading"

func NewBaidu(bin, home, cookies, bduss, stoken string) (*Baidu, error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}
	return &Baidu{Bin: bin, Home: home, Cookies: cookies, BDUSS: bduss, SToken: stoken, Poll: 10 * time.Second, Wait: 24 * time.Hour}, nil
}

var (
	reBaiduShare = regexp.MustCompile(`pan\.baidu\.com/(?:s/|share/init\?surl=)([0-9A-Za-z_-]+)`)
	reBaiduCode  = regexp.MustCompile(`(?:[?&#]pwd=|提取码\s*[:：]?\s*)([0-9A-Za-z]{4})(?:[^0-9A-Za-z]|$)`)
	reBaiduTask  = regexp.MustCompile(`task_id\): (\d+)`)
)

// baiduSource tells whether raw is a link fetched through Baidu netdisk: a
// share link with its code, a magnet, ed2k or ftp link, or any link after
// "baidu:". src is the link as the job keeps it.
func baiduSource(raw string) (src, name string, ok bool, err error) {
	raw = strings.TrimSpace(raw)
	low := strings.ToLower(raw)
	if m := reBaiduShare.FindStringSubmatch(raw); m != nil && !strings.HasPrefix(low, "baidu:") {
		id := m[1]
		if strings.Contains(m[0], "surl=") {
			id = "1" + id
		}
		code := reBaiduCode.FindStringSubmatch(raw)
		if code == nil {
			return "", "", true, errors.New("a Baidu share link needs its 4-character code, as in https://pan.baidu.com/s/…?pwd=abcd")
		}
		return "https://pan.baidu.com/s/" + id + "?pwd=" + code[1], "百度分享 " + id, true, nil
	}
	forced := false
	if strings.HasPrefix(low, "baidu:") {
		raw, forced = strings.TrimSpace(raw[len("baidu:"):]), true
		low = strings.ToLower(raw)
	}
	switch {
	case strings.HasPrefix(low, "magnet:?"):
		name = "磁力链接"
		if u, err := url.Parse(raw); err == nil && u.Query().Get("dn") != "" {
			name = u.Query().Get("dn")
		}
	case strings.HasPrefix(low, "ed2k://"):
		name = "ed2k 链接"
		if f := strings.Split(raw, "|"); len(f) > 2 && f[2] != "" {
			name = f[2]
			if n, err := url.PathUnescape(name); err == nil {
				name = n
			}
		}
	case strings.HasPrefix(low, "ftp://"), forced && (strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")):
		name = "离线下载"
		if u, err := url.Parse(raw); err == nil && path.Base(u.Path) != "/" && path.Base(u.Path) != "." {
			name = path.Base(u.Path)
		}
	case forced:
		return "", "", true, errors.New("baidu: takes a magnet, ed2k, ftp, http or https link")
	default:
		return "", "", false, nil
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", "", true, errors.New("the link must not contain spaces")
	}
	return raw, path.Base(filepath.ToSlash(name)), true, nil
}

func (m *Manager) baiduDir(id string) string {
	return filepath.Join(m.filesDir, "baidu", id)
}

// baiduFolder is the netdisk folder that holds what the job id fetches.
func baiduFolder(id string) string { return "/crypta/" + id }

func (b *Baidu) run(ctx context.Context, home string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, b.Bin, args...)
	cmd.Env = append(os.Environ(), "BAIDUPCS_GO_CONFIG_DIR="+home)
	cmd.Dir = home
	cmd.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return out.String(), err
}

// baiduErr is what BaiduPCS-Go printed, as the error of a job. BaiduPCS-Go
// exits with 0 whatever happened.
func baiduErr(what, out string, err error) error {
	msg := strings.Join(strings.Fields(out), " ")
	if len(msg) > 400 {
		msg = "…" + msg[len(msg)-400:]
	}
	if msg == "" && err != nil {
		msg = err.Error()
	}
	return fmt.Errorf("BaiduPCS-Go: %s: %s", what, msg)
}

// session logs the job id in and returns its settings folder.
func (b *Baidu) session(ctx context.Context, id string) (string, error) {
	home := filepath.Join(b.Home, id)
	if _, err := os.Stat(filepath.Join(home, "ready")); err == nil {
		// A job that resumes takes the settings of today, not of its start.
		return home, b.configure(ctx, home)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", err
	}
	args := []string{"login", "-cookies=" + b.Cookies}
	if b.Cookies == "" {
		args = []string{"login", "-bduss=" + b.BDUSS, "-stoken=" + b.SToken}
	}
	out, err := b.run(ctx, home, args...)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil || !strings.Contains(out, "登录成功") {
		return "", baiduErr("login failed", out, err)
	}
	if err := b.configure(ctx, home); err != nil {
		return "", err
	}
	return home, os.WriteFile(filepath.Join(home, "ready"), nil, 0o600)
}

// configure writes the proxy and the parallel downloads into the settings of
// a job.
func (b *Baidu) configure(ctx context.Context, home string) error {
	set := []string{"config", "set"}
	if b.Proxy != "" {
		set = append(set, "-proxy", b.Proxy)
	}
	if b.MaxParallel > 0 {
		set = append(set, "-max_parallel", strconv.Itoa(b.MaxParallel))
	}
	if len(set) == 2 {
		return nil
	}
	if out, err := b.run(ctx, home, set...); err != nil || !strings.Contains(out, "保存配置成功") {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return baiduErr("settings were not saved", out, err)
	}
	return nil
}

// baiduTaskState is the state of the offline download id in the table
// "offlinedl query" prints: done, or failed with the reason Baidu gives.
func baiduTaskState(out, id string) (done bool, failed string, found bool) {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != id {
			continue
		}
		switch line = strings.TrimSpace(line); {
		case strings.HasSuffix(line, "下载成功"):
			return true, "", true
		case strings.HasSuffix(line, "下载进行中"):
			return false, "", true
		case strings.Contains(line, "未知状态码"):
			return false, "未知状态码 " + f[len(f)-1], true
		}
		return false, f[len(f)-1], true
	}
	return false, "", false
}

// fetchBaidu has Baidu netdisk fetch t.Source (a share link is saved, any
// other link is downloaded offline) to a folder of its own, downloads that
// folder to the files directory and queues an upload for every file in it.
// A job that is run again continues after the last step it finished.
func (m *Manager) fetchBaidu(ctx context.Context, t *Transfer) error {
	b := m.Baidu
	if b == nil {
		return errors.New("Baidu netdisk is not set up on this server")
	}
	home, err := b.session(ctx, t.ID)
	if err != nil {
		return err
	}
	folder := baiduFolder(t.ID)
	m.mu.Lock()
	stage, source := t.Baidu, t.Source
	m.mu.Unlock()
	step := func(to, phase string) {
		stage = to
		m.update(t, func() {
			t.Baidu = to
			if phase != "" {
				t.Phase = phase
			}
		})
	}
	if stage == "" {
		out, err := b.run(ctx, home, "mkdir", folder)
		if err != nil || !strings.Contains(out, "创建目录成功") {
			return baiduErr("the netdisk folder was not made", out, err)
		}
		step(baiduDirMade, "")
	}
	if stage == baiduDirMade {
		if link, code, ok := strings.Cut(source, "?pwd="); ok && reBaiduShare.MatchString(source) {
			m.update(t, func() { t.Phase = PhaseSaving })
			// A share link is saved to the working directory.
			if out, err := b.run(ctx, home, "cd", folder); err != nil || !strings.Contains(out, "改变工作目录") {
				return baiduErr("the netdisk folder was not opened", out, err)
			}
			out, err := b.run(ctx, home, "transfer", link, code)
			if err != nil || strings.Contains(out, "失败") || !strings.Contains(out, "成功") {
				return baiduErr("the share link was not saved", out, err)
			}
			step(baiduSaved, "")
		} else {
			out, err := b.run(ctx, home, "offlinedl", "add", "-path="+folder, source)
			id := reBaiduTask.FindStringSubmatch(out)
			if err != nil || id == nil {
				return baiduErr("the offline download was not added", out, err)
			}
			step(baiduTaskAdded+id[1], PhaseOffline)
		}
	}
	if id, ok := strings.CutPrefix(stage, baiduTaskAdded); ok {
		m.update(t, func() { t.Phase = PhaseOffline })
		m.kick() // a job waiting for Baidu does not hold a worker
		deadline := time.Now().Add(b.Wait)
		for misses := 0; ; {
			out, err := b.run(ctx, home, "offlinedl", "query", id)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			done, failed, found := baiduTaskState(out, id)
			if done {
				break
			}
			if failed != "" {
				return fmt.Errorf("BaiduPCS-Go: the offline download failed: %s", failed)
			}
			if misses++; found {
				misses = 0
			} else if misses >= 5 {
				return baiduErr("the offline download cannot be looked up", out, err)
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("BaiduPCS-Go: the offline download did not finish in %s", b.Wait)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(b.Poll):
			}
		}
		step(baiduSaved+":"+id, "")
	}

	dir := m.baiduDir(t.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	m.update(t, func() { t.Phase = "downloading" })
	stop := make(chan struct{})
	go func() {
		pr := &progress{m: m, t: t}
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Second):
				_, size, _ := pulled(dir, baiduPartial)
				pr.set(size, false)
			}
		}
	}()
	// Files that are complete are skipped and the others continued.
	out, err := b.run(ctx, home, "download", "--saveto", dir, folder)
	close(stop)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	files, size, partial := pulled(dir, baiduPartial)
	if err != nil || partial || len(files) == 0 || strings.Contains(out, "下载失败") {
		if strings.TrimSpace(out) == "" || len(files) == 0 && !strings.Contains(out, "错误") {
			out = "nothing was downloaded"
		}
		return baiduErr("the download did not finish", out, err)
	}
	// BaiduPCS-Go keeps the name of the folder it was given.
	root := dir
	if fi, err := os.Stat(filepath.Join(dir, t.ID)); err == nil && fi.IsDir() {
		root = filepath.Join(dir, t.ID)
	}
	if err := m.handOver(t, dir, root, files); err != nil {
		return err
	}
	m.update(t, func() { t.Size = size })
	return nil
}

// forgetBaidu removes what the job left in the netdisk: its folder (to the
// recycle bin) and its offline download.
func (m *Manager) forgetBaidu(id, stage string) {
	b := m.Baidu
	if b == nil {
		return
	}
	defer os.RemoveAll(filepath.Join(b.Home, id))
	if stage == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	home, err := b.session(ctx, id)
	if err != nil {
		log.Printf("file=%s baidu cleanup failed: login", id)
		return
	}
	if task, ok := strings.CutPrefix(stage, baiduTaskAdded); ok {
		b.run(ctx, home, "offlinedl", "cancel", task)
		b.run(ctx, home, "offlinedl", "delete", task)
	} else if task, ok := strings.CutPrefix(stage, baiduSaved+":"); ok {
		b.run(ctx, home, "offlinedl", "delete", task)
	}
	if out, err := b.run(ctx, home, "rm", baiduFolder(id)); err != nil || !strings.Contains(out, "操作成功") {
		log.Printf("file=%s baidu cleanup failed: the netdisk folder was not removed", id)
	}
}
