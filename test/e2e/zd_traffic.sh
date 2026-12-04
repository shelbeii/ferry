#!/bin/sh
# 不停机发布持续压测探针：
#   sh zt.sh <url> <outfile> <stopfile> [resolve_host_port_ip]
# 每 40 毫秒请求一次 <url>，写入 "<http_code>|<首行响应>" 到 <outfile>；
# 检测到 <stopfile> 出现后继续采集 5 次收尾请求，最后写入 "done" 并退出 0。
# 可选环境变量 ZT_CACERT 指定受信任根证书（启用真实 TLS 信任链与主机名校验）。
url=$1
out=$2
stop=$3
resolve=${4:-}
rm -f "$out" "$stop"
tail_left=-1
max_loops=6000
i=0
while [ "$i" -lt "$max_loops" ]; do
  if [ -z "$resolve" ]; then
    resp=$(curl -sS --max-time 3 -w '\n%{http_code}' "$url" 2>/dev/null || printf '\n000')
  elif [ -n "${ZT_CACERT:-}" ]; then
    resp=$(curl -sS --max-time 3 --cacert "$ZT_CACERT" --resolve "$resolve" -w '\n%{http_code}' "$url" 2>/dev/null || printf '\n000')
  else
    resp=$(curl -ksS --max-time 3 --resolve "$resolve" -w '\n%{http_code}' "$url" 2>/dev/null || printf '\n000')
  fi
  code=$(printf '%s\n' "$resp" | tail -n 1)
  body=$(printf '%s\n' "$resp" | sed -n '1p' | tr -d '\r')
  printf '%s|%s\n' "$code" "$body" >> "$out"
  if [ "$tail_left" -lt 0 ] && [ -e "$stop" ]; then
    tail_left=5
  fi
  if [ "$tail_left" -ge 0 ]; then
    if [ "$tail_left" -eq 0 ]; then
      echo done >> "$out"
      exit 0
    fi
    tail_left=$((tail_left - 1))
  fi
  sleep 0.04
  i=$((i + 1))
done
echo timeout >> "$out"
exit 1
