import { reactive } from 'vue'
import type { Running } from './ferry'
import { cancelEffect } from './taskPolicy'

export type FileJob = 'upload' | 'download' | 'compress' | 'extract'

// 文件面板和预览共用一次传输。关闭主窗口时也要统计独立面板中尚未结束的任务。
const active = new Set<{ kind: FileJob }>()
export const activeFileJobs = () => Array.from(active, x => x.kind)
export const fileEffect = (kind: FileJob, state: 'running' | 'canceling' | 'cancelled', singleFile = false) => {
  if (singleFile && kind === 'download') {
    if (state === 'running') return '下载过程中可随时取消，未完成的临时文件会自动清理。'
    if (state === 'canceling') return '正在取消下载，并清理未完成的临时文件…'
    return '已取消下载，未完成的临时文件已清理。'
  }
  return cancelEffect({ operation: 'files ' + kind, status: state === 'cancelled' ? 'failed' : 'running',
    canceling: state === 'canceling', cancelled: state === 'cancelled' })
}

export function formatTransferEta(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds <= 0) return ''
  const s = Math.ceil(seconds)
  if (s < 60) return `剩余约 ${s} 秒`
  const m = Math.floor(s / 60)
  const rem = s % 60
  if (m < 60) return rem > 0 ? `剩余约 ${m} 分 ${rem} 秒` : `剩余约 ${m} 分`
  const h = Math.floor(m / 60)
  return `剩余约 ${h} 小时 ${m % 60} 分`
}

export function trackTransfer(kind: FileJob, what: string, run: Running<unknown>, onError: (message: string) => void, singleFile = false) {
  let sampleAt = 0
  let sampleDone = 0
  const job = reactive({
    kind, what, file: '', done: 0, total: 0, speed: 0, eta: '', singleFile, canceling: false, killDelivered: false,
    update(file: string, done: number, total: number) {
      if (job.canceling) return
      job.file = file
      job.done = done
      job.total = total
      const now = Date.now()
      if (done <= 0 || done < sampleDone) {
        sampleAt = now
        sampleDone = done
        job.speed = 0
        job.eta = ''
        return
      }
      if (!sampleAt) {
        sampleAt = now
        sampleDone = done
        return
      }
      const dt = (now - sampleAt) / 1000
      if (dt >= 0.4) {
        const inst = (done - sampleDone) / dt
        job.speed = job.speed > 0 ? job.speed * 0.6 + inst * 0.4 : inst
        sampleAt = now
        sampleDone = done
        job.eta = total > done && job.speed > 1024 ? formatTransferEta((total - done) / job.speed) : ''
      }
    },
    async kill() {
      if (job.canceling || !active.has(job)) return
      job.canceling = true
      try {
        await run.kill('report-failure')
        if (!run.wasCancelDelivered || run.wasCancelDelivered()) job.killDelivered = true
      } catch (e) {
        if (active.has(job)) {
          job.canceling = false
          onError('取消请求未成功，请检查传输进度。' + (e as Error).message)
        }
      }
    },
  })
  active.add(job)
  const finish = () => {
    if (run.wasCancelDelivered?.()) job.killDelivered = true
    active.delete(job)
  }
  void run.done.then(finish, finish)
  return job
}

export interface DownloadResult {
  mappings?: { remote: string; local: string; renamed?: boolean; skipped?: boolean }[]
}

export function downloadFeedback(data: DownloadResult | undefined, what: string, dir: string, fallback: string) {
  const mappings = data?.mappings ?? []
  const skipped = mappings.filter(m => m.skipped).length
  const saved = mappings.filter(m => !m.skipped)
  const renamed = saved.filter(m => m.renamed)
  const first = saved[0]?.local || (skipped ? dir : fallback)
  const details = [skipped ? `跳过 ${skipped} 项` : '', renamed.length
    ? `改名 ${renamed.length} 项，${renamed.slice(0, 3).map(m => m.remote + ' → ' + m.local).join('、')}` : '']
    .filter(Boolean).join('。')
  const title = skipped && !saved.length ? '已跳过全部已有项' : '下载完成'
  const message = [saved.length || !skipped ? `${what} 的下载目录为 ${dir}` : '', details, '点这里打开文件夹'].filter(Boolean).join('。')
  return { title, message, first }
}
