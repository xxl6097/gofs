package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/xxl6097/gofs/internal/fsutil"
)

// settingsFileServer 造一个带持久化设置文件的实例。
//
// testConfig 默认把 --settings-file 置空（避免测试碰真实配置目录），
// 这里在解析之后显式补上。
func settingsFileServer(t *testing.T, sf string) *Server {
	t.Helper()
	cfg := testConfig(t, t.TempDir())
	cfg.SettingsFile = sf
	return newTestServer(t, cfg)
}

func putSettingsFile(t *testing.T, s *Server, content string, headers map[string]string) resp {
	t.Helper()
	body, err := json.Marshal(map[string]string{"content": content})
	if err != nil {
		t.Fatal(err)
	}
	return do(t, s, http.MethodPut, "/fs/settings/file", strings.NewReader(string(body)), headers)
}

func decodeReply(t *testing.T, body string) map[string]any {
	t.Helper()
	var rep map[string]any
	if err := json.Unmarshal([]byte(body), &rep); err != nil {
		t.Fatalf("响应不是 JSON：%v\n%s", err, body)
	}
	return rep
}

// TestSettingsFileGetAndSave 覆盖：文件不存在时给出当前生效配置作为初稿，
// 保存后写盘、内存同步，再次读取与保存结果一致。
func TestSettingsFileGetAndSave(t *testing.T) {
	sf := filepath.Join(t.TempDir(), "settings.json")
	s := settingsFileServer(t, sf)

	got := do(t, s, http.MethodGet, "/fs/settings/file", nil, nil)
	if got.code != http.StatusOK {
		t.Fatalf("GET 返回 %d：%s", got.code, got.body)
	}
	rep := decodeReply(t, got.body)
	if rep["persistent"] != true {
		t.Errorf("persistent = %v，期望 true", rep["persistent"])
	}
	if rep["exists"] != false {
		t.Errorf("文件尚不存在时 exists = %v，期望 false", rep["exists"])
	}
	if rep["path"] != sf {
		t.Errorf("path = %v，期望 %s", rep["path"], sf)
	}
	// 文件不存在时应给出可直接编辑的规范文本。
	var draft settingsDoc
	if err := json.Unmarshal([]byte(rep["content"].(string)), &draft); err != nil {
		t.Fatalf("初稿不是合法 JSON：%v", err)
	}
	if draft.Version != settingsDocVersion {
		t.Errorf("初稿 version = %d，期望 %d", draft.Version, settingsDocVersion)
	}

	content := `{
  "version": 5,
  "title": "配置标题",
  "upload_max_size": 1234,
  "edit_max_size": 2345,
  "public_dirs": ["public", "/docs"]
}`
	put := putSettingsFile(t, s, content, nil)
	if put.code != http.StatusOK {
		t.Fatalf("保存返回 %d：%s", put.code, put.body)
	}
	out := decodeReply(t, put.body)
	if out["valid"] != true || out["exists"] != true {
		t.Errorf("保存后 valid/exists = %v/%v，期望 true/true", out["valid"], out["exists"])
	}
	if out["title"] != "配置标题" {
		t.Errorf("title = %v，期望 配置标题", out["title"])
	}

	// 磁盘上的内容必须是规范格式，且字段都在。
	raw, err := os.ReadFile(sf)
	if err != nil {
		t.Fatalf("设置文件没写出来: %v", err)
	}
	var doc settingsDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("写出的文件不是合法 JSON：%v\n%s", err, raw)
	}
	if doc.Title != "配置标题" {
		t.Errorf("磁盘 title = %q", doc.Title)
	}
	if doc.UploadMaxSize == nil || *doc.UploadMaxSize != 1234 {
		t.Errorf("磁盘 upload_max_size = %v", doc.UploadMaxSize)
	}
	if doc.EditMaxSize == nil || *doc.EditMaxSize != 2345 {
		t.Errorf("磁盘 edit_max_size = %v", doc.EditMaxSize)
	}
	wantDirs := []string{"/public", "/docs"}
	if len(doc.PublicDirs) != len(wantDirs) {
		t.Fatalf("公开目录 = %v，期望 %v", doc.PublicDirs, wantDirs)
	}
	for i := range wantDirs {
		if doc.PublicDirs[i] != wantDirs[i] {
			t.Errorf("公开目录[%d] = %q，期望 %q", i, doc.PublicDirs[i], wantDirs[i])
		}
	}

	// 内存里必须同步生效。
	if s.settings.Title() != "配置标题" ||
		s.settings.UploadMaxSize() != 1234 ||
		s.settings.EditMaxSize() != 2345 {
		t.Errorf("内存未同步：title=%q upload=%d edit=%d",
			s.settings.Title(), s.settings.UploadMaxSize(), s.settings.EditMaxSize())
	}

	// 再次 GET 拿到的应是同一份规范文本。
	again := do(t, s, http.MethodGet, "/fs/settings/file", nil, nil)
	if again.code != http.StatusOK {
		t.Fatalf("再次 GET 返回 %d：%s", again.code, again.body)
	}
	if gotContent := decodeReply(t, again.body)["content"]; gotContent != out["content"] {
		t.Errorf("GET 内容与保存响应不一致：\nGET: %v\nPUT: %v", gotContent, out["content"])
	}
}

// TestSettingsFileRejectsInvalidJSON 确认坏输入不会写盘。
func TestSettingsFileRejectsInvalidJSON(t *testing.T) {
	sf := filepath.Join(t.TempDir(), "settings.json")
	s := settingsFileServer(t, sf)

	for _, tc := range []struct {
		name    string
		content string
		want    string
	}{
		{"语法错误", `{ not json`, "JSON"},
		{"顶层不是对象", `[]`, "JSON 对象"},
		{"版本过高", `{"version":99}`, "version"},
		{"编辑上限为零", `{"version":5,"edit_max_size":0}`, "edit_max_size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			put := putSettingsFile(t, s, tc.content, nil)
			if put.code != http.StatusBadRequest {
				t.Fatalf("返回 %d，期望 400：%s", put.code, put.body)
			}
			if !strings.Contains(put.body, tc.want) {
				t.Errorf("错误信息缺少 %q：%s", tc.want, put.body)
			}
			if _, err := os.Stat(sf); !os.IsNotExist(err) {
				t.Errorf("非法内容不应创建/改写设置文件（stat err = %v）", err)
			}
		})
	}
}

// TestSettingsFileIgnoresUnknownFields 覆盖「文件里混入不认识的字段」：
// 编辑器应能打开、能保存，并明确列出被忽略的字段，而不是整份文件报
// 「unknown field」。
func TestSettingsFileIgnoresUnknownFields(t *testing.T) {
	sf := filepath.Join(t.TempDir(), "settings.json")
	raw := `{
  "version": 6,
  "title": "旧标题",
  "not_a_setting": {"x": 1},
  "titel": "拼错了"
}`
	writeFile(t, sf, []byte(raw))
	s := settingsFileServer(t, sf)

	got := do(t, s, http.MethodGet, "/fs/settings/file", nil, nil)
	if got.code != http.StatusOK {
		t.Fatalf("GET 返回 %d：%s", got.code, got.body)
	}
	rep := decodeReply(t, got.body)
	if rep["valid"] != true {
		t.Errorf("带未知字段的文件应可读取，valid = %v（%v）", rep["valid"], rep["parse_error"])
	}
	for _, want := range []string{"not_a_setting", "titel"} {
		if !replyListContains(rep["ignored_fields"], want) {
			t.Errorf("ignored_fields 缺少 %q：%v", want, rep["ignored_fields"])
		}
	}

	// 保存后未知字段按规范格式丢弃，其它字段正常生效。
	content := `{
  "version": 6,
  "title": "新标题",
  "not_a_setting": {"x": 1},
  "titel": "拼错了"
}`
	put := putSettingsFile(t, s, content, nil)
	if put.code != http.StatusOK {
		t.Fatalf("保存返回 %d：%s", put.code, put.body)
	}
	out := decodeReply(t, put.body)
	if out["title"] != "新标题" {
		t.Errorf("title = %v，期望 新标题", out["title"])
	}
	if !replyListContains(out["ignored_fields"], "not_a_setting") {
		t.Errorf("保存响应应列出被忽略的字段：%v", out["ignored_fields"])
	}
	onDisk, err := os.ReadFile(sf)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(onDisk), "not_a_setting") || strings.Contains(string(onDisk), "titel") {
		t.Errorf("规范格式不应保留未识别字段：\n%s", onDisk)
	}

	// 再读一次：文件已经干净，不应再提示 ignored_fields。
	again := decodeReply(t, do(t, s, http.MethodGet, "/fs/settings/file", nil, nil).body)
	if _, ok := again["ignored_fields"]; ok {
		t.Errorf("规范文件不应再有 ignored_fields：%v", again["ignored_fields"])
	}
}

// TestSettingsFileAllowRoots 覆盖 allow_roots 的完整往返：
// 文件里给了就以它为准（换根与加站点范围都跟着变）；保存后持久化；
// 删掉后回到启动默认；空数组表示全部关死。
func TestSettingsFileAllowRoots(t *testing.T) {
	root := t.TempDir()
	// 默认范围是启动根的父目录，这里另选一个不在其中的目录。
	other, err := os.MkdirTemp("", "gofs-allow-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(other) })
	if other, err = fsutil.NormalizePath(other); err != nil {
		t.Fatal(err)
	}

	sf := filepath.Join(t.TempDir(), "settings.json")
	cfg := testConfig(t, root)
	cfg.SettingsFile = sf
	s := newTestServer(t, cfg)

	defaults := s.settings.AllowRoots()
	if len(defaults) == 0 {
		t.Fatal("启动默认范围不应为空")
	}
	defaultBase := defaults[0]

	// 相对路径会被明确拒绝（而不是静默按 CWD 解析）。
	bad := putSettingsFile(t, s, `{"version":6,"allow_roots":["relative/path"]}`, nil)
	if bad.code != http.StatusBadRequest || !strings.Contains(bad.body, "绝对路径") {
		t.Fatalf("相对路径应被拒绝，返回 %d：%s", bad.code, bad.body)
	}

	content := fmt.Sprintf(`{"version":6,"allow_roots":[%q]}`, other)
	put := putSettingsFile(t, s, content, nil)
	if put.code != http.StatusOK {
		t.Fatalf("保存返回 %d：%s", put.code, put.body)
	}
	if got := s.settings.AllowRoots(); !reflect.DeepEqual(got, []string{other}) {
		t.Errorf("AllowRoots = %v，期望 [%s]", got, other)
	}
	if got := s.settings.SiteRoots(); !reflect.DeepEqual(got, []string{other}) {
		t.Errorf("SiteRoots = %v，期望 [%s]", got, other)
	}
	if !s.settings.AllowsRoot(other) {
		t.Errorf("allow_roots 里的目录应可切换")
	}
	if s.settings.AllowsRoot(defaultBase) {
		t.Errorf("文件指定 allow_roots 后，启动默认范围不应再被放行：%s", defaultBase)
	}

	// 常规页拿到的设置响应也应反映新范围（界面提示用）。
	rep := decodeReply(t, do(t, s, http.MethodGet, "/fs/settings", nil, nil).body)
	if !replyListContains(rep["allow_roots"], other) {
		t.Errorf("/fs/settings 的 allow_roots = %v，应包含 %s", rep["allow_roots"], other)
	}
	if !replyListContains(rep["site_roots"], other) {
		t.Errorf("/fs/settings 的 site_roots = %v，应包含 %s", rep["site_roots"], other)
	}
	if rep["site_allow_any"] != false {
		t.Errorf("site_allow_any = %v，期望 false", rep["site_allow_any"])
	}

	// 文件里必须留下 allow_roots；重建实例后仍然生效。
	onDisk, err := os.ReadFile(sf)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(onDisk), `"allow_roots"`) {
		t.Errorf("allow_roots 未落盘：\n%s", onDisk)
	}
	cfg2 := testConfig(t, root)
	cfg2.SettingsFile = sf
	s2 := newTestServer(t, cfg2)
	if got := s2.settings.AllowRoots(); !reflect.DeepEqual(got, []string{other}) {
		t.Errorf("重启后 AllowRoots = %v，期望 [%s]", got, other)
	}

	// 常规页保存其它项（标题）时不能把 allow_roots 弄丢。
	ch := do(t, s2, http.MethodPut, "/fs/settings",
		strings.NewReader(`{"title":"改标题"}`), nil)
	if ch.code != http.StatusOK {
		t.Fatalf("改标题返回 %d：%s", ch.code, ch.body)
	}
	onDisk, err = os.ReadFile(sf)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(onDisk), `"allow_roots"`) {
		t.Errorf("改标题后 allow_roots 丢失：\n%s", onDisk)
	}

	// 删掉 allow_roots：回到启动默认，文件里也不再保留。
	put = putSettingsFile(t, s2, `{"version":6,"title":"改标题"}`, nil)
	if put.code != http.StatusOK {
		t.Fatalf("删除 allow_roots 返回 %d：%s", put.code, put.body)
	}
	if got := s2.settings.AllowRoots(); !reflect.DeepEqual(got, defaults) {
		t.Errorf("删除后 AllowRoots = %v，期望启动默认 %v", got, defaults)
	}
	onDisk, err = os.ReadFile(sf)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(onDisk), `"allow_roots"`) {
		t.Errorf("删除后不应再写 allow_roots：\n%s", onDisk)
	}

	// 显式空数组：不开放换根/加站点，并且作为空数组落盘。
	put = putSettingsFile(t, s2, `{"version":6,"allow_roots":[]}`, nil)
	if put.code != http.StatusOK {
		t.Fatalf("清空 allow_roots 返回 %d：%s", put.code, put.body)
	}
	if got := s2.settings.AllowRoots(); len(got) != 0 {
		t.Errorf("AllowRoots = %v，期望空", got)
	}
	if s2.settings.AllowsRoot(defaultBase) {
		t.Errorf("空 allow_roots 时不应放行任何目录")
	}
	onDisk, err = os.ReadFile(sf)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ReplaceAll(string(onDisk), " ", ""), `"allow_roots":[]`) {
		t.Errorf("空数组也应落盘：\n%s", onDisk)
	}
}

// replyListContains 判断 JSON 响应里的数组是否包含某个字符串。
func replyListContains(v any, want string) bool {
	arr, _ := v.([]any)
	for _, item := range arr {
		if s, _ := item.(string); s == want {
			return true
		}
	}
	return false
}

// TestSettingsFileRejectsSiteEdits 确认站点列表不能通过整份文件保存来增删。
func TestSettingsFileRejectsSiteEdits(t *testing.T) {
	sf := filepath.Join(t.TempDir(), "settings.json")
	s := settingsFileServer(t, sf)

	put := putSettingsFile(t, s, `{"version":5,"sites":[{"path":"/tmp/foo","label":"foo"}]}`, nil)
	if put.code != http.StatusBadRequest {
		t.Fatalf("返回 %d，期望 400：%s", put.code, put.body)
	}
	if !strings.Contains(put.body, "常规") {
		t.Errorf("错误信息应指向「常规」页：%s", put.body)
	}
	if _, err := os.Stat(sf); !os.IsNotExist(err) {
		t.Errorf("被拒绝的保存不应创建设置文件（stat err = %v）", err)
	}
}

// TestSettingsFileListenHotSwap 确认改监听会先重绑再落盘，并如实回传。
func TestSettingsFileListenHotSwap(t *testing.T) {
	sf := filepath.Join(t.TempDir(), "settings.json")
	rl := &fakeRelistener{can: true}
	s := listenServer(t, sf, rl, "--bind", "127.0.0.1", "--port", "8080")

	put := putSettingsFile(t, s, `{"version":5,"listen_port":9000}`, adminSettingsHdr())
	if put.code != http.StatusOK {
		t.Fatalf("返回 %d：%s", put.code, put.body)
	}
	if rl.calls != 1 || rl.gotPort != 9000 {
		t.Errorf("Relistener 调用 %d 次、端口 %d，期望 1 次、9000", rl.calls, rl.gotPort)
	}
	if s.ListenPort() != 9000 {
		t.Errorf("内存端口 = %d，期望 9000", s.ListenPort())
	}
	out := decodeReply(t, put.body)
	if out["listen_changed"] != true {
		t.Errorf("listen_changed = %v，期望 true", out["listen_changed"])
	}
	raw, err := os.ReadFile(sf)
	if err != nil {
		t.Fatalf("设置文件没写出来: %v", err)
	}
	var doc settingsDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.ListenPort == nil || *doc.ListenPort != 9000 {
		t.Errorf("磁盘 listen_port = %v，期望 9000", doc.ListenPort)
	}

	// 没有 Relistener 时必须拒绝，而不是「写进文件等下次启动」。
	sf2 := filepath.Join(t.TempDir(), "settings.json")
	s2 := listenServer(t, sf2, nil, "--bind", "127.0.0.1", "--port", "8080")
	put2 := putSettingsFile(t, s2, `{"version":5,"listen_port":9001}`, adminSettingsHdr())
	if put2.code != http.StatusConflict {
		t.Fatalf("无 Relistener 时返回 %d，期望 409：%s", put2.code, put2.body)
	}
	if _, err := os.Stat(sf2); !os.IsNotExist(err) {
		t.Errorf("被拒绝的保存不应创建设置文件（stat err = %v）", err)
	}
}

// TestSettingsFileLockedStartupParams 确认启动参数显式给定、会压过文件的项，
// 在文件里写另一个值时直接报错（而不是保存成功但重启后静默回退）。
func TestSettingsFileLockedStartupParams(t *testing.T) {
	sf := filepath.Join(t.TempDir(), "settings.json")
	cfg := testConfig(t, t.TempDir(), "--path-prefix", "/files")
	cfg.SettingsFile = sf
	s := newTestServer(t, cfg)

	// 带前缀部署时，接口本身也在这个前缀下。
	target := "/files/fs/settings/file"
	rep := do(t, s, http.MethodPut, target,
		strings.NewReader(`{"content":"{\"version\":5,\"path_prefix\":\"/other\"}"}`), nil)
	if rep.code != http.StatusBadRequest {
		t.Fatalf("返回 %d，期望 400：%s", rep.code, rep.body)
	}
	if !strings.Contains(rep.body, "path_prefix") {
		t.Errorf("错误信息应指出 path_prefix：%s", rep.body)
	}

	// 与启动参数一致的值可以保存。
	ok := do(t, s, http.MethodPut, target,
		strings.NewReader(`{"content":"{\"version\":5,\"path_prefix\":\"/files\"}"}`), nil)
	if ok.code != http.StatusOK {
		t.Fatalf("相同前缀应可保存，返回 %d：%s", ok.code, ok.body)
	}

	// 监听：端口被启动参数锁定后，文件不能改成另一个值。
	sf2 := filepath.Join(t.TempDir(), "settings.json")
	cfg2 := testConfig(t, t.TempDir())
	cfg2.SettingsFile = sf2
	cfg2.Port = 9090
	cfg2.PortSet = true
	s2 := newTestServer(t, cfg2)
	rep2 := putSettingsFile(t, s2, `{"version":5,"listen_port":9999}`, nil)
	if rep2.code != http.StatusBadRequest {
		t.Fatalf("返回 %d，期望 400：%s", rep2.code, rep2.body)
	}
	if !strings.Contains(rep2.body, "listen_port") {
		t.Errorf("错误信息应指出 listen_port：%s", rep2.body)
	}
}

// TestSettingsFileLockedParamsAllowCurrentValue 确认启动参数锁定的项
// 可以原样保存当前生效值 —— 否则在常规页改过前缀/端口后，配置文件页
// 连改个标题都会被这两项拦住。
func TestSettingsFileLockedParamsAllowCurrentValue(t *testing.T) {
	sf := filepath.Join(t.TempDir(), "settings.json")
	cfg := testConfig(t, t.TempDir(), "--path-prefix", "/files")
	cfg.SettingsFile = sf
	s := newTestServer(t, cfg)

	// 常规页允许在启动参数锁定的情况下改「本轮运行」的前缀。
	ch := do(t, s, http.MethodPut, "/files/fs/settings",
		strings.NewReader(`{"path_prefix":"/data"}`), nil)
	if ch.code != http.StatusOK {
		t.Fatalf("改前缀返回 %d：%s", ch.code, ch.body)
	}

	// 配置文件里保留当前生效的 /data，保存不该被「启动参数优先」拒绝。
	put := do(t, s, http.MethodPut, "/data/fs/settings/file",
		strings.NewReader(`{"content":"{\"version\":5,\"path_prefix\":\"/data\",\"title\":\"改标题\"}"}`), nil)
	if put.code != http.StatusOK {
		t.Fatalf("原样保存当前前缀返回 %d：%s", put.code, put.body)
	}
	if s.settings.Title() != "改标题" {
		t.Errorf("title = %q，期望 改标题", s.settings.Title())
	}
	if s.PathPrefix() != "/data" {
		t.Errorf("前缀 = %q，期望 /data", s.PathPrefix())
	}

	// 监听同理：先由常规页改到 9000，再原样保存时不应再次重绑。
	sf2 := filepath.Join(t.TempDir(), "settings.json")
	rl := &fakeRelistener{can: true}
	cfg2 := testConfig(t, t.TempDir())
	cfg2.SettingsFile = sf2
	cfg2.Port = 9090
	cfg2.PortSet = true
	cfg2.Relistener = rl
	s2 := newTestServer(t, cfg2)
	ch2 := do(t, s2, http.MethodPut, "/fs/settings",
		strings.NewReader(`{"listen_port":9000}`), nil)
	if ch2.code != http.StatusOK {
		t.Fatalf("改端口返回 %d：%s", ch2.code, ch2.body)
	}
	if rl.calls != 1 {
		t.Fatalf("Relistener 调用 %d 次，期望 1", rl.calls)
	}

	put2 := putSettingsFile(t, s2, `{"version":5,"listen_port":9000,"title":"改标题2"}`, nil)
	if put2.code != http.StatusOK {
		t.Fatalf("原样保存当前端口返回 %d：%s", put2.code, put2.body)
	}
	if rl.calls != 1 {
		t.Errorf("原样保存不应再次重绑，Relistener 共调用 %d 次", rl.calls)
	}
	if s2.ListenPort() != 9000 || s2.settings.Title() != "改标题2" {
		t.Errorf("保存后 port=%d title=%q", s2.ListenPort(), s2.settings.Title())
	}
}

// TestSettingsFileMemoryOnly 确认 --settings-file "" 时只读可看、写入被拒绝。
func TestSettingsFileMemoryOnly(t *testing.T) {
	cfg := testConfig(t, t.TempDir())
	cfg.SettingsFile = ""
	s := newTestServer(t, cfg)

	got := do(t, s, http.MethodGet, "/fs/settings/file", nil, nil)
	if got.code != http.StatusOK {
		t.Fatalf("GET 返回 %d：%s", got.code, got.body)
	}
	rep := decodeReply(t, got.body)
	if rep["persistent"] != false {
		t.Errorf("persistent = %v，期望 false", rep["persistent"])
	}
	if rep["content"] == "" {
		t.Errorf("只存内存时也应返回当前生效配置作为初稿")
	}

	put := putSettingsFile(t, s, `{"version":5}`, nil)
	if put.code != http.StatusConflict {
		t.Fatalf("返回 %d，期望 409：%s", put.code, put.body)
	}
}

// TestSettingsFileCorruptCanBeFixed 确认坏文件仍可在页面上读到原文并修好。
func TestSettingsFileCorruptCanBeFixed(t *testing.T) {
	sf := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(sf, []byte(`{ broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := settingsFileServer(t, sf)

	got := do(t, s, http.MethodGet, "/fs/settings/file", nil, nil)
	if got.code != http.StatusOK {
		t.Fatalf("GET 返回 %d：%s", got.code, got.body)
	}
	rep := decodeReply(t, got.body)
	if rep["valid"] != false {
		t.Errorf("valid = %v，期望 false", rep["valid"])
	}
	if rep["content"] != `{ broken` {
		t.Errorf("应返回原文以便修复，得到 %q", rep["content"])
	}
	if !strings.Contains(rep["parse_error"].(string), "JSON") {
		t.Errorf("应给出解析错误：%v", rep["parse_error"])
	}

	put := putSettingsFile(t, s, `{"version":5,"title":"修好了"}`, nil)
	if put.code != http.StatusOK {
		t.Fatalf("修复后保存返回 %d：%s", put.code, put.body)
	}
	if s.settings.Title() != "修好了" {
		t.Errorf("内存 title = %q，期望 修好了", s.settings.Title())
	}
}

// TestSettingsFileRequiresAdmin 确认无管理权限时读写都被拒绝。
func TestSettingsFileRequiresAdmin(t *testing.T) {
	cfg := testConfigDefaultPolicy(t, t.TempDir())
	s := newTestServer(t, cfg)

	for _, method := range []string{http.MethodGet, http.MethodPut} {
		got := do(t, s, method, "/fs/settings/file", strings.NewReader(`{"content":"{}"}`), nil)
		if got.code != http.StatusForbidden {
			t.Errorf("%s 返回 %d，期望 403：%s", method, got.code, got.body)
		}
	}
}
