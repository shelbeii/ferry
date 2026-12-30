package dbx

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
)

// RedisSlowLogEntry 单条 SLOWLOG GET 记录。
type RedisSlowLogEntry struct {
	ID         int64    `json:"id"`
	Time       string   `json:"time"`
	DurationUs int64    `json:"durationUs"`
	Command    []string `json:"command"`
	ClientAddr string   `json:"clientAddr,omitempty"`
	ClientName string   `json:"clientName,omitempty"`
}

// RedisClientInfo 单条 CLIENT LIST 客户端连接摘要。
type RedisClientInfo struct {
	ID    string `json:"id"`
	Addr  string `json:"addr"`
	Name  string `json:"name,omitempty"`
	DB    string `json:"db"`
	Age   int64  `json:"age"`
	Idle  int64  `json:"idle"`
	Flags string `json:"flags,omitempty"`
	Cmd   string `json:"cmd,omitempty"`
}

// RedisServerStats Redis / Valkey 服务端概览、慢日志与活跃客户端列表。
type RedisServerStats struct {
	Version             string                       `json:"version"`
	Mode                string                       `json:"mode"`
	UptimeSec           int64                        `json:"uptimeSec"`
	ConnectedClients    int64                        `json:"connectedClients"`
	BlockedClients      int64                        `json:"blockedClients"`
	UsedMemory          int64                        `json:"usedMemory"`
	UsedMemoryHuman     string                       `json:"usedMemoryHuman"`
	UsedMemoryPeakHuman string                       `json:"usedMemoryPeakHuman"`
	MaxMemory           int64                        `json:"maxMemory"`
	MaxMemoryHuman      string                       `json:"maxMemoryHuman"`
	MemFragmentation    float64                      `json:"memFragmentation"`
	OpsPerSec           int64                        `json:"opsPerSec"`
	TotalCommands       int64                        `json:"totalCommands"`
	KeyspaceHits        int64                        `json:"keyspaceHits"`
	KeyspaceMisses      int64                        `json:"keyspaceMisses"`
	HitRate             float64                      `json:"hitRate"`
	EvictedKeys         int64                        `json:"evictedKeys"`
	ExpiredKeys         int64                        `json:"expiredKeys"`
	Role                string                       `json:"role"`
	ConnectedSlaves     int64                        `json:"connectedSlaves"`
	Keyspace            map[string]string            `json:"keyspace,omitempty"`
	Sections            map[string]map[string]string `json:"sections,omitempty"`
	SlowLog             []RedisSlowLogEntry          `json:"slowLog"`
	Clients             []RedisClientInfo            `json:"clients"`
	SlowLogError        string                       `json:"slowLogError,omitempty"`
	ClientsError        string                       `json:"clientsError,omitempty"`
}

// redisClusterClient 返回按槽位自动路由的 Redis Cluster 客户端（经 SSH 隧道时自动通过 cl.dialAddr 拨号到目标节点）。
func (cl *Client) redisClusterClient() (*redis.ClusterClient, error) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if cl.closed {
		return nil, errors.New("连接已关闭，请重试")
	}
	if cl.rcluster != nil {
		return cl.rcluster, nil
	}
	addrs := []string{cl.addr}
	cl.rcluster = redis.NewClusterClient(&redis.ClusterOptions{
		Addrs:    addrs,
		Username: cl.Conn.User,
		Password: cl.password,
		Dialer: func(ctx context.Context, _, addr string) (net.Conn, error) {
			c, err := cl.dialAddr(ctx, addr)
			if err != nil {
				return nil, err
			}
			return cl.redisTLSAddr(ctx, c, addr)
		},
		Protocol:                 2,
		DisableIdentity:          true,
		MaintNotificationsConfig: &maintnotifications.Config{Mode: maintnotifications.ModeDisabled},
		DialTimeout:              dialTimeout,
		ReadTimeout:              redisTimeout,
		WriteTimeout:             redisTimeout,
		ContextTimeoutEnabled:    true,
		PoolSize:                 4,
	})
	return cl.rcluster, nil
}

func isRedisClusterRedirect(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.HasPrefix(s, "MOVED ") || strings.HasPrefix(s, "ASK ")
}

// RedisStats 聚合 Redis 服务端 INFO、SLOWLOG GET 与 CLIENT LIST。
func (cl *Client) RedisStats(ctx context.Context, slowLimit int) (*RedisServerStats, error) {
	if cl.Conn.Kind != Redis {
		return nil, errors.New("不是 Redis 连接")
	}
	if slowLimit <= 0 || slowLimit > 200 {
		slowLimit = 50
	}
	db, err := cl.redisIndex("")
	if err != nil {
		return nil, err
	}
	r, err := cl.Redis(ctx, db)
	if err != nil {
		return nil, err
	}
	// 单次 Pipeline 合并 INFO、SLOWLOG GET 与 CLIENT LIST，将 3 次串行 RTT 压为 1 次；
	// 托管 Redis 禁用 SLOWLOG / CLIENT LIST 时各自返回子错误，不阻塞整个页面。
	pipe := r.Pipeline()
	infoCmd := pipe.Info(ctx)
	slowCmd := pipe.SlowLogGet(ctx, int64(slowLimit))
	clientCmd := pipe.ClientList(ctx)
	_, _ = pipe.Exec(ctx)

	infoRaw, err := infoCmd.Result()
	if err != nil {
		return nil, cl.explain(err)
	}
	stats := parseRedisServerStats(infoRaw)

	slows, err := slowCmd.Result()
	if err != nil {
		stats.SlowLogError = err.Error()
	} else {
		stats.SlowLog = make([]RedisSlowLogEntry, 0, len(slows))
		for _, item := range slows {
			stats.SlowLog = append(stats.SlowLog, RedisSlowLogEntry{
				ID:         item.ID,
				Time:       item.Time.Format(time.RFC3339),
				DurationUs: item.Duration.Microseconds(),
				Command:    item.Args,
				ClientAddr: item.ClientAddr,
				ClientName: item.ClientName,
			})
		}
	}

	clientRaw, err := clientCmd.Result()
	if err != nil {
		stats.ClientsError = err.Error()
	} else {
		stats.Clients = parseRedisClientList(clientRaw)
	}
	return stats, nil
}

func parseRedisServerStats(raw string) *RedisServerStats {
	sections := map[string]map[string]string{}
	flat := map[string]string{}
	cur := "General"
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			cur = strings.TrimSpace(strings.TrimPrefix(line, "#"))
			if cur == "" {
				cur = "General"
			}
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		flat[k] = v
		if sections[cur] == nil {
			sections[cur] = map[string]string{}
		}
		sections[cur][k] = v
	}
	pInt := func(k string) int64 {
		n, _ := strconv.ParseInt(flat[k], 10, 64)
		return n
	}
	pFloat := func(k string) float64 {
		f, _ := strconv.ParseFloat(flat[k], 64)
		return f
	}
	ver := flat["redis_version"]
	if flat["server_name"] == "valkey" && flat["valkey_version"] != "" {
		ver = "Valkey " + flat["valkey_version"]
	}
	hits := pInt("keyspace_hits")
	misses := pInt("keyspace_misses")
	hitRate := 0.0
	if hits+misses > 0 {
		hitRate = float64(hits) * 100.0 / float64(hits+misses)
	}
	ks := map[string]string{}
	for k, v := range sections["Keyspace"] {
		ks[k] = v
	}
	return &RedisServerStats{
		Version:             ver,
		Mode:                flat["redis_mode"],
		UptimeSec:           pInt("uptime_in_seconds"),
		ConnectedClients:    pInt("connected_clients"),
		BlockedClients:      pInt("blocked_clients"),
		UsedMemory:          pInt("used_memory"),
		UsedMemoryHuman:     flat["used_memory_human"],
		UsedMemoryPeakHuman: flat["used_memory_peak_human"],
		MaxMemory:           pInt("maxmemory"),
		MaxMemoryHuman:      flat["maxmemory_human"],
		MemFragmentation:    pFloat("mem_fragmentation_ratio"),
		OpsPerSec:           pInt("instantaneous_ops_per_sec"),
		TotalCommands:       pInt("total_commands_processed"),
		KeyspaceHits:        hits,
		KeyspaceMisses:      misses,
		HitRate:             hitRate,
		EvictedKeys:         pInt("evicted_keys"),
		ExpiredKeys:         pInt("expired_keys"),
		Role:                flat["role"],
		ConnectedSlaves:     pInt("connected_slaves"),
		Keyspace:            ks,
		Sections:            sections,
		SlowLog:             []RedisSlowLogEntry{},
		Clients:             []RedisClientInfo{},
	}
}

func parseRedisClientList(raw string) []RedisClientInfo {
	out := []RedisClientInfo{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		kv := map[string]string{}
		for _, tok := range strings.Fields(line) {
			if k, v, ok := strings.Cut(tok, "="); ok {
				kv[k] = v
			}
		}
		if kv["id"] == "" && kv["addr"] == "" {
			continue
		}
		age, _ := strconv.ParseInt(kv["age"], 10, 64)
		idle, _ := strconv.ParseInt(kv["idle"], 10, 64)
		out = append(out, RedisClientInfo{
			ID:    kv["id"],
			Addr:  kv["addr"],
			Name:  kv["name"],
			DB:    kv["db"],
			Age:   age,
			Idle:  idle,
			Flags: kv["flags"],
			Cmd:   kv["cmd"],
		})
	}
	if len(out) > 500 {
		out = out[:500]
	}
	return out
}

// formatRedisClusterNote 当连接为 Cluster 模式且遇到重定向时提供清晰提示。
func formatRedisClusterNote(err error) string {
	return fmt.Sprintf("集群路由失败（%v）", err)
}
