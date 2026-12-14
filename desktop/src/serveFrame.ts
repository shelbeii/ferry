const maxRequestBytes = 32 << 20
const encoder = new TextEncoder()

export function serveFrame(msg: unknown, limit = maxRequestBytes): string {
  const line = JSON.stringify(msg)
  // UTF-8 每个 UTF-16 单元最多 3 字节，小请求无需再分配字节数组。
  if (line.length > limit || (line.length * 3 > limit && encoder.encode(line).byteLength > limit)) {
    throw new Error('请求超过 32 MiB，请缩小内容，或通过「执行 SQL 文件」导入 .sql / .sql.gz')
  }
  return line
}
