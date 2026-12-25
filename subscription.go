package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	// subscriptionMaxSize 订阅响应体大小上限，防止恶意/异常地址把内存打满
	subscriptionMaxSize = 10 << 20 // 10MB
	// subscriptionTimeout 单次订阅下载的总超时（托盘可交互时使用）
	subscriptionTimeout = 180 * time.Second
	// firstRunSubscriptionTimeout 首次启动同步拉取的超时。
	// 这次拉取发生在托盘创建之前，用户看不到任何进度、也无从取消：
	// 宿主域名被黑洞时 180s 意味着三分钟没有任何窗口，再启动一次只会撞上单实例锁
	firstRunSubscriptionTimeout = 20 * time.Second

	// coreConfigFileName 订阅产物写入的文件名。
	// 必须与 resolveCoreConfigPath 的首选搜索路径一致，订阅才能实际生效
	coreConfigFileName = "config.yaml"
	// coreConfigStagingSuffix 原子替换用的临时文件后缀
	coreConfigStagingSuffix = ".staging"
)

var (
	// subscriptionMutex 串行化订阅拉取，避免托盘连点与启动刷新并发写同一份文件
	subscriptionMutex sync.Mutex

	// subscriptionConfigPath 订阅写入路径，initSubscription 中初始化
	subscriptionConfigPath string
)

// initSubscription 在核心初始化之前决定配置文件来源。
// 无启用订阅时什么都不做，行为与没有本功能时完全一致；
// 有启用订阅但本地尚无配置时同步拉取一次，避免用户手工创建核心配置。
// 本地已有配置时直接用缓存启动，刷新交给 initSystray 之后的异步任务。
// initSubscription 在核心初始化之前决定配置文件来源，并返回"核心就绪后是否还需刷新一次订阅"。
//
// 三种情形：
//   - 未启用订阅：无缓存配置，返回 false，无事可做
//   - 已有本地缓存：用缓存启动核心，返回 true，仍需取一次最新的
//   - 首次启动无缓存：同步拉取。成功返回 false（刚拉过，不必重复），
//     失败返回 true（核心就绪后还有一次机会）
//
// 刷新动作本身由调用方在 initCore 之后执行：本函数跑在核心启动之前，
// 此刻发起网络请求会撞上"代理指向核心端口、而核心尚未监听"的竞态
func initSubscription() bool {
	subscriptionConfigPath = filepath.Join(dataDir, coreConfigFileName)

	sub := enabledSubscription(getAppConfig())
	if sub == nil {
		return false
	}

	if isFileExist(subscriptionConfigPath) {
		log.Println("Subscription enabled, using cached config:", subscriptionConfigPath)
		return true
	}

	// 首次使用：必须先把配置拉下来，否则核心无配置可启动。
	// 先清掉上次遗留的临时文件：本函数在托盘就绪前执行，失败没有托盘可点，
	// 只能靠手动改配置恢复，残留的 .staging 只会让用户困惑
	_ = os.Remove(coreConfigStagingPath())

	log.Println("Subscription enabled but no local config, reading:", sub.source())
	decoded, err := fetchSubscriptionWithTimeout(*sub, firstRunSubscriptionTimeout)
	if err == nil {
		_, err = writeCoreConfig(decoded)
	}
	if err != nil {
		// 拉取失败不中断启动：交给 ensureCoreConfigPath 的兜底路径保证程序能起来。
		// 首轮失败只记日志不弹框——此刻托盘还不存在，弹出来的框没有归属窗口，
		// 而且"将使用本地已有配置"这类提示在首次运行时根本不成立（本地没有配置，
		// 核心会用兜底的 mixed-port: 7890 启动）。核心就绪后的那次刷新会带上正常提示
		log.Println("Failed to fetch subscription on first run, core will start with a fallback config:", err)
		// 核心就绪后再试一次，也顺带覆盖"首轮撞上端口未就绪"的可能
		return true
	}
	return false
}

// refreshSubscription 重新拉取当前启用的订阅并让核心生效。
// 分两段执行以规避锁竞争：先无锁下载（不落盘），再持 appConfigMutex 复查启用态 + 落盘 + 应用。
// 订阅未启用时什么都不做——停用不还原、不备份，用户手上正在用的那份配置原样留着。
// reportErrors 区分触发来源：手动点击需要弹窗告知失败，启动时的自动刷新只记日志，
// 否则订阅源不可用会让每次启动都弹一个用户并未主动触发的错误框
func refreshSubscription(reportErrors bool) {
	subscriptionMutex.Lock()
	defer subscriptionMutex.Unlock()

	// 在下载前取定快照：下载期间用户可能又改了配置，不能拿"过期的启用态"去下载
	sub := enabledSubscription(getAppConfig())

	// 未启用订阅：核心配置不归订阅管，磁盘上是什么就继续用什么，什么都不做。
	// 这里不是"早期优化"而是语义本身——停用订阅不还原、不备份，
	// 用户手上正在用的那份配置原样留着，核心也无需重启。
	// 用户改 core-run-mode / core-override 不会走到这里，diffApply 另有分支处理
	if sub == nil {
		return
	}

	// 第一段：网络 IO —— 不持 appConfigMutex，避免阻塞托盘操作。
	// 只下载与解码，不落盘：下载期间用户可能点过"不使用订阅"或换成另一个订阅，
	// 那种情况下这次下载的结果整份作废，提前落盘等于用一份已被放弃的配置覆盖
	// 用户正打算停用的文件
	log.Println("Refreshing subscription:", sub.source())
	decoded, err := fetchSubscription(*sub)
	if err != nil {
		log.Println("Failed to refresh subscription:", err)
		if reportErrors {
			go messageBoxAlert(AppName, fmt.Sprint(err))
		}
		return
	}

	// 第二段：落盘 + 应用 —— 持 appConfigMutex，与 diffApply 的决策串行。
	// 停用订阅的核心语义是"程序停止接管该文件"：一旦落盘，用户点停用时的
	// "磁盘上是什么就继续用什么"就会拿到订阅内容，因此落盘必须与启用态复查原子
	appConfigMutex.Lock()
	defer appConfigMutex.Unlock()

	// 下载期间可能已经开始退出：此时不能再动核心进程，退出清理路径不持锁，
	// 两边同时操作同一个进程会留下半清理状态
	if appExiting.Load() {
		log.Println("Application is exiting, skip applying subscription")
		return
	}

	// 复查启用态。停用（或改选了另一个订阅）时不落盘、不重启：
	// 用户刚做出的选择优先于在途下载，新一轮刷新会去应用用户真正选中的那份
	current := enabledSubscription(getAppConfig())
	if current == nil || current.Name != sub.Name {
		log.Println("Subscription no longer active, discard downloaded config")
		return
	}

	changed, err := writeCoreConfig(decoded)
	if err != nil {
		log.Println("Failed to write subscription config:", err)
		if reportErrors {
			go messageBoxAlert(AppName, fmt.Sprint(err))
		}
		return
	}
	if !changed {
		// 磁盘配置与当前生效的一致，无需重启核心。
		// 这里必须提前返回：若继续走下面的重载，配置加载失败还会再弹一次错误框
		log.Println("Core config unchanged, core restart skipped")
		// 手动点击时仍给出与成功一致的提示，让用户知道操作已完成、只是无需变更
		if reportErrors {
			go sendNotification(I.TranSys("msg.subscription.updated", map[string]any{"Name": sub.Name}))
		}
		return
	}

	// 内容确有变更、且确实会应用到核心：此时才提示订阅已更新
	// （自动刷新同样提示：核心即将重启，用户需要知道原因）
	log.Println("Subscription updated:", sub.Name)
	go sendNotification(I.TranSys("msg.subscription.updated", map[string]any{"Name": sub.Name}))

	// 订阅可能改变了生效的配置文件（例如解除 core/config.yaml 兜底），需要重新定位
	resolveCoreConfigPath()
	// 自动刷新不弹错误框：失败只记日志，与 reportErrors 的语义保持一致
	applyCoreConfigChange(getAppConfig(), reportErrors)
}

// fetchSubscription 读取并解码订阅，不接触核心配置文件。
// 拆出本函数是为了让"是否仍然启用"的复查发生在落盘之前：
// 读取期间的用户操作必须能撤销掉这次在途结果
func fetchSubscription(sub SubscriptionConfig) ([]byte, error) {
	return fetchSubscriptionWithTimeout(sub, subscriptionTimeout)
}

// fetchSubscriptionWithTimeout 同 fetchSubscription，但可指定本次下载的总超时。
// 首次启动的同步拉取必须用更短的预算：它跑在托盘创建之前，超时就意味着
// 程序看起来根本没启动，而用户没有任何可点的东西来取消
func fetchSubscriptionWithTimeout(sub SubscriptionConfig, timeout time.Duration) ([]byte, error) {
	content, err := readSubscriptionSource(sub, timeout)
	if err != nil {
		return nil, err
	}
	return decodeSubscription(content, sub.File != "")
}

// readSubscriptionSource 读取订阅的原始内容。
// 远程地址走 HTTP（代理由标准库默认的环境变量决定，与 checkAppUpdate 一致），
// 本地路径直接读文件。两者产出的内容走完全相同的后续流程：解码 → 校验 → 原子写入
func readSubscriptionSource(sub SubscriptionConfig, timeout time.Duration) ([]byte, error) {
	if sub.File != "" {
		return readLocalConfig(sub.File)
	}
	return downloadSubscription(sub, timeout)
}

// downloadSubscription 拉取远程订阅原始内容，返回响应体
func downloadSubscription(sub SubscriptionConfig, timeout time.Duration) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, sub.URL, nil)
	if err != nil {
		return nil, errors.New(I.TranSys("msg.subscription.bad_url", map[string]any{"Error": redactError(err)}))
	}
	// 默认标识自身，机场可据此返回对应格式；用户配置的同名头优先
	req.Header.Set("User-Agent", fmt.Sprintf("%s/%s", AppName, version))
	for k, v := range sub.Headers {
		if strings.TrimSpace(k) == "" {
			continue
		}
		req.Header.Set(k, v)
	}

	// 走 newHTTPClient：代理在每次请求时现读，system → tun 切换后不会沿用旧端口
	client := newHTTPClient(timeout)
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New(I.TranSys("msg.subscription.request_failed", map[string]any{"Error": redactError(err)}))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(I.TranSys("msg.subscription.http_error", map[string]any{"Code": resp.StatusCode}))
	}

	// 多读一个字节以识别超限，避免无界读取
	content, err := io.ReadAll(io.LimitReader(resp.Body, subscriptionMaxSize+1))
	if err != nil {
		return nil, errors.New(I.TranSys("msg.subscription.read_failed", map[string]any{"Error": err}))
	}
	if len(content) > subscriptionMaxSize {
		return nil, errors.New(I.TranSys("msg.subscription.too_large", map[string]any{"Size": subscriptionMaxSize >> 20}))
	}
	if len(bytes.TrimSpace(content)) == 0 {
		return nil, errors.New(I.TranSys("msg.subscription.empty", nil))
	}
	return content, nil
}

// readLocalConfig 读取本地配置文件。
// 相对路径基于 data 目录解析：整个 data 目录是便携单元，用户把文件放进去即可整体迁移；
// 绝对路径原样使用，因此 D:/configs/x.yaml、\\server\share\x.yaml 都能直接写
func readLocalConfig(path string) ([]byte, error) {
	resolved := resolveLocalConfigPath(path)

	// 拒绝对订阅自身的输出文件取源：否则"更新订阅"会把上次写入的结果当成输入，
	// 用户误配后只会看到"内容未变"，而真正想读的文件从未被读过
	if sameFilePath(resolved, subscriptionConfigPath) {
		return nil, errors.New(I.TranSys("msg.subscription.file_self", map[string]any{"Path": resolved}))
	}

	info, err := os.Stat(resolved)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.New(I.TranSys("msg.subscription.file_not_found", map[string]any{"Path": resolved}))
		}
		return nil, errors.New(I.TranSys("msg.subscription.file_read_failed", map[string]any{
			"Path": resolved, "Error": err,
		}))
	}
	if info.IsDir() {
		// 提前拦掉：直接 ReadFile 目录会得到一个含义模糊的错误
		return nil, errors.New(I.TranSys("msg.subscription.file_is_dir", map[string]any{"Path": resolved}))
	}
	if info.Size() > subscriptionMaxSize {
		return nil, errors.New(I.TranSys("msg.subscription.too_large", map[string]any{"Size": subscriptionMaxSize >> 20}))
	}

	content, err := os.ReadFile(resolved)
	if err != nil {
		return nil, errors.New(I.TranSys("msg.subscription.file_read_failed", map[string]any{
			"Path": resolved, "Error": err,
		}))
	}
	if len(bytes.TrimSpace(content)) == 0 {
		return nil, errors.New(I.TranSys("msg.subscription.file_empty", map[string]any{"Path": resolved}))
	}
	return content, nil
}

// resolveLocalConfigPath 把配置里的本地路径解析为绝对路径。
// 相对路径基于 data 目录，与其余用户数据保持一致的可迁移性。
//
// UNC 路径（\\server\share\x）必须单独判断：Windows 上 filepath.IsAbs 对它们返回 false，
// 直接丢给 filepath.Join 会被拼成 data\server\share\x，网络共享路径就彻底失效了
func resolveLocalConfigPath(path string) string {
	if isAbsPath(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(dataDir, path)
}

// isAbsPath 判断路径是否绝对，兼容 Windows 的 UNC 形式
func isAbsPath(path string) bool {
	return filepath.IsAbs(path) || strings.HasPrefix(path, `\\`)
}

// sameFilePath 比较两个路径是否指向同一文件。
// Windows 路径大小写不敏感，直接比字符串会漏判（如 D:\A 与 d:\a）
func sameFilePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// decodeSubscription 把订阅内容转换为正文 Mihomo 配置。
// 优先按明文解析；明文不是 YAML 时再尝试 base64 解码（很多机场把整份配置套了一层 base64）
func decodeSubscription(content []byte, isLocal bool) ([]byte, error) {
	if isYAMLConfig(content) {
		return content, nil
	}

	if decoded, err := tryDecodeBase64(content); err == nil && isYAMLConfig(decoded) {
		log.Println("Subscription content is base64 encoded, decoded")
		return decoded, nil
	}

	// 错误提示要贴合来源：本地文件解析失败时让用户去"检查订阅链接"只会误导
	if isLocal {
		return nil, errors.New(I.TranSys("msg.subscription.invalid_file", nil))
	}
	return nil, errors.New(I.TranSys("msg.subscription.invalid", nil))
}

// isYAMLConfig 判断内容能否解析为一份 YAML 配置（顶层是映射）
func isYAMLConfig(content []byte) bool {
	parsed := make(map[string]any)
	if err := yaml.Unmarshal(content, &parsed); err != nil {
		return false
	}
	return len(parsed) > 0
}

// tryDecodeBase64 尝试 base64 解码，兼容有/无填充两种编码（与 mihomo 的解析保持一致）。
// 编码串通常含有换行，需要先剔除空白字符
func tryDecodeBase64(content []byte) ([]byte, error) {
	compact := bytes.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, content)

	// 依次尝试标准与 URL 安全两种字母表，有填充与无填充各一次
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if decoded, err := enc.DecodeString(string(compact)); err == nil {
			return decoded, nil
		}
	}
	return nil, errors.New("not base64 encoded")
}

// coreConfigStagingPath 返回订阅配置原子替换用的临时文件路径。
// 临时文件统一放在 data/tmp；目标不在 data 目录时退回目标同目录（保证同卷原子替换）
func coreConfigStagingPath() string {
	return filepath.Join(tempDirFor(subscriptionConfigPath), filepath.Base(subscriptionConfigPath)+coreConfigStagingSuffix)
}

// writeCoreConfig 校验后原子落盘核心配置：先写临时文件，再替换正式文件。
// 内容与磁盘现有一致时返回 changed=false，不做任何写入
func writeCoreConfig(content []byte) (bool, error) {
	// 落盘前先跑一遍与运行时相同的校验。只解析 YAML 是不够的：一份缺 mixed-port 的配置
	// 能覆盖掉用户原本可用的文件，而下一次启动会在 initCore 里 fatal——那时托盘还没建起来，
	// 用户没有任何界面可以自救，只能手工改文件
	if err := validateCoreConfigContent(content); err != nil {
		return false, errors.New(I.TranSys("msg.subscription.unusable", map[string]any{"Error": err}))
	}

	existing, err := os.ReadFile(subscriptionConfigPath)
	if err == nil && bytes.Equal(existing, content) {
		// 顺手清掉可能残留在盘上的临时文件
		_ = os.Remove(coreConfigStagingPath())
		return false, nil
	}

	// 原子替换：临时文件 + Rename，避免写入中途断电/崩溃留下半份配置
	stagingPath := coreConfigStagingPath()
	if err = os.WriteFile(stagingPath, content, 0644); err != nil {
		return false, errors.New(I.TranSys("msg.subscription.write_failed", map[string]any{"Error": err}))
	}

	if err = renameWithRetry(stagingPath, subscriptionConfigPath); err != nil {
		_ = os.Remove(stagingPath)
		return false, errors.New(I.TranSys("msg.subscription.write_failed", map[string]any{"Error": err}))
	}
	return true, nil
}

// renameWithRetry 带重试地替换目标文件。
// Windows 上 Rename 走 MoveFileEx，若目标文件正被任何进程打开（杀软/索引器临时持有，
// 或本程序另一次读取）会直接返回 ERROR_ACCESS_DENIED / ERROR_SHARING_VIOLATION，
// 这类占用通常在百毫秒级释放。不重试就意味着一次订阅更新因为一个瞬时占用而整份失败，
// 报错内容对用户毫无意义。
// 预算刻意压到约 300ms：本函数在 appConfigMutex 内被调用，长时间占着锁会把
// 托盘所有操作（含核心重启）一起拖住，而"文件真被长期占用"本就该报错让用户处理
func renameWithRetry(src, dst string) error {
	const attempts = 6
	delay := 10 * time.Millisecond

	var err error
	for i := range attempts {
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
		if i < attempts-1 {
			time.Sleep(delay)
			delay *= 2
		}
	}
	return err
}

// redactURL 去掉订阅 URL 的查询串与用户信息，只保留 scheme 与 host。
// 订阅地址的 query 里通常带着用户 token，不能进日志
func redactURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<invalid url>"
	}
	return fmt.Sprintf("%s://%s", parsed.Scheme, parsed.Host)
}

// redactError 把错误文本里出现的订阅地址换成脱敏后的形式。
// http.Client 返回的是 *url.Error，它的 Error() 会原样打印完整 URL（只对 user:password
// 打码），query 里的 token 会一路进日志和弹出框，所以必须在拼消息之前处理
func redactError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()

	var urlErr *url.Error
	// URL 为空时绝不能用 ReplaceAll：空串会匹配到每个字符间隙，把消息彻底毁掉
	if errors.As(err, &urlErr) && urlErr.URL != "" {
		// 先替换完整 URL 再替换剥离后的形式，长串优先，避免只匹配到一半
		msg = strings.ReplaceAll(msg, urlErr.URL, redactURL(urlErr.URL))
	}
	// 外层错误可能已把 URL 拼进文本（如 net.OpError 的地址），兜底扫描一遍。
	// 必须先确认字段里确实带 scheme，否则 url.Parse 会把任意单词解析成
	// scheme/host 均为空的 URL，脱敏成一个毫无意义的 "://"
	for _, field := range strings.Fields(msg) {
		trimmed := strings.Trim(field, `"'()`+"，。,:;")
		if !strings.Contains(trimmed, "://") {
			continue
		}
		if redacted := redactURL(trimmed); redacted != trimmed {
			msg = strings.ReplaceAll(msg, trimmed, redacted)
		}
	}
	return msg
}
