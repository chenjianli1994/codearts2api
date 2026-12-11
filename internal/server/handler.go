// Package server 暴露 OpenAI 兼容接口：/v1/chat/completions、/v1/models、/status、WebUI。
package server

import (
	"context"
	crand "crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"codearts2api/internal/auth"
	"codearts2api/internal/cli"
	"codearts2api/internal/pool"
	"codearts2api/internal/upstream"
)

// Config handler 依赖。
type Config struct {
	Pool      *pool.Pool
	Upstream  *upstream.Client
	APIKey    string
	MaxRotate int
	// Session 会话粘性（B45：面板可改）。
	Session      SessionConfig
	SoftCooldown time.Duration
	ErrThreshold int
	ErrCooldown  time.Duration
	// CodeArts 上游把并发会话/TPM 排队既可能返回 HTTP 400/429，
	// 也可能嵌在 HTTP 200 SSE 内。默认每 10s 重试一次、最多 30 次（约 5 分钟）。
	QueueRetryDelay  time.Duration
	QueueMaxAttempts int
	DefaultModel     string
	ConvStateFile    string
	WatchInfo        map[string]any
	AuthDir          string
	Listen           string
	// OAuthClient 短超时客户端，用于 WebUI 登录换取 token（可注入测试端点）。
	OAuthClient *upstream.Client
	// LoginConfig WebUI 登录配置（client_id 以官方客户端为准）。
	LoginConfig upstream.LoginConfig
	// OAuthCallbackHost 可选：覆盖授权链接回调 host（如 https://oneapi.example.com/codearts）。
	OAuthCallbackHost string

	// CLI 官方客户端后端（codearts serve / opencode API）。
	//
	// 背景：官方对 snap-access 裸 chat 调用加了传输层加密，直调已用模型可能拿到
	// TM.000010051「无权调用该模型」；CLI 内部走加密通道可用全部模型。因此命中
	// CLIModels 的模型转给 CLI，其余仍走原直连路径。
	CLI         *cli.Client
	CLIProvider string            // 例如 huaweicloud-maas
	CLIAgent    string            // 例如 build
	CLIModels   map[string]string // 小写 OpenAI 模型 ID -> CLI modelID
	// CLIEnabled 配置里是否开启 CLI 后端（区分「没开」与「开了但没起来」）。
	CLIEnabled bool
	// CLIEndpoint 配置里的 serve 地址（面板展示用）。
	CLIEndpoint string
	// CLIMultimodal serve 侧配置的多模态模型列表（面板展示用）。
	CLIMultimodal []string
}

var dynamicModelsCache struct {
	sync.RWMutex
	ids      []upstream.ModelInfo
	fetched  time.Time
	lastFail time.Time
}

// staticModel 静态兜底模型：动态发现失败时 /v1/models 仍能列出实测可用模型。
type staticModel struct {
	ID            string
	ContextWindow int64
	Benefit       bool
}

// staticModels 静态兜底表：**只放实测确认可用的模型**。
//
// 上游的模型发现（agent-center / builtin）会列出当前账号未注册的模型，静态表
// 若照抄发现结果，就等于把 404 写进了兜底路径。以下清单来自 2026-09-15 真实账号
// 逐个调用验证（见 docs/reverse-engineering.md §7）：
//
//	✅ GLM-5.2、glm-5.2-sft-harmony、Qwen3-VL-235B
//	❌ GLM-5.2-ArkTS-SPARK、OpenPangu-2.0-Pro、OpenPangu-2.0-Flash（002002009.404）
var staticModels = []staticModel{
	{ID: "GLM-5.2", ContextWindow: 202752},
	{ID: "glm-5.2-sft-harmony", ContextWindow: 131072},
	{ID: "Qwen3-VL-235B", ContextWindow: 131072},
	// 限时福利（需领取；领取后实测可用，聊天自动带 maas_type: benefit）
	{ID: "deepseek-v4-flash-0731", ContextWindow: 1048576, Benefit: true},
	{ID: "deepseek-v4-pro-0813", ContextWindow: 1048576, Benefit: true},
	{ID: "glm-5.3-flash", ContextWindow: 1048576, Benefit: true},
}

const (
	dynamicModelsTTL        = time.Hour
	modelsFetchFailCooldown = 5 * time.Minute
)

const maxBodyBytes = 8 << 20

// Handler 主路由。
type Handler struct {
	cfg   Config
	mux   *http.ServeMux
	oauth *oauthStore

	// 每请求一行的访问日志：面板「本日调用 / 最近调用」的唯一来源。
	access *accessLogger

	convMu sync.Mutex
	chats  map[string]string // account → 最近 chat_id
	// 黏性路由：conversation_id → account_name（多轮续接锁定同一账号，减少上游并发会话占用）。
	convAcct map[string]convPin

	loginMu sync.Mutex
	logins  map[string]*pendingLogin
}

// pendingLogin WebUI 登录中间状态。
type pendingLogin struct {
	TicketID string
	Secret   string
	Verifier string
	Port     int
	Done     bool
	Err      string
}

// NewHandler 构建 handler。
func NewHandler(cfg Config) *Handler {
	if cfg.MaxRotate <= 0 {
		cfg.MaxRotate = 3
	}
	// CLI 模型映射统一小写：OpenAI 客户端传的模型 ID 大小写不定，而配置里写的是
	// 人读的原始 ID（如 GLM-5.2），查表前必须归一，否则「配了却命不中」。
	if len(cfg.CLIModels) > 0 {
		norm := make(map[string]string, len(cfg.CLIModels))
		for k, v := range cfg.CLIModels {
			norm[strings.ToLower(strings.TrimSpace(k))] = v
		}
		cfg.CLIModels = norm
	}
	if cfg.SoftCooldown <= 0 {
		cfg.SoftCooldown = 60 * time.Second
	}
	if cfg.ErrThreshold <= 0 {
		cfg.ErrThreshold = 3
	}
	if cfg.ErrCooldown <= 0 {
		cfg.ErrCooldown = 10 * time.Minute
	}
	if cfg.QueueRetryDelay <= 0 {
		cfg.QueueRetryDelay = 10 * time.Second
	}
	if cfg.QueueMaxAttempts <= 0 {
		// 上游并发/TPM 排队是瞬时的，但 180×10s = 30 分钟对交互式调用等于挂死；
		// 取 30 次（约 5 分钟）作为默认，可用 queue_max_attempts 调整。
		cfg.QueueMaxAttempts = 30
	}
	if cfg.DefaultModel == "" {
		cfg.DefaultModel = "glm-5.2"
	}
	if cfg.Upstream == nil {
		cfg.Upstream = upstream.New(120 * time.Second)
	}
	if cfg.OAuthClient == nil {
		cfg.OAuthClient = upstream.New(15 * time.Second)
	}
	if cfg.LoginConfig.ClientID == "" {
		cfg.LoginConfig = upstream.DefaultLoginConfig()
	}
	h := &Handler{
		cfg: cfg, mux: http.NewServeMux(), oauth: newOAuthStore(),
		access: newAccessLogger(),
		chats:  map[string]string{}, logins: map[string]*pendingLogin{},
		convAcct: map[string]convPin{},
	}
	h.loadChats()
	h.mux.HandleFunc("POST /v1/chat/completions", h.withAuth(h.chatCompletions))
	h.mux.HandleFunc("GET /v1/models", h.withAuth(h.models))
	h.mux.HandleFunc("GET /status", h.withAuth(h.status))
	h.mux.HandleFunc("GET /healthz", h.healthz)
	// WorkBuddy 风格控制台（页面不鉴权，API 走 Bearer）
	h.mux.HandleFunc("GET /{$}", h.servePanel)
	h.mux.HandleFunc("GET /admin", h.servePanel)
	h.mux.HandleFunc("GET /panel", h.servePanel)
	h.mux.HandleFunc("GET /panel/", h.servePanel)
	h.mux.HandleFunc("GET /admin/api/overview", h.withAuth(h.adminOverview))
	h.mux.HandleFunc("POST /admin/api/credits", h.withAuth(h.adminCredits))
	h.mux.HandleFunc("POST /admin/api/checkin", h.withAuth(h.adminCheckin))
	h.mux.HandleFunc("POST /admin/api/keepalive", h.withAuth(h.adminKeepalive))
	h.mux.HandleFunc("POST /admin/api/reload", h.withAuth(h.adminReload))
	h.mux.HandleFunc("POST /admin/api/accounts/enable", h.withAuth(h.adminEnable))
	h.mux.HandleFunc("POST /admin/api/accounts/disable", h.withAuth(h.adminDisable))
	h.mux.HandleFunc("POST /admin/api/accounts/clear-cooldown", h.withAuth(h.adminClearCooldown))
	h.mux.HandleFunc("GET /admin/api/accounts/export", h.withAuth(h.adminExportAccounts))
	h.mux.HandleFunc("POST /admin/api/accounts/import", h.withAuth(h.adminImportAccounts))
	h.mux.HandleFunc("POST /admin/api/oauth/start", h.withAuth(h.adminOAuthStart))
	h.mux.HandleFunc("POST /admin/api/oauth/open", h.withAuth(h.adminOAuthOpen))
	h.mux.HandleFunc("POST /admin/api/oauth/poll", h.withAuth(h.adminOAuthPoll))
	h.mux.HandleFunc("POST /admin/api/oauth/import-callback", h.withAuth(h.adminOAuthImportCallback))
	h.mux.HandleFunc("GET /oauth/callback", h.oauthCallback)
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.cfg.APIKey != "" {
			authz := r.Header.Get("Authorization")
			const prefix = "Bearer "
			if len(authz) < len(prefix) || !strings.EqualFold(authz[:len(prefix)], prefix) {
				writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
				return
			}
			key := authz[len(prefix):]
			if subtle.ConstantTimeCompare([]byte(key), []byte(h.cfg.APIKey)) != 1 {
				writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
				return
			}
		}
		next(w, r)
	}
}

func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"accounts": h.cfg.Pool.List()})
}

// oauthCallback 本地回调：浏览器同机时由 portal 携带 code 跳到这里。
func (h *Handler) oauthCallback(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	secret := r.URL.Query().Get("secret")
	redirect := r.URL.Query().Get("redirect")
	log.Printf("oauth callback hit: has_code=%t has_secret=%t has_redirect=%t", code != "", secret != "", redirect != "")
	// portal 第一次回调：带 secret + redirect，要求 307 跳转（登录页链路的一部分）。
	if secret != "" && redirect != "" {
		// 用 redirect 里的 ticket_id 定位 pending login，并把华为云下发的 secret 换进去
		// （ticket 轮询必须用 portal 的 secret，而不是本地生成的）。
		if u, err := url.Parse(redirect); err == nil {
			tid := u.Query().Get("ticket_id")
			if tid != "" {
				h.oauth.enableTicketFallbackByTicket(tid, secret)
				h.loginMu.Lock()
				if p, ok := h.logins[tid]; ok {
					p.Secret = secret
					log.Printf("oauth callback: updated secret for ticket=%s", shortID(tid))
				}
				h.loginMu.Unlock()
			}
		}
		http.Redirect(w, r, redirect, http.StatusTemporaryRedirect)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if code == "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("<h3>登录失败：缺少 code</h3><p>请回到 WebUI 重新发起登录。</p>"))
		return
	}
	candidates := h.oauth.codeSessionCandidates(r.URL.Query().Get("ticket_id"), secret)
	if len(candidates) == 0 {
		// 没有匹配（浏览器在远端时 code 通道不可用），提示用 ticket 通道
		_, _ = w.Write([]byte("<h3>登录已提交，请回到 WebUI 等待结果。</h3>"))
		return
	}
	// portal 的回调可能不带任何配对信息（实测只带 code），因此逐个候选尝试。
	// 授权码与 PKCE verifier 一对一校验：用错只会 STS5.1805，不会消耗授权码。
	var (
		tok     *upstream.TokenResponse
		sess    *oauthSession
		lastErr error
	)
	for _, cand := range candidates {
		t, err := h.cfg.OAuthClient.ExchangeCode(r.Context(), h.cfg.LoginConfig, code, cand.Verifier, cand.Port, cand.DPoPPrivateKey)
		if err == nil {
			tok, sess, lastErr = t, cand, nil
			break
		}
		lastErr = err
	}
	if lastErr != nil {
		// STS5.1805 = 授权码与服务端保存的 PKCE verifier 对不上，最常见的成因是
		// 链接生成后服务重启过（会话只在内存里）或重复使用了旧链接。
		hint := ""
		if strings.Contains(lastErr.Error(), "STS5.1805") || strings.Contains(lastErr.Error(), "invalid authorization code") {
			hint = "<p>授权码已失效：请回到 WebUI 重新点「登录」获取新链接，" +
				"并确保从生成到完成授权期间服务没有重启。</p>"
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<h3>换取凭证失败：" + lastErr.Error() + "</h3>" + hint))
		return
	}
	if err := h.saveLoginResult(tok, sess.Verifier, sess.DPoPPrivateKey); err != nil {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<h3>保存账号失败：" + err.Error() + "</h3>"))
		return
	}
	h.oauth.complete(sess.ID)
	_, _ = w.Write([]byte("<h3>登录成功，可关闭此页面并回到 WebUI。</h3>"))
}

func tokName(t *upstream.TokenResponse) string {
	if t == nil {
		return ""
	}
	return t.UserName
}

func tokToken(t *upstream.TokenResponse) string {
	if t == nil {
		return ""
	}
	return t.Credentials.SecurityToken
}

// saveLoginResult 落盘 auth 并加入账号池。
func (h *Handler) saveLoginResult(tok *upstream.TokenResponse, codeVerifier string, dpopPrivateJWK ...upstream.DPoPPrivateJWK) error {
	if h.cfg.AuthDir == "" {
		return errors.New("auth_dir not configured")
	}
	cred := tok.Credentials
	var privateJWK map[string]string
	if len(dpopPrivateJWK) > 0 {
		privateJWK = map[string]string(dpopPrivateJWK[0])
	}
	a := auth.New(tok.UserID, tok.UserName, tok.DomainID,
		cred.SecurityToken, cred.AccessKeyID, cred.SecretAccessKey,
		cred.Expiration, tok.RefreshToken, codeVerifier)
	a.SetClientID(h.cfg.LoginConfig.ClientID)
	a.SetDPoPPrivateKey(privateJWK)

	// portal 回调只回传 code，不带身份；user_id 为空会让 auth.FileName() 退化成
	// codearts-unknown.json，账号池按 UserID 建索引就会加载不到（或与既有账号重复）。
	// 因此落盘前用 STS 凭证把身份补全，补全失败也要保证 user_id 有值。
	if a.UserID == "" || a.UserName == "" {
		uid, uname, domain := lookupIdentity(a)
		if uid == "" {
			// 兜底：refresh_token 里的 sub 是唯一且稳定的，避免写出 unknown 文件
			uid = identityFromRefreshToken(tok.RefreshToken)
			log.Printf("webui login: identity lookup failed, fallback user_id=%q", uid)
		}
		if uid != "" {
			a.UserID, a.UserName = uid, firstNonEmpty(uname, a.UserName)
			if domain != "" {
				a.DomainID = domain
			}
		}
	}
	if err := auth.SaveNew(h.cfg.AuthDir, a); err != nil {
		return err
	}
	if p := h.cfg.Pool.AddAccount(a); p != nil && p.Auth != nil {
		// 刚登录的账号先不探测：用户很可能马上就要用，探测占用的上游会话
		// 槽位释放很慢，会把第一个真实请求挤到排队。
		noteTraffic(a.UserID)
		log.Printf("webui login success user_id=%s name=%s", a.UserID, a.UserName)
	} else {
		log.Printf("webui login saved user_id=%s name=%s (pool add failed)", a.UserID, a.UserName)
	}
	return nil
}

// lookupIdentity 用刚拿到的 STS 凭证查身份（先 caller-identity，再 current/user）。
func lookupIdentity(a *auth.Auth) (uid, name, domain string) {
	cred := upstream.SignCredential{
		AccessKeyID:     a.AccessKeyID,
		SecretAccessKey: a.SecretAccessKey,
		SecurityToken:   a.CloudDragonTok,
	}
	if uid, name, domain, err := upstream.CallerIdentity(cred); err == nil && uid != "" {
		return uid, name, domain
	} else if err != nil {
		log.Printf("webui login: caller-identity: %v", err)
	}
	if uid, name, domain, err := upstream.CurrentUser(cred); err == nil && uid != "" {
		return uid, name, domain
	} else if err != nil {
		log.Printf("webui login: current/user: %v", err)
	}
	return "", "", ""
}

// identityFromRefreshToken 从 JWT 形式的 refresh_token 里取 sub 作为兜底 user_id。
func identityFromRefreshToken(tok string) string {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return ""
	}
	return claims.Sub
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// models
// ---------------------------------------------------------------------------

// models 返回模型列表：优先动态（缓存 1h），失败回退静态表（仅精确模型名）。
func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   h.modelList(),
	})
}

// modelList 动态获取模型列表并包装成 OpenAI 格式。
func (h *Handler) modelList() []map[string]any {
	entries := modelEntries(h.fetchDynamicModels())
	// CLI 后端能用的模型单独补进列表：它们不在直连可用目录里（直连对这些模型
	// 会回 TM.000010051），但对客户端必须可见。
	if extra := h.cliModelExtras(entries); len(extra) > 0 {
		entries = append(entries, extra...)
	}
	// 过滤掉「已知不可用」的模型：这些条目在客户端点开就是 404 / benefit not
	// found，列出来只会误导。必须作用在最终条目上——静态兜底表也会补位，
	// 只在动态结果上过滤会让被下架的模型又从静态表冒出来。
	// 未知（还没探测出结论）的保留：宁可让用户试，也别把可用模型藏起来。
	if len(entries) > 0 {
		kept := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			id, _ := e["id"].(string)
			if !h.modelKnownUnusable(id) {
				kept = append(kept, e)
			}
		}
		if len(kept) > 0 {
			entries = kept
		}
	}
	// 刚发现到的模型还没有可用性结论：后台补一轮探测，供后续请求过滤。
	// （首次请求返回的是「发现结果」，之后才收敛到「真实可用」。）
	h.probeUnknownAsync()
	return entries
}

// probeUnknownAsync 后台探测「还没有结论」的模型，不阻塞请求。
func (h *Handler) probeUnknownAsync() {
	availability.Lock()
	busy := availability.sweeping
	if !busy {
		availability.sweeping = true
	}
	availability.Unlock()
	if busy {
		return
	}
	go func() {
		defer func() {
			availability.Lock()
			availability.sweeping = false
			availability.Unlock()
		}()
		h.runProbes(h.pendingProbes())
	}()
}

// modelKnownUnusable 报告该模型是否在**所有**健康账号上都被判定为不可用。
// 只要有一个账号没结论或可用，就返回 false（列表保留该模型）。
func (h *Handler) modelKnownUnusable(model string) bool {
	anyKnown, allUnusable := false, true
	for _, acct := range h.cfg.Pool.Accounts() {
		if acct == nil || !h.cfg.Pool.Healthy(acct.Name) {
			continue
		}
		st, _ := modelAvailability(acct.UID, model)
		if st == availUnknown {
			return false // 还没结论，别急着下架
		}
		anyKnown = true
		if st != availUnusable {
			allUnusable = false
		}
	}
	return anyKnown && allUnusable
}

// modelEntries 把账号模型目录 + 静态兜底包装成 OpenAI /v1/models 条目。
//
// 上游模型 ID 区分大小写：既列精确 ID（GLM-5.2），也补一条小写别名（glm-5.2，
// 老客户端习惯用小写），聊天时由 CanonicalModel 归一回精确 ID。
// 静态表只在动态目录缺失该 ID 时补位，顺序固定（动态已排序，静态按表序）。
func modelEntries(infos []upstream.ModelInfo) []map[string]any {
	out := make([]map[string]any, 0, len(infos)+len(staticModels))
	seen := map[string]bool{}
	add := func(id string, ctx, maxOut int64, benefit bool) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		if ctx == 0 {
			ctx = 131072 // 兜底
		}
		entry := map[string]any{
			"id":             id,
			"object":         "model",
			"created":        1753600000,
			"owned_by":       "codearts",
			"context_length": ctx,
		}
		if maxOut > 0 {
			entry["max_output_tokens"] = maxOut
		}
		if benefit {
			entry["benefit"] = true
		}
		out = append(out, entry)
	}
	// addAlias 精确 ID + 就近补一条小写别名（已是小写则跳过）。
	addAlias := func(id string, ctx, maxOut int64, benefit bool) {
		add(id, ctx, maxOut, benefit)
		if lower := strings.ToLower(id); lower != id {
			add(lower, ctx, maxOut, benefit)
		}
	}
	for _, mi := range infos {
		addAlias(mi.ID, mi.ContextWindow, mi.MaxTokens, mi.Benefit)
	}
	for _, sm := range staticModels {
		addAlias(sm.ID, sm.ContextWindow, 0, sm.Benefit)
	}
	return out
}

// fetchDynamicModels 刷新各账号模型目录并返回合并后的展示列表，缓存 1h。
//
// 目录按账号存放（限时福利按账号授予，账号之间不能互相污染），因此这里逐个健康
// 账号发现并写入其目录；发现失败的账号沿用旧目录或冷启动种子。
func (h *Handler) fetchDynamicModels() []upstream.ModelInfo {
	dynamicModelsCache.RLock()
	if len(dynamicModelsCache.ids) > 0 && time.Since(dynamicModelsCache.fetched) < dynamicModelsTTL {
		out := dynamicModelsCache.ids
		dynamicModelsCache.RUnlock()
		return out
	}
	// 失败负缓存：冷却期内不再请求上游。
	if !dynamicModelsCache.lastFail.IsZero() && time.Since(dynamicModelsCache.lastFail) < modelsFetchFailCooldown {
		dynamicModelsCache.RUnlock()
		return nil
	}
	dynamicModelsCache.RUnlock()

	var sets [][]upstream.ModelInfo
	for _, acct := range h.cfg.Pool.Accounts() {
		if acct.Auth == nil || !h.cfg.Pool.Healthy(acct.Name) {
			continue
		}
		if !upstream.AccountCatalogStale(acct.UID) {
			if infos, ok := upstream.AccountModels(acct.UID); ok {
				sets = append(sets, infos)
				continue
			}
		}
		infos, err := h.cfg.Upstream.FetchModels(acct.Auth) // 成功即写入该账号目录
		if err != nil {
			log.Printf("model discovery failed for account %s: %v", acct.Name, err)
			continue
		}
		if len(infos) == 0 {
			log.Printf("model discovery returned no models for account %s", acct.Name)
			continue
		}
		sets = append(sets, infos)
	}
	infos := upstream.MergeModels(sets...)
	if len(infos) == 0 {
		dynamicModelsCache.Lock()
		dynamicModelsCache.lastFail = time.Now()
		dynamicModelsCache.Unlock()
		return nil
	}
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = infos
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{} // 成功则清空负缓存
	dynamicModelsCache.Unlock()
	return infos
}

// pickAccount 挑一个「目录里登记了这个模型」的健康账号，没有则退回普通轮转。
//
// 混合账号池里各账号的套餐不同：/v1/models 展示的是并集，若把请求先发给目录里
// 没有该模型的账号，上游会按「未注册模型」报 400，既浪费一次轮转（MaxRotate 只有
// 3 次，池子超过 3 个账号时可能永远轮不到有能力的那台），又会给健康账号记错误、
// 累计到阈值就冷却 10 分钟。所以按能力优先挑号。
func (h *Handler) pickAccount(tried map[string]bool, model string) *pool.Account {
	// 先同步「哪些号的华为会话槽快满了」，否则本地看谁都空闲。
	h.feedSessionCounts()
	want := strings.ToLower(upstream.CanonicalModel(model))
	if acct := h.pickByCatalog(tried, want); acct != nil {
		return acct
	}
	// 目录里没人登记这个模型。两种可能：① 谁都没有；② 目录还没发现
	// （客户端只调 /v1/chat/completions、从没调过 /v1/models 就属于这种）。
	// 直接退回轮转的话，混合池里没有该模型的账号会先吃一次 400，白耗 MaxRotate
	// （默认 3 次，账号多于 3 个时可能永远轮不到有能力的那台），还会给健康账号
	// 记错误、到阈值冷却 10 分钟。所以先补齐缺失的目录再挑一次。
	h.discoverMissingCatalogs(tried)
	if acct := h.pickByCatalog(tried, want); acct != nil {
		return acct
	}
	return h.cfg.Pool.PickExcluding(tried)
}

// pickByCatalog 在已发现目录的健康账号里按「会话槽 > 并发负载/权重 > 最久未用」挑出能服务该模型的账号。
func (h *Handler) pickByCatalog(tried map[string]bool, wantLower string) *pool.Account {
	exclude := make(map[string]bool, len(tried))
	for name, skip := range tried {
		if skip {
			exclude[name] = true
		}
	}
	eligible := 0
	for _, acct := range h.cfg.Pool.Accounts() {
		if acct == nil || exclude[acct.Name] {
			continue
		}
		models, known := upstream.AccountModels(acct.UID)
		if !known || !catalogHas(models, wantLower) {
			exclude[acct.Name] = true
			continue
		}
		if st, _ := modelAvailability(acct.UID, wantLower); st == availUnusable {
			exclude[acct.Name] = true // 该账号实测调不通这个模型，别选它
			continue
		}
		eligible++
	}
	if eligible == 0 {
		return nil
	}
	return h.cfg.Pool.PickExcluding(exclude)
}

// pickCreditPlusReplacement 为当前处于今日积分负档（minus）的粘性会话寻找一个
// 「健康、能服务当前模型、华为会话槽未满且今日积分为正（plus）」的替代账号；
// 找不到则返回 nil（留在原号保持粘性，避免退化到另一个同样亏积分的号）。
func (h *Handler) pickCreditPlusReplacement(origName string, tried map[string]bool, model string) *pool.Account {
	h.feedSessionCounts()
	exclude := make(map[string]bool, len(tried)+1)
	for name, skip := range tried {
		if skip {
			exclude[name] = true
		}
	}
	exclude[origName] = true
	for _, acct := range h.cfg.Pool.Accounts() {
		if acct == nil || exclude[acct.Name] {
			continue
		}
		if !h.cfg.Pool.IsCreditPlus(acct.UID) || !h.cfg.Pool.SessionsFree(acct.Name) {
			exclude[acct.Name] = true
		}
	}
	cand := h.pickAccount(exclude, model)
	if cand == nil || !h.cfg.Pool.IsCreditPlus(cand.UID) || !h.cfg.Pool.SessionsFree(cand.Name) {
		return nil
	}
	return cand
}

// discoverMissingCatalogs 为「目录未知或已过期」的健康账号补一次模型发现。
//
// 只在聊天挑号失败时调用（不是热路径），且有 CatalogTTL 与失败退避兜底：
// 刚发现过的账号不会被重复打，上游某一路挂了也不会每次请求都空等超时。
func (h *Handler) discoverMissingCatalogs(tried map[string]bool) {
	for _, acct := range h.cfg.Pool.Accounts() {
		if acct == nil || acct.Auth == nil || tried[acct.Name] || !h.cfg.Pool.Healthy(acct.Name) {
			continue
		}
		if !upstream.AccountCatalogStale(acct.UID) {
			continue
		}
		if _, err := h.cfg.Upstream.FetchModels(acct.Auth); err != nil {
			log.Printf("lazy model discovery failed for account %s: %v", acct.Name, err)
		}
	}
}

// accountCanServe 报告账号目录里是否登记了该模型；账号不存在或目录未知时乐观放行
// （交给上游判定，不凭缺失的目录拒请求）。
func (h *Handler) accountCanServe(acct *pool.Account, model string) bool {
	if acct == nil {
		return true
	}
	models, known := upstream.AccountModels(acct.UID)
	if !known {
		return true
	}
	return catalogHas(models, strings.ToLower(upstream.CanonicalModel(model)))
}

// catalogHas 按小写 ID 在模型目录里查模型。
func catalogHas(models []upstream.ModelInfo, wantLower string) bool {
	for _, mi := range models {
		if strings.ToLower(mi.ID) == wantLower {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// chat
// ---------------------------------------------------------------------------

func (h *Handler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	if len(body) > maxBodyBytes {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 8MB limit")
		return
	}
	req, err := parseChatRequest(body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	tools, err := nativeTools(req.Tools, req.ToolChoice)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	affinity := r.Header.Get("X-Codearts-Chat-Id")
	if affinity == "" {
		affinity = r.Header.Get("X-Session-Affinity")
	}
	if affinity == "" {
		affinity = r.Header.Get("X-Session-Id")
	}
	req.ConversationID = conversationIDFor(req, affinity)

	toolsOn := toolsActive(req)
	model := h.cfg.DefaultModel
	if req.Model != "" && req.Model != "auto" {
		model = req.Model
	}

	// 命中 CLI 后端的模型走 codearts serve（官方 CLI 走加密通道，可绕开直调的
	// TM.000010051「无权调用该模型」）；其余保持原直连路径不变。
	if cliModel, ok := h.cliModelFor(model); ok {
		h.chatViaCLI(w, r, req, cliModel, affinity)
		return
	}

	// OpenAI 线格式本身不携带会话 ID；conversationIDFor 用首条 user 消息
	// 为整条 Agent 工具链固定 CodeArts 内置 chat_id 与账号亲和。V2 接口
	// 不保留语义上下文，所以每轮仍重放完整 OpenAI 历史。
	explicitChat := validChatID(req.ConversationID)
	// stickyState 记本轮亲和的结局，用它回 X-Sticky：
	//   hit = 命中已有绑定；new = 本轮新建（临时）绑定；miss = 没有可用绑定。
	// stickyReset 记绑定被丢掉的原因，只在真正清绑定时写。
	stickyState := "miss"
	stickyReset := ""
	stickyAcct := ""
	if explicitChat {
		var why string
		stickyAcct, why = h.stickyAccountEx(req.ConversationID)
		switch why {
		case "hit":
			stickyState = "hit"
		case "ttl":
			stickyReset = "ttl"
		}
	}
	msgs := buildUpstreamMessages(req, toolsOn)

	// 已经确认「所有健康账号都用不了这个模型」时直接快速失败：不必再打上游、
	// 也不必把账号轮转一遍（轮转只会拿到同样的 not registered / benefit not found）。
	if h.modelKnownUnusable(model) {
		writeOpenAIError(w, http.StatusNotFound, "model_not_available",
			"model "+model+" is not available on any configured account")
		return
	}

	tried := map[string]bool{}
	for _, acct := range h.cfg.Pool.Accounts() {
		if st, reason := modelAvailability(acct.UID, model); st == availUnusable && reason == modelAccessDeniedReason {
			tried[acct.Name] = true
		}
	}
	if tried[stickyAcct] {
		// 绑定号已被判定「这个模型不可用」：留着只会每次都先失败一次再换号。
		stickyAcct = ""
		stickyState = "miss"
		stickyReset = "model_denied"
	}
	var lastErr error
	var modelAccessErr error

	// 换号时必须重算签名凭证与福利档位：华为按 AK/SK 归属的账号记账，
	// 只改 acct 会「用旧账号的凭证打新账号的通道」，等于换号没换凭证
	// （2026-12-03 实测：换号后仍报旧号的 TM.00001041，绑定和日志却记在新号上）。
	var cred upstream.SignCredential
	var benefit bool

	applyAccount := func(a *pool.Account) {
		token, accessKeyID, secretAccessKey := a.Auth.Credentials()
		cred = upstream.SignCredential{
			AccessKeyID:     accessKeyID,
			SecretAccessKey: secretAccessKey,
			SecurityToken:   token,
		}
		benefit = upstream.IsBenefitModel(a.UID, model)
	}
	for i := 0; i < h.cfg.MaxRotate; i++ {
		var acct *pool.Account
		if stickyAcct != "" {
			// 续接会话：锁定原账号（若仍健康）；但如果原账号今日积分已落入负档（minus），
			// 且池里还有健康、有会话空槽的正档（plus）账号，优先迁移过去。
			acct = h.cfg.Pool.Get(stickyAcct)
			if acct == nil || !h.cfg.Pool.Healthy(stickyAcct) {
				stickyAcct = ""
				stickyState = "miss"
				stickyReset = "unhealthy"
				acct = h.pickAccount(tried, model)
			} else if h.cfg.Pool.IsCreditMinus(acct.UID) {
				if alt := h.pickCreditPlusReplacement(acct.Name, tried, model); alt != nil {
					log.Printf("sticky credit_minus migrate: %s -> %s", acct.Name, alt.Name)
					stickyAcct = ""
					stickyState = "miss"
					stickyReset = "credit_minus"
					acct = alt
				} else {
					tried[acct.Name] = true
				}
			} else {
				tried[acct.Name] = true
			}
		}
		if acct == nil {
			acct = h.pickAccount(tried, model)
		}
		if acct == nil {
			break
		}
		tried[acct.Name] = true

		// 先落一条临时绑定：同一个会话在首次请求失败/换号重试时也留在同一个号上，
		// 不必等成功回包才记（以前只有 storeChat 里写，首个请求失败就等于没绑过）。
		// 成功时由 storeChat 转正，换号或失败时用 forgetStickyIfProvisional 撤销。
		if explicitChat && stickyAcct == "" && h.setStickyProvisional(req.ConversationID, acct.Name) {
			stickyState = "new"
		}

		// 阻塞等待并发槽位（上游单账号并发会话释放慢，串行最稳）。
		// 超时 180s 排队（5 个请求 × ~30s 上限），避免高并发立即失败跳号。
		if !h.cfg.Pool.AcquireLockWait(acct.Name, 180*time.Second) {
			log.Printf("account %s concurrent limit reached after wait, trying next", acct.Name)
			continue
		}

		ok, verr := h.cfg.Pool.Validate(acct)
		if verr == nil && !ok {
			h.cfg.Pool.ReleaseLock(acct.Name)
			lastErr = errors.New("token invalid")
			continue
		}
		if verr != nil {
			h.cfg.Pool.ReleaseLock(acct.Name)
			lastErr = verr
			continue
		}

		// 检查是否需要保活
		if h.cfg.Pool.NeedKeepalive(acct.Name) {
			h.cfg.Pool.PingKeepalive(acct.Name)
		}

		chatID := req.ConversationID
		// 上游要求 chat_id 为 32 位十六进制（UUID 去连字符）；无显式 id 时每次新建。
		if !validChatID(chatID) {
			chatID = randHex(32)
		}

		applyAccount(acct)
		chatOpts := upstream.ChatOptions{
			ReasoningEffort: req.ReasoningEffort,
			MaxTokens:       req.MaxTokens,
			Temperature:     req.Temperature,
			TopP:            req.TopP,
			Tools:           tools,
			ToolChoice:      nativeToolChoice(req.ToolChoice),
		}
		// 上游并发会话/TPM 排队是瞬时的。对齐 CodeArts Agent IDE
		// 参考实现：默认每 10s 重试同一账号，最多 180 次（30min）。
		// 等待期间释放并发锁，让排队的请求也能尝试（避免死锁式串行等待）。
		var rc io.ReadCloser
		var serr error
		origAcctName := acct.Name
		authRetried := false
		limitStreak := 0
		// borrowed = 这次响应是从别的号借来的（原号在忙）。借来的号不能被写成主绑定。
		borrowed := false
		switchCount := 0                // 连续撞队列限流的次数（判分段退避）
		limitWaited := time.Duration(0) // 本轮已为限流等掉的时间
		// 限时福利路由按「本次实际使用的账号」判定：账号池里套餐可能不同。
		// 命中与否要在本次请求开始时就定死：下面换号会把 stickyState 改成 "miss"，
		// 若阈值跟着它变，命中会话的「只等不换」预算会在换一次号后失效（实测 12s 内换两次）。
		wasStickyHit := stickyState == "hit"
		noteTraffic(acct.UID) // 有真实流量：本轮探测整体避让
		for retry := 0; retry < h.cfg.QueueMaxAttempts; retry++ {
			rc, serr = acct.Client.ChatStreamWithOptions(r.Context(), chatID, msgs, "", cred, acct.UserName, model, chatOpts, benefit)
			if serr == nil {
				break
			}
			var ae *upstream.ApiError
			if errors.As(serr, &ae) && (ae.Status == 401 || ae.Code == 401) && !authRetried && acct.Auth.Refresh() != "" {
				if rerr := h.cfg.Pool.RefreshToken(acct.Name); rerr == nil {
					applyAccount(acct)
					authRetried = true
					log.Printf("upstream 401 account=%s: token refreshed, retrying request once", acct.Name)
					continue
				} else {
					log.Printf("upstream 401 account=%s: refresh before retry failed: %v", acct.Name, rerr)
				}
			}
			if errors.As(serr, &ae) && isQueueLimitError(ae) {
				// 华为侧会话释放有十几秒滞后，固定 10s 等待会把首字拖到 20-30s。
				// 改成 2s 起翻倍、封顶 QueueRetryDelay：短时间内可能刚好赶上释放。
				delay := queueBackoff(retry, h.cfg.QueueRetryDelay)
				// 把华为返回的错误原文/状态码一起打出来：否则只知道「撞限流」，
				// 分不清是并发会话（TM.00001041）、RPS（81101）还是 TPM（81114），
				// 只能靠猜（2026-12-01 排查 7 个号都被调用时就是卡在这里）。
				log.Printf("upstream queue limit retry=%d/%d account=%s, waiting %s (code=%d http=%d msg=%s)",
					retry+1, h.cfg.QueueMaxAttempts, acct.Name, delay,
					ae.Code, ae.Status, truncateMsg(ae.Message, 200))
				// 释放锁让其他请求有机会，等待后重新获取
				h.cfg.Pool.ReleaseLock(acct.Name)
				limitStreak++
				// 分段退避：轻负载下撞一次限流不值得换号（换号=在华为侧多开一个会话，
				// 每号只有 3 个并发会话槽），先短退避、保留绑定；连续 4 次或累计等到
				// 15s 仍未拿到槽位，才认定这个号确实排不上，走下面的换号逻辑。
				// 命中（这条会话上次就在这个号上）时更保守：换号的代价是
				// 新账号多开一个会话、旧账号的会话还要挂到释放，这正是「越换越满」的来源。
				// 先把本轮真正会等的时间定下来，再做阈值判断：否则判断用 8s、实际等 10s，
				// 「累计等 15s 就换号」会被拖到 22s 才升级，远早于华为 ~60s 的释放周期。
				if limitStreak >= 2 {
					delay = h.cfg.QueueRetryDelay
				}
				streakLimit, waitLimit, switchLimit := 4, 15*time.Second, stickySwitchLimit
				if wasStickyHit {
					streakLimit, waitLimit, switchLimit = stickyHitStreakLimit, stickyHitWaitLimit, stickyHitSwitchLimit
				}
				if !(limitStreak >= streakLimit || limitWaited+delay > waitLimit) {
					log.Printf("upstream queue limit streak=%d account=%s, keep sticky, waiting %s (code=%d http=%d msg=%s)",
						limitStreak, acct.Name, delay, ae.Code, ae.Status, truncateMsg(ae.Message, 200))
					limitWaited += delay
					select {
					case <-time.After(delay):
					case <-r.Context().Done():
						writeOpenAIError(w, http.StatusServiceUnavailable, "client_cancelled", "client disconnected")
						return
					}
					if !h.cfg.Pool.AcquireLockWait(acct.Name, 30*time.Second) {
						lastErr = errors.New("concurrent limit: could not reacquire lock after wait")
						break
					}
					continue
				}
				// 到这里才准备换号。命中会话走「快响应借用」：只有在真正借到空闲号并完成切换时，
				// 才标 borrowed=true 与 stickyReset="queue_limit"；若无号可借留在原号成功，
				// 仍算正常命中（刷新主绑定 TTL，不误报 queue_limit）。
				if !wasStickyHit {
					if stickyState == "hit" || stickyState == "new" {
						stickyState = "miss"
						if stickyReset == "" {
							stickyReset = "queue_limit"
						}
					}
					h.forgetStickyIfProvisional(req.ConversationID, acct.Name)
				}
				// 队列限流是按上游 chat_id 排的：同一条会话被拒后重试仍排在同一条队列，
				// 实测能一路等到 50s+；同一时刻新会话却能立刻拿到槽位。因此重试前换一条新会话
				// （客户端显式指定 chat_id 时不改），并解除账号黏性，让选号可以换号。
				if !wasStickyHit {
					stickyAcct = ""
				}
				// 注意：这里**不要**给每次重试换新 chat_id。上游按账号统计「并发会话数」，
				// 每换一次就多一个会话，反而更快撞上限（实测换会话后重试次数从 7 次涨到 9 次）。
				// 能换号就换号：另一个账号此刻往往是空的，干等这个账号释放要 60s。
				// 但换号必须配一次短停：两个账号同时被限流时若无等待，会在几秒内来回切 30 次，
				// 把上游打成 concurrent limit (transient)，请求直接失败。所以只在最初几次
				// 重试里换号，之后老实按退避等。
				// 换号必须有上限（stickySwitchLimit）：华为「每账号 3 个并发会话」是硬上限，
				// 全池打满时换号换到的号一样排不上，于是一个请求会在 8 个号之间来回跳
				// （2026-12-03 实测一次请求 retry=3..8 每跳一次换一个号），既救不了首字，
				// 又白白在华为侧多开会话、把临时绑定一路撤掉。
				// 因此：最多换 stickySwitchLimit 次；换到新号后本账号的短退避额度重置
				// （新账号是新队列，值得再给 3 次机会）；到上限后就老实在这个号上等。
				if switchCount < switchLimit && retry < 6 {
					h.feedSessionCounts()
					exclude := make(map[string]bool, len(tried)+1)
					for name := range tried {
						exclude[name] = true
					}
					exclude[acct.Name] = true
					if alt := h.cfg.Pool.PickOtherIdleExcluding(exclude); alt != nil {
						if h.cfg.Pool.AcquireLockWait(alt.Name, 5*time.Second) {
							log.Printf("upstream queue limit: switch account %s -> %s (retry=%d switch=%d/%d)",
								acct.Name, alt.Name, retry+1, switchCount+1, switchLimit)
							select {
							case <-time.After(1500 * time.Millisecond):
							case <-r.Context().Done():
								h.cfg.Pool.ReleaseLock(alt.Name)
								return
							}
							if ok, verr := h.cfg.Pool.Validate(alt); verr != nil || !ok {
								// 换到的号自己可能已经不可用（token 过期/被禁用）：放弃这次换号，
								// 留在原账号上继续等，别把请求丢给一个必然失败的号。
								h.cfg.Pool.ReleaseLock(alt.Name)
								log.Printf("upstream queue limit: alt %s unusable (ok=%v err=%v), stay on %s",
									alt.Name, ok, verr, acct.Name)
							} else {
								acct = alt
								tried[acct.Name] = true
								// 换号必须重算签名凭证与福利档位：华为按 AK/SK 归属的账号记账，
								// 复用旧凭证等于「换号没换凭证」（2026-12-03 实测）。
								applyAccount(acct)
								noteTraffic(acct.UID)
								if wasStickyHit {
									borrowed = acct.Name != origAcctName
									if borrowed && stickyReset == "" {
										stickyReset = "queue_limit"
									}
								}
								authRetried = false
								switchCount++
								limitStreak = 0
								limitWaited = 0
								continue
							}
						}
					}
				}
				if switchCount >= switchLimit {
					log.Printf("upstream queue limit: switch budget used (%d), waiting on %s instead",
						switchCount, acct.Name)
				}
				select {
				case <-time.After(delay):
				case <-r.Context().Done():
					writeOpenAIError(w, http.StatusServiceUnavailable, "client_cancelled", "client disconnected")
					return
				}
				if !h.cfg.Pool.AcquireLockWait(acct.Name, 30*time.Second) {
					lastErr = errors.New("concurrent limit: could not reacquire lock after wait")
					break
				}
				continue
			}
			break // 非并发错误，跳出重试
		}
		var comp *upstream.RawCompletion
		readCompletion := serr == nil && !req.Stream
		if readCompletion {
			comp, serr = upstream.AggregateRaw(rc)
			rc.Close()
		}
		if serr != nil {
			modelDenied := upstreamUnavailableReason(serr) == modelAccessDeniedReason
			if modelDenied {
				markUnusable(acct.UID, model, modelAccessDeniedReason)
			}
			h.cfg.Pool.ReleaseLock(acct.Name) // 释放槽位再换号
			if isParamInvalidError(serr) {
				// Client request-param problem: rotating accounts yields the same 400,
				// and cooling accounts takes down the whole pool for minutes.
				writeOpenAIError(w, http.StatusBadRequest, "invalid_request",
					"upstream rejected request params: "+truncateMsg(serr.Error(), 200))
				return
			}
			if modelDenied {
				modelAccessErr = serr
				stickyAcct = ""
				stickyState = "miss"
				stickyReset = "model_denied"
				h.forgetStickyIfProvisional(req.ConversationID, acct.Name)
				continue
			}
			lastErr = serr
			h.forgetStickyIfProvisional(req.ConversationID, acct.Name)
			if readCompletion {
				h.cfg.Pool.Cooldown(acct.Name, pool.CoolErr, h.cfg.ErrCooldown, serr.Error())
				continue
			}
			if h.handleUpstreamError(acct, model, serr) {
				// 模型级错误：换账号也是同样结果，直接给客户端明确答复。
				writeOpenAIError(w, http.StatusNotFound, "model_not_available",
					"model "+model+" is not available: "+truncateMsg(serr.Error(), 200))
				return
			}
			continue
		}
		noteTraffic(acct.UID)

		w.Header().Set("X-Codearts-Chat-Id", chatID)
		// 把亲和的结局回给面板，落进 request_logs —— 否则「为什么换号了」只能靠
		// 数上游日志的行（2026-12-01 排查 7 个号几分钟内都被调用就是这么查的）。
		w.Header().Set("X-Sticky", stickyState)
		if stickyReset != "" {
			w.Header().Set("X-Sticky-Reset", stickyReset)
		}

		storeChat := func() {
			// 借用来的号不能写成主绑定：否则每次限流都把这条会话漂到一个新号上。
			if borrowed {
				return
			}
			// 仅缓存显式会话，便于同 conversation_id 续聊；不把一次性测连写进账号默认会话。
			if !explicitChat {
				return
			}
			h.convMu.Lock()
			h.chats[acct.Name] = chatID
			// 这里已经持有 convMu：写粘性记录必须直接写字段，不能再调 setStickyAccount
			// （它内部会 Lock 同一个 Mutex —— 那会自死锁：请求拿到上游响应后永久挂住）。
			if h.cfg.Session.Enabled && req.ConversationID != "" {
				// 转正：成功回包后这条绑定才算定下来（provisional=false）。
				h.convAcct[req.ConversationID] = convPin{acct: acct.Name, at: time.Now()}
			}
			h.convMu.Unlock()
			h.saveChats()
		}
		if req.Stream {
			var usage func(*upstream.RawCompletion) map[string]any
			if req.IncludeUsage {
				usage = func(comp *upstream.RawCompletion) map[string]any { return usageEstimate(msgs, comp) }
			}
			var firstAt time.Time
			var streamTokens int
			werr := upstream.StreamCaptureWithUsage(w, rc, model, func(comp *upstream.RawCompletion) {
				if firstAt.IsZero() {
					firstAt = time.Now() // 回调第一次进来 = 首字节到达
				}
				if comp.Usage != nil {
					streamTokens = usageTokens(comp.Usage)
				}
				storeChat()
				// 流式传输中定期保活
				h.cfg.Pool.PingKeepalive(acct.Name)
			}, usage)
			rc.Close()
			if werr != nil {
				log.Printf("chat stream account=%s error: %v", acct.Name, werr)
				if upstreamUnavailableReason(werr) == modelAccessDeniedReason {
					markUnusable(acct.UID, model, modelAccessDeniedReason)
				} else if !isParamInvalidError(werr) {
					h.cfg.Pool.NoteError(acct.Name, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
				}
			} else {
				markUsable(acct.UID, model)
				h.cfg.Pool.NoteSuccess(acct.Name)
			}
			status := http.StatusOK
			if werr != nil {
				status = http.StatusBadGateway
			}
			var ttfb time.Duration
			if !firstAt.IsZero() {
				ttfb = firstAt.Sub(started)
			}
			h.logAccess(model, true, status, acct, started, ttfb, streamTokens)
			h.cfg.Pool.ReleaseLock(acct.Name) // 释放锁
			return
		}

		markUsable(acct.UID, model)
		h.cfg.Pool.ReleaseLock(acct.Name) // 释放锁

		content, finish := comp.Content, comp.Finish
		calls := fromUpstreamToolCalls(comp.ToolCalls)
		// 原生 tool_calls 是 GLM-5.2 的主路径。仅保留文本协议解析作为
		// 旧模型/异常输出的兼容兜底，并同时检查 reasoning_content，
		// 避免模型把工具 JSON 放到思考通道时错误以 stop 结束。
		if toolsOn && len(calls) == 0 {
			if c, cleanContent, found := toolResponse(comp.Content + "\n" + comp.Reasoning); found {
				calls = c
				assignCallIDs(calls)
				content = cleanContent
				finish = "tool_calls"
			}
		}
		if len(calls) > 0 {
			finish = "tool_calls"
		}
		storeChat()
		h.cfg.Pool.NoteSuccess(acct.Name)

		usage := usageEstimate(msgs, comp)
		// 非流式拿不到「首字节」时刻（聚合完才有结果），TTFB 记 0 而不是拿总耗时冒充。
		h.logAccess(model, false, http.StatusOK, acct, started, 0, usageTokens(usage))
		writeJSON(w, http.StatusOK, buildCompletion(model, comp.Reasoning, content, calls, finish, chatID, usage))
		return
	}
	if lastErr == nil && modelAccessErr != nil {
		writeOpenAIError(w, http.StatusNotFound, "model_not_available",
			"model "+model+" is not available: "+truncateMsg(modelAccessErr.Error(), 200))
		return
	}
	// 失败也要告诉面板这一轮的亲和结局（否则只有成功请求才看得见）。
	w.Header().Set("X-Sticky", stickyState)
	if stickyReset != "" {
		w.Header().Set("X-Sticky-Reset", stickyReset)
	}
	msg := "all accounts unavailable (disabled/cooldown)"
	if lastErr != nil {
		msg += ": " + lastErr.Error()
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account", msg)
}

// buildUpstreamMessages 把 OpenAI 消息原生映射为 CodeArts V2 chat-completions。
// Chat-Id/Session-Id 只做亲和与缓存；多轮语义仍由完整 messages 承载。
func buildUpstreamMessages(req *chatRequest, toolsOn bool) []upstream.ChatMessage {
	_ = toolsOn // 保留参数以稳定内部调用面；工具 schema 由 ChatOptions 原生传递。
	keepCalls, keepResults := pairedToolMessages(req.Messages)
	out := make([]upstream.ChatMessage, 0, len(req.Messages))
	for i, m := range req.Messages {
		switch m.Role {
		case "system", "user":
			// 带分片（图片等）时把原始分片数组原样上送：华为 /api/v2/chat/completions
			// 的 content 支持 OpenAI 多模态数组，而 m.Text 只是拍平后的纯文本，
			// 用它就会把图片整段丢掉（2026-12-11 实测：带图请求只回一句「没有附图像」）。
			content := any(m.Text)
			if len(m.Parts) > 0 {
				content = partsAsAny(m.Parts)
			}
			out = append(out, upstream.ChatMessage{Role: m.Role, Content: content})
		case "assistant":
			reasoning := m.ReasoningContent
			wire := upstream.ChatMessage{Role: "assistant", Content: m.Text, ReasoningContent: &reasoning}
			if keepCalls[i] {
				for _, c := range m.ToolCalls {
					wire.ToolCalls = append(wire.ToolCalls, upstream.ChatToolCall{
						ID: c.ID, Type: "function",
						Function: upstream.ChatToolFunction{Name: c.Name, Arguments: c.Arguments},
					})
				}
				if m.Text == "" {
					wire.Content = nil
				}
			}
			out = append(out, wire)
		case "tool":
			if keepResults[i] {
				content := m.Text
				if content == "" {
					content = "(no output)"
				}
				out = append(out, upstream.ChatMessage{
					Role: "tool", Content: content, ToolCallID: m.ToolCallID, Name: m.Name,
				})
			}
		}
	}
	return out
}

// partsAsAny 把分片数组转成 []any：sanitizeContent 只认 []any（只动 text part，
// 图片等其它分片原样保留），而 json.Marshal 对两种形态的输出完全一致。
func partsAsAny(parts []map[string]any) []any {
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		out = append(out, p)
	}
	return out
}

// pairedToolMessages 只保留完整成对的 assistant.tool_calls + tool results。
// CodeArts 会对孤儿或部分成对的工具历史返回 400，并使后续每轮持续失败。
func pairedToolMessages(messages []openAIMessage) (map[int]bool, map[int]bool) {
	resultIndex := make(map[string]int)
	for i, m := range messages {
		if m.Role == "tool" && m.ToolCallID != "" {
			resultIndex[m.ToolCallID] = i
		}
	}
	keepCalls := make(map[int]bool)
	keepResults := make(map[int]bool)
	for i, m := range messages {
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		complete := true
		for _, c := range m.ToolCalls {
			if c.ID == "" {
				complete = false
				break
			}
			if _, ok := resultIndex[c.ID]; !ok {
				complete = false
				break
			}
		}
		if !complete {
			continue
		}
		keepCalls[i] = true
		for _, c := range m.ToolCalls {
			keepResults[resultIndex[c.ID]] = true
		}
	}
	return keepCalls, keepResults
}

// nativeTools preserves a named function choice by exposing only that function
// to the upstream, whose tool_choice accepts strings but not a named object.
func nativeTools(tools []map[string]any, choice toolChoiceOpenAI) ([]map[string]any, error) {
	if choice.Mode != "function" {
		return tools, nil
	}
	var selected map[string]any
	for _, tool := range tools {
		fn, ok := tool["function"].(map[string]any)
		if !ok || fn["name"] != choice.Function {
			continue
		}
		if selected != nil {
			return nil, fmt.Errorf("tool_choice function %q is defined more than once", choice.Function)
		}
		selected = tool
	}
	if selected == nil {
		return nil, fmt.Errorf("tool_choice function %q is not defined in tools", choice.Function)
	}
	return []map[string]any{selected}, nil
}

func nativeToolChoice(choice toolChoiceOpenAI) any {
	switch choice.Mode {
	case "none", "required":
		return choice.Mode
	case "function":
		// CodeArts InferHub only accepts string-form tool_choice; the object form
		// is rejected with InferHub.001001005.400 param invalid (measured 2026-10-06).
		// nativeTools limits the tools to the named function, so "required"
		// preserves the client's forced-function constraint.
		return "required"
	default:
		return "auto"
	}
}

func fromUpstreamToolCalls(calls []upstream.ChatToolCall) []openAIToolCall {
	out := make([]openAIToolCall, 0, len(calls))
	for _, c := range calls {
		out = append(out, openAIToolCall{ID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments})
	}
	assignCallIDs(out)
	return out
}

func usageEstimate(msgs []upstream.ChatMessage, comp *upstream.RawCompletion) map[string]any {
	if comp.Usage != nil {
		return comp.Usage
	}
	var pt int
	for _, m := range msgs {
		switch content := m.Content.(type) {
		case string:
			pt += len([]rune(content))/4 + 1
		default:
			raw, _ := json.Marshal(content)
			pt += len([]rune(string(raw)))/4 + 1
		}
	}
	ct := (len([]rune(comp.Content))+len([]rune(comp.Reasoning)))/4 + 1
	return map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct}
}

// buildCompletion 组装非流式响应。
func buildCompletion(model, reasoning, content string, calls []openAIToolCall, finish, chatID string, usage map[string]any) map[string]any {
	message := map[string]any{"role": "assistant"}
	if len(calls) > 0 {
		message["tool_calls"] = toOpenAIToolCalls(calls)
		if content == "" {
			message["content"] = nil
		} else {
			message["content"] = content
		}
	} else {
		message["content"] = content
	}
	if reasoning != "" {
		message["reasoning_content"] = reasoning
	}
	resp := map[string]any{
		"id":      fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano()),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
		"chat_id": chatID,
	}
	if usage != nil {
		resp["usage"] = usage
	}
	return resp
}

// handleUpstreamError 记录错误并决定是否处罚账号。
// 返回 true 表示这是「模型对这个账号不可用」的模型级错误：调用方应立即结束
// 轮转并向客户端返回明确错误（换账号也是同样的结果）。
func (h *Handler) handleUpstreamError(acct *pool.Account, model string, err error) bool {
	if isParamInvalidError(err) {
		return false
	}
	var ae *upstream.ApiError
	if errors.As(err, &ae) {
		// 「模型对这个账号不可用」是账号能力问题，不是账号故障，必须在状态码分支
		// **之前**判断：not registered / benefit not found 会被嵌入错误包装成
		// 5xx，落到下面的 `ae.Status >= 500` 就把健康账号冷却 10 分钟——实测
		// 调用一个未注册模型，整个账号被冷却，后续正常请求全部失败。
		if reason := upstreamUnavailableReason(err); reason != "" {
			markUnusable(acct.UID, model, reason)
			log.Printf("model unusable account=%s model=%s: %s", acct.Name, model, reason)
			return true
		}
		switch {
		case ae.Status == 401 || ae.Code == 401:
			h.cfg.Pool.Disable(acct.Name, "401 "+ae.Message)
		case ae.Status == 429:
			h.cfg.Pool.Cooldown(acct.Name, pool.CoolSoft, h.cfg.SoftCooldown, ae.Error())
		case ae.Status == 400 && isConcurrentLimitError(ae.Message):
			// 并发会话上限（TM.00001041）是瞬时错误：上游会话槽位会被其他请求释放，
			// 不冷却账号——池的并发锁已防止过载，冷却反而误伤后续请求。
			log.Printf("upstream concurrent limit (transient) account=%s msg=%s", acct.Name, truncateMsg(ae.Message, 80))
		case ae.Status >= 500:
			h.cfg.Pool.Cooldown(acct.Name, pool.CoolErr, h.cfg.ErrCooldown, ae.Error())
		default:
			h.cfg.Pool.NoteError(acct.Name, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
		}
		return false
	}
	h.cfg.Pool.NoteError(acct.Name, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
	return false
}

// isParamInvalidError 判断是否为上游「请求参数无效」类错误（InferHub.001001005）。
// 这类错误是客户端请求形状问题：换账号结果相同，绝不能冷却账号（曾因此打停整池）。
func isParamInvalidError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *upstream.ApiError
	var streamErr *upstream.UpstreamError
	var message string
	switch {
	case errors.As(err, &apiErr):
		message = apiErr.Message
	case errors.As(err, &streamErr):
		message = streamErr.Code + " " + streamErr.Msg
	default:
		return false
	}
	low := strings.ToLower(message)
	return strings.Contains(low, "inferhub.001001005") || strings.Contains(low, "request param is invalid")
}

// isConcurrentLimitError 判断是否为上游并发会话上限错误（瞬时、可重试）。
func isConcurrentLimitError(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "tm.00001041") || strings.Contains(low, "并发会话")
}

// queueBackoff 队列限流重试等待：2s 起翻倍，封顶 fallback（默认 10s）。
// 华为侧会话释放滞后通常 10-20s，越早回来重试越可能刚好碰上释放时刻。
func queueBackoff(retry int, fallback time.Duration) time.Duration {
	if fallback <= 0 {
		fallback = 10 * time.Second
	}
	d := 2 * time.Second
	for i := 0; i < retry; i++ {
		d *= 2
		if d >= fallback {
			return fallback
		}
	}
	return d
}

// stickyLimitEscalated 判断「撞队列限流」要不要升级成换号。
//
// 轻负载下一次限流通常只是赶上了会话释放的滞后窗口（华为侧 10–20s），同号短退避
// 就能拿到槽位；此时换号反而更贵：换个号等于在华为侧多开一个会话，而每个号只有
// 3 个并发会话槽，多开会更快撞 TM.00001041。
//
// 只有连续 4 次、或本轮已经等掉 15s 以上还拿不到槽位，才认定这个号确实排不上。
// 两个阈值都是实测口径：单次限流的等待通常在 2–4s 内回到正常；等到 15s 以上时
// 首字已经要往 30s 走了，继续等不比换号便宜。
// stickySwitchLimit 是**单个请求**允许换几个账号。
//
// 华为侧每账号只有 3 个并发会话槽，全池打满时换到的号照样排不上队：2026-12-03 实测
// 一次请求 retry 从 3 一路跳到 8，每跳一次换一个号，用户看到的就是「同一条会话在多个
// 账号之间来回切」。换两次已经覆盖「原来的号确实坏了/满了」的情况，再换就只是抖动。
const stickySwitchLimit = 2

// 已绑定会话走「快响应借用」：短等 2 次（≤4s）仍撞限流就临时借用 1 次空闲号，
// 借用只用新号发这一轮、不改写主绑定（storeChat 跳过），避免客户端卡死 30–60s。
const (
	stickyHitStreakLimit = 2
	stickyHitWaitLimit   = 4 * time.Second
	stickyHitSwitchLimit = 1
)

func stickyLimitEscalated(streak int, waited, delay time.Duration) bool {
	return streak >= 4 || waited+delay > 15*time.Second
}

func isQueueLimitError(err *upstream.ApiError) bool {
	if err == nil {
		return false
	}
	if err.Status == http.StatusTooManyRequests {
		return true
	}
	low := strings.ToLower(err.Message)
	return (err.Status == http.StatusBadRequest && isConcurrentLimitError(low)) ||
		strings.Contains(low, "inferhub.modelarts.81111.429") ||
		strings.Contains(low, "tpm limit")
}

func truncateMsg(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": "api_error", "code": code},
	})
}

func randHex(n int) string {
	b := make([]byte, (n+1)/2)
	if _, err := crand.Read(b); err != nil {
		seed := fmt.Sprintf("%x", time.Now().UnixNano())
		for len(seed) < n {
			seed += seed
		}
		return seed[:n]
	}
	return hex.EncodeToString(b)[:n]
}

func validChatID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func (h *Handler) loadChats() {
	if h.cfg.ConvStateFile == "" {
		return
	}
	raw, err := os.ReadFile(h.cfg.ConvStateFile)
	if err != nil {
		return
	}
	_ = json.Unmarshal(raw, &h.chats)
}

func (h *Handler) saveChats() {
	if h.cfg.ConvStateFile == "" {
		return
	}
	raw, _ := json.MarshalIndent(h.chats, "", "  ")
	if err := os.WriteFile(h.cfg.ConvStateFile+".tmp", raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(h.cfg.ConvStateFile+".tmp", h.cfg.ConvStateFile)
}

// ── 会话粘性（B45）────────────────────────────────────────────────────────

// SessionConfig 会话粘性配置：开关、保持时长与清理周期。
type SessionConfig struct {
	Enabled bool
	TTL     time.Duration
	GC      time.Duration
}

// convPin 一条会话绑定：账号名 + 最后活动时间（判 TTL 用）。
// provisional 表示这条绑定只是「本轮先这么走」的临时决定：请求还没成功，
// 一旦换号或失败就会被撤掉；成功回包（storeChat）时转正。
//
// 为什么要临时绑定：以前只有成功回包才写绑定，于是首个请求撞限流/超时的那次
// 交互完全不受粘性保护，同一个会话的前两轮可能分别落到两个号上（各占一个华为
// 并发会话槽）。
type convPin struct {
	acct        string
	at          time.Time
	provisional bool
}

// stickyAccount 读取会话绑定；开关关闭、记录过期或不存在都返回空串。
func (h *Handler) stickyAccount(convID string) string {
	if convID == "" || !h.cfg.Session.Enabled {
		return ""
	}
	h.convMu.Lock()
	pin, ok := h.convAcct[convID]
	h.convMu.Unlock()
	if !ok || pin.acct == "" {
		return ""
	}
	if ttl := h.sessionTTL(); ttl > 0 && time.Since(pin.at) > ttl {
		h.forgetSticky(convID)
		return ""
	}
	return pin.acct
}

// setStickyAccount 记录或刷新一条会话绑定；开关关闭时不记录。
func (h *Handler) setStickyAccount(convID, acct string) {
	if convID == "" || acct == "" || !h.cfg.Session.Enabled {
		return
	}
	h.convMu.Lock()
	h.convAcct[convID] = convPin{acct: acct, at: time.Now()}
	h.convMu.Unlock()
}

func (h *Handler) forgetSticky(convID string) {
	h.convMu.Lock()
	delete(h.convAcct, convID)
	h.convMu.Unlock()
}

// stickyAccountEx 读会话绑定，同时返回结局供 X-Sticky / X-Sticky-Reset 用：
//   "hit"  命中未过期的绑定；"ttl"  有绑定但已过期（顺手清掉）；"miss" 没有绑定。
func (h *Handler) stickyAccountEx(convID string) (string, string) {
	if convID == "" || !h.cfg.Session.Enabled {
		return "", "miss"
	}
	h.convMu.Lock()
	pin, ok := h.convAcct[convID]
	h.convMu.Unlock()
	if !ok || pin.acct == "" {
		return "", "miss"
	}
	if ttl := h.sessionTTL(); ttl > 0 && time.Since(pin.at) > ttl {
		h.forgetSticky(convID)
		return "", "ttl"
	}
	return pin.acct, "hit"
}

// setStickyProvisional 在没有有效绑定时先落一条临时绑定；已有绑定则不动。
// 返回 true 表示这次是新落的（调用方据此把 X-Sticky 记成 new）。
func (h *Handler) setStickyProvisional(convID, acct string) bool {
	if convID == "" || acct == "" || !h.cfg.Session.Enabled {
		return false
	}
	h.convMu.Lock()
	defer h.convMu.Unlock()
	if pin, ok := h.convAcct[convID]; ok && pin.acct != "" && time.Since(pin.at) <= h.sessionTTL() {
		return false
	}
	h.convAcct[convID] = convPin{acct: acct, at: time.Now(), provisional: true}
	return true
}

// forgetStickyIfProvisional 只撤临时绑定：已转正的绑定不因为某次换号被抹掉
// （否则成功过一次的会话又会被打散）。
func (h *Handler) forgetStickyIfProvisional(convID, acct string) {
	if convID == "" {
		return
	}
	h.convMu.Lock()
	if pin, ok := h.convAcct[convID]; ok && pin.provisional && pin.acct == acct {
		delete(h.convAcct, convID)
	}
	h.convMu.Unlock()
}

// sessionCountsByAccount 统计每个账号当前绑定的会话数，供选号避开「会话槽已满」的号。
//
// 华为侧一个账号最多 3 个并发会话（TM.00001041），会话按 chat_id 计、请求跑完也
// 不立刻释放（实测 15–60s）。池子的 activeConcurrent 只看得见在途请求，看不见这
// 条上限，于是「本地有空槽」的号照样回 400，接着触发换号 —— 而换号会在新账号上
// 再开一个会话，越换越满，首字 p50 从 2.2s 涨到 50s。
//
// 过期绑定按已释放处理（与 stickyAccount 判 TTL 的口径一致），否则账号会永远被
// 记成满槽，选号再也轮不到它。
func (h *Handler) sessionCountsByAccount() map[string]int {
	h.convMu.Lock()
	defer h.convMu.Unlock()
	if len(h.convAcct) == 0 {
		return nil
	}
	now := time.Now()
	ttl := h.sessionTTL()
	counts := make(map[string]int, len(h.convAcct))
	for _, pin := range h.convAcct {
		if pin.acct == "" || !pin.at.Add(ttl).After(now) {
			continue
		}
		counts[pin.acct]++
	}
	return counts
}

// feedSessionCounts 把当前会话占用同步给账号池。选号（含换号）前都要调一次。
func (h *Handler) feedSessionCounts() {
	if h.cfg.Pool == nil {
		return
	}
	h.cfg.Pool.SetSessionCounts(h.sessionCountsByAccount())
}

func (h *Handler) sessionTTL() time.Duration {
	if h.cfg.Session.TTL <= 0 {
		return 30 * time.Minute
	}
	return h.cfg.Session.TTL
}

// RunConversationGC 按 session.gc 周期清理过期绑定，阻塞到 ctx 结束。
func (h *Handler) RunConversationGC(ctx context.Context) {
	interval := h.cfg.Session.GC
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !h.cfg.Session.Enabled {
				continue
			}
			cutoff := time.Now().Add(-h.sessionTTL())
			h.convMu.Lock()
			for k, v := range h.convAcct {
				if v.at.Before(cutoff) {
					delete(h.convAcct, k)
				}
			}
			h.convMu.Unlock()
		}
	}
}
