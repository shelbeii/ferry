package config

import (
	"fmt"
	"regexp"
	"strings"

	"filippo.io/age"
)

// Backup 一项备份（顶层 backups）：数据库（MySQL、PostgreSQL、Redis、MongoDB、SQLite）、目录，或自己写的命令。
// 写在配置里不会自动开始：在服务器上打开（ferry backup <目标> on，或桌面版的「数据备份」）后才按时备份，随时可以关掉。
type Backup struct {
	Name     string        `yaml:"name"`
	MySQL    *DBBackup     `yaml:"mysql"`
	Postgres *DBBackup     `yaml:"postgres"`
	Redis    *RedisBackup  `yaml:"redis"`
	MongoDB  *MongoBackup  `yaml:"mongodb"`
	SQLite   *SQLiteBackup `yaml:"sqlite"`
	// Paths 要打包的目录或文件（服务器上的绝对路径，可以用 ${变量}）
	Paths []string `yaml:"paths"`
	// Command 输出就是备份内容的命令（sh -c，以 root 执行），如 redis-cli --rdb -
	Command string `yaml:"command"`
	// Restore 恢复的命令：备份的内容从标准输入进来。内置引擎和 paths 不用写
	Restore string `yaml:"restore"`
	// EnvFile 执行时读的环境变量文件（服务器上）：数据库密码放这里（MYSQL_PWD=…、PGPASSWORD=…、REDISCLI_AUTH=…、MONGO_URI=…），不写进配置
	EnvFile StringList `yaml:"envFile"`
	// Schedule daily（默认，每天 3 点）| hourly | weekly | systemd 的 OnCalendar（如 *-*-* 02:30:00）
	Schedule string `yaml:"schedule"`
	Keep     int    `yaml:"keep"` // 保留最近几份，默认 7
	// BeforeDeploy 部署前先备份一次（失败就不部署）
	BeforeDeploy bool `yaml:"beforeDeploy"`
	// Targets 只在这些目标上；空 = 全部
	Targets []string `yaml:"targets"`
	// Upload 每次定时、手动备份完，再传一份到别处（服务器坏了、被删、被勒索加密时数据还在）
	Upload *BackupUpload `yaml:"upload"`
}

// BackupUpload 异地备份：传到 S3 兼容的对象存储（阿里云 OSS、腾讯云 COS、MinIO、AWS S3……）。
// 访问密钥写在 envFile 里（S3_ACCESS_KEY_ID、S3_SECRET_ACCESS_KEY）；
// 支持非对称防勒索公钥加密（publicKey / recipients，服务器无需保存解密口令）或对称口令加密（envFile 里的 FERRY_BACKUP_PASSWORD）。
type BackupUpload struct {
	S3 *S3Upload `yaml:"s3"`
	// Encrypt 上传前加密（age 格式，没有 Ferry 也能用 age -d 解开）；默认 true
	Encrypt *bool `yaml:"encrypt"`
	// PublicKey 防勒索非对称 age X25519 公钥（age1...）；配置后服务器上仅凭公钥加密，无需 FERRY_BACKUP_PASSWORD
	PublicKey string `yaml:"publicKey"`
	// Recipients 多个 age X25519 公钥（age1...），可任选其一对应私钥解密
	Recipients []string `yaml:"recipients"`
	// AppendOnly 仅追加模式：不删除对象存储上的旧备份（配合只写凭证/Object Lock 防止服务器沦陷后被删库）
	AppendOnly bool `yaml:"appendOnly"`
	// Keep 那边留几份；默认和 keep 一样（appendOnly 为 true 时不删远端）
	Keep int `yaml:"keep"`
}

// S3Upload 对象存储的桶。
type S3Upload struct {
	// Endpoint 地址：https://oss-cn-hangzhou.aliyuncs.com、https://cos.ap-guangzhou.myqcloud.com、http://10.0.0.5:9000
	Endpoint string `yaml:"endpoint"`
	Bucket   string `yaml:"bucket"`
	// Region 签名用的区域；不写按地址猜（OSS、COS、AWS 猜得出来），猜不到用 us-east-1
	Region string `yaml:"region"`
	// Prefix 放在桶里的哪个目录；默认 ferry/<项目>/<目标>/
	Prefix string `yaml:"prefix"`
	// PathStyle 用 http://地址/桶/文件 的形式（MinIO 常用）；默认 http://桶.地址/文件。地址是 IP 或带端口时自动用路径形式
	PathStyle bool `yaml:"pathStyle"`
}

// EncryptOn 上传前要不要加密（默认要）。
func (u *BackupUpload) EncryptOn() bool {
	if u.IsAsymmetric() {
		return true
	}
	return u.Encrypt == nil || *u.Encrypt
}

// AllRecipients 返回去重后的全部 age 公钥（合并 publicKey 与 recipients）。
func (u *BackupUpload) AllRecipients() []string {
	if u == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	add(u.PublicKey)
	for _, r := range u.Recipients {
		add(r)
	}
	return out
}

// IsAsymmetric 是否启用了非对称 X25519 公钥防勒索加密。
func (u *BackupUpload) IsAsymmetric() bool { return len(u.AllRecipients()) > 0 }

// DBBackup 数据库：连哪个库。密码放在 envFile 里（MYSQL_PWD / PGPASSWORD）。
type DBBackup struct {
	Database string `yaml:"database"`
	Host     string `yaml:"host"` // 默认 127.0.0.1（容器里默认 localhost）
	Port     int    `yaml:"port"` // 默认 3306 / 5432
	User     string `yaml:"user"` // 默认 root / postgres
	// Container 数据库在 Docker 容器里（如 1Panel 装的 1Panel-mysql）：在容器里执行 mysqldump / pg_dump
	Container string `yaml:"container"`
	// Bin mysqldump / pg_dump 等程序所在的目录（数据库的客户端不在 PATH 里时，如 Ferry 用官方安装包装的 MySQL）
	Bin string `yaml:"bin"`
}

// RedisBackup Redis RDB 原生备份（redis-cli --rdb -）。密码放在 envFile 里（REDISCLI_AUTH）。
type RedisBackup struct {
	Host      string `yaml:"host"`      // 默认 127.0.0.1
	Port      int    `yaml:"port"`      // 默认 6379
	User      string `yaml:"user"`      // Redis 6+ ACL 用户名（可选）
	Container string `yaml:"container"` // Docker 容器名（可选）
	Bin       string `yaml:"bin"`       // redis-cli 所在目录（可选）
	DataDir   string `yaml:"dataDir"`   // 恢复 RDB 时写入 dump.rdb 的目录（可选）
}

// MongoBackup MongoDB 原生备份（mongodump --archive / mongorestore --archive --drop）。
// 连接串或密码放在 envFile 里（MONGO_URI 或 MONGO_PASSWORD）。
type MongoBackup struct {
	Database   string `yaml:"database"`   // * 或空表示全部库
	Host       string `yaml:"host"`       // 默认 127.0.0.1
	Port       int    `yaml:"port"`       // 默认 27017
	User       string `yaml:"user"`       // 可选
	AuthSource string `yaml:"authSource"` // 认证库，默认 admin
	Container  string `yaml:"container"`  // Docker 容器名（可选）
	Bin        string `yaml:"bin"`        // mongodump / mongorestore 所在目录（可选）
}

// SQLiteBackup SQLite 在线快照备份（sqlite3 .backup 或内置一致性安全拷贝）。
type SQLiteBackup struct {
	Path string `yaml:"path"` // 服务器上的 SQLite 数据库文件绝对路径（支持 ${变量}）
	Bin  string `yaml:"bin"`  // sqlite3 所在目录（可选）
}

// Kind 备份的种类：mysql | postgres | redis | mongodb | sqlite | paths | command。
func (b *Backup) Kind() string {
	switch {
	case b.MySQL != nil:
		return "mysql"
	case b.Postgres != nil:
		return "postgres"
	case b.Redis != nil:
		return "redis"
	case b.MongoDB != nil:
		return "mongodb"
	case b.SQLite != nil:
		return "sqlite"
	case len(b.Paths) > 0:
		return "paths"
	}
	return "command"
}

// KeepN 保留几份。
func (b *Backup) KeepN() int {
	if b.Keep <= 0 {
		return 7
	}
	return b.Keep
}

// OnCalendar systemd 定时器的 OnCalendar。
func (b *Backup) OnCalendar() string {
	switch b.Schedule {
	case "", "daily":
		return "*-*-* 03:00:00"
	case "hourly":
		return "hourly"
	case "weekly":
		return "Sun *-*-* 03:00:00"
	}
	return b.Schedule
}

// AppliesTo 这项备份在目标 t 上有没有。
func (b *Backup) AppliesTo(t string) bool {
	if len(b.Targets) == 0 {
		return true
	}
	for _, x := range b.Targets {
		if x == t {
			return true
		}
	}
	return false
}

var (
	reBackupName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	reDBName     = regexp.MustCompile(`^[A-Za-z0-9_$-]+$`)
	reDBHost     = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)
	reCalendar   = regexp.MustCompile(`^[A-Za-z0-9*:/,. -]+$`)
	reEndpoint   = regexp.MustCompile(`^https?://[A-Za-z0-9.-]+(:\d+)?/?$`)
	reBucket     = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	reS3Prefix   = regexp.MustCompile(`^[A-Za-z0-9._/${}-]*$`)
	reRegion     = regexp.MustCompile(`^[a-z0-9-]*$`)
)

func checkBinPath(at, bin string, bad func(string, ...any)) {
	if bin != "" && !strings.Contains(bin, "${") && (!strings.HasPrefix(bin, "/") || strings.ContainsAny(bin, " '\"$`;&|")) {
		bad("%s：bin 要写服务器上的绝对路径（当前 %q）", at, bin)
	}
}

// CheckBackupDBFields 校验展开后的数据库备份字段（供配置加载与运行前展开后复用）。
func CheckBackupDBFields(at, kind, database, host, user, authSource, container, bin string) error {
	if bin != "" && (!strings.HasPrefix(bin, "/") || strings.ContainsAny(bin, " '\"$`;&|")) {
		return fmt.Errorf("%s：bin 要写服务器上的绝对路径（当前 %q）", at, bin)
	}
	switch kind {
	case "mysql", "postgres":
		if database != "*" && !reDBName.MatchString(database) {
			return fmt.Errorf("%s：database 要写库名，* 为全部库（当前 %q）", at, database)
		}
	case "mongodb":
		if database != "" && database != "*" && !reDBName.MatchString(database) {
			return fmt.Errorf("%s：mongodb.database 无效 %q", at, database)
		}
		if authSource != "" && !reDBName.MatchString(authSource) {
			return fmt.Errorf("%s：mongodb.authSource 无效 %q", at, authSource)
		}
	}
	if host != "" && !reDBHost.MatchString(host) {
		return fmt.Errorf("%s：host 无效 %q", at, host)
	}
	if user != "" && !reDBName.MatchString(user) {
		return fmt.Errorf("%s：user 无效 %q", at, user)
	}
	if container != "" && !reDBName.MatchString(strings.ReplaceAll(container, ".", "_")) {
		return fmt.Errorf("%s：container 无效 %q", at, container)
	}
	return nil
}

// ValidateS3Prefix 校验异地对象存储前缀，拒绝路径穿越段（..）与 ASCII 控制字符（[\x00-\x1f\x7f]）。
func ValidateS3Prefix(prefix string) error {
	for i := 0; i < len(prefix); i++ {
		if prefix[i] < 0x20 || prefix[i] == 0x7f {
			return fmt.Errorf("upload.s3.prefix 包含非法控制字符：%q", prefix)
		}
	}
	cleaned := strings.ReplaceAll(strings.TrimSpace(prefix), "\\", "/")
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." {
			return fmt.Errorf("upload.s3.prefix 不能包含路径穿越段 ..：%q", prefix)
		}
	}
	return nil
}

// NormalizeS3Prefix 统一规范化 S3 前缀：去除首尾空白与前导斜杠、折叠重复斜杠与 "." 段，
// 非空时确保以单个 "/" 结尾，保证上传、列举、拉取、策略比较与远端轮换使用完全一致的对象路径。
func NormalizeS3Prefix(prefix string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(prefix), "\\", "/")
	if cleaned == "" {
		return ""
	}
	var parts []string
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == "" || seg == "." {
			continue
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "/") + "/"
}

// CheckBackupUploadFields 校验展开后的异地备份字段（供运行前展开后校验）。
// 可选参数 prefix 用于校验展开后的 upload.s3.prefix。
func CheckBackupUploadFields(at, endpoint, bucket, region string, recipients []string, prefix ...string) error {
	if !reEndpoint.MatchString(endpoint) {
		return fmt.Errorf("%s.upload.s3.endpoint：写成 https://域名 或 http://地址:端口（当前 %q）", at, endpoint)
	}
	if !reBucket.MatchString(bucket) {
		return fmt.Errorf("%s.upload.s3.bucket：3～63 个小写字母、数字、点、横线（当前 %q）", at, bucket)
	}
	if !reRegion.MatchString(region) {
		return fmt.Errorf("%s.upload.s3.region 无效 %q", at, region)
	}
	for _, p := range prefix {
		if err := ValidateS3Prefix(p); err != nil {
			return fmt.Errorf("%s.%w", at, err)
		}
	}
	for _, pk := range recipients {
		if _, err := age.ParseX25519Recipient(pk); err != nil {
			return fmt.Errorf("%s.upload：公钥 %q 无效（需要 age1 开头的 X25519 公钥）", at, pk)
		}
	}
	return nil
}

func checkBackups(f *File, bad func(string, ...any)) {
	seen := map[string]bool{}
	for i, b := range f.Backups {
		at := "backups[" + itoa(i) + "]"
		if b == nil {
			bad("%s 是空的", at)
			continue
		}
		if b.Name != "" {
			at = "backups." + b.Name
		}
		if !reBackupName.MatchString(b.Name) {
			bad("%s：name 只能是小写字母、数字、横线（当前 %q）", at, b.Name)
		}
		if seen[b.Name] {
			bad("%s：name 重复", at)
		}
		seen[b.Name] = true
		n := 0
		for _, set := range []bool{
			b.MySQL != nil, b.Postgres != nil, b.Redis != nil,
			b.MongoDB != nil, b.SQLite != nil, len(b.Paths) > 0, b.Command != "",
		} {
			if set {
				n++
			}
		}
		if n != 1 {
			bad("%s：mysql、postgres、redis、mongodb、sqlite、paths、command 要写一个，且只写一个", at)
		}
		for _, db := range []*DBBackup{b.MySQL, b.Postgres} {
			if db == nil {
				continue
			}
			if db.Database != "*" && !strings.Contains(db.Database, "${") && !reDBName.MatchString(db.Database) {
				bad("%s：database 要写库名，* 为全部库（当前 %q）", at, db.Database)
			}
			checkBinPath(at, db.Bin, bad)
			if db.Host != "" && !strings.Contains(db.Host, "${") && !reDBHost.MatchString(db.Host) {
				bad("%s：host 无效 %q", at, db.Host)
			}
			if db.User != "" && !strings.Contains(db.User, "${") && !reDBName.MatchString(db.User) {
				bad("%s：user 无效 %q", at, db.User)
			}
			if db.Container != "" && !strings.Contains(db.Container, "${") && !reDBName.MatchString(strings.ReplaceAll(db.Container, ".", "_")) {
				bad("%s：container 无效 %q", at, db.Container)
			}
			if db.Port < 0 || db.Port > 65535 {
				bad("%s：port 不对", at)
			}
		}
		if rd := b.Redis; rd != nil {
			checkBinPath(at, rd.Bin, bad)
			if rd.Host != "" && !strings.Contains(rd.Host, "${") && !reDBHost.MatchString(rd.Host) {
				bad("%s：redis.host 无效 %q", at, rd.Host)
			}
			if rd.User != "" && !strings.Contains(rd.User, "${") && !reDBName.MatchString(rd.User) {
				bad("%s：redis.user 无效 %q", at, rd.User)
			}
			if rd.Container != "" && !strings.Contains(rd.Container, "${") && !reDBName.MatchString(strings.ReplaceAll(rd.Container, ".", "_")) {
				bad("%s：redis.container 无效 %q", at, rd.Container)
			}
			if rd.Port < 0 || rd.Port > 65535 {
				bad("%s：redis.port 不对", at)
			}
			if rd.DataDir != "" && !strings.HasPrefix(rd.DataDir, "/") && !strings.HasPrefix(rd.DataDir, "${") {
				bad("%s：redis.dataDir 要写服务器上的绝对路径（当前 %q）", at, rd.DataDir)
			}
		}
		if mg := b.MongoDB; mg != nil {
			checkBinPath(at, mg.Bin, bad)
			if mg.Database != "" && mg.Database != "*" && !strings.Contains(mg.Database, "${") && !reDBName.MatchString(mg.Database) {
				bad("%s：mongodb.database 无效 %q", at, mg.Database)
			}
			if mg.Host != "" && !strings.Contains(mg.Host, "${") && !reDBHost.MatchString(mg.Host) {
				bad("%s：mongodb.host 无效 %q", at, mg.Host)
			}
			if mg.User != "" && !strings.Contains(mg.User, "${") && !reDBName.MatchString(mg.User) {
				bad("%s：mongodb.user 无效 %q", at, mg.User)
			}
			if mg.AuthSource != "" && !strings.Contains(mg.AuthSource, "${") && !reDBName.MatchString(mg.AuthSource) {
				bad("%s：mongodb.authSource 无效 %q", at, mg.AuthSource)
			}
			if mg.Container != "" && !strings.Contains(mg.Container, "${") && !reDBName.MatchString(strings.ReplaceAll(mg.Container, ".", "_")) {
				bad("%s：mongodb.container 无效 %q", at, mg.Container)
			}
			if mg.Port < 0 || mg.Port > 65535 {
				bad("%s：mongodb.port 不对", at)
			}
		}
		if sq := b.SQLite; sq != nil {
			if strings.TrimSpace(sq.Path) == "" || (!strings.HasPrefix(sq.Path, "/") && !strings.HasPrefix(sq.Path, "${")) {
				bad("%s：sqlite.path 要写服务器上的绝对路径（当前 %q）", at, sq.Path)
			}
			checkBinPath(at, sq.Bin, bad)
		}
		for _, p := range b.Paths {
			if !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "${") {
				bad("%s：paths 要写服务器上的绝对路径（当前 %q）", at, p)
			}
		}
		if b.Restore != "" && b.Command == "" {
			bad("%s：restore 只在 command 时用（mysql、postgres、redis、mongodb、sqlite、paths 由 Ferry 恢复）", at)
		}
		if b.Schedule != "" && !reCalendar.MatchString(b.Schedule) {
			bad("%s：schedule 写 daily、hourly、weekly 或 systemd 的 OnCalendar（当前 %q）", at, b.Schedule)
		}
		if b.Keep < 0 || b.Keep > 1000 {
			bad("%s：keep 最多 1000", at)
		}
		for _, t := range b.Targets {
			if _, ok := f.Targets[t]; !ok {
				bad("%s.targets：没有目标 %q", at, t)
			}
		}
		if u := b.Upload; u != nil {
			switch {
			case u.S3 == nil:
				bad("%s.upload：要写 s3（传到哪个对象存储）", at)
			case !reEndpoint.MatchString(u.S3.Endpoint) && !strings.Contains(u.S3.Endpoint, "${"):
				bad("%s.upload.s3.endpoint：写成 https://域名 或 http://地址:端口（当前 %q）", at, u.S3.Endpoint)
			case !reBucket.MatchString(u.S3.Bucket) && !strings.Contains(u.S3.Bucket, "${"):
				bad("%s.upload.s3.bucket：3～63 个小写字母、数字、点、横线（当前 %q）", at, u.S3.Bucket)
			case !reS3Prefix.MatchString(u.S3.Prefix) || strings.Contains(u.S3.Prefix, "..") || strings.HasPrefix(u.S3.Prefix, "/"):
				bad("%s.upload.s3.prefix：只能有字母、数字、. _ - /，不以 / 开头（当前 %q）", at, u.S3.Prefix)
			case !reRegion.MatchString(u.S3.Region) && !strings.Contains(u.S3.Region, "${"):
				bad("%s.upload.s3.region 无效 %q", at, u.S3.Region)
			}
			if u.Keep < 0 || u.Keep > 1000 {
				bad("%s.upload.keep：最多 1000", at)
			}
			for _, pk := range u.AllRecipients() {
				if strings.Contains(pk, "${") {
					continue
				}
				if _, err := age.ParseX25519Recipient(pk); err != nil {
					bad("%s.upload：公钥 %q 无效（需要 age1 开头的 X25519 公钥）", at, pk)
				}
			}
			if u.IsAsymmetric() && u.Encrypt != nil && !*u.Encrypt {
				bad("%s.upload：已配置 publicKey / recipients 时不能设置 encrypt: false", at)
			}
			if len(b.EnvFile) == 0 {
				extra := ""
				if u.EncryptOn() && !u.IsAsymmetric() {
					extra = "，和加密的密码 FERRY_BACKUP_PASSWORD"
				}
				bad("%s.upload：要写 envFile（服务器上的文件，放对象存储的访问密钥 S3_ACCESS_KEY_ID、S3_SECRET_ACCESS_KEY%s）", at, extra)
			}
		}
	}
}
