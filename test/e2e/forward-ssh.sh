#!/usr/bin/env bash
# 仅使用隔离容器的回环网络。测试密钥、sshd、测试程序随容器销毁。
set -euo pipefail
cd "$(dirname "$0")/../.."
image=ferry-e2e:ubuntu2204
if ! docker image inspect "$image" >/dev/null 2>&1; then
  docker build -t "$image" -f test/e2e/Dockerfile.ubuntu test/e2e
fi
tmp=$(mktemp -d)
trap 'rm -f -- "$tmp/engine.test" "$tmp/mcp.test" "$tmp/ferry"; rmdir "$tmp"' EXIT
GOARCH=$(docker image inspect -f '{{.Architecture}}' "$image")
export CGO_ENABLED=0 GOOS=linux GOARCH
go test -c -o "$tmp/engine.test" ./internal/engine
go test -c -o "$tmp/mcp.test" ./internal/mcpserver
go build -o "$tmp/ferry" ./cmd/ferry
tar -C "$tmp" -cf - engine.test mcp.test ferry | MSYS_NO_PATHCONV=1 docker run --rm -i --network none --entrypoint /bin/bash "$image" -ec '
  set -eu
  export FERRY_TEST_FORWARD_SSH_DIR=/tmp/forward
  mkdir -p /run/sshd "$FERRY_TEST_FORWARD_SSH_DIR"
  cd "$FERRY_TEST_FORWARD_SSH_DIR"
  tar -xf -
  chmod 700 engine.test mcp.test ferry
  ssh-keygen -q -t ed25519 -f client -N ""
  ssh-keygen -q -t ed25519 -f host -N ""
  install -m 600 client.pub /root/.ssh/authorized_keys
  /usr/sbin/sshd -f /dev/null -h "$PWD/host" -p 22222 -o ListenAddress=127.0.0.1 \
    -o UsePAM=yes -o PermitRootLogin=prohibit-password -o PasswordAuthentication=no \
    -o KbdInteractiveAuthentication=no -o AllowTcpForwarding=yes -o "Subsystem=sftp internal-sftp"
  fingerprint=$(ssh-keygen -lf host.pub | cut -d" " -f2)
  cat > ferry.yaml <<EOF
version: 1
project: transfer
targets:
  box:
    host: 127.0.0.1
    port: 22222
    user: root
    root: /opt/transfer
    runAs: app
    identityFile: $PWD/client
    hostKey: $fingerprint
apps:
  - {name: api, type: binary, artifact: {path: api}}
EOF
  mkdir one two out
  echo first > one/a.txt
  echo second > two/a.txt
  ln -s "$PWD/one" alias
  ln -s "$PWD/one/a.txt" alias_file
  ln -s "$PWD/one" one/loop
  ln -s "$PWD/missing" broken
  ./engine.test -test.v -test.timeout=60s -test.run "^Test(Review|Concurrent)ForwardOpenSSH$"
  ./mcp.test -test.v -test.timeout=60s -test.run "^TestOpenSSHDownloadMappings$"
  export FERRY_HOME="$PWD/home"
  ./ferry --json files download box --to "$PWD/out" "$PWD/one/a.txt" "$PWD/two/a.txt" > result.jsonl
  grep -Fq "\"local\":\"$PWD/out/a (2).txt\"" result.jsonl
  cmp two/a.txt "out/a (2).txt"
  ./ferry files download box --skip-existing --to "$PWD/out" "$PWD/one/a.txt" "$PWD/two/a.txt" > log 2>&1
  grep -Fq "已跳过" log
  ./ferry files download box --keep-paths --to "$PWD/out" "$PWD/one/a.txt" "$PWD/two/a.txt" > log 2>&1
  grep -Fq "扫描完成" log
  cmp two/a.txt "out$PWD/two/a.txt"
  mkdir out-sym
  ./ferry --json files download box --to "$PWD/out-sym" "$PWD/alias" > sym.jsonl
  cmp one/a.txt "out-sym/alias/a.txt"
  test ! -e "out-sym/alias/loop"
  if ./ferry --json files download box --to "$PWD/out-sym" "$PWD/broken" > broken.jsonl 2>&1; then
    echo "expected broken symlink download to fail" >&2
    exit 1
  fi
  echo "CLI download OK"
'
