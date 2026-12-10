package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/xxl6097/gofs/internal/config"
	"github.com/xxl6097/gofs/internal/fsutil"
)

// runtimeSettings 保存「运行期可以修改、且会被并发读取」的设置。
//
// 为什么不能直接改 cfg 里的字段：cfg 是启动时构造好后被所有请求共享的，
// 在请求处理中途写它会造成数据竞争（Go 的 race detector 会直接报错）。
// 所以这些可变的取值单独抽出来，用锁保护。
//
// 目前有四处：
//   - 站点标题（浏览器标签页与顶栏品牌名）
//   - 单文件上传上限
//   - 在线编辑的大小上限
//   - 访问路径前缀
//   - 允许切换服务根目录的范围（由启动参数推导，运行期不变）
//
// 前四项都会落盘（见 saveSettings）。**但不是无条件写**：值与启动参数
// 相同时不写磁盘（见 saveSettings 的说明）—— 那样运维之后改启动参数
// 仍然生效，不会被一个「其实等于默认值」的旧记录压住。
//
// 服务根目录的切换仍然**不落盘**：那是「这个部署该服务哪个目录」的声明，
// 属于启动参数，不该被一次页面操作固化。
type runtimeSettings struct {
	cfg *config.Config

	// writeMu 把「改内存 + 落盘」整段串起来（见 mutate）。
	//
	// 与 mu 分开是刻意的：mu 保护**单个字段**的读写，读路径（每请求都要读
	// PathPrefix）必须保持无阻塞；而这个锁只在设置写入时短暂持有，
	// 里面确实有文件 IO，绝不能让它挡住请求。
	writeMu sync.Mutex

	mu            sync.RWMutex
	uploadMaxSize int64
	editMaxSize   int64
	title         string
	// pathPrefix 是当前生效的访问路径前缀（"" 或 "/xxx"）。
	pathPrefix string
	// listenBind / listenPort 是当前生效的监听地址与端口。
	//
	// 权威值存在这里（而不是 cfg）有两个原因：一是 cfg 启动后不可写
	// （见上面的说明）；二是只有这里能落盘，于是「重启后还在」成立。
	// 根包建监听时也是来问这里（Server.ListenBind/ListenPort），
	// 不另存一份，免得两个来源各说各话。
	listenBind string
	listenPort int
	// sites 是运行期新增的附加站点（持久化的那份）。
	sites []siteRecord

	// settingsFile 是标题的持久化路径；空表示只存内存。
	settingsFile string

	// allowRoots 是「允许把服务根目录切换到哪些地方」的前缀列表。
	//
	// 启动默认是「启动根的父目录 + --root-allow」；settings.json 里给了
	// allow_roots 时以文件为准。它可以在运行期通过「配置文件」页修改，
	// 所以读写都要持 mu。
	allowRoots []string
	// allowRootsFromFile 表示 allowRoots/siteRoots 来自 settings.json 的
	// allow_roots（而不是启动默认）。写盘时据此决定是否保留这一项：
	// 文件里原本有就继续写，没有就不凭空加。
	allowRootsFromFile bool

	// siteRoots 是加站点时的白名单前缀。
	//
	// 启动默认是 --root-allow；文件里的 allow_roots 会同时设置它（与
	// --root-allow 同时约束换根与加站点的语义一致）。为空时 AllowsSite
	// 回退到 allowRoots。
	siteRoots []string

	// defaultAllowRoots / defaultSiteRoots 是启动时的默认范围，之后不变。
	//
	// 文件里没有 allow_roots 时作为缺省值；文件里有、随后又被删掉时，
	// 也回落到这里（与「删掉字段 = 恢复启动默认」的语义一致）。
	defaultAllowRoots []string
	defaultSiteRoots  []string

	// allowAnySite 对应 --allow-any-site：显式承担”管理员可挂载主机任意目录”。
	allowAnySite bool
	// publicDirs 是无需登录即可只读访问的路径前缀列表。
	publicDirs []string
}

// mutate 串行化一次「改内存 + 落盘」。
//
// ⚠️ 所有 Set* 都必须走它。直接「先改字段、再 saveSettings」有两个问题，
// 合起来会让改动从磁盘上消失：
//
//   - saveSettings 是「读一份快照 → 写文件」，两次并发保存的读取会互相跨越；
//   - 于是后写的那份可能读到的是**旧值**，把先写的那份整个盖掉。
//     内存里两个改动都在，文件里少一个 —— 重启后静默回退，没人会察觉。
//
// 加锁之后「最后一次写盘」必定持有最新的内存状态（保存顺序与状态一致）。
// 这条有并发用例钉着：TestSettingsConcurrentSaveKeepsAllFields。
func (s *runtimeSettings) mutate(fn func()) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	fn()
	return s.saveSettings()
}

// Title 返回当前站点标题。
func (s *runtimeSettings) Title() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.title
}

// SetTitle 修改站点标题并落盘。
//
// 落盘失败不影响本次生效（内存里已经是新值），但要把错误回给调用方 ——
// 否则管理员会以为「设好了」，重启后才发现又变回去了。
func (s *runtimeSettings) SetTitle(v string) error {
	return s.mutate(func() {
		s.mu.Lock()
		s.title = v
		s.mu.Unlock()
	})
}

// PathPrefix 返回当前生效的访问路径前缀（"" 表示服务在根）。
//
// 每次请求都要读它（withPathPrefix、cookie Path、链接生成），所以走 RLock ——
// 与其它设置项共用同一把锁，改前缀的频率远低于读它的频率。
func (s *runtimeSettings) PathPrefix() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pathPrefix
}

// SetPathPrefix 修改访问路径前缀并落盘。
//
// 调用方必须先用 config.NormalizePathPrefix 归一化并校验：这里不做校验，
// 是因为启动参数那条路径也走同一个函数，两处各校验一次容易走岔。
func (s *runtimeSettings) SetPathPrefix(v string) error {
	return s.mutate(func() {
		s.mu.Lock()
		s.pathPrefix = v
		s.mu.Unlock()
	})
}

// ListenBind 返回当前生效的监听地址（"" 表示所有网卡，"/" 开头为 unix socket）。
func (s *runtimeSettings) ListenBind() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.listenBind
}

// ListenPort 返回当前生效的监听端口。
func (s *runtimeSettings) ListenPort() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.listenPort
}

// SetListen 记下新的监听地址与端口并落盘。
//
// ⚠️ 调用方必须**先**把监听真正建起来（Relistener.Relisten）再调它：
// 反过来的话，一个建不起来的地址会被写进文件，下次重启就起不来了 ——
// 那正是「把服务改坏」最难看的一种。
func (s *runtimeSettings) SetListen(bind string, port int) error {
	return s.mutate(func() {
		s.mu.Lock()
		s.listenBind = bind
		s.listenPort = port
		s.mu.Unlock()
	})
}

// settingsDocVersion 是设置文件当前格式版本（见 settingsDoc 的版本说明）。
const settingsDocVersion = 6

// settingsDoc 是设置文件的磁盘格式。
//
// 带 version 是为了以后加字段时能识别旧文件：
//
//	1 只有 title
//	2 起多了 sites（运行期新增的附加站点）
//	3 起多了两个上限（upload_max_size / edit_max_size）
//	4 起多了 path_prefix
//	5 起多了 listen_bind / listen_port
//	6 起多了 allow_roots（运行期可配置的换根/加站点范围）
//
// 两个上限用**指针**：上传上限的 0 是有意义的取值（不限制），
// 用零值当「没存过」会把「不限制」读成「没设置」。
//
// path_prefix、listen_bind、listen_port 同样用指针：空串与 0 都是合法取值
// （服务在根、所有网卡、系统分配端口），用零值当「没存过」就分不出
// 「显式改成空」与「文件里压根没这项」。
type settingsDoc struct {
	Version int          `json:"version"`
	Title   string       `json:"title,omitempty"`
	Sites   []siteRecord `json:"sites,omitempty"`
	// 只在「与启动参数不同」时才写（见 saveSettings）。
	UploadMaxSize *int64  `json:"upload_max_size,omitempty"`
	EditMaxSize   *int64  `json:"edit_max_size,omitempty"`
	PathPrefix    *string `json:"path_prefix,omitempty"`
	// 与 path_prefix 同一口径：启动参数显式给过就压过文件里的值。
	ListenBind *string `json:"listen_bind,omitempty"`
	ListenPort *int    `json:"listen_port,omitempty"`
	// 公开目录：运行时可修改，会落盘。
	PublicDirs []string `json:"public_dirs,omitempty"`
	// 可切换/可挂载范围：文件里存在时以它为准；缺省用启动默认
	// （启动根的父目录 + --root-allow）。空数组表示不开放换根与加站点。
	// 用指针是为了区分「文件里没这项」与「显式清空」。
	AllowRoots *[]string `json:"allow_roots,omitempty"`
}

// siteRecord 是一个持久化的附加站点。
//
// 只存**运行期新增**的站点：启动时用命令行给的附加目录仍由命令行说了算
// （去掉那个参数就等于去掉站点）。记 label 是为了让书签跨重启仍然有效。
type siteRecord struct {
	Path  string `json:"path"`
	Label string `json:"label"`
}

// loadSettings 读取设置文件（标题 + 附加站点）。
//
// 读不到（文件不存在 / 内容损坏 / 路径为空）一律**保留启动参数给的默认值**，
// 不报错、也不让服务起不来：一个坏掉的设置文件不该影响整个服务可用。
func (s *runtimeSettings) loadSettings() {
	path := s.settingsFile
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var doc settingsDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return
	}
	if t := strings.TrimSpace(doc.Title); t != "" {
		s.title = t
	}
	s.sites = append([]siteRecord(nil), doc.Sites...)
	// 文件里的值优先于启动参数 —— 与标题、站点同一个口径。
	// 上传上限 0 是合法值（不限制），所以只判「有没有存过」。
	if doc.UploadMaxSize != nil {
		s.uploadMaxSize = *doc.UploadMaxSize
	}
	// 编辑上限没有「不限制」这一档：文件里被手工写成 0/负数时忽略它，
	// 让它回落到启动参数 —— 否则每个文件都会被判成超限（全都 413）。
	if doc.EditMaxSize != nil && *doc.EditMaxSize > 0 {
		s.editMaxSize = *doc.EditMaxSize
	}
	// 前缀是**唯一**一个「启动参数优先于文件」的项，与上面几项刻意相反。
	//
	// 原因是它的失败模式特殊：前缀改成一个 nginx 没路由的值，页面在两个前缀
	// 下都打不开 —— 而页面正是改回它的唯一入口。这时唯一的自救办法就是
	// 「用 --path-prefix 重启一次」。若这里让文件压住参数，那条路就断了。
	// 因此只在参数没给（或给了空值）时才采纳文件里的前缀。
	//
	// ⚠️ 文件内容不能直接信任：它可能被旧版本写入、被手工改过，或被
	// 越权接口改过。读取时重新执行与 API 相同的校验，非法值直接忽略
	// （回落到启动参数），别把一个注入/坏前缀带进页面。
	if doc.PathPrefix != nil && s.cfg.PathPrefix == "" {
		if prefix, err := config.NormalizePathPrefix(*doc.PathPrefix); err == nil {
			s.pathPrefix = prefix
		}
	}
	// 监听地址/端口同理，只是判据用「启动参数有没有显式给过」而不是「值是否为空」——
	// Port 有默认值 5000，光看值分不出「显式写了 5000」与「默认就是 5000」，
	// 所以由解析阶段记下 BindSet / PortSet（见 config.Config 的同名字段）。
	//
	// 两项一起校验：只采纳一组**能成立**的 bind:port。特别地，如果
	// listen_bind 指向一个已存在的普通文件，绝不能把它带进启动流程 ——
	// 那会让服务在启动时拒绝覆盖（而不是删除），但结果仍是起不来。
	if (doc.ListenBind != nil && !s.cfg.BindSet) ||
		(doc.ListenPort != nil && !s.cfg.PortSet) {
		bind, port := s.listenBind, s.listenPort
		if doc.ListenBind != nil && !s.cfg.BindSet {
			bind = strings.TrimSpace(*doc.ListenBind)
		}
		if doc.ListenPort != nil && !s.cfg.PortSet {
			port = *doc.ListenPort
		}
		if nb, np, err := config.NormalizeListen(bind, port); err == nil && unixSocketPathUsable(nb) {
			s.listenBind, s.listenPort = nb, np
		}
	}
	// 公开目录：只从 settings.json 读取（不走启动参数）。
	// 路径校验：只接受以 / 开头的绝对路径前缀。
	if len(doc.PublicDirs) > 0 {
		cleaned := make([]string, 0, len(doc.PublicDirs))
		for _, dir := range doc.PublicDirs {
			d := fsutil.CleanURLPath(dir)
			if d != "" && d[0] == '/' {
				cleaned = append(cleaned, d)
			}
		}
		s.publicDirs = cleaned
	}
	// 可切换/可挂载范围：文件里出现 allow_roots 时以文件为准。
	//
	// 单个坏条目跳过；整项都不可用时保留启动默认 —— 一个坏掉的设置文件
	// 不该让服务起不来，也不该把范围意外清空。显式空数组是合法取值，
	// 表示不开放换根与加站点。
	if doc.AllowRoots != nil {
		if roots, ok := normalizePersistedAllowRoots(*doc.AllowRoots); ok {
			s.allowRoots = copyStrings(roots)
			s.siteRoots = copyStrings(roots)
			s.allowRootsFromFile = true
		}
	}
}

// normalizePersistedAllowRoots 归一化文件里读到的 allow_roots。
//
// 返回 ok=false 表示整项都不可用（比如全是相对路径/非法路径），调用方应
// 保留启动默认，而不是把范围意外清空。显式的空数组是合法取值
// （ok=true，返回空列表），表示不开放换根与加站点。
func normalizePersistedAllowRoots(in []string) ([]string, bool) {
	if len(in) == 0 {
		return []string{}, true
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		p := strings.TrimSpace(raw)
		if p == "" || strings.ContainsRune(p, 0) || !filepath.IsAbs(p) {
			continue
		}
		abs, err := fsutil.NormalizePath(p)
		if err != nil {
			continue
		}
		if _, ok := seen[abs]; ok {
			continue
		}
		seen[abs] = struct{}{}
		out = append(out, abs)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// normalizeAllowRootsStrict 校验编辑器提交的 allow_roots。
//
// 与启动加载不同，这里直接报错：用户在页面上明确保存一个坏路径，
// 静默跳过会让他以为已经生效。
func normalizeAllowRootsStrict(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for i, raw := range in {
		p := strings.TrimSpace(raw)
		if p == "" {
			return nil, fmt.Errorf("第 %d 项为空", i+1)
		}
		if strings.ContainsRune(p, 0) {
			return nil, fmt.Errorf("第 %d 项含有非法字符", i+1)
		}
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("第 %d 项必须是绝对路径：%q", i+1, p)
		}
		abs, err := fsutil.NormalizePath(p)
		if err != nil {
			return nil, fmt.Errorf("第 %d 项无法解析：%w", i+1, err)
		}
		if _, ok := seen[abs]; ok {
			continue
		}
		seen[abs] = struct{}{}
		out = append(out, abs)
	}
	return out, nil
}

// unixSocketPathUsable 判断持久化的 bind 是否还能用来启动。
//
// 非 unix socket 一律可用（真正能否绑定由 net.Listen 决定）；unix socket
// 路径要求「不存在」或「已经是 socket」。普通文件/目录/软链会让启动失败，
// 也会让「清理残留 socket」的逻辑被误用，因此在加载阶段就丢弃。
func unixSocketPathUsable(path string) bool {
	if !strings.HasPrefix(path, "/") {
		return true
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return os.IsNotExist(err)
	}
	return fi.Mode()&os.ModeSocket != 0
}

// Sites 返回持久化的附加站点。
func (s *runtimeSettings) Sites() []siteRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]siteRecord, len(s.sites))
	copy(out, s.sites)
	return out
}

// SetSites 记下当前的附加站点并落盘。
func (s *runtimeSettings) SetSites(v []siteRecord) error {
	return s.mutate(func() {
		s.mu.Lock()
		s.sites = append([]siteRecord(nil), v...)
		s.mu.Unlock()
	})
}

// snapshotDoc 在**一把锁**里把全部字段读成一份可落盘的快照。
//
// ⚠️ 不能像早先那样逐个字段去调访问器：每次调用各取一次 RLock，于是
// 一次保存的读取会跨越另一次保存的写入 —— 两个管理员同时改**不同**字段时，
// 后写的那份可能读到的是旧值，把先写的那份整个盖掉。内存里两个改动都在，
// 磁盘上少一个，重启后静默回退（这条有并发用例钉着：
// TestSettingsConcurrentSaveKeepsAllFields）。
func (s *runtimeSettings) snapshotDoc() settingsDoc {
	s.mu.RLock()
	defer s.mu.RUnlock()

	doc := settingsDoc{
		Version: settingsDocVersion,
		Title:   s.title,
		Sites:   append([]siteRecord(nil), s.sites...),
	}
	// 只在**与启动参数不同**时才写这几项。
	//
	// 为什么不无脑写：那样「恢复启动时的默认值」之后，文件里会留下一份
	// 等于旧默认值的记录；运维以后把 --upload-max-size 改大，重启却仍被
	// 那份旧记录压住 —— 参数明明改了却不生效，很难查。
	if v := s.uploadMaxSize; v != s.cfg.UploadMaxSize {
		doc.UploadMaxSize = &v
	}
	if v := s.editMaxSize; v != s.cfg.EditMaxSize {
		doc.EditMaxSize = &v
	}
	if v := s.pathPrefix; v != s.cfg.PathPrefix {
		doc.PathPrefix = &v
	}
	if v := s.listenBind; v != s.cfg.Bind {
		doc.ListenBind = &v
	}
	if v := s.listenPort; v != s.cfg.Port {
		doc.ListenPort = &v
	}
	// 公开目录始终写入：这是纯运行期配置，没有对应的启动参数。
	doc.PublicDirs = append([]string(nil), s.publicDirs...)
	// allow_roots 是否写盘取决于「文件里原本有没有这一项」：
	//   - 有：原样写回（哪怕值恰好等于启动默认，也保留用户显式配置）；
	//   - 没有：不写，让 --root-allow / 启动根的父目录继续作为默认，
	//     这样以后改启动参数仍然生效。
	if s.allowRootsFromFile {
		roots := copyStrings(s.allowRoots)
		doc.AllowRoots = &roots
	}
	return doc
}

// copyStrings 复制一份字符串列表，并保留「nil 与空列表」的区别。
//
// append([]string(nil), empty...) 会把空列表变成 nil；allow_roots 用指针
// 序列化时，nil 会写成 null，而空列表必须写成 [] —— 两者语义不同
// （缺省 vs 显式关闭）。
func copyStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// saveSettings 原子写回设置文件（路径为空时只留在内存里）。
//
// ⚠️ 必须把**当前全部**字段一起写：只写 title 会把 sites 清空 ——
// 改一次标题就把站点列表弄丢，是这套「单文件多字段」最容易踩的坑。
func (s *runtimeSettings) saveSettings() error {
	path := s.settingsFile
	if path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(s.snapshotDoc(), "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建设置目录失败: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".settings-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	abort := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(raw); err != nil {
		abort()
		return err
	}
	if err := tmp.Sync(); err != nil {
		abort()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// filePath 返回设置文件的持久化路径（空表示只存内存）。
func (s *runtimeSettings) filePath() string { return s.settingsFile }

// canonicalContent 返回当前设置对应的规范 JSON 文本。
//
// 与 saveSettings 写出的内容完全一致，只是不碰磁盘 —— 「配置文件」页在
// 文件尚不存在（或只存内存）时用它给出一份可编辑的初稿。
func (s *runtimeSettings) canonicalContent() ([]byte, error) {
	return json.MarshalIndent(s.snapshotDoc(), "", "  ")
}

// settingsValues 是一次性替换运行时设置所需的全部取值。
//
// 只给「配置文件」页用：它把整份 settings.json 作为一次修改提交，因此
// 不能再走逐个 Set*（每个都会单独落盘一次，中途失败会留下半套配置）。
type settingsValues struct {
	title         string
	uploadMaxSize int64
	editMaxSize   int64
	pathPrefix    string
	listenBind    string
	listenPort    int
	sites         []siteRecord
	publicDirs    []string
	allowRoots    []string
	siteRoots     []string
	// allowRootsFromFile 表示这次提交的文档里显式带了 allow_roots，
	// 保存后应继续写盘（即使值恰好等于启动默认）。
	allowRootsFromFile bool
}

// replaceAll 用一组新取值整体替换运行期设置并落盘一次。
func (s *runtimeSettings) replaceAll(v settingsValues) error {
	return s.mutate(func() {
		s.mu.Lock()
		s.title = v.title
		s.uploadMaxSize = v.uploadMaxSize
		s.editMaxSize = v.editMaxSize
		s.pathPrefix = v.pathPrefix
		s.listenBind = v.listenBind
		s.listenPort = v.listenPort
		s.sites = append([]siteRecord(nil), v.sites...)
		s.publicDirs = copyStrings(v.publicDirs)
		s.allowRoots = copyStrings(v.allowRoots)
		s.siteRoots = copyStrings(v.siteRoots)
		s.allowRootsFromFile = v.allowRootsFromFile
		s.mu.Unlock()
	})
}

// newRuntimeSettings 依据启动配置与启动根目录构造运行时设置。
func newRuntimeSettings(cfg *config.Config, startRoot string) *runtimeSettings {
	rs := &runtimeSettings{
		cfg:           cfg,
		uploadMaxSize: cfg.UploadMaxSize,
		editMaxSize:   cfg.EditMaxSize,
		title:         cfg.Title,
		pathPrefix:    cfg.PathPrefix,
		listenBind:    cfg.Bind,
		listenPort:    cfg.Port,
		settingsFile:  cfg.SettingsFile,
		allowAnySite:  cfg.AllowAnySite,
	}

	// 先把启动默认范围算出来：文件里没有 allow_roots 时用它；文件里有
	// allow_roots 时，loadSettings 会覆盖下面两个运行期字段，默认范围
	// 仍保留下来作为「删掉字段后回落」的缺省。
	//
	// 默认可切换范围是启动根的**父目录**：
	// 启动根是 /srv/data 时能切到 /srv/* 下的任何地方（含兄弟目录），
	// 但够不到系统别处 —— 既能满足「换个数据目录」的常见需求，
	// 又不会因为一次误操作把整个文件系统暴露出去。
	base := filepath.Dir(startRoot)
	if base == "" || base == "." {
		base = startRoot
	}
	rs.defaultAllowRoots = append(rs.defaultAllowRoots, base)
	for _, p := range cfg.RootAllow {
		abs, err := fsutil.NormalizePath(p)
		if err != nil {
			continue
		}
		rs.defaultAllowRoots = append(rs.defaultAllowRoots, abs)
		rs.defaultSiteRoots = append(rs.defaultSiteRoots, abs)
	}
	rs.allowRoots = copyStrings(rs.defaultAllowRoots)
	rs.siteRoots = copyStrings(rs.defaultSiteRoots)

	rs.loadSettings()
	return rs
}

// AllowsSite 判断某个目录能否被新增为站点。
//
// 默认与运行期换根一致：只允许启动根的同级目录。加站点会把服务根之外的
// 目录暴露给对 / 有读写权限的账号，不应在未显式确认时默认放开主机任意
// 目录；确需该能力时使用 --allow-any-site 或 --root-allow。
func (s *runtimeSettings) AllowsSite(abs string) bool {
	if s.allowAnySite {
		return true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	roots := s.siteRoots
	if len(roots) == 0 {
		roots = s.allowRoots
	}
	for _, base := range roots {
		if fsutil.IsWithin(base, abs) {
			return true
		}
	}
	return false
}

// SiteRoots 返回当前生效的可挂载白名单（供界面提示与错误信息用）。
// allow-any-site 下返回 nil，表示不限制。
func (s *runtimeSettings) SiteRoots() []string {
	if s.allowAnySite {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	src := s.siteRoots
	if len(src) == 0 {
		src = s.allowRoots
	}
	out := make([]string, len(src))
	copy(out, src)
	return out
}

// UploadMaxSize 返回当前生效的单文件上传上限，0 表示不限制。
func (s *runtimeSettings) UploadMaxSize() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.uploadMaxSize
}

// SetUploadMaxSize 修改单文件上传上限并落盘。负值会被归一化为 0（不限制）。
//
// 落盘失败不影响本次生效（内存里已经是新值），但要把错误回给调用方 ——
// 否则管理员会以为「设好了」，重启后才发现又变回去了。
func (s *runtimeSettings) SetUploadMaxSize(n int64) error {
	if n < 0 {
		n = 0
	}
	return s.mutate(func() {
		s.mu.Lock()
		s.uploadMaxSize = n
		s.mu.Unlock()
	})
}

// EditMaxSize 返回当前生效的在线编辑大小上限（恒为正数）。
//
// 注意：这个上限**服务端也要用**（见 textRead/textSave），不能只靠前端
// 判断是否显示「编辑」按钮 —— 那样绕过去就能改一个几百 MB 的文件。
func (s *runtimeSettings) EditMaxSize() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.editMaxSize
}

// SetEditMaxSize 修改在线编辑大小上限并落盘。
//
// 非正值会被归一化为默认值 —— 调用方（handler_settings）已经先校验过，
// 这里只是兜底，避免出现「上限为 0」把每个文件都判成超限。
func (s *runtimeSettings) SetEditMaxSize(n int64) error {
	if n <= 0 {
		n = config.DefaultEditMaxSize
	}
	return s.mutate(func() {
		s.mu.Lock()
		s.editMaxSize = n
		s.mu.Unlock()
	})
}

// AllowRoots 返回允许切换到的路径前缀（供界面展示）。
func (s *runtimeSettings) AllowRoots() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, len(s.allowRoots))
	copy(out, s.allowRoots)
	return out
}

// DefaultAllowRoots 返回启动时的默认可切换范围。
//
// 它不随运行期修改变化，供配置文件保存时判断「是否与默认值不同」。
func (s *runtimeSettings) DefaultAllowRoots() []string {
	out := make([]string, len(s.defaultAllowRoots))
	copy(out, s.defaultAllowRoots)
	return out
}

// DefaultSiteRoots 返回启动时的默认可挂载白名单。
func (s *runtimeSettings) DefaultSiteRoots() []string {
	out := make([]string, len(s.defaultSiteRoots))
	copy(out, s.defaultSiteRoots)
	return out
}

// AllowsRoot 判断 abs 是否在允许切换的范围内。
//
// 只做字符串前缀比较，不访问文件系统 —— 白名单里的路径可能还不存在。
// 调用方必须先把 abs 规范化（Abs + 软链解析），否则可以拿 ".." 或软链绕过。
func (s *runtimeSettings) AllowsRoot(abs string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, base := range s.allowRoots {
		if fsutil.IsWithin(base, abs) {
			return true
		}
	}
	return false
}

// PublicDirs 返回当前生效的公开目录列表（无需登录即可只读访问的路径前缀）。
func (s *runtimeSettings) PublicDirs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, len(s.publicDirs))
	copy(out, s.publicDirs)
	return out
}

// SetPublicDirs 修改公开目录列表并落盘。
// 空列表表示没有公开目录（全部路径需要登录）。
func (s *runtimeSettings) SetPublicDirs(dirs []string) error {
	// 校验：只接受以 / 开头的绝对路径前缀。
	cleaned := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		d := fsutil.CleanURLPath(dir)
		if d != "" && d[0] == '/' {
			cleaned = append(cleaned, d)
		}
	}
	return s.mutate(func() {
		s.mu.Lock()
		s.publicDirs = append([]string(nil), cleaned...)
		s.mu.Unlock()
	})
}
