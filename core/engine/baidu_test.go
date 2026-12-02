package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A stand-in for BaiduPCS-Go with the netdisk in $FAKE_BAIDU/disk. Like
// BaiduPCS-Go it reports failures only in its output.
const fakeBaidu = `#!/bin/sh
F=$FAKE_BAIDU; H=$BAIDUPCS_GO_CONFIG_DIR
echo "$*" >>"$F/log"
case "$1" in
login)
	[ "$2" = "-cookies=BDUSS=good; STOKEN=s" ] || { echo "检测BDUSS有效性错误代码: 1, 消息: 用户未登录或登录失败"; exit 0; }
	touch "$H/in"; echo "百度帐号登录成功: me" ;;
config) echo "保存配置成功!" ;;
*) [ -e "$H/in" ] || { echo "操作失败, 可能百度帐号登录状态过期"; exit 0; } ;;
esac
case "$1" in
mkdir) mkdir -p "$F/disk$2"; echo "创建目录成功: $2" ;;
cd) echo "$2" >"$H/wd"; echo "改变工作目录: $2" ;;
transfer)
	[ "$3" = abcd ] || { echo "分享链接转存到网盘失败: 提取码错误"; exit 0; }
	cp -R "$F/share/." "$F/disk$(cat "$H/wd")/"
	echo "分享链接转存到网盘成功, 保存了show到当前目录" ;;
offlinedl)
	case "$2" in
	add)
		case "$4" in *dead*) echo "[1] 添加离线下载任务: 遇到错误, 地址: $4"; exit 0 ;; esac
		echo "${3#-path=}" >"$F/task"
		echo "[1] 添加离线任务成功, 任务ID(task_id): 77, 源地址: $4, 保存路径: ${3#-path=}" ;;
	query)
		st=下载进行中
		if [ -e "$F/broken" ]; then st=资源不存在
		elif [ -e "$F/asked" ]; then st=下载成功; cp -R "$F/magnet/." "$F/disk$(cat "$F/task")/"
		fi
		touch "$F/asked"
		echo "  #  任务ID  任务名称  文件大小  创建日期  保存路径  资源地址  状态"
		echo "  0  $3  my file.bin  1.00KB  2026-01-02 03:04:05  $(cat "$F/task")  magnet:?xt=x  $st" ;;
	*) echo "[$3] 成功" ;;
	esac ;;
download)
	out="$3/$(basename "$4")"; mkdir -p "$out"
	cp -R "$F/disk$4/." "$out/"
	if [ -e "$F/partial" ]; then rm "$F/partial"; touch "$out/x.bin.BaiduPCS-Go-downloading"; else rm -f "$out/x.bin.BaiduPCS-Go-downloading"; fi
	echo "下载结束, 时间: 1s, 数据总量: 1KB" ;;
rm) rm -rf "$F/disk$2"; echo "操作成功, 以下文件/目录已删除, 可在网盘文件回收站找回: " ;;
esac
`

func TestBaiduSource(t *testing.T) {
	for raw, want := range map[string]string{
		"https://pan.baidu.com/s/1AbC_d-9?pwd=x1Y2":                    "https://pan.baidu.com/s/1AbC_d-9?pwd=x1Y2",
		"链接: https://pan.baidu.com/s/1AbC_d-9 提取码: x1Y2 复制这段内容后打开百度网盘": "https://pan.baidu.com/s/1AbC_d-9?pwd=x1Y2",
		"https://pan.baidu.com/share/init?surl=AbC_d-9&pwd=x1Y2":       "https://pan.baidu.com/s/1AbC_d-9?pwd=x1Y2",
		"magnet:?xt=urn:btih:abc&dn=a.mkv":                             "magnet:?xt=urn:btih:abc&dn=a.mkv",
		"ed2k://|file|a.mkv|12|ABCDEF|/":                               "ed2k://|file|a.mkv|12|ABCDEF|/",
		"baidu:https://example.com/a.zip":                              "https://example.com/a.zip",
	} {
		if src, _, ok, err := baiduSource(raw); !ok || err != nil || src != want {
			t.Errorf("%q: %q %v %v", raw, src, ok, err)
		}
	}
	if _, name, _, _ := baiduSource("ed2k://|file|a%20b.mkv|12|ABCDEF|/"); name != "a b.mkv" {
		t.Errorf("ed2k name %q", name)
	}
	if _, name, _, _ := baiduSource("magnet:?xt=urn:btih:abc&dn=a.mkv"); name != "a.mkv" {
		t.Errorf("magnet name %q", name)
	}
	if _, _, ok, _ := baiduSource("https://example.com/a.zip"); ok {
		t.Error("a plain link was taken for Baidu")
	}
	for _, raw := range []string{"https://pan.baidu.com/s/1AbC", "baidu:/a/b", "magnet:?xt=a b"} {
		if _, _, ok, err := baiduSource(raw); !ok || err == nil {
			t.Errorf("%q was accepted", raw)
		}
	}
}

func TestBaiduJobs(t *testing.T) {
	m, fs, _ := driveRig(t)
	dir := t.TempDir()
	if _, err := m.Add(Transfer{Kind: KindURL, URL: "magnet:?xt=urn:btih:abc"}); err == nil {
		t.Fatal("accepted without a Baidu account")
	}
	bin := filepath.Join(dir, "BaiduPCS-Go")
	if err := os.WriteFile(bin, []byte(fakeBaidu), 0o755); err != nil {
		t.Fatal(err)
	}
	cloud := filepath.Join(dir, "cloud")
	t.Setenv("FAKE_BAIDU", cloud)
	os.MkdirAll(filepath.Join(cloud, "share", "show", "extras"), 0o755)
	os.WriteFile(filepath.Join(cloud, "share", "show", "e1.mkv"), []byte("one"), 0o644)
	os.WriteFile(filepath.Join(cloud, "share", "show", "extras", "e2.mkv"), []byte("two"), 0o644)
	os.MkdirAll(filepath.Join(cloud, "magnet"), 0o755)
	os.WriteFile(filepath.Join(cloud, "magnet", "x.bin"), []byte("file"), 0o644)
	var err error
	if m.Baidu, err = NewBaidu(bin, filepath.Join(dir, "baidu-home"), "BDUSS=good; STOKEN=s", "", ""); err != nil {
		t.Fatal(err)
	}
	m.Baidu.Poll, m.Baidu.MaxParallel = 10*time.Millisecond, 4
	settle := func() {
		t.Helper()
		for _, tr := range m.List() {
			if s := waitState(t, m, tr.ID, StateDone, StateFailed); s.State != StateDone {
				t.Fatalf("%s: %s", s.Name, s.Error)
			}
		}
	}
	// Nothing of a finished or removed job stays in the netdisk or on disk.
	clean := func() {
		t.Helper()
		for range 500 {
			disk, _ := os.ReadDir(filepath.Join(cloud, "disk", "crypta"))
			homes, _ := os.ReadDir(m.Baidu.Home)
			local, _ := os.ReadDir(filepath.Join(m.filesDir, "baidu"))
			if len(disk)+len(homes)+len(local) == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("a job left files behind")
	}

	// A share link: its folders are kept, one upload per file.
	tr, err := m.Add(Transfer{Kind: KindURL, URL: "https://pan.baidu.com/s/1AbC 提取码: abcd", Remote: "dl"})
	if err != nil || tr.Kind != KindBaidu || tr.Source != "https://pan.baidu.com/s/1AbC?pwd=abcd" {
		t.Fatal(tr, err)
	}
	waitState(t, m, tr.ID, StateDone, StateFailed)
	settle()
	if string(read(t, fs, "dl/show/e1.mkv")) != "one" || string(read(t, fs, "dl/show/extras/e2.mkv")) != "two" {
		t.Fatal("the share was not uploaded")
	}
	children := 0
	for _, c := range m.List() {
		if c.Parent == tr.ID {
			children++
		}
	}
	if children != 2 {
		t.Fatalf("%d uploads name the job as their parent", children)
	}
	clean()
	if cmds, _ := os.ReadFile(filepath.Join(cloud, "log")); !strings.Contains(string(cmds), "config set -max_parallel 4") {
		t.Fatalf("settings were not applied:\n%s", cmds)
	}

	// A wrong code fails with what BaiduPCS-Go said.
	tr, _ = m.Add(Transfer{Kind: KindURL, URL: "https://pan.baidu.com/s/1AbC?pwd=zzzz", Remote: "dl"})
	if s := waitState(t, m, tr.ID, StateDone, StateFailed); s.State != StateFailed || !strings.Contains(s.Error, "提取码错误") {
		t.Fatalf("wrong code: %+v", s)
	}
	m.Act(tr.ID, "remove")
	clean()

	// A magnet link waits for the offline download; a download that stopped
	// half way fails, and a retry finishes it without a second offline task.
	os.WriteFile(filepath.Join(cloud, "partial"), nil, 0o644)
	tr, _ = m.Add(Transfer{Kind: KindURL, URL: "magnet:?xt=urn:btih:abc&dn=x.bin", Remote: "dl"})
	if s := waitState(t, m, tr.ID, StateDone, StateFailed); s.State != StateFailed || s.Baidu != baiduSaved+":77" {
		t.Fatalf("an unfinished download passed as done: %+v", s)
	}
	m.Act(tr.ID, "resume")
	waitState(t, m, tr.ID, StateDone)
	settle()
	if string(read(t, fs, "dl/x.bin")) != "file" {
		t.Fatal("the magnet was not uploaded")
	}
	clean()
	cmds, _ := os.ReadFile(filepath.Join(cloud, "log"))
	if n := strings.Count(string(cmds), "offlinedl add"); n != 1 {
		t.Fatalf("%d offline tasks were added", n)
	}
	if !strings.Contains(string(cmds), "offlinedl delete 77") {
		t.Fatal("the offline task was not deleted")
	}

	// An offline download Baidu gives up on.
	os.WriteFile(filepath.Join(cloud, "broken"), nil, 0o644)
	tr, _ = m.Add(Transfer{Kind: KindURL, URL: "ed2k://|file|a.mkv|12|ABCDEF|/", Remote: "dl"})
	if s := waitState(t, m, tr.ID, StateDone, StateFailed); s.State != StateFailed || !strings.Contains(s.Error, "资源不存在") {
		t.Fatalf("broken task: %+v", s)
	}
	m.Act(tr.ID, "remove")
	clean()

	// A wrong account.
	m.Baidu.Cookies = "BDUSS=bad"
	tr, _ = m.Add(Transfer{Kind: KindURL, URL: "magnet:?xt=urn:btih:abc", Remote: "dl"})
	if s := waitState(t, m, tr.ID, StateDone, StateFailed); s.State != StateFailed || !strings.Contains(s.Error, "login failed") {
		t.Fatalf("wrong account: %+v", s)
	}
}

func TestBaiduWaitTakesNoWorker(t *testing.T) {
	m, fs, files := driveRig(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "BaiduPCS-Go")
	os.WriteFile(bin, []byte(fakeBaidu), 0o755)
	cloud := filepath.Join(dir, "cloud")
	t.Setenv("FAKE_BAIDU", cloud)
	os.MkdirAll(cloud, 0o755)
	m.Baidu, _ = NewBaidu(bin, filepath.Join(dir, "home"), "BDUSS=good; STOKEN=s", "", "")
	m.Baidu.Poll = time.Hour
	m.Workers = 1
	tr, err := m.Add(Transfer{Kind: KindURL, URL: "magnet:?xt=urn:btih:abc", Remote: "dl"})
	if err != nil {
		t.Fatal(err)
	}
	for range 500 {
		waiting := false
		for _, s := range m.List() {
			waiting = waiting || s.ID == tr.ID && s.Phase == PhaseOffline
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	os.WriteFile(filepath.Join(files, "a.txt"), []byte("hello"), 0o644)
	up, err := m.Add(Transfer{Kind: KindUpload, Local: "a.txt", Remote: "dl"})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, up.ID, StateDone)
	if string(read(t, fs, "dl/a.txt")) != "hello" {
		t.Fatal("upload")
	}
	m.Act(tr.ID, "remove")
}
