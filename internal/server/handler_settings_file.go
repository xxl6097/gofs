package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/xxl6097/gofs/internal/config"
	"github.com/xxl6097/gofs/internal/fsutil"
)

// 配置文件（settings.json）在线编辑接口。
//
// 为什么单独开一个接口而不是并进 /fs/settings：常规页提交的是「改动项」
// （patch），这里提交的是**整份文件**。两者的校验与生效方式不同，混在一个
// 请求体里只会让「没传某个字段」的语义打架。
//
// 安全边界与常规页一致：只有对服务根有读写权限的账号（requireAdmin）能读写。

const (
	// settingsFileMaxBytes 是设置文件内容的上限。settings.json 只存少量
	// 结构化字段，正常几 KB；给 1 MiB 已远超实际需要，又不至于让一次
	// 粘贴把内存与写盘撑爆。
	settingsFileMaxBytes = 1 << 20
	// settingsFileBodyMax 是请求体上限。content 是 JSON 字符串，最坏情况下
	// 每个字符都要转义（引号、换行、反斜杠），所以留出两倍加余量。
	settingsFileBodyMax = settingsFileMaxBytes*2 + 64<<10
)

// settingsFileReply 是配置文件接口的响应。
//
// GET 返回磁盘上的原文（文件不存在/只存内存时给当前生效值的规范文本）；
// PUT 额外带上本次保存的生效结果，供前端决定是否跳转。
type settingsFileReply struct {
	// Path 为设置文件路径；空表示 --settings-file ""（只存内存）。
	Path string `json:"path"`
	// Persistent 表示当前部署是否会把设置写入文件。
	Persistent bool `json:"persistent"`
	// Exists 表示文件当前是否存在（PUT 成功后恒为 true）。
	Exists bool `json:"exists"`
	// Valid 表示 Content 是否为可解析的设置 JSON。
	Valid bool `json:"valid"`
	// ParseError 在 Valid=false 时给出原因，便于用户在编辑器里修正。
	ParseError string `json:"parse_error,omitempty"`
	// IgnoredFields 是文件里出现、但不属于设置文件格式的顶层字段。
	// 它们不影响读取，保存时按规范格式丢弃 —— 这里列出来是为了让用户
	// 知道「为什么保存后这些字段没了」。典型例子：把 GET /fs/settings
	// 的响应（带 allow_roots）整段粘进编辑器。
	IgnoredFields []string `json:"ignored_fields,omitempty"`
	// Content 为文件原文（GET）或保存后的规范文本（PUT）。
	Content string `json:"content"`

	// 以下为当前生效值，供前端确认「这份文件会改掉什么」。
	Title         string   `json:"title"`
	UploadMaxSize int64    `json:"upload_max_size"`
	EditMaxSize   int64    `json:"edit_max_size"`
	PublicDirs    []string `json:"public_dirs"`
	AllowRoots    []string `json:"allow_roots"`
	PathPrefix    string   `json:"path_prefix"`
	ListenAddr    string   `json:"listen_addr"`
	ListenPort    int      `json:"listen_port"`

	// PathPrefixChanged / ListenChanged 仅 PUT 时可能出现：
	// 前者表示访问前缀变了（前端应跳到新前缀），后者表示监听已热切换。
	PathPrefixChanged bool   `json:"path_prefix_changed,omitempty"`
	ListenChanged     bool   `json:"listen_changed,omitempty"`
	ListenJumpURL     string `json:"listen_jump_url,omitempty"`
}

func (s *Server) handleSettingsFile(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !s.requireAdmin(w, r) {
			return
		}
		rep, err := s.readSettingsFile()
		if err != nil {
			http.Error(w, "500 Internal Server Error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.writeJSON(w, rep)
	case http.MethodPut, http.MethodPost:
		if !s.requireAdmin(w, r) {
			return
		}
		s.updateSettingsFile(w, r)
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT, POST")
		http.Error(w, "405 Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

// settingsFileState 收集当前生效值（不含文件内容）。
func (s *Server) settingsFileState() settingsFileReply {
	path := s.settings.filePath()
	dirs := s.settings.PublicDirs()
	if dirs == nil {
		// 显式给空数组而不是 null：前端不必为「没有公开目录」写两套分支。
		dirs = []string{}
	}
	roots := s.settings.AllowRoots()
	if roots == nil {
		roots = []string{}
	}
	return settingsFileReply{
		Path:          path,
		Persistent:    path != "",
		Valid:         true,
		Title:         s.settings.Title(),
		UploadMaxSize: s.settings.UploadMaxSize(),
		EditMaxSize:   s.settings.EditMaxSize(),
		PublicDirs:    dirs,
		AllowRoots:    roots,
		PathPrefix:    s.settings.PathPrefix(),
		ListenAddr:    s.settings.ListenBind(),
		ListenPort:    s.settings.ListenPort(),
	}
}

// readSettingsFile 读取磁盘上的设置文件。
//
// 三种「没有原文」的情况都回退到当前生效值的规范文本，让编辑器打开就能用：
//   - --settings-file ""（只存内存）；
//   - 文件还不存在；
//   - 文件存在但内容损坏 —— 这种情况仍返回原文（Valid=false），让用户能
//     在页面里直接修复，而不是只看到一句「读取失败」。
func (s *Server) readSettingsFile() (settingsFileReply, error) {
	rep := s.settingsFileState()
	path := rep.Path
	if path == "" {
		raw, err := s.settings.canonicalContent()
		if err != nil {
			return rep, err
		}
		rep.Content = string(raw)
		return rep, nil
	}

	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			raw, cerr := s.settings.canonicalContent()
			if cerr != nil {
				return rep, cerr
			}
			rep.Content = string(raw)
			return rep, nil
		}
		return rep, fmt.Errorf("读取设置文件失败：%w", err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, settingsFileMaxBytes+1))
	if err != nil {
		return rep, fmt.Errorf("读取设置文件失败：%w", err)
	}
	if len(raw) > settingsFileMaxBytes {
		return rep, fmt.Errorf("设置文件超过 %d 字节，请在磁盘上直接处理", settingsFileMaxBytes)
	}

	rep.Exists = true
	rep.Content = string(raw)
	if _, ignored, perr := decodeSettingsDoc(raw); perr != nil {
		rep.Valid = false
		rep.ParseError = perr.Error()
	} else {
		rep.IgnoredFields = ignored
	}
	return rep, nil
}

// updateSettingsFile 校验并保存整份设置文件。
//
// 生效方式与常规页一致：能热改的立即生效（标题、上限、公开目录、前缀、
// 监听），需要重启的项（站点）在这里不做批量替换，要求保持原样。
// 把监听放在最前面执行：它最可能失败（端口被占用），失败时其它项都还没动。
func (s *Server) updateSettingsFile(w http.ResponseWriter, r *http.Request) {
	path := s.settings.filePath()
	if path == "" {
		http.Error(w, "409 Conflict: 当前未配置设置文件（--settings-file 为空），设置只保存在内存中，无法写入",
			http.StatusConflict)
		return
	}

	var req struct {
		Content string `json:"content"`
	}
	resetRead := withBodyReadDeadline(w, apiBodyReadTimeout)
	defer resetRead()
	dec := json.NewDecoder(io.LimitReader(r.Body, settingsFileBodyMax))
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "400 Bad Request: 请求体必须是 {\"content\": \"…\"}", http.StatusBadRequest)
		return
	}
	if len(req.Content) > settingsFileMaxBytes {
		http.Error(w, fmt.Sprintf("400 Bad Request: 配置内容超过 %d 字节", settingsFileMaxBytes),
			http.StatusBadRequest)
		return
	}

	doc, ignoredFields, err := decodeSettingsDoc([]byte(req.Content))
	if err != nil {
		http.Error(w, "400 Bad Request: "+err.Error(), http.StatusBadRequest)
		return
	}

	// sites 的增删会改变挂载表（URL 路由），而「立即生效」的批量替换一旦
	// 中途失败很难回退干净；现有实现只对「单条增删」做了完整校验。
	// 所以这里要求它与当前运行期记录一致，把增删留给「常规」页。
	if !sameSiteRecords(doc.Sites, s.settings.Sites()) {
		http.Error(w, "400 Bad Request: 站点的增删请使用「常规」页；配置文件里请保留当前 sites 列表不变",
			http.StatusBadRequest)
		return
	}

	values, err := s.resolveSettingsDoc(doc)
	if err != nil {
		http.Error(w, "400 Bad Request: "+err.Error(), http.StatusBadRequest)
		return
	}

	// 监听地址的变更必须先真正绑成功，再写进内存/文件 —— 顺序见 changeListen。
	oldPrefix := s.settings.PathPrefix()
	oldAddr := config.ListenAddr(s.settings.ListenBind(), s.settings.ListenPort())
	listenChanged := values.listenBind != s.settings.ListenBind() ||
		values.listenPort != s.settings.ListenPort()
	var jump string
	if listenChanged {
		if !s.listenEditable() {
			http.Error(w, "409 Conflict: 本服务未启用运行期改监听地址"+
				"（未注入 Relistener，或以库方式嵌入由宿主监听）", http.StatusConflict)
			return
		}
		// 与 changeListen 同一条兜底：路径上已有普通文件/目录时拒绝覆盖。
		if strings.HasPrefix(values.listenBind, "/") {
			if fi, lerr := os.Lstat(values.listenBind); lerr == nil && fi.Mode()&os.ModeSocket == 0 {
				http.Error(w, fmt.Sprintf("400 Bad Request: %s 已存在且不是 socket，拒绝覆盖", values.listenBind),
					http.StatusBadRequest)
				return
			}
		}
		addr, rerr := s.cfg.Relistener.Relisten(r.Context(), values.listenBind, values.listenPort)
		if rerr != nil {
			s.logger.Errorf("切换监听地址失败（旧地址 %s 未受影响）: %v", oldAddr, rerr)
			http.Error(w, "400 Bad Request: "+rerr.Error(), http.StatusBadRequest)
			return
		}
		jump = listenJumpURL(r, values.pathPrefix, oldAddr, addr)
	}

	if err := s.settings.replaceAll(values); err != nil {
		s.logger.Errorf("配置文件落盘失败: %v", err)
		http.Error(w, "500 Internal Server Error: 设置已生效，但写入设置文件失败："+err.Error(),
			http.StatusInternalServerError)
		return
	}

	if values.pathPrefix != oldPrefix {
		s.migrateSessionCookie(w, r, oldPrefix, values.pathPrefix)
	}
	s.logger.Infof("配置文件已保存：%s", path)

	rep := s.settingsFileState()
	raw, err := s.settings.canonicalContent()
	if err != nil {
		http.Error(w, "500 Internal Server Error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	rep.Content = string(raw)
	rep.Exists = true
	rep.Valid = true
	rep.IgnoredFields = ignoredFields
	rep.PathPrefixChanged = values.pathPrefix != oldPrefix
	rep.ListenChanged = listenChanged
	rep.ListenJumpURL = jump
	s.writeJSON(w, rep)
}

// resolveSettingsDoc 把文件内容换算成一组可生效的运行期取值。
//
// 缺省语义与启动加载保持一致：
//   - title 为空 → 启动参数的标题；
//   - 两个上限缺省 → 启动参数的值；
//   - path_prefix / listen_* 缺省 → 启动参数的值；
//   - 启动参数显式给过的项压过文件 —— 这时文件里写另一个值会被拒绝，
//     而不是「保存成功但重启后静默回退」。
func (s *Server) resolveSettingsDoc(doc settingsDoc) (settingsValues, error) {
	v := settingsValues{
		title:         s.cfg.Title,
		uploadMaxSize: s.cfg.UploadMaxSize,
		editMaxSize:   s.cfg.EditMaxSize,
		pathPrefix:    s.cfg.PathPrefix,
		listenBind:    s.cfg.Bind,
		listenPort:    s.cfg.Port,
		sites:         append([]siteRecord(nil), doc.Sites...),
		allowRoots:    s.settings.DefaultAllowRoots(),
		siteRoots:     s.settings.DefaultSiteRoots(),
	}
	if strings.TrimSpace(v.title) == "" {
		v.title = config.DefaultTitle
	}

	if t := strings.TrimSpace(doc.Title); t != "" {
		title, err := normalizeTitle(doc.Title)
		if err != nil {
			return v, err
		}
		v.title = title
	}
	if doc.UploadMaxSize != nil {
		if *doc.UploadMaxSize < 0 {
			return v, errors.New("upload_max_size 不能为负数（0 表示不限制）")
		}
		v.uploadMaxSize = *doc.UploadMaxSize
	}
	if doc.EditMaxSize != nil {
		// 与常规页、启动参数一致：编辑上限没有「不限制」这一档。
		if *doc.EditMaxSize <= 0 {
			return v, errors.New("edit_max_size 必须为正整数")
		}
		v.editMaxSize = *doc.EditMaxSize
	}

	if doc.PathPrefix != nil {
		prefix, err := config.NormalizePathPrefix(*doc.PathPrefix)
		if err != nil {
			return v, fmt.Errorf("path_prefix 非法：%w", err)
		}
		// 启动参数显式给过前缀时它压过文件。允许把**当前生效值**原样
		// 写回（常规页可能在本轮运行里改过它），否则用户只改标题也会
		// 被这一项拦住；但一个新的、重启后不会生效的值仍然拒绝。
		if s.cfg.PathPrefix != "" && prefix != s.cfg.PathPrefix &&
			prefix != s.settings.PathPrefix() {
			return v, fmt.Errorf("启动参数 --path-prefix 已指定 %q，文件里的 path_prefix 不会生效",
				s.cfg.PathPrefix)
		}
		v.pathPrefix = prefix
	}

	if doc.ListenBind != nil {
		bind := strings.TrimSpace(*doc.ListenBind)
		switch {
		case !s.cfg.BindSet:
			v.listenBind = bind
		case bind == s.cfg.Bind:
			// 与启动参数一致，保持默认即可。
		case bind != s.settings.ListenBind():
			return v, fmt.Errorf("启动参数已指定监听地址 %q，文件里的 listen_bind 不会生效", s.cfg.Bind)
		default:
			// 与当前生效值一致：允许原样写回。
			v.listenBind = bind
		}
	}
	if doc.ListenPort != nil {
		switch {
		case !s.cfg.PortSet:
			v.listenPort = *doc.ListenPort
		case *doc.ListenPort == s.cfg.Port:
			// 与启动参数一致。
		case *doc.ListenPort != s.settings.ListenPort():
			return v, fmt.Errorf("启动参数已指定监听端口 %d，文件里的 listen_port 不会生效", s.cfg.Port)
		default:
			// 与当前生效值一致：允许原样写回。
			v.listenPort = *doc.ListenPort
		}
	}

	// 只有真的要换监听时才校验：已有部署可能用 --bind host:port 这种
	// 「端口写在地址里」的写法，NormalizeListen 会拒绝它；文件没改这一项时，
	// 没有理由因为旧写法让整份配置保存不了。
	if v.listenBind != s.settings.ListenBind() || v.listenPort != s.settings.ListenPort() {
		bind, port, err := config.NormalizeListen(v.listenBind, v.listenPort)
		if err != nil {
			return v, err
		}
		if !unixSocketPathUsable(bind) {
			return v, fmt.Errorf("listen_bind 指向的 %q 已存在且不是 socket", bind)
		}
		v.listenBind, v.listenPort = bind, port
	}

	// 换根/加站点范围：文件里有 allow_roots 时以它为准，缺省用启动默认
	// （启动根的父目录 + --root-allow）。两者都同时作用于加站点，与
	// --root-allow 的语义保持一致。
	if doc.AllowRoots != nil {
		roots, err := normalizeAllowRootsStrict(*doc.AllowRoots)
		if err != nil {
			return v, fmt.Errorf("allow_roots 非法：%w", err)
		}
		v.allowRoots = roots
		v.siteRoots = copyStrings(roots)
		v.allowRootsFromFile = true
	}

	v.publicDirs = cleanSettingsPublicDirs(doc.PublicDirs)
	return v, nil
}

// cleanSettingsPublicDirs 归一化公开目录：去空白、补前导斜杠、去重。
//
// 与 runtimeSettings.SetPublicDirs 同一套口径 —— 手工改写文件时写个
// 不带前导斜杠的 "public" 也能被正常接受。
func cleanSettingsPublicDirs(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		d := strings.TrimSpace(raw)
		if d == "" {
			continue
		}
		c := fsutil.CleanURLPath(d)
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}

// knownSettingsDocFields 是 settings.json 支持的顶层字段。
//
// 不在表里的字段不当作错误：它们可能来自更新/更旧版本，或者用户把
// GET /fs/settings 的响应（带 allow_roots 这类派生字段）整段粘了进来。
// 这些字段读的时候忽略、保存时按规范格式丢弃，并在响应里列出来。
var knownSettingsDocFields = map[string]struct{}{
	"version":         {},
	"title":           {},
	"sites":           {},
	"upload_max_size": {},
	"edit_max_size":   {},
	"path_prefix":     {},
	"listen_bind":     {},
	"listen_port":     {},
	"public_dirs":     {},
	"allow_roots":     {},
}

// decodeSettingsDoc 解析一份设置文件，返回文档与「被忽略的顶层字段」。
//
// 只对已知字段做类型校验；未知字段不再直接报错（早先的 DisallowUnknownFields
// 会让一份带 allow_roots 的文件整份打不开，而那只是接口派生字段）。
// 拼错的字段名仍会被列进 ignored，用户能在界面上看到提示。
func decodeSettingsDoc(raw []byte) (settingsDoc, []string, error) {
	var doc settingsDoc
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return doc, nil, errors.New("配置内容为空（至少应是一个 JSON 对象，例如 {}）")
	}
	if trimmed[0] != '{' {
		return doc, nil, errors.New("顶层必须是一个 JSON 对象")
	}

	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&fields); err != nil {
		return doc, nil, fmt.Errorf("JSON 解析失败：%w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return doc, nil, errors.New("顶层只能有一个 JSON 对象")
	}

	known := make(map[string]json.RawMessage, len(fields))
	var ignored []string
	for k, v := range fields {
		if _, ok := knownSettingsDocFields[k]; ok {
			known[k] = v
		} else {
			ignored = append(ignored, k)
		}
	}
	sort.Strings(ignored)

	if len(known) > 0 {
		// 先过滤掉未知字段再解码：未知字段可能是任意 JSON，混在一起
		// 会让类型错误指向它们，反而掩盖真正的问题。
		buf, err := json.Marshal(known)
		if err != nil {
			return doc, ignored, err
		}
		// 这里不用 DisallowUnknownFields：顶层未知字段已经单独收走了；
		// sites 内部若混入未知字段，按忽略处理更宽容。
		if err := json.Unmarshal(buf, &doc); err != nil {
			return doc, ignored, fmt.Errorf("JSON 解析失败：%w", err)
		}
	}
	if doc.Version < 0 || doc.Version > settingsDocVersion {
		return doc, ignored, fmt.Errorf("不支持的 version %d（本版本最高 %d）", doc.Version, settingsDocVersion)
	}
	return doc, ignored, nil
}

// sameSiteRecords 比较两组站点记录（忽略顺序，因为顺序不影响 URL）。
func sameSiteRecords(a, b []siteRecord) bool {
	if len(a) != len(b) {
		return false
	}
	type rec struct{ path, label string }
	counts := make(map[rec]int, len(b))
	for _, r := range b {
		counts[rec{r.Path, r.Label}]++
	}
	for _, r := range a {
		k := rec{r.Path, r.Label}
		if counts[k] == 0 {
			return false
		}
		counts[k]--
	}
	return true
}
