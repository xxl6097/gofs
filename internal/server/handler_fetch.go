package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/xxl6097/gofs/internal/auth"
	"github.com/xxl6097/gofs/internal/fsutil"
)

// 「从 URL 下载」的实现。
//
// 与浏览器里的下载不同，这里是**服务端**去抓远端文件并写进服务目录：
//   - 不依赖远端站点的 CORS，也不需要把整个文件先读进浏览器内存；
//   - 浏览器关掉页面/最小化都不影响任务，用户可以继续浏览其它目录；
//   - 远端要求 HTTP Basic 时，任务停在 auth_required，等用户补交账号密码。
//
// 任务只活在内存里：重启服务即丢失（正在写的临时文件会被清掉）。
// 这对一个文件服务器是合理的取舍 —— 落盘的是最终文件本身，任务记录只是进度。

const (
	// fetchRequestBodyMax 是创建任务/补交凭据时 JSON 请求体的上限。
	fetchRequestBodyMax = 1 << 20
	// fetchTaskRetention 是任务结束后在内存里保留的时长。
	// 前端轮询拿到 done/failed 后就不再关心它；保留一段时间只是为了
	// 让迟到的轮询也能看到最终状态。
	fetchTaskRetention = 10 * time.Minute
	// fetchMaxTasks 是内存里任务记录总数的上限。并发下载本身由
	// MaxConcurrentJobs 闸门限制；这里挡的是「只创建不完成」的记录堆积。
	fetchMaxTasks = 128
	// fetchMaxURLBytes 限制单个 URL 的长度，避免把超长字符串塞进日志与内存。
	fetchMaxURLBytes = 8 << 10
	// fetchBufferSize 是流式拷贝的缓冲区大小。
	fetchBufferSize = 128 << 10
)

// fetchState 是一个后台下载任务的状态。
type fetchState string

const (
	fetchDownloading  fetchState = "downloading"
	fetchAuthRequired fetchState = "auth_required"
	fetchDone         fetchState = "done"
	fetchFailed       fetchState = "failed"
	fetchCanceled     fetchState = "canceled"
)

// fetchHTTPClient 是抓取远端文件用的客户端。
//
// 刻意不设 Client.Timeout：大文件下载可以持续很久，总时长超时会把正常
// 传输误杀。真正需要防的是「连上后不干活」——头部等待用
// ResponseHeaderTimeout，正文用任务里的无进展看门狗（DownloadTimeout）。
var fetchHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		// 文件服务器下载的是**原始字节**：不能让 Transport 自作主张给
		// .gz / .zip 加 Accept-Encoding: gzip 再透明解压，否则存下来的
		// 内容与远端文件不一致，长度也与 Content-Length 对不上。
		DisableCompression: true,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("重定向次数过多")
		}
		return nil
	},
}

// fetchTask 是一个后台下载任务。
type fetchTask struct {
	id  string
	url string // 已去掉 userinfo，可安全展示
	dir string // 目标目录的 URL 路径
	req *http.Request

	// realDir / realDirURL 是目标目录解析软链之后的磁盘路径与 URL。
	// 写入走 realDir（临时文件也建在这里，保证 rename 是原子的），
	// 权限复核则同时看用户给的 dir 与真实目标 realDirURL。
	realDir    string
	realDirURL string
	// requestedName 是用户显式指定的文件名；为空时从响应头/URL 推断。
	requestedName string

	loaded atomic.Int64
	total  atomic.Int64

	mu           sync.Mutex
	state        fetchState
	name         string
	dest         string
	errMsg       string
	authAttempts int
	// username/password 只在「等待认证」与「刚发起下一次请求」之间存在，
	// 请求发出后立即清空；任务结束时也会清空。
	username   string
	password   string
	startedAt  time.Time
	finishedAt time.Time
	cancel     context.CancelFunc
}

// fetchView 是任务对前端暴露的视图。
type fetchView struct {
	ID           string `json:"id"`
	URL          string `json:"url"`
	Dir          string `json:"dir"`
	Name         string `json:"name,omitempty"`
	State        string `json:"state"`
	Loaded       int64  `json:"loaded"`
	Total        int64  `json:"total"`
	Error        string `json:"error,omitempty"`
	Dest         string `json:"dest,omitempty"`
	AuthAttempts int    `json:"auth_attempts,omitempty"`
	StartedAt    int64  `json:"started_at"`
	FinishedAt   int64  `json:"finished_at,omitempty"`
}

// fetchStartRequest 是 POST /fs/fetch 的请求体。
type fetchStartRequest struct {
	URL      string `json:"url"`
	Dir      string `json:"dir"`
	Name     string `json:"name"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// fetchAuthRequest 是 POST /fs/fetch/auth 的请求体。
type fetchAuthRequest struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// handleFetch 处理下载任务的创建、查询与取消。
func (s *Server) handleFetch(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.fetchStatus(w, r)
	case http.MethodPost:
		s.fetchStart(w, r)
	case http.MethodDelete:
		s.fetchCancel(w, r)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST, DELETE")
		http.Error(w, "405 Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

// handleFetchAuth 在远端要求 Basic 认证时补交账号密码并继续任务。
func (s *Server) handleFetchAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "405 Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.cfg.AllowUpload {
		http.Error(w, "403 Forbidden: 未开启上传（--allow-upload）", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, fetchRequestBodyMax)
	var req fetchAuthRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "400 Bad Request: 请求体不是合法 JSON", http.StatusBadRequest)
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		http.Error(w, "400 Bad Request: 缺少任务 id", http.StatusBadRequest)
		return
	}
	if len(req.Username) > 4096 || len(req.Password) > 4096 {
		http.Error(w, "400 Bad Request: 账号或密码过长", http.StatusBadRequest)
		return
	}

	s.fetchMu.Lock()
	s.pruneFetchesLocked(time.Now())
	t := s.fetches[req.ID]
	s.fetchMu.Unlock()
	if t == nil {
		http.Error(w, "404 Not Found: 下载任务不存在或已过期", http.StatusNotFound)
		return
	}
	if _, ok := s.authorizeFetch(w, r, t); !ok {
		return
	}

	t.mu.Lock()
	if t.state == fetchCanceled {
		t.mu.Unlock()
		http.Error(w, "409 Conflict: 任务已取消", http.StatusConflict)
		return
	}
	if t.state != fetchAuthRequired {
		t.mu.Unlock()
		http.Error(w, "409 Conflict: 任务不在等待认证状态", http.StatusConflict)
		return
	}
	t.state = fetchDownloading
	t.errMsg = ""
	t.username = req.Username
	t.password = req.Password
	t.mu.Unlock()

	go s.runFetch(t)
	s.writeJSON(w, t.view())
}

// fetchStart 创建并启动一个后台下载任务。
func (s *Server) fetchStart(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.AllowUpload {
		http.Error(w, "403 Forbidden: 未开启上传（--allow-upload）", http.StatusForbidden)
		return
	}
	if s.res.SingleFile() != "" {
		http.Error(w, "403 Forbidden: 单文件模式不支持下载文件", http.StatusForbidden)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, fetchRequestBodyMax)
	var req fetchStartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "400 Bad Request: 请求体不是合法 JSON", http.StatusBadRequest)
		return
	}
	req.URL = strings.TrimSpace(req.URL)
	if req.URL == "" {
		http.Error(w, "400 Bad Request: 请填写文件 URL", http.StatusBadRequest)
		return
	}
	if len(req.Name) > 4096 || len(req.Username) > 4096 || len(req.Password) > 4096 {
		http.Error(w, "400 Bad Request: 请求字段过长", http.StatusBadRequest)
		return
	}

	// 目标目录来自前端当前路径。与其他写接口同一口径：拒绝 `..`，
	// 再走 authorize 验身份与路径权限。
	if fsutil.HasParentSegment(req.Dir) {
		http.Error(w, "400 Bad Request: 非法的目标目录", http.StatusBadRequest)
		return
	}
	dir := fetchCleanDir(fsutil.CleanURLPath(req.Dir))
	p, ok := s.authorize(w, r, dir)
	if !ok {
		return
	}
	if !s.requireWrite(w, p) {
		return
	}
	canonDir, ok := s.canonicalPath(r, dir)
	if !ok {
		http.Error(w, "403 Forbidden: 目标目录超出服务范围或无法安全规范化", http.StatusForbidden)
		return
	}
	canonDir = fetchCleanDir(canonDir)

	abs, err := s.res.Resolve(canonDir)
	if err != nil {
		http.Error(w, "403 Forbidden: 目标目录非法", http.StatusForbidden)
		return
	}
	info, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "404 Not Found: 目标目录不存在", http.StatusNotFound)
			return
		}
		s.writeErr(w, err)
		return
	}
	if !info.IsDir() {
		http.Error(w, "400 Bad Request: 下载目标必须是目录", http.StatusBadRequest)
		return
	}
	// 目录本身可能是软链或大小写别名：按真实路径再复核一次，
	// 否则「对 /docs 有写权限、但 /docs 指向只读目录」的部署能被绕过。
	realDirURL, _, realPerm, within := s.realPermOf(r, abs)
	if within {
		if realDirURL != canonDir && realPerm < auth.PermReadWrite {
			http.Error(w, "403 Forbidden: 对目标目录的真实路径没有写权限", http.StatusForbidden)
			return
		}
	} else if s.shareTokenOf(r) != "" || !s.cfg.AllowSymlink {
		http.Error(w, "403 Forbidden: 目标目录超出服务范围", http.StatusForbidden)
		return
	}
	realDir, err := fsutil.ResolveReal(abs)
	if err != nil {
		http.Error(w, "403 Forbidden: 无法解析目标目录", http.StatusForbidden)
		return
	}
	if st, err := os.Stat(realDir); err != nil || !st.IsDir() {
		http.Error(w, "403 Forbidden: 目标目录不可用", http.StatusForbidden)
		return
	}

	rawURL, username, password, err := parseFetchURL(req.URL, req.Username, req.Password)
	if err != nil {
		http.Error(w, "400 Bad Request: "+err.Error(), http.StatusBadRequest)
		return
	}

	name := ""
	if strings.TrimSpace(req.Name) != "" {
		name = sanitizeFetchName(req.Name, s.cfg.MaxNameBytes)
		if name == "" {
			http.Error(w, "400 Bad Request: 文件名不合法", http.StatusBadRequest)
			return
		}
		// 用户指定了名字就能在启动前把权限查清楚，不必等远端响应。
		if _, allowed := s.fetchTargetAllowedFor(r, canonDir, realDirURL, name); !allowed {
			http.Error(w, "403 Forbidden: 对目标文件没有写权限", http.StatusForbidden)
			return
		}
	}

	id, err := newFetchID()
	if err != nil {
		s.logger.Errorf("生成下载任务 id 失败: %v", err)
		http.Error(w, "500 Internal Server Error", http.StatusInternalServerError)
		return
	}

	// 后台任务要在请求结束之后继续复核权限，所以留一份干净的请求副本：
	// 只保留头（会话 Cookie / Basic / X-Gofs-Ajax）与 URL（分享令牌），
	// 不保留请求体与请求上下文（后者会随 ServeHTTP 返回而取消）。
	//
	// 路径形式的分享链接（/s/<token>/…）把令牌放在 context 里，不在 URL 上；
	// 把它原样带进后台上下文，否则下载完成时的权限复核会认不出分享访客。
	bgCtx := context.Background()
	if tok := s.shareTokenOf(r); tok != "" {
		bgCtx = context.WithValue(bgCtx, shareCtxKey{}, tok)
	}
	bgReq := r.Clone(bgCtx)
	bgReq.Body = nil
	bgReq.GetBody = nil
	bgReq.ContentLength = 0

	task := &fetchTask{
		id:            id,
		url:           rawURL,
		dir:           canonDir,
		req:           bgReq,
		realDir:       realDir,
		realDirURL:    fetchCleanDir(realDirURL),
		requestedName: name,
		state:         fetchDownloading,
		name:          name,
		username:      username,
		password:      password,
		startedAt:     time.Now(),
	}

	s.fetchMu.Lock()
	s.pruneFetchesLocked(time.Now())
	if len(s.fetches) >= fetchMaxTasks {
		s.fetchMu.Unlock()
		w.Header().Set("Retry-After", "5")
		http.Error(w, "429 Too Many Requests: 下载任务过多，请稍后重试", http.StatusTooManyRequests)
		return
	}
	s.fetches[id] = task
	s.fetchMu.Unlock()

	go s.runFetch(task)
	s.writeJSONStatus(w, http.StatusAccepted, task.view())
}

// fetchStatus 返回任务进度。
func (s *Server) fetchStatus(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	t, ok := s.lookupFetch(w, r, id)
	if !ok {
		return
	}
	s.writeJSON(w, t.view())
}

// fetchCancel 取消一个任务。已经结束的任务保持原状态返回，由前端移除记录。
func (s *Server) fetchCancel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	t, ok := s.lookupFetch(w, r, id)
	if !ok {
		return
	}
	t.stop()
	s.writeJSON(w, t.view())
}

// lookupFetch 按 id 取任务，并要求请求方对任务的目标目录至少有读权限。
//
// 任务 id 是 128 位随机值，本身已不可猜；这里再按路径权限复核一次，
// 避免「把链接转给别人」时对方能读到文件名/远端地址/进度。
func (s *Server) lookupFetch(w http.ResponseWriter, r *http.Request, id string) (*fetchTask, bool) {
	if id == "" {
		http.Error(w, "400 Bad Request: 缺少任务 id", http.StatusBadRequest)
		return nil, false
	}
	s.fetchMu.Lock()
	s.pruneFetchesLocked(time.Now())
	t := s.fetches[id]
	s.fetchMu.Unlock()
	if t == nil {
		http.Error(w, "404 Not Found: 下载任务不存在或已过期", http.StatusNotFound)
		return nil, false
	}
	return s.authorizeFetch(w, r, t)
}

// authorizeFetch 复核请求方对任务目标目录的读权限。
func (s *Server) authorizeFetch(w http.ResponseWriter, r *http.Request, t *fetchTask) (*fetchTask, bool) {
	p, ok := s.authorize(w, r, t.dir)
	if !ok {
		return nil, false
	}
	if p.Perm < auth.PermRead {
		http.Error(w, "403 Forbidden: 没有访问该下载任务的权限", http.StatusForbidden)
		return nil, false
	}
	return t, true
}

// runFetch 执行一次下载尝试。
//
// 「一次尝试」可能以三种方式结束：完成、失败、或远端 401 后停在
// auth_required 等待用户补交凭据。补交凭据会再次调用 runFetch。
func (s *Server) runFetch(t *fetchTask) {
	t.mu.Lock()
	if t.state == fetchCanceled {
		t.mu.Unlock()
		return
	}
	t.state = fetchDownloading
	t.errMsg = ""
	username, password := t.username, t.password
	// 凭据只在构造请求时用一次；接下来的请求头里已经有了，内存里不再保留。
	t.username, t.password = "", ""
	rawURL := t.url
	t.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.mu.Lock()
	if t.state == fetchCanceled {
		t.mu.Unlock()
		return
	}
	t.cancel = cancel
	t.mu.Unlock()

	release, ok := s.acquireJob(ctx)
	if !ok {
		t.finish(fetchFailed, "下载任务过多，请稍后重试")
		return
	}
	defer release()

	// 无进展看门狗：只要还在收数据就不断续期；长时间一个字节都没有
	// 就主动取消，避免一个僵尸连接长期占着重任务名额。
	var timedOut atomic.Bool
	var idle *time.Timer
	if timeout := s.cfg.DownloadTimeout; timeout > 0 {
		idle = time.AfterFunc(timeout, func() {
			timedOut.Store(true)
			cancel()
		})
		defer idle.Stop()
	}

	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		t.finish(fetchFailed, "URL 无法使用")
		return
	}
	hreq.Header.Set("User-Agent", "gofs/"+s.cfg.Version)
	hreq.Header.Set("Accept", "*/*")
	hreq.Header.Set("Accept-Encoding", "identity")
	if username != "" || password != "" {
		hreq.SetBasicAuth(username, password)
	}

	resp, err := fetchHTTPClient.Do(hreq)
	if err != nil {
		if ctx.Err() != nil {
			if timedOut.Load() {
				t.finish(fetchFailed, "下载超时：长时间没有收到数据")
			} else {
				t.finish(fetchCanceled, "已取消")
			}
			return
		}
		t.finish(fetchFailed, "无法连接远端地址："+fetchNetErrorText(err))
		return
	}
	defer resp.Body.Close()

	// 401 交给前端补交账号密码。凭据错误也走这里：任务停在
	// auth_required，authAttempts 自增，前端据此重新弹出认证框。
	if resp.StatusCode == http.StatusUnauthorized {
		t.mu.Lock()
		if t.state != fetchCanceled {
			t.authAttempts++
			t.state = fetchAuthRequired
			if username != "" || password != "" {
				t.errMsg = "用户名或密码不正确"
			} else {
				t.errMsg = "该地址需要用户名和密码"
			}
		}
		t.mu.Unlock()
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		t.finish(fetchFailed, "远端服务器返回 "+resp.Status)
		return
	}

	// 文件名优先级：用户指定 > Content-Disposition > URL 路径。
	name := t.requestedName
	if name == "" {
		name = fetchNameFromDisposition(resp.Header.Get("Content-Disposition"))
	}
	if name == "" {
		name = fetchNameFromURL(resp.Request.URL)
	}
	name = sanitizeFetchName(name, s.cfg.MaxNameBytes)
	if name == "" {
		name = "download"
	}

	total := resp.ContentLength
	if total > 0 {
		t.total.Store(total)
	}
	maxSize := s.settings.UploadMaxSize()
	if maxSize > 0 && total > maxSize {
		t.finish(fetchFailed, fmt.Sprintf("文件超过单文件上限 %s", humanSize(maxSize)))
		return
	}
	dest, allowed := s.fetchTargetAllowed(t, name)
	if !allowed {
		t.finish(fetchFailed, "没有写入目标文件的权限")
		return
	}
	t.mu.Lock()
	t.name = name
	t.dest = dest
	t.mu.Unlock()

	rootFS, err := os.OpenRoot(t.realDir)
	if err != nil {
		s.logger.Errorf("打开下载目标目录失败: %v", err)
		t.finish(fetchFailed, "无法打开目标目录")
		return
	}
	defer rootFS.Close()

	tempName := ".gofs-download-" + t.id + ".part"
	// 同一任务重试时（只可能发生在认证补交后的重新开始）先清掉上一轮的残留。
	_ = rootFS.Remove(tempName)
	f, err := rootFS.OpenFile(tempName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		s.logger.Errorf("创建下载临时文件失败: %v", err)
		t.finish(fetchFailed, "无法在目标目录创建文件")
		return
	}
	removeTemp := true
	defer func() {
		if removeTemp {
			_ = rootFS.Remove(tempName)
		}
	}()

	pw := &fetchProgressWriter{w: f, task: t, limit: maxSize}
	buf := make([]byte, fetchBufferSize)
	var copyErr error
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := pw.Write(buf[:n]); werr != nil {
				copyErr = werr
				break
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				copyErr = rerr
			}
			break
		}
		if idle != nil {
			idle.Reset(s.cfg.DownloadTimeout)
		}
		if ctx.Err() != nil {
			copyErr = ctx.Err()
			break
		}
	}
	if cerr := f.Close(); copyErr == nil {
		copyErr = cerr
	}

	if copyErr != nil {
		switch {
		case errors.Is(copyErr, errFetchTooLarge):
			t.finish(fetchFailed, fmt.Sprintf("文件超过单文件上限 %s", humanSize(maxSize)))
		case ctx.Err() != nil:
			if timedOut.Load() {
				t.finish(fetchFailed, "下载超时：长时间没有收到数据")
			} else {
				t.finish(fetchCanceled, "已取消")
			}
		default:
			s.logger.Errorf("从 URL 下载中断（%s）: %v", t.url, copyErr)
			t.finish(fetchFailed, "下载中断，请检查网络或目标目录权限")
		}
		return
	}

	// 同名文件自动加序号，不覆盖已有内容（与浏览器下载的行为一致）。
	finalName, err := uniqueFetchName(rootFS, name, s.cfg.MaxNameBytes)
	if err != nil {
		s.logger.Errorf("生成下载文件名失败: %v", err)
		t.finish(fetchFailed, "无法生成可用的文件名")
		return
	}
	// 最终名字可能变了（同名去重），按最终名字再复核一次权限。
	dest, allowed = s.fetchTargetAllowed(t, finalName)
	if !allowed {
		t.finish(fetchFailed, "没有写入目标文件的权限")
		return
	}
	if err := rootFS.Rename(tempName, finalName); err != nil {
		s.logger.Errorf("保存下载文件失败: %v", err)
		t.finish(fetchFailed, "保存文件失败，请检查目标目录权限")
		return
	}
	removeTemp = false

	t.mu.Lock()
	t.name = finalName
	t.dest = dest
	t.mu.Unlock()
	t.finish(fetchDone, "")
	s.logger.Infof("从 URL 下载完成：%s → %s", t.url, dest)
}

// stop 取消正在进行的任务。已经结束的任务保持原状态。
func (t *fetchTask) stop() {
	t.mu.Lock()
	cancel := t.cancel
	switch t.state {
	case fetchDownloading, fetchAuthRequired:
		t.state = fetchCanceled
		t.errMsg = "已取消"
		t.finishedAt = time.Now()
		t.cancel = nil
		t.username, t.password = "", ""
	}
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// finish 写入任务终态。取消是「一旦发生就不许再改」的：
// 取消之后后台协程可能还会带着网络错误回来，不能把状态改回 failed。
func (t *fetchTask) finish(state fetchState, msg string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == fetchCanceled && state != fetchCanceled {
		return
	}
	t.state = state
	t.errMsg = msg
	t.username, t.password = "", ""
	t.cancel = nil
	if state == fetchDone || state == fetchFailed || state == fetchCanceled {
		if t.finishedAt.IsZero() {
			t.finishedAt = time.Now()
		}
	}
}

// view 返回一份不持锁的快照。
func (t *fetchTask) view() fetchView {
	v := fetchView{
		ID:        t.id,
		URL:       t.url,
		Dir:       t.dir,
		Loaded:    t.loaded.Load(),
		Total:     t.total.Load(),
		StartedAt: t.startedAt.Unix(),
	}
	t.mu.Lock()
	v.Name = t.name
	v.State = string(t.state)
	v.Dest = t.dest
	v.Error = t.errMsg
	v.AuthAttempts = t.authAttempts
	if !t.finishedAt.IsZero() {
		v.FinishedAt = t.finishedAt.Unix()
	}
	t.mu.Unlock()
	return v
}

// fetchProgressWriter 在写盘的同时更新任务进度，并执行单文件上限。
type fetchProgressWriter struct {
	w       io.Writer
	task    *fetchTask
	limit   int64
	written int64
}

var errFetchTooLarge = errors.New("文件超过单文件上限")

func (p *fetchProgressWriter) Write(b []byte) (int, error) {
	if p.limit > 0 && p.written+int64(len(b)) > p.limit {
		return 0, errFetchTooLarge
	}
	n, err := p.w.Write(b)
	p.written += int64(n)
	p.task.loaded.Store(p.written)
	return n, err
}

// fetchTargetAllowed 判断当前任务背后的身份是否仍能写目标文件。
//
// 走 checkPerm 而不是凭启动时的一次性结论：下载可能持续很久，
// 期间账号权限/分享链接可能被撤销。真实路径（软链目标）也要复核。
func (s *Server) fetchTargetAllowed(t *fetchTask, name string) (string, bool) {
	return s.fetchTargetAllowedFor(t.req, t.dir, t.realDirURL, name)
}

func (s *Server) fetchTargetAllowedFor(r *http.Request, dir, realDirURL, name string) (string, bool) {
	if !s.cfg.AllowUpload || name == "" {
		return "", false
	}
	fileURL := path.Join(dir, name)
	if s.checkPerm(r, fileURL) != auth.PermReadWrite {
		return "", false
	}
	if realDirURL != "" {
		realURL := path.Join(realDirURL, name)
		if realURL != fileURL && s.checkPerm(r, realURL) != auth.PermReadWrite {
			return "", false
		}
	}
	return fileURL, true
}

// pruneFetchesLocked 删除已经结束且超过保留期的任务记录。调用方须持有 fetchMu。
func (s *Server) pruneFetchesLocked(now time.Time) {
	for id, t := range s.fetches {
		t.mu.Lock()
		finished := t.finishedAt
		t.mu.Unlock()
		if !finished.IsZero() && now.Sub(finished) > fetchTaskRetention {
			delete(s.fetches, id)
		}
	}
}

// closeFetches 取消全部后台任务（服务关闭时调用）。
func (s *Server) closeFetches() {
	s.fetchMu.Lock()
	tasks := make([]*fetchTask, 0, len(s.fetches))
	for _, t := range s.fetches {
		tasks = append(tasks, t)
	}
	s.fetchMu.Unlock()
	for _, t := range tasks {
		t.stop()
	}
}

// fetchCleanDir 去掉目录 URL 的尾部斜杠（根目录除外），便于 path.Join。
func fetchCleanDir(p string) string {
	p = fsutil.CleanURLPath(p)
	if p != "/" {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}

// parseFetchURL 校验并规范化远端 URL，同时提取 URL 内嵌的 Basic 凭据。
//
// 只允许 http / https：file:// 会读到服务端本地文件，ftp:// 等协议
// 也不在支持范围内。userinfo 会从展示/请求 URL 中移除，改用
// Authorization 头——这样日志与前端都看不到明文密码。
func parseFetchURL(raw, username, password string) (string, string, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", "", errors.New("请填写文件 URL")
	}
	if len(raw) > fetchMaxURLBytes {
		return "", "", "", errors.New("URL 过长")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", "", errors.New("URL 格式不正确")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", "", "", errors.New("只支持 http / https 地址")
	}
	if u.Host == "" {
		return "", "", "", errors.New("URL 缺少主机名")
	}
	if u.User != nil {
		if username == "" && password == "" {
			username = u.User.Username()
			if p, ok := u.User.Password(); ok {
				password = p
			}
		}
		u.User = nil
	}
	u.Fragment = ""
	return u.String(), username, password, nil
}

// fetchNameFromDisposition 从 Content-Disposition 里取文件名。
func fetchNameFromDisposition(v string) string {
	if v == "" {
		return ""
	}
	_, params, err := mime.ParseMediaType(v)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(params["filename"])
}

// fetchNameFromURL 用 URL 路径的最后一段作为文件名。
func fetchNameFromURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	p := u.Path
	if p == "" || strings.HasSuffix(p, "/") {
		return ""
	}
	base := path.Base(p)
	if base == "/" || base == "." || base == ".." {
		return ""
	}
	return base
}

// sanitizeFetchName 把远端提供的文件名收敛成单段、可跨平台落盘的名字。
//
// 远端文件名可能带路径分隔符、控制字符或 Windows 非法字符；这些都不该
// 让一次下载在目标目录里写出额外层级，或让后续操作报错。
func sanitizeFetchName(raw string, max int) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	raw = strings.ReplaceAll(raw, "\\", "/")
	base := path.Base(raw)
	base = strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f:
			return -1
		case strings.ContainsRune(`/\:*?"<>|`, r):
			return '_'
		}
		return r
	}, base)
	// Windows 不允许文件名以空格或点结尾；去掉它们不会改变常见名字。
	base = strings.TrimRight(base, " .")
	if base == "" || base == "." || base == ".." {
		return ""
	}
	if max > 0 && len(base) > max {
		base = truncateFetchName(base, max)
	}
	return base
}

// truncateFetchName 按字节截断文件名，尽量保留扩展名且不切断 UTF-8 字符。
func truncateFetchName(name string, max int) string {
	if max <= 0 || len(name) <= max {
		return name
	}
	ext := path.Ext(name)
	if ext == name || len(ext) >= max {
		ext = ""
	}
	stem := strings.TrimSuffix(name, ext)
	keep := max - len(ext)
	if keep <= 0 {
		return ext
	}
	if keep > len(stem) {
		keep = len(stem)
	}
	for keep > 0 && !utf8.RuneStart(stem[keep]) {
		keep--
	}
	return stem[:keep] + ext
}

// uniqueFetchName 为同名文件生成「名称 (n).扩展名」，绝不覆盖已有条目。
func uniqueFetchName(root *os.Root, name string, max int) (string, error) {
	if _, err := root.Lstat(name); errors.Is(err, fs.ErrNotExist) {
		return name, nil
	} else if err != nil {
		return "", err
	}
	ext := path.Ext(name)
	if ext == name {
		ext = ""
	}
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i <= 1000; i++ {
		cand := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if max > 0 && len(cand) > max {
			cand = truncateFetchName(cand, max)
		}
		if _, err := root.Lstat(cand); errors.Is(err, fs.ErrNotExist) {
			return cand, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", errors.New("无法生成不重名的文件名")
}

// newFetchID 生成 128 位随机的任务 id。
func newFetchID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// fetchNetErrorText 把网络错误收敛成一句可展示的话，不把底层地址细节透给前端。
func fetchNetErrorText(err error) string {
	if err == nil {
		return ""
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "连接超时"
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	msg := err.Error()
	if msg == "" {
		return "网络错误"
	}
	// 只保留常见且不敏感的类别，其余统一为「网络错误」。
	switch {
	case strings.Contains(msg, "no such host"):
		return "域名解析失败"
	case strings.Contains(msg, "connection refused"):
		return "连接被拒绝"
	case strings.Contains(msg, "certificate"):
		return "TLS 证书校验失败"
	}
	return "网络错误"
}
