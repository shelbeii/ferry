package engine

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"

	"github.com/captain/ferry/internal/config"
	"github.com/captain/ferry/internal/remote"
	"github.com/captain/ferry/internal/secret"
	"golang.org/x/crypto/ssh"
)

// credentials 一次连接用到的凭据：记录来源，连接成功后决定是否询问「记住」，失败时判断是否是凭据错误。
type credentials struct {
	mu       sync.Mutex
	e        *Engine
	t        *config.Target
	pwSource secret.Source
	password string
	keyPaths map[string]secret.Source // 私钥 → 密码来源
	keyPass  map[string]string
	// forcePassword 本次连接用密码登录（keygen 安装公钥时，不管目标配置的 auth）
	forcePassword bool
	// missingKey 目标指定的私钥在这台电脑上不存在（改用默认私钥、ssh-agent 试）
	missingKey string
	// mfaUsed 本次认证使用了键盘交互 MFA/TOTP 验证码
	mfaUsed   bool
	mfaPrompt string
	// jumps 跳板机链上各跳对应的凭据记录，用于统一翻译拒绝错误与询问记住密码
	jumps []*credentials
}

func (e *Engine) credentials(t *config.Target) *credentials {
	return &credentials{e: e, t: t, keyPaths: map[string]secret.Source{}, keyPass: map[string]string{}}
}

func (c *credentials) addJump(jc *credentials) {
	if c == nil || jc == nil {
		return
	}
	c.mu.Lock()
	c.jumps = append(c.jumps, jc)
	c.mu.Unlock()
}

func (c *credentials) addrLabel() string {
	if c == nil || c.t == nil {
		return ""
	}
	port := c.t.Port
	if port == 0 {
		port = 22
	}
	return c.t.User + "@" + net.JoinHostPort(c.t.Host, strconv.Itoa(port))
}

func (c *credentials) passwordNeed(rejected bool) *secret.NeedError {
	t := c.t
	return &secret.NeedError{
		Kind: secret.KindPassword, Target: t.Name, Env: secret.SessionEnv(secret.PasswordAccount(t.User, t.Host, t.Port)),
		Account: secret.PasswordAccount(t.User, t.Host, t.Port), Rejected: rejected,
		Prompt: fmt.Sprintf("%s@%s:%d 的登录密码", t.User, t.Host, t.Port),
	}
}

// Password 取服务器密码：环境变量 → 系统凭据库 → 终端询问。
func (c *credentials) Password() (string, error) {
	c.mu.Lock()
	if c.password != "" {
		p := c.password
		c.mu.Unlock()
		return p, nil // 多路上传的额外连接复用同一个密码，不再询问
	}
	c.mu.Unlock()
	need := c.passwordNeed(false)
	v, src, err := secret.Lookup(func(key string) string {
		if v := c.e.getenv(key); v != "" {
			return v
		}
		return c.e.getenv(secret.PasswordEnv(c.t.Name))
	}, need.Env, need.Account)
	if err != nil {
		c.e.Rep.Warn("%v", err)
	}
	if src == secret.FromNone {
		if p, ok := c.e.Rep.Secret(need.Prompt + "："); ok {
			v, src = p, secret.FromPrompt
		}
	}
	if src == secret.FromNone {
		return "", need
	}
	c.mu.Lock()
	if c.password == "" {
		c.password, c.pwSource = v, src
	} else {
		v = c.password
	}
	c.mu.Unlock()
	return v, nil
}

// Passphrase 取私钥密码：环境变量 → 系统凭据库 → 终端询问。
func (c *credentials) Passphrase(keyPath string) (string, error) {
	c.mu.Lock()
	if v := c.keyPass[keyPath]; v != "" {
		c.mu.Unlock()
		return v, nil
	}
	c.mu.Unlock()
	need := c.passphraseNeed(keyPath, false)
	v, src, err := secret.Lookup(c.e.getenv, need.Env, need.Account)
	if err != nil {
		c.e.Rep.Warn("%v", err)
	}
	if src == secret.FromNone {
		if p, ok := c.e.Rep.Secret(need.Prompt + "："); ok {
			v, src = p, secret.FromPrompt
		}
	}
	if src == secret.FromNone {
		return "", need
	}
	c.mu.Lock()
	if c.keyPaths == nil {
		c.keyPaths = map[string]secret.Source{}
	}
	if c.keyPass == nil {
		c.keyPass = map[string]string{}
	}
	if cur := c.keyPass[keyPath]; cur != "" {
		v = cur
	} else {
		c.keyPaths[keyPath], c.keyPass[keyPath] = src, v
	}
	c.mu.Unlock()
	return v, nil
}

func (c *credentials) passphraseNeed(keyPath string, rejected bool) *secret.NeedError {
	return &secret.NeedError{
		Kind: secret.KindPassphrase, Target: c.t.Name, Key: keyPath, Env: secret.PassphraseEnv(keyPath),
		Account: secret.PassphraseAccount(keyPath), Rejected: rejected, Prompt: "私钥 " + keyPath + " 的密码",
	}
}

func (c *credentials) allCreds() []*credentials {
	c.mu.Lock()
	jumps := append([]*credentials(nil), c.jumps...)
	c.mu.Unlock()
	out := make([]*credentials, 0, 1+len(jumps))
	out = append(out, c)
	for _, j := range jumps {
		out = append(out, j.allCreds()...)
	}
	return out
}

// translate 把连接错误换成凭据错误（密码 / 私钥密码不对时，告诉 GUI 重新询问，完整覆盖跳板机链路）。
func (c *credentials) translate(err error) error {
	all := c.allCreds()
	var pr *remote.PassphraseRejectedError
	if errors.As(err, &pr) {
		for _, cand := range all {
			cand.mu.Lock()
			_, used := cand.keyPaths[pr.Key]
			cand.mu.Unlock()
			if used {
				return cand.passphraseNeed(pr.Key, true)
			}
		}
		return c.passphraseNeed(pr.Key, true)
	}
	var af *remote.AuthFailedError
	if errors.As(err, &af) {
		matched := false
		checkCand := func(cand *credentials) error {
			cand.mu.Lock()
			pwSrc := cand.pwSource
			missing := cand.missingKey
			mfaUsed := cand.mfaUsed
			mfaPrompt := cand.mfaPrompt
			cand.mu.Unlock()
			if mfaUsed {
				account := secret.MFAAccount(cand.t.User, cand.t.Host, cand.t.Port)
				prompt := mfaPrompt
				if prompt == "" {
					prompt = fmt.Sprintf("%s@%s:%d 二次验证：动态验证码（MFA / TOTP）", cand.t.User, cand.t.Host, cand.t.Port)
				}
				return &secret.NeedError{
					Kind:     secret.KindMFA,
					Target:   cand.t.Name,
					Env:      secret.SessionEnv(account),
					Account:  account,
					Rejected: true,
					Prompt:   prompt,
				}
			}
			if (cand.t.Auth == "password" || cand.forcePassword) && pwSrc != secret.FromNone {
				return cand.passwordNeed(true)
			}
			if missing != "" && !cand.forcePassword {
				return &MissingKeyError{Target: cand.t.Name, Key: cand.t.IdentityFile, Path: missing, Local: cand.t.Local != nil && cand.t.Local.IdentityFile != ""}
			}
			return nil
		}
		for _, cand := range all {
			if af.Addr != "" && af.Addr != cand.addrLabel() {
				continue
			}
			matched = true
			if translated := checkCand(cand); translated != nil {
				return translated
			}
		}
		if !matched {
			if translated := checkCand(c); translated != nil {
				return translated
			}
		}
	}
	if errors.Is(err, remote.ErrNoKey) {
		for _, cand := range all {
			cand.mu.Lock()
			missing := cand.missingKey
			cand.mu.Unlock()
			if missing != "" && !cand.forcePassword {
				return &MissingKeyError{Target: cand.t.Name, Key: cand.t.IdentityFile, Path: missing, Local: cand.t.Local != nil && cand.t.Local.IdentityFile != ""}
			}
		}
	}
	return err
}

// MissingKeyError 目标指定的私钥在这台电脑上不存在，默认私钥、ssh-agent 也登录不了。
// 常见于把 ferry.yaml 拿到另一台电脑上用：私钥只在配置它的那台电脑上。
type MissingKeyError struct {
	Target string
	Key    string // 配置里写的私钥（可能是 ~/...）
	Path   string // 在这台电脑上的位置
	Local  bool   // 私钥来自本机设置（不是 ferry.yaml）
}

func (e *MissingKeyError) Error() string {
	from := "ferry.yaml 里 targets." + e.Target + ".identityFile 指定的私钥 " + e.Key
	if e.Local {
		from = "本机设置里的私钥 " + e.Key
	}
	where := ""
	if e.Path != e.Key {
		where = "（在这台电脑上是 " + e.Path + "）"
	}
	return fmt.Sprintf("这台电脑上没有%s%s。私钥只在配置它的那台电脑上，不会跟着 ferry.yaml 走。在这台电脑上任选一种："+
		"配置这台电脑自己的免密登录（ferry keygen %s --local，推荐）；选这台电脑上的一个私钥（ferry local set %s --key <私钥>）；"+
		"改用密码登录（ferry local set %s --password）。这些只记在这台电脑上，不改 ferry.yaml",
		from, where, e.Target, e.Target, e.Target)
}

// JSONDetail --json 输出的附加信息。
func (e *MissingKeyError) JSONDetail() map[string]any {
	return map[string]any{"kind": "key-missing", "target": e.Target, "key": e.Path, "local": e.Local}
}

// offerRemember 连接成功后：终端里输入的密码（含跳板机），问一次要不要保存到系统凭据库。
func (c *credentials) offerRemember() {
	for _, cand := range c.allCreds() {
		cand.offerRememberSelf()
	}
}

func (c *credentials) offerRememberSelf() {
	c.mu.Lock()
	pwSrc, pw := c.pwSource, c.password
	var promptKeys []struct{ key, pass string }
	for key, src := range c.keyPaths {
		if src == secret.FromPrompt {
			promptKeys = append(promptKeys, struct{ key, pass string }{key, c.keyPass[key]})
		}
	}
	c.mu.Unlock()
	if pwSrc == secret.FromPrompt {
		need := c.passwordNeed(false)
		if c.e.Rep.Confirm("把 " + need.Prompt + "保存到系统凭据库（以后不再询问）？") {
			if err := secret.Set(need.Account, pw); err != nil {
				c.e.Rep.Warn("%v", err)
			} else {
				c.e.Rep.Info("已保存，可用 ferry secret delete %s 删除", c.t.Name)
			}
		}
	}
	for _, kp := range promptKeys {
		need := c.passphraseNeed(kp.key, false)
		if c.e.Rep.Confirm("把" + need.Prompt + "保存到系统凭据库？") {
			if err := secret.Set(need.Account, kp.pass); err != nil {
				c.e.Rep.Warn("%v", err)
			}
		}
	}
}

// dialOptions 目标的连接参数（含跳板机链、代理、交互式 MFA 回调）。
// 指定的私钥在这台电脑上不存在时改用默认私钥、ssh-agent 试（登录不了时报 MissingKeyError）。
func (e *Engine) dialOptions(t *config.Target, cred *credentials) remote.Options {
	return e.buildDialOptions(t, cred, "", map[string]bool{t.Name: true}, 0)
}

func (e *Engine) buildDialOptions(t *config.Target, cred *credentials, jumpLabel string, visited map[string]bool, depth int) remote.Options {
	key := identity(e.File, t)
	if e.File != nil {
		if p := e.File.KeyMissing(t); p != "" {
			cred.missingKey, key = p, ""
		}
	}
	o := remote.Options{
		Host: t.Host, Port: t.Port, User: t.User, HostKey: t.HostKey, AcceptNew: e.AcceptNewHostKey,
		IdentityFile: key, Auth: t.Auth,
		ProxyURL:     strings.TrimSpace(t.Proxy),
		JumpLabel:    jumpLabel,
		Password:     cred.Password,
		Passphrase:   cred.Passphrase,
		Challenge:    cred.Challenge,
		Timeout:      e.Settings.Timeout(),
		OnNewHostKey: func(fp string) { e.Rep.Warn("首次连接，已记录主机公钥 %s", fp) },
	}
	if t.Auth != "password" {
		if name, data := envKey(e.getenv, t.Name); data != nil {
			cred.missingKey = ""
			o.IdentityFile, o.KeyData, o.KeyName = "", data, "环境变量 "+name
			o.Passphrase = func(string) (string, error) {
				if p := e.getenv(name + "_PASSPHRASE"); p != "" {
					return p, nil
				}
				return "", fmt.Errorf("环境变量 %s 里的私钥有密码：密码放在 %s_PASSPHRASE", name, name)
			}
		}
	}
	if !t.Jump.Empty() && depth < config.MaxJumpHops {
		o.Jump = e.resolveJumpOptions(t.Jump, cred, visited, depth)
		if o.Jump != nil && o.ProxyURL != "" {
			applyLeafProxy(o.Jump, o.ProxyURL)
			o.ProxyURL = ""
		}
	}
	return o
}

func (e *Engine) resolveJumpOptions(j *config.JumpSpec, parentCred *credentials, visited map[string]bool, depth int) *remote.Options {
	if j == nil || j.Empty() || depth >= config.MaxJumpHops {
		return nil
	}
	if j.Ref == "" {
		jt := &config.Target{
			Name:         "jump-" + j.Host,
			Host:         j.Host,
			Port:         j.Port,
			User:         j.User,
			Auth:         j.Auth,
			IdentityFile: j.IdentityFile,
			HostKey:      j.HostKey,
			Proxy:        j.Proxy,
		}
		if jt.Port == 0 {
			jt.Port = 22
		}
		if jt.User == "" {
			jt.User = "root"
		}
		if jt.Auth == "" {
			jt.Auth = "key"
		}
		jc := e.credentials(jt)
		parentCred.addJump(jc)
		opt := e.buildDialOptions(jt, jc, jt.StringLabel(), visited, depth+1)
		return &opt
	}

	// 支持多跳逗号分隔：hop1,hop2 → 先连 hop1，再经 hop1 连 hop2
	parts := config.SplitJumpRefs(j.Ref)
	var chain *remote.Options
	curDepth := depth
	for _, part := range parts {
		if curDepth >= config.MaxJumpHops {
			break
		}
		user, host, port, _, err := config.ParseJumpRef(part)
		if err != nil {
			continue
		}
		var opt remote.Options
		if e.File != nil {
			if refTarget, ok := e.File.Targets[part]; ok && refTarget != nil && !visited[part] {
				nextVisited := make(map[string]bool, len(visited)+1)
				for k, v := range visited {
					nextVisited[k] = v
				}
				nextVisited[part] = true
				jc := e.credentials(refTarget)
				parentCred.addJump(jc)
				opt = e.buildDialOptions(refTarget, jc, part, nextVisited, curDepth+1)
				if chain != nil {
					// 如果当前跳本身没有上级跳板机，则挂到前一个逗号跳上
					attachLeafJump(&opt, chain)
				}
				chain = &opt
				curDepth++
				continue
			}
		}
		if host == "" {
			host = part
		}
		if user == "" {
			user = "root"
		}
		if port == 0 {
			port = 22
		}
		jt := &config.Target{Name: "jump-" + host, Host: host, Port: port, User: user, Auth: "key"}
		jc := e.credentials(jt)
		parentCred.addJump(jc)
		opt = e.buildDialOptions(jt, jc, part, visited, curDepth+1)
		opt.Jump = chain
		chain = &opt
		curDepth++
	}
	return chain
}

func attachLeafJump(opt *remote.Options, base *remote.Options) {
	cur := opt
	for cur.Jump != nil {
		cur = cur.Jump
	}
	cur.Jump = base
}

func applyLeafProxy(opt *remote.Options, proxyURL string) {
	cur := opt
	for cur.Jump != nil {
		cur = cur.Jump
	}
	if strings.TrimSpace(cur.ProxyURL) == "" {
		cur.ProxyURL = proxyURL
	}
}

// Challenge 交互式 MFA / TOTP 键盘交互验证回调（绝不保存到凭据库）。
func (c *credentials) Challenge(name, instruction string, questions []string, echos []bool) ([]string, error) {
	if len(questions) == 0 {
		return nil, nil
	}
	t := c.t
	account := secret.MFAAccount(t.User, t.Host, t.Port)
	envName := secret.SessionEnv(account)
	answers := make([]string, len(questions))
	firstPrompt := ""
	for i, q := range questions {
		qText := strings.TrimSpace(q)
		if qText == "" {
			qText = "动态验证码（MFA / TOTP）"
		}
		prompt := fmt.Sprintf("%s@%s:%d 二次验证：%s", t.User, t.Host, t.Port, qText)
		if instruction != "" && i == 0 {
			prompt = fmt.Sprintf("%s@%s:%d（%s）%s", t.User, t.Host, t.Port, strings.TrimSpace(instruction), qText)
		}
		if i == 0 {
			firstPrompt = prompt
		}
		// 1. 优先读取一次性环境变量（桌面端弹窗或 CI 传入）
		if v := strings.TrimSpace(c.e.getenv(envName)); v != "" && i == 0 {
			answers[i] = v
			continue
		}
		if v := strings.TrimSpace(c.e.getenv("FERRY_MFA_CODE")); v != "" && i == 0 {
			answers[i] = v
			continue
		}
		// 2. 交互终端询问
		if p, ok := c.e.Rep.Secret(prompt + " "); ok {
			answers[i] = strings.TrimSpace(p)
			continue
		}
		// 3. 非交互模式（如桌面版）：返回 NeedError(KindMFA) 让界面弹窗询问（绝不记住）
		return nil, &secret.NeedError{
			Kind:    secret.KindMFA,
			Target:  t.Name,
			Env:     envName,
			Account: account,
			Prompt:  prompt,
		}
	}
	c.mu.Lock()
	c.mfaUsed = true
	c.mfaPrompt = firstPrompt
	c.mu.Unlock()
	return answers, nil
}

func (c *credentials) usedEncryptedKeys() []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.keyPaths) == 0 {
		return nil
	}
	out := make([]string, 0, len(c.keyPaths))
	for p := range c.keyPaths {
		out = append(out, p)
	}
	return out
}

func keyBytesEncrypted(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	_, err := ssh.ParsePrivateKey(data)
	var missing *ssh.PassphraseMissingError
	return errors.As(err, &missing)
}

// envKey CI 里用的私钥：环境变量 FERRY_SSH_KEY_<目标名大写> 或 FERRY_SSH_KEY 的内容（私钥文件原文，
// 也可以是 base64，或把换行写成了 \n 的一行）。设置了就只用它，不看 identityFile。
func envKey(getenv func(string) string, target string) (string, []byte) {
	for _, name := range []string{"FERRY_SSH_KEY_" + strings.TrimPrefix(secret.PasswordEnv(target), "FERRY_PASSWORD_"), "FERRY_SSH_KEY"} {
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			continue
		}
		if !strings.Contains(v, "-----BEGIN") {
			if b, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(v), "")); err == nil {
				v = strings.TrimSpace(string(b))
			}
		}
		if !strings.Contains(v, "\n") && strings.Contains(v, `\n`) {
			v = strings.ReplaceAll(v, `\n`, "\n")
		}
		return name, []byte(v + "\n")
	}
	return "", nil
}

// buildOmitEnv 返回构建子进程（本地 build、Docker build、Compose build）必须剥离的所有 Ferry 敏感环境变量名与前缀。
// 所有条目统一大写，与 internal/build 及 internal/artifact 的大小写不敏感匹配约定保持一致。
func (e *Engine) buildOmitEnv() (exact, prefixes []string) {
	exact = []string{
		ageIdentityEnv,
		"FERRY_BACKUP_AGE_IDENTITY",
		"FERRY_BACKUP_PASSWORD",
		"FERRY_SSH_KEY",
		"FERRY_SECRET_VALUE",
		"FERRY_NOTIFY",
		"FERRY_NOTIFY_SECRET",
		"FERRY_MFA_CODE",
		"FERRY_AI_KEY",
		"FERRY_AI_SECRETS",
		"FERRY_SETTINGS_SECRETS",
		"FERRY_FW_AUTH_SECRET",
		"FERRY_FW_UNINSTALL_TOKEN",
		"FERRY_SOFTWARE_PASSWORD",
		"FERRY_WEB_PASSWORD",
		"FERRY_NATIVE_PASSWORD",
		"FERRY_MIGRATION_PASSWORD",
		"FERRY_DB_NEW_PASSWORD",
		"FERRY_DB_NEW_AI_PASSWORD",
	}
	if e != nil && e.File != nil {
		for _, app := range e.File.Apps {
			for _, ref := range app.Service.Secrets {
				exact = append(exact, secret.AppEnv(app.Name, ref.Name))
			}
		}
	}
	prefixes = []string{
		"FERRY_PASSWORD_",
		"FERRY_SSH_KEY_",
		"FERRY_PASSPHRASE_",
		"FERRY_SUDO_",
		"FERRY_DNS_",
		"FERRY_SECRET_",
		"FERRY_DB_PASSWORD_",
		"FERRY_MFA_SESSION_",
		"FERRY_BACKUP_AGE_IDENTITY_",
		"FERRY_AI_KEY_",
	}
	return exact, prefixes
}
