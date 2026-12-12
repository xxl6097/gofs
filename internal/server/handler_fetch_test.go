package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// decodeFetchView 从响应体里取任务视图。
func decodeFetchView(t *testing.T, body string) fetchView {
	t.Helper()
	var v fetchView
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("解析任务 JSON 失败: %v（%s）", err, body)
	}
	if v.ID == "" {
		t.Fatalf("任务响应缺少 id：%s", body)
	}
	return v
}

// waitFetch 轮询任务状态，直到 cond 成立或超时。
func waitFetch(t *testing.T, s *Server, id string, cond func(fetchView) bool) fetchView {
	t.Helper()
	return waitFetchURL(t, s, "/fs/fetch?id="+url.QueryEscape(id), cond)
}

// waitFetchURL 与 waitFetch 相同，但使用调用方给定的状态地址
// （分享链接需要走 /s/<token>/fs/fetch）。
func waitFetchURL(t *testing.T, s *Server, statusURL string, cond func(fetchView) bool) fetchView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last fetchView
	for time.Now().Before(deadline) {
		r := do(t, s, http.MethodGet, statusURL, nil, nil)
		if r.code != http.StatusOK {
			t.Fatalf("查询任务状态失败：%d %s", r.code, r.body)
		}
		last = decodeFetchView(t, r.body)
		if cond(last) {
			return last
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待任务状态超时，最后状态：%+v", last)
	return last
}

// waitFetchState 等待任务进入指定状态之一。
func waitFetchState(t *testing.T, s *Server, id string, want ...fetchState) fetchView {
	t.Helper()
	return waitFetch(t, s, id, func(v fetchView) bool {
		for _, w := range want {
			if v.State == string(w) {
				return true
			}
		}
		return false
	})
}

func startFetch(t *testing.T, s *Server, body string) fetchView {
	t.Helper()
	r := do(t, s, http.MethodPost, "/fs/fetch", strings.NewReader(body), nil)
	if r.code != http.StatusAccepted {
		t.Fatalf("创建下载任务失败：%d %s", r.code, r.body)
	}
	return decodeFetchView(t, r.body)
}

// TestFetchURLDownloadsFile 验证最基本的「输入 URL → 后台下载到当前目录」。
func TestFetchURLDownloadsFile(t *testing.T) {
	payload := []byte("hello from remote\n")
	var hits int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.URL.Path != "/files/demo.bin" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer remote.Close()

	root := t.TempDir()
	s := newTestServer(t, testConfig(t, root, "--allow-upload"))
	v := startFetch(t, s, `{"url":"`+remote.URL+`/files/demo.bin","dir":"/"}`)
	v = waitFetchState(t, s, v.ID, fetchDone)

	if v.Name != "demo.bin" || v.Dest != "/demo.bin" {
		t.Fatalf("文件名/落点不对：%+v", v)
	}
	got, err := os.ReadFile(filepath.Join(root, "demo.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("文件内容不对：%q", got)
	}
	if atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("远端应只被请求一次，实际 %d 次", hits)
	}
}

// TestFetchURLBasicAuthFlow 验证远端 401 时任务暂停、补交账号密码后继续。
func TestFetchURLBasicAuthFlow(t *testing.T) {
	const user, pass = "alice", "s3cret"
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != user || p != pass {
			w.Header().Set("WWW-Authenticate", `Basic realm="remote"`)
			http.Error(w, "401 Unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="远端报告.txt"`)
		_, _ = io.WriteString(w, "authenticated payload\n")
	}))
	defer remote.Close()

	root := t.TempDir()
	s := newTestServer(t, testConfig(t, root, "--allow-upload"))

	// 第一次不带凭据：应停在 auth_required。
	v := startFetch(t, s, `{"url":"`+remote.URL+`/private/report.txt","dir":"/"}`)
	v = waitFetchState(t, s, v.ID, fetchAuthRequired)
	if v.AuthAttempts != 1 || v.Error == "" {
		t.Fatalf("首次 401 的任务视图不对：%+v", v)
	}

	// 错误的账号密码：仍然停在 auth_required，并且尝试次数递增。
	r := do(t, s, http.MethodPost, "/fs/fetch/auth",
		strings.NewReader(`{"id":"`+v.ID+`","username":"`+user+`","password":"wrong"}`), nil)
	if r.code != http.StatusOK {
		t.Fatalf("补交凭据失败：%d %s", r.code, r.body)
	}
	v = waitFetch(t, s, v.ID, func(x fetchView) bool {
		return x.State == string(fetchAuthRequired) && x.AuthAttempts >= 2
	})
	if !strings.Contains(v.Error, "不正确") {
		t.Fatalf("错误凭据的提示不对：%+v", v)
	}

	// 正确凭据：下载完成，文件名取自 Content-Disposition。
	r = do(t, s, http.MethodPost, "/fs/fetch/auth",
		strings.NewReader(`{"id":"`+v.ID+`","username":"`+user+`","password":"`+pass+`"}`), nil)
	if r.code != http.StatusOK {
		t.Fatalf("补交凭据失败：%d %s", r.code, r.body)
	}
	v = waitFetchState(t, s, v.ID, fetchDone)
	if v.Name != "远端报告.txt" {
		t.Fatalf("没有采用 Content-Disposition 里的文件名：%+v", v)
	}
	got, err := os.ReadFile(filepath.Join(root, "远端报告.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "authenticated payload\n" {
		t.Fatalf("文件内容不对：%q", got)
	}
}

// TestFetchURLRequiresUpload 验证未开启上传时接口直接拒绝。
func TestFetchURLRequiresUpload(t *testing.T) {
	root := t.TempDir()
	s := newTestServer(t, testConfig(t, root))
	r := do(t, s, http.MethodPost, "/fs/fetch",
		strings.NewReader(`{"url":"http://example.invalid/a.txt","dir":"/"}`), nil)
	if r.code != http.StatusForbidden {
		t.Fatalf("应拒绝未开启上传的下载，得到 %d %s", r.code, r.body)
	}
}

// TestFetchURLRequiresWritePerm 验证只读账号不能发起下载。
func TestFetchURLRequiresWritePerm(t *testing.T) {
	root := t.TempDir()
	s := newTestServer(t, testConfig(t, root, "--allow-upload",
		"--auth-fail-limit", "0", "-a", "reader:pw@/:r"))
	r := do(t, s, http.MethodPost, "/fs/fetch",
		strings.NewReader(`{"url":"http://example.invalid/a.txt","dir":"/"}`),
		map[string]string{"Authorization": basicAuth("reader", "pw")})
	if r.code != http.StatusForbidden {
		t.Fatalf("只读账号应被拒绝，得到 %d %s", r.code, r.body)
	}
}

// TestFetchURLRejectsBadInput 验证 URL 与路径的输入校验。
func TestFetchURLRejectsBadInput(t *testing.T) {
	root := t.TempDir()
	s := newTestServer(t, testConfig(t, root, "--allow-upload"))
	cases := []struct {
		name string
		body string
		code int
	}{
		{"ftp 协议", `{"url":"ftp://example.com/a.txt","dir":"/"}`, http.StatusBadRequest},
		{"file 协议", `{"url":"file:///etc/passwd","dir":"/"}`, http.StatusBadRequest},
		{"缺少主机", `{"url":"http:///a.txt","dir":"/"}`, http.StatusBadRequest},
		{"目录穿越", `{"url":"http://example.invalid/a.txt","dir":"/../etc"}`, http.StatusBadRequest},
		{"目录不存在", `{"url":"http://example.invalid/a.txt","dir":"/nope"}`, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := do(t, s, http.MethodPost, "/fs/fetch", strings.NewReader(tc.body), nil)
			if r.code != tc.code {
				t.Fatalf("状态码 %d，期望 %d：%s", r.code, tc.code, r.body)
			}
		})
	}
}

// TestFetchURLRespectsUploadMaxSize 验证远端文件超过单文件上限时任务失败且不落盘。
func TestFetchURLRespectsUploadMaxSize(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "0123456789")
	}))
	defer remote.Close()

	root := t.TempDir()
	s := newTestServer(t, testConfig(t, root, "--allow-upload", "--upload-max-size", "4"))
	v := startFetch(t, s, `{"url":"`+remote.URL+`/big.bin","dir":"/"}`)
	v = waitFetchState(t, s, v.ID, fetchFailed)
	if !strings.Contains(v.Error, "上限") {
		t.Fatalf("失败提示应说明大小上限：%+v", v)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("失败后不应留下文件：%v", entries)
	}
}

// TestFetchURLDoesNotOverwrite 验证同名文件不会被覆盖，而是自动加序号。
func TestFetchURLDoesNotOverwrite(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "new content")
	}))
	defer remote.Close()

	root := t.TempDir()
	oldPath := filepath.Join(root, "demo.bin")
	if err := os.WriteFile(oldPath, []byte("old content"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, testConfig(t, root, "--allow-upload"))
	v := startFetch(t, s, `{"url":"`+remote.URL+`/demo.bin","dir":"/"}`)
	v = waitFetchState(t, s, v.ID, fetchDone)

	if old, _ := os.ReadFile(oldPath); string(old) != "old content" {
		t.Fatalf("原文件被覆盖了：%q", old)
	}
	if v.Name != "demo (1).bin" {
		t.Fatalf("同名去重后的文件名不对：%+v", v)
	}
	got, err := os.ReadFile(filepath.Join(root, "demo (1).bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new content" {
		t.Fatalf("新文件内容不对：%q", got)
	}
}

// TestFetchURLThroughReadWriteShare 验证可读写分享（路径形式）也能发起下载。
//
// 路径形式把分享令牌放在请求 context 里，后台任务完成时请求早已返回；
// 如果克隆请求时把令牌丢了，下载会在最后一步的权限复核失败。
func TestFetchURLThroughReadWriteShare(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "shared download")
	}))
	defer remote.Close()

	s, root := shareServer(t)
	tok := newShareRW(t, s, "/docs")
	base := "/s/" + tok + "/fs/fetch"

	r := do(t, s, http.MethodPost, base,
		strings.NewReader(`{"url":"`+remote.URL+`/shared.txt","dir":"/docs"}`), nil)
	if r.code != http.StatusAccepted {
		t.Fatalf("分享链接发起下载失败：%d %s", r.code, r.body)
	}
	v := decodeFetchView(t, r.body)
	v = waitFetchURL(t, s, base+"?id="+url.QueryEscape(v.ID), func(x fetchView) bool {
		return x.State == string(fetchDone) || x.State == string(fetchFailed)
	})
	if v.State != string(fetchDone) {
		t.Fatalf("分享链接下载失败：%+v", v)
	}
	got, err := os.ReadFile(filepath.Join(root, "docs", "shared.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "shared download" {
		t.Fatalf("文件内容不对：%q", got)
	}
}

// TestFetchURLCancel 验证取消一个还在等响应的任务。
func TestFetchURLCancel(t *testing.T) {
	started := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer remote.Close()

	root := t.TempDir()
	s := newTestServer(t, testConfig(t, root, "--allow-upload"))
	v := startFetch(t, s, `{"url":"`+remote.URL+`/slow.bin","dir":"/"}`)

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("远端请求没有发出来")
	}

	r := do(t, s, http.MethodDelete, "/fs/fetch?id="+url.QueryEscape(v.ID), nil, nil)
	if r.code != http.StatusOK {
		t.Fatalf("取消失败：%d %s", r.code, r.body)
	}
	got := decodeFetchView(t, r.body)
	if got.State != string(fetchCanceled) {
		t.Fatalf("取消后的状态不对：%+v", got)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("取消后不应留下文件：%v", entries)
	}
}
