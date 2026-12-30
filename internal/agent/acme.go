package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/crypto/acme"

	"github.com/captain/ferry/internal/proto"
)

// HTTPS 证书（static.https）：由 agent 在服务器上用 ACME（默认 Let's Encrypt）申请，
//
//	.ferry/apps/<app>/tls/fullchain.pem、privkey.pem    证书和私钥（root:<运行用户的组>，nginx 能读）
//	.ferry/acme/apps/<app>.json                          续期用的记录（域名、验证方式、要重新加载的单元）
//	.ferry/acme/dns-<服务商>.json                        DNS 验证的密钥（只有 root 能读）
//	.ferry/acme/account-<CA>.pem                         ACME 账号的私钥
//	<ferryDir>/ferry-acme、ferry-acme.timer              每天检查一次，30 天内到期的续期并重新加载 nginx
//
// 证书还没申请到时先放一张自签名的临时证书，nginx 才能启动；申请失败不影响 http 访问。

const (
	certFile     = "fullchain.pem"
	certKeyFile  = "privkey.pem"
	tempCertName = "Ferry 临时证书"
	renewBefore  = 30 * 24 * time.Hour
	acmeTimeout  = 5 * time.Minute
	acmeUnit     = "ferry-acme"
)

var reACMEToken = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func (a *Agent) tlsDir(app string) string { return filepath.Join(a.appMetaDir(app), "tls") }
func (a *Agent) acmeDir() string          { return filepath.Join(a.meta(), "acme") }

// acmeRecord 续期用的记录。
type acmeRecord struct {
	App     string        `json:"app"`
	Unit    string        `json:"unit"`
	User    string        `json:"user"`
	TLS     proto.TLSSpec `json:"tls"`            // 不含 DNSCred
	Root    string        `json:"root,omitempty"` // 应用单独设置的部署根目录
	At      time.Time     `json:"at"`
	Backend bool          `json:"backend,omitempty"`
}

// certInfo 证书文件里第一张证书。
func certInfo(dir string) (*x509.Certificate, error) {
	b, err := os.ReadFile(filepath.Join(dir, certFile))
	if err != nil {
		return nil, err
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, errors.New("证书文件格式不对")
	}
	return x509.ParseCertificate(blk.Bytes)
}

// needCert 要不要申请：没有证书、是临时证书、域名变了、30 天内到期。
func needCert(dir string, domains []string, now time.Time) (bool, string) {
	c, err := certInfo(dir)
	switch {
	case err != nil:
		return true, "还没有证书"
	case c.Subject.CommonName == tempCertName:
		return true, "现在用的是临时证书"
	case !sameSet(c.DNSNames, domains):
		return true, "域名变了（证书里是 " + strings.Join(c.DNSNames, "、") + "）"
	case c.NotAfter.Sub(now) < renewBefore:
		return true, "证书 " + c.NotAfter.Local().Format("2006-01-02") + " 到期"
	}
	return false, ""
}

func sameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	sort.Strings(x)
	sort.Strings(y)
	return slices.Equal(x, y)
}

// writeCertFileAtomic 在 os.Root 约束下先写入随机独占临时文件、设置 0640 与属组 0:gid、fsync 后再原子重命名，
// 消除重命名后的权限窗口，并对全部 I/O、chmod 与 chown 错误显式返回。
func (a *Agent) writeCertFileAtomic(tlsRoot *os.Root, dir, name string, data []byte, gid int) error {
	f, tmpName, err := safeRootCreateTemp(tlsRoot, ".", ".ferry-cert-", 0o640)
	if err != nil {
		return err
	}
	cleanup := func(cause error) error {
		_ = f.Close()
		_ = tlsRoot.Remove(tmpName)
		return cause
	}
	if _, err := f.Write(data); err != nil {
		return cleanup(err)
	}
	if err := f.Chmod(0o640); err != nil {
		return cleanup(err)
	}
	if isRealSystem(a.Sys) {
		if err := f.Chown(0, gid); err != nil {
			return cleanup(err)
		}
	}
	if err := f.Sync(); err != nil {
		return cleanup(err)
	}
	if err := f.Close(); err != nil {
		_ = tlsRoot.Remove(tmpName)
		return err
	}
	if !isRealSystem(a.Sys) {
		if err := a.Sys.Lchown(filepath.Join(dir, tmpName), 0, gid); err != nil {
			_ = tlsRoot.Remove(tmpName)
			return err
		}
	}
	if err := tlsRoot.Rename(tmpName, name); err != nil {
		_ = tlsRoot.Remove(tmpName)
		return err
	}
	return syncBackupDir(dir)
}

// writeCert 写证书和私钥：归 root、组为运行用户的组（nginx 以运行用户运行，要能读），
// 按固定顺序在临时文件改名前完成 chmod/chown 与错误校验，第二份写入失败时回滚第一份，绝不留下不匹配的半套证书。
func (a *Agent) writeCert(dir string, chain [][]byte, key *ecdsa.PrivateKey, gid int) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if err := safeChmodNoFollow(dir, 0o750); err != nil {
		return err
	}
	if err := a.Sys.Lchown(dir, 0, gid); err != nil {
		return err
	}
	var certs []byte
	for _, d := range chain {
		certs = append(certs, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: d})...)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})

	tlsRoot, err := safeOpenRoot(dir)
	if err != nil {
		return err
	}
	defer tlsRoot.Close()

	type part struct {
		name     string
		data     []byte
		previous []byte
		existed  bool
	}
	parts := []part{
		{name: certKeyFile, data: keyPEM},
		{name: certFile, data: certs},
	}
	for i := range parts {
		if st, lerr := tlsRoot.Lstat(parts[i].name); lerr == nil {
			if !st.Mode().IsRegular() {
				return fmt.Errorf("证书路径不是普通文件：%s", parts[i].name)
			}
			f, _, oerr := openNoFollowInRoot(tlsRoot, parts[i].name)
			if oerr != nil {
				return oerr
			}
			prev, rerr := io.ReadAll(io.LimitReader(f, 4<<20))
			_ = f.Close()
			if rerr != nil {
				return rerr
			}
			parts[i].previous = prev
			parts[i].existed = true
		} else if !os.IsNotExist(lerr) {
			return lerr
		}
	}

	written := 0
	rollback := func() {
		for i := written - 1; i >= 0; i-- {
			if parts[i].existed {
				_ = a.writeCertFileAtomic(tlsRoot, dir, parts[i].name, parts[i].previous, gid)
			} else {
				_ = tlsRoot.Remove(parts[i].name)
			}
		}
	}
	for i := range parts {
		if err := a.writeCertFileAtomic(tlsRoot, dir, parts[i].name, parts[i].data, gid); err != nil {
			rollback()
			return err
		}
		written++
	}
	return nil
}

// chownTLSDir 将应用 tls 目录及证书/私钥文件的属组同步为指定运行用户的 GID（跨 Nginx 实例迁移与回滚时使用）。
func (a *Agent) chownTLSDir(app, user string) error {
	dir := a.tlsDir(app)
	if !exists(dir) {
		return nil
	}
	_, gid, err := a.Sys.LookupUser(user)
	if err != nil {
		return err
	}
	tlsRoot, err := safeOpenRoot(dir)
	if err != nil {
		return err
	}
	defer tlsRoot.Close()
	if err := a.Sys.Lchown(dir, 0, gid); err != nil {
		return err
	}
	for _, name := range []string{certKeyFile, certFile} {
		st, lerr := tlsRoot.Lstat(name)
		if os.IsNotExist(lerr) {
			continue
		}
		if lerr != nil {
			return lerr
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("证书路径不是普通文件：%s", name)
		}
		if err := a.Sys.Lchown(filepath.Join(dir, name), 0, gid); err != nil {
			return err
		}
	}
	return nil
}

// tlsPrepare 启动 nginx 之前：还没有证书时放一张自签名的临时证书（nginx 配置里写了证书文件，没有就起不来）；
// 已有证书时对齐目录与证书属组，确保跨实例迁移后的目标实例可读。
func (a *Agent) tlsPrepare(s *proto.AppSpec) error {
	if s.TLS == nil {
		return nil
	}
	dir := a.tlsDir(s.Name)
	if _, err := certInfo(dir); err == nil {
		if s.User != "" {
			return a.chownTLSDir(s.Name, s.User)
		}
		return nil
	}
	_, gid, err := a.Sys.LookupUser(s.User)
	if err != nil {
		return err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := a.Sys.Now()
	tpl := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: tempCertName},
		DNSNames: s.TLS.Domains, NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(1, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	a.info(proto.EvCert, s.Name, "先用自签名的临时证书启动（正式证书在站点起来之后申请）")
	return a.writeCert(dir, [][]byte{der}, key, gid)
}

// tlsAfterStart 站点起来之后：记下续期的配置、装上每天检查的定时器；需要时申请证书、换上、重新加载 nginx。
// 失败只提示：网站照常能用 http 访问，https 先用临时证书。
func (a *Agent) tlsAfterStart(s *proto.AppSpec) {
	a.configureRenewal(s, false)
}

func (a *Agent) configureRenewal(s *proto.AppSpec, backend bool) {
	t := s.TLS
	if t == nil {
		return
	}
	if len(t.DNSCred) > 0 {
		if err := a.saveDNSCred(t.DNS, t.DNSCred); err != nil {
			a.warn(proto.EvCert, s.Name, "保存 DNS 密钥失败：%v", err)
		}
	}
	rec := acmeRecord{App: s.Name, Unit: s.Unit, User: s.User, TLS: *t, Root: a.appRoots[s.Name], At: a.Sys.Now(), Backend: backend}
	rec.TLS.DNSCred = nil
	if err := a.saveRenewal(rec); err != nil {
		if backend {
			a.httpsProblem(s.Name, "设置自动续期失败："+err.Error())
		}
		a.warn(proto.EvCert, s.Name, "装续期的定时器失败（证书到期前要重新部署一次）：%v", err)
	}
	if err := a.ensureCert(rec, false); err != nil {
		if backend {
			a.httpsRenewalProblem(s.Name, "申请证书失败："+err.Error())
			a.warn(proto.EvCert, s.Name, "申请 HTTPS 证书失败：%v；服务器每天会再试一次", err)
			return
		}
		a.warn(proto.EvCert, s.Name, "申请 HTTPS 证书失败：%v。网站照常能用 http 访问，https 先用临时证书（浏览器会提示不安全）；"+
			"服务器每天会再试一次，也可以改好后重新部署", err)
	} else if backend {
		a.httpsRenewalProblem(s.Name, "")
	}
}

// ensureCert 需要时（或 force）申请证书、换上、重新加载 nginx。
func (a *Agent) ensureCert(rec acmeRecord, force bool) error {
	dir := a.tlsDir(rec.App)
	need, why := needCert(dir, rec.TLS.Domains, a.Sys.Now())
	if !need && !force {
		if c, err := certInfo(dir); err == nil {
			a.info(proto.EvCert, rec.App, "证书有效到 %s（%s）", c.NotAfter.Local().Format("2006-01-02"), strings.Join(c.DNSNames, "、"))
		}
		return nil
	}
	if force && !need {
		why = "强制续期"
	}
	how := "HTTP 验证"
	if rec.TLS.DNS != "" {
		how = dnsNames[rec.TLS.DNS] + " DNS 验证"
	}
	a.info(proto.EvCert, rec.App, "申请证书 %s（%s，%s）", strings.Join(rec.TLS.Domains, "、"), why, how)
	var cred map[string]string
	if rec.TLS.DNS != "" {
		if _, ok := DNSProviders[rec.TLS.DNS]; !ok {
			return fmt.Errorf("不支持的 DNS 服务商：%s", rec.TLS.DNS)
		}
		unlock, err := a.Sys.Lock(filepath.Join(a.ferryDir(), "acme-dns-"+rec.TLS.DNS+".lock"), acmeTimeout)
		if err != nil {
			return err
		}
		defer unlock()
		if cred, err = a.loadDNSCred(rec.TLS.DNS); err != nil {
			return err
		}
	}
	_, gid, err := a.Sys.LookupUser(rec.User)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), acmeTimeout)
	defer cancel()
	if err := a.issueCert(ctx, rec.App, &rec.TLS, cred, dir, gid); err != nil {
		return err
	}
	if err := a.reloadUnitAndWait(rec.Unit); err != nil {
		return fmt.Errorf("证书已经申请到，重新加载 nginx 失败：%v", err)
	}
	if c, err := certInfo(dir); err == nil {
		a.info(proto.EvCert, rec.App, "证书已换上：%s，有效到 %s（%s）", strings.Join(c.DNSNames, "、"), c.NotAfter.Local().Format("2006-01-02"), c.Issuer.CommonName)
	}
	return nil
}

// reloadUnitAndWait 重新加载 nginx，并等待新 worker 拉起、旧 worker 退出，
// 避免 ExecReload（kill -HUP）异步返回后，紧接着的请求仍命中尚未退出的旧 worker 或临时证书。
func (a *Agent) reloadUnitAndWait(unit string) error {
	masterPID := a.Sys.UnitProps(unit).PID
	oldWorkers := map[int]bool{}
	if masterPID > 0 {
		for _, p := range a.Sys.Processes(masterPID) {
			if p.PID > 0 && p.PID != masterPID {
				oldWorkers[p.PID] = true
			}
		}
	}
	if err := a.Sys.Systemctl("reload", unit); err != nil {
		return err
	}
	if masterPID <= 0 || len(oldWorkers) == 0 {
		return nil
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if a.Sys.UnitProps(unit).PID != masterPID {
			return nil
		}
		hasNew, hasOld := false, false
		for _, p := range a.Sys.Processes(masterPID) {
			if p.PID <= 0 || p.PID == masterPID {
				continue
			}
			if oldWorkers[p.PID] {
				hasOld = true
			} else {
				hasNew = true
			}
		}
		if hasNew && !hasOld {
			return nil
		}
		time.Sleep(40 * time.Millisecond)
	}
	return nil
}

// acmeAccountKey ACME 账号的私钥（每个 CA 一个，第一次用时加锁生成避免并发覆写）。
func (a *Agent) acmeAccountKey(ca string) (*ecdsa.PrivateKey, error) {
	sum := sha256.Sum256([]byte(ca))
	tag := hex.EncodeToString(sum[:6])
	p := filepath.Join(a.acmeDir(), "account-"+tag+".pem")
	readKey := func() *ecdsa.PrivateKey {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		blk, _ := pem.Decode(b)
		if blk == nil {
			return nil
		}
		k, err := x509.ParseECPrivateKey(blk.Bytes)
		if err != nil {
			return nil
		}
		return k
	}
	if k := readKey(); k != nil {
		return k, nil
	}
	if err := os.MkdirAll(a.acmeDir(), 0o700); err != nil {
		return nil, err
	}
	unlock, err := a.Sys.Lock(filepath.Join(a.acmeDir(), "account-"+tag+".lock"), 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if k := readKey(); k != nil {
		return k, nil
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	kb, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		return nil, err
	}
	return k, writeFileAtomic(p, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
}

// issueCert 用 ACME 申请证书：每个域名过一遍验证（HTTP 或 DNS），再用新的私钥申请证书。
func (a *Agent) issueCert(ctx context.Context, app string, t *proto.TLSSpec, cred map[string]string, dir string, gid int) error {
	key, err := a.acmeAccountKey(t.CA)
	if err != nil {
		return err
	}
	client := &acme.Client{Key: key, DirectoryURL: t.CA, UserAgent: "ferry"}
	acct := &acme.Account{}
	if t.Email != "" {
		acct.Contact = []string{"mailto:" + t.Email}
	}
	if _, err := client.Register(ctx, acct, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return fmt.Errorf("连接证书服务（%s）：%v", t.CA, shortErr(err))
	}
	order, err := client.AuthorizeOrder(ctx, acme.DomainIDs(t.Domains...))
	if err != nil {
		return fmt.Errorf("申请：%v", shortErr(err))
	}
	var prov dnsProvider
	if t.DNS != "" {
		if prov, err = newDNSProvider(t.DNS, cred, &http.Client{Timeout: 30 * time.Second}); err != nil {
			return err
		}
	}
	want := "http-01"
	if prov != nil {
		want = "dns-01"
	}
	for _, u := range order.AuthzURLs {
		z, err := client.GetAuthorization(ctx, u)
		if err != nil {
			return err
		}
		if z.Status == acme.StatusValid {
			continue
		}
		domain := z.Identifier.Value
		var chal *acme.Challenge
		for _, c := range z.Challenges {
			if c.Type == want {
				chal = c
			}
		}
		if chal == nil {
			return fmt.Errorf("%s 不能用 %s 验证", domain, want)
		}
		var cleanup func()
		if prov != nil {
			cleanup, err = a.presentDNS(ctx, client, prov, app, domain, chal)
		} else {
			cleanup, err = presentHTTP(client, t.Webroot, chal)
		}
		if err != nil {
			return err
		}
		_, err = client.Accept(ctx, chal)
		if err == nil {
			_, err = client.WaitAuthorization(ctx, z.URI)
		}
		cleanup()
		if err != nil {
			hint := ""
			if prov == nil {
				hint = "。HTTP 验证要求：域名已经解析到这台服务器、外网能访问它的 80 端口（国内服务器通常要备案）；不满足时改用 DNS 验证（https.dns）"
			}
			return fmt.Errorf("%s 验证没通过：%v%s", domain, shortErr(err), hint)
		}
		a.info(proto.EvCert, app, "%s 验证通过", domain)
	}
	if order, err = client.WaitOrder(ctx, order.URI); err != nil {
		return fmt.Errorf("申请：%v", shortErr(err))
	}
	ck, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: t.Domains[0]}, DNSNames: t.Domains}, ck)
	if err != nil {
		return err
	}
	chain, _, err := client.CreateOrderCert(ctx, order.FinalizeURL, csr, true)
	if err != nil {
		// 有的证书服务完成订单时不在回应里给订单地址（库就去请求空地址）：订单已经提交了，用已知的订单地址等它签发、取证书
		o, werr := client.WaitOrder(ctx, order.URI)
		if werr != nil || o.CertURL == "" {
			return fmt.Errorf("签发：%v", shortErr(err))
		}
		if chain, err = client.FetchCert(ctx, o.CertURL, true); err != nil {
			return fmt.Errorf("取证书：%v", shortErr(err))
		}
	}
	return a.writeCert(dir, chain, ck, gid)
}

// presentHTTP HTTP 验证：挑战文件放到 <webroot>/.well-known/acme-challenge/<token>（站点的 nginx 指向这里）。
// 使用多级 os.OpenRoot + O_NOFOLLOW + fchmod + O_EXCL，杜绝非 root 所有 webroot 内符号链接诱导 root 越界 chmod 或写文件。
func presentHTTP(client *acme.Client, webroot string, chal *acme.Challenge) (func(), error) {
	if webroot == "" {
		return nil, errors.New("没有放验证文件的目录")
	}
	if !reACMEToken.MatchString(chal.Token) {
		return nil, fmt.Errorf("ACME HTTP-01 验证令牌无效：%q", chal.Token)
	}
	body, err := client.HTTP01ChallengeResponse(chal.Token)
	if err != nil {
		return nil, err
	}
	cleanRoot := filepath.Clean(webroot)
	webRoot, err := safeOpenOrCreateDirRoot(cleanRoot, 0o755)
	if err != nil {
		return nil, fmt.Errorf("ACME HTTP-01 验证目录不安全：%w", err)
	}
	defer webRoot.Close()

	if err := safeRootEnsureDir(webRoot, ".well-known", 0o755, -1, -1, false); err != nil {
		return nil, fmt.Errorf("准备 .well-known 目录失败：%w", err)
	}
	wkRoot, err := safeOpenSubRoot(webRoot, ".well-known")
	if err != nil {
		return nil, err
	}
	defer wkRoot.Close()

	if err := safeRootEnsureDir(wkRoot, "acme-challenge", 0o755, -1, -1, false); err != nil {
		return nil, fmt.Errorf("准备 acme-challenge 目录失败：%w", err)
	}
	chalRoot, err := safeOpenSubRoot(wkRoot, "acme-challenge")
	if err != nil {
		return nil, err
	}
	if st, lerr := chalRoot.Lstat(chal.Token); lerr == nil {
		if !st.Mode().IsRegular() {
			_ = chalRoot.Close()
			return nil, fmt.Errorf("ACME HTTP-01 挑战路径不是普通文件：%s", chal.Token)
		}
		if err := chalRoot.Remove(chal.Token); err != nil {
			_ = chalRoot.Close()
			return nil, err
		}
	} else if !os.IsNotExist(lerr) {
		_ = chalRoot.Close()
		return nil, lerr
	}
	f, err := chalRoot.OpenFile(chal.Token, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		_ = chalRoot.Close()
		return nil, err
	}
	if _, err := f.Write([]byte(body)); err != nil {
		_ = f.Close()
		_ = chalRoot.Remove(chal.Token)
		_ = chalRoot.Close()
		return nil, err
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		_ = chalRoot.Remove(chal.Token)
		_ = chalRoot.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		_ = chalRoot.Remove(chal.Token)
		_ = chalRoot.Close()
		return nil, err
	}
	return func() {
		_ = chalRoot.Remove(chal.Token)
		_ = chalRoot.Close()
	}, nil
}

// presentDNS DNS 验证：加 TXT 记录，等公共 DNS 查得到再让证书服务来验证；验证完删掉记录。
func (a *Agent) presentDNS(ctx context.Context, client *acme.Client, prov dnsProvider, app, domain string, chal *acme.Challenge) (func(), error) {
	value, err := client.DNS01ChallengeRecord(chal.Token)
	if err != nil {
		return nil, err
	}
	fqdn := "_acme-challenge." + strings.TrimPrefix(domain, "*.")
	id, err := prov.Present(ctx, fqdn, value)
	if err != nil {
		return nil, err
	}
	a.info(proto.EvCert, app, "已加 TXT 记录 %s，等它生效", fqdn)
	cleanup := func() {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := prov.CleanUp(c, fqdn, id); err != nil {
			a.warn(proto.EvCert, app, "删除 TXT 记录 %s 失败（可以手动删掉）：%v", fqdn, err)
		}
	}
	if !waitTXT(ctx, fqdn, value, 3*time.Minute) {
		a.warn(proto.EvCert, app, "公共 DNS 还查不到 %s，照常继续验证", fqdn)
	}
	return cleanup, nil
}

// waitTXT 等公共 DNS（阿里、腾讯、Cloudflare）里任意一个查得到这条 TXT 记录。
func waitTXT(ctx context.Context, fqdn, value string, max time.Duration) bool {
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		for _, srv := range []string{"223.5.5.5:53", "119.29.29.29:53", "1.1.1.1:53"} {
			r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, srv)
			}}
			c, cancel := context.WithTimeout(ctx, 5*time.Second)
			txts, _ := r.LookupTXT(c, fqdn)
			cancel()
			if slices.Contains(txts, value) {
				time.Sleep(5 * time.Second) // 证书服务查的服务器可能还慢一点
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(5 * time.Second):
		}
	}
	return false
}

// ---------------------------------------------------------------- 密钥、续期记录

func (a *Agent) dnsCredFile(provider string) string {
	return filepath.Join(a.acmeDir(), "dns-"+provider+".json")
}

func (a *Agent) saveDNSCred(provider string, cred map[string]string) error {
	if _, ok := DNSProviders[provider]; !ok {
		return fmt.Errorf("不支持的 DNS 服务商：%s", provider)
	}
	if err := os.MkdirAll(a.acmeDir(), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(cred)
	return writeFileAtomic(a.dnsCredFile(provider), b, 0o600)
}

func (a *Agent) loadDNSCred(provider string) (map[string]string, error) {
	b, err := os.ReadFile(a.dnsCredFile(provider))
	if err != nil {
		return nil, fmt.Errorf("服务器上没有%s的密钥：在 Ferry 的「设置 → 部署 → HTTPS 证书」里填上后重新部署", dnsNames[provider])
	}
	var cred map[string]string
	if err := json.Unmarshal(b, &cred); err != nil {
		return nil, err
	}
	return cred, nil
}

// saveRenewal 记下续期的配置，把自己复制成 <ferryDir>/ferry-acme，装上每天运行的定时器。
func (a *Agent) saveRenewal(rec acmeRecord) error {
	dir := filepath.Join(a.acmeDir(), "apps")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(rec, "", "  ")
	if err := writeFileAtomic(a.acmeRecordPath(rec.App), b, 0o600); err != nil {
		return err
	}
	// 记下这个部署目录（一台服务器上可以有好几个项目），加全局锁避免并发写丢更新
	if err := a.registerACMERoot(a.req.Root); err != nil {
		return err
	}
	dst, err := a.selfCopy(acmeUnit)
	if err != nil {
		return err
	}
	svc := ManagedMarker + " — 由 ferry 生成：检查 HTTPS 证书，30 天内到期的续期\n[Unit]\nDescription=Ferry HTTPS 证书续期\nAfter=network-online.target\nWants=network-online.target\n\n" +
		"[Service]\nType=oneshot\nExecStart=" + dst + " acme-renew\n"
	timer := ManagedMarker + " — 由 ferry 生成\n[Unit]\nDescription=Ferry HTTPS 证书续期（每天）\n\n[Timer]\nOnCalendar=daily\nRandomizedDelaySec=3600\nPersistent=true\n\n" +
		"[Install]\nWantedBy=timers.target\n"
	if err := a.installUnit(rec.App, acmeUnit+".service", []byte(svc)); err != nil {
		return err
	}
	if err := a.installUnit(rec.App, acmeUnit+".timer", []byte(timer)); err != nil {
		return err
	}
	return a.Sys.Systemctl("enable", "--now", acmeUnit+".timer")
}

func sameContent(a, b string) bool {
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	if err1 != nil || err2 != nil || !fa.Mode().IsRegular() || !fb.Mode().IsRegular() || fa.Size() != fb.Size() {
		return false
	}
	x, err1 := os.ReadFile(a)
	y, err2 := os.ReadFile(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

// copyFileAtomic 使用同目录独占随机临时文件流式复制、fchmod、fsync、关闭后原子改名并同步目录，
// 失败时自动清理临时文件，彻底避免固定 .tmp 文件名并发竞态与断电截断。
func copyFileAtomic(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	dir := filepath.Dir(dst)
	out, err := os.CreateTemp(dir, "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	cleanup := func(cause error) error {
		_ = out.Close()
		_ = os.Remove(tmp)
		return cause
	}
	if _, err := io.Copy(out, in); err != nil {
		return cleanup(err)
	}
	if err := out.Chmod(mode); err != nil {
		return cleanup(err)
	}
	if err := out.Sync(); err != nil {
		return cleanup(err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncBackupDir(dir)
}

func copyFile(src, dst string, mode os.FileMode) error {
	return copyFileAtomic(src, dst, mode)
}

// registerACMERoot 在全局文件锁保护下将项目部署根目录登记到 <ferryDir>/acme-roots，防止多项目并发启用 HTTPS 丢更新。
func (a *Agent) registerACMERoot(root string) error {
	if root == "" {
		return nil
	}
	if err := os.MkdirAll(a.ferryDir(), 0o700); err != nil {
		return err
	}
	unlock, err := a.Sys.Lock(filepath.Join(a.ferryDir(), "acme-roots.lock"), 30*time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	roots := filepath.Join(a.ferryDir(), "acme-roots")
	have, _ := os.ReadFile(roots)
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(have)), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	if slices.Contains(lines, root) {
		return nil
	}
	lines = append(lines, root)
	return writeFileAtomic(roots, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

// renewStaticRecord 在项目锁保护下为静态站点续期：持锁后重新读取 acmeRecordPath(rec.App) 避免使用加锁前的过期快照，
// 若记录已被移除或已转为后端 HTTPS 则跳过，遇正在部署/回滚（ErrLocked）则跳过，防止并发交错覆写证书私钥。
func (a *Agent) renewStaticRecord(rec acmeRecord, force bool) error {
	unlock, err := a.lock(0)
	if err != nil {
		return err
	}
	defer unlock()
	data, err := os.ReadFile(a.acmeRecordPath(rec.App))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var fresh acmeRecord
	if err := json.Unmarshal(data, &fresh); err != nil || fresh.App != rec.App {
		return fmt.Errorf("HTTPS 续期配置无效，请重新部署：%s", rec.App)
	}
	if fresh.Backend {
		return nil
	}
	if a.appRoots == nil {
		a.appRoots = map[string]string{}
	}
	if fresh.Root != "" {
		a.appRoots[fresh.App] = fresh.Root
	} else {
		delete(a.appRoots, fresh.App)
	}
	return a.ensureCert(fresh, force)
}

// syncACMERecordTarget 将已存在的静态站点 ACME 续期记录中的 Unit 与 User 同步至最新生效的服务单元。
func (a *Agent) syncACMERecordTarget(app, unit, user string) {
	p := a.acmeRecordPath(app)
	data, err := os.ReadFile(p)
	if err != nil {
		if !os.IsNotExist(err) {
			a.warn(proto.EvCert, app, "读取 ACME 续期记录失败：%v", err)
		}
		return
	}
	var rec acmeRecord
	if err := json.Unmarshal(data, &rec); err != nil || rec.App != app {
		a.warn(proto.EvCert, app, "解析 ACME 续期记录失败，未能同步目标服务单元")
		return
	}
	rec.Unit = unit
	if user != "" {
		rec.User = user
	}
	rec.At = a.Sys.Now()
	b, _ := json.MarshalIndent(rec, "", "  ")
	if err := writeFileAtomic(p, b, 0o600); err != nil {
		a.warn(proto.EvCert, app, "同步 ACME 续期记录失败：%v", err)
	}
}

// RenewAll ferry-acme acme-renew：定时器每天运行，检查记下的每个站点的证书，30 天内到期的续期（force：都重新申请）。
// 部署目录从 <自己所在的目录>/acme-roots 读。输出给 journald 看。
func RenewAll(sys System, out io.Writer, force bool) int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	return renewAllFromDir(sys, out, filepath.Dir(exe), force)
}

func renewAllFromDir(sys System, out io.Writer, ferryDir string, force bool) int {
	b, _ := os.ReadFile(filepath.Join(ferryDir, "acme-roots"))
	rc := 0
	for _, root := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if root == "" {
			continue
		}
		recs, _ := filepath.Glob(filepath.Join(root, ".ferry", "acme", "apps", "*.json"))
		for _, f := range recs {
			var rec acmeRecord
			data, err := os.ReadFile(f)
			if err != nil || json.Unmarshal(data, &rec) != nil {
				fmt.Fprintf(out, "%s：读不了续期记录\n", f)
				rc = 1
				continue
			}
			a := &Agent{Sys: sys, Out: out, Plain: true, req: &proto.Request{Root: root, FerryDir: ferryDir}, appRoots: map[string]string{}}
			if rec.Root != "" {
				a.appRoots[rec.App] = rec.Root
			}
			if rec.Backend {
				err = a.renewSavedBackendHTTPS(rec.App, force)
				if errors.Is(err, ErrLocked) || os.IsNotExist(err) {
					continue
				}
				if err != nil {
					fmt.Fprintf(out, "%s %s：续期失败：%v\n", root, rec.App, err)
					rc = 1
				}
				continue
			}
			err = a.renewStaticRecord(rec, force)
			if errors.Is(err, ErrLocked) || os.IsNotExist(err) {
				continue
			}
			if err != nil {
				fmt.Fprintf(out, "%s %s：续期失败：%v\n", root, rec.App, err)
				rc = 1
			}
		}
	}
	return rc
}
