import { reactive } from 'vue'
import type { Running } from './ferry'
import { cancelEffect } from './taskPolicy'

export type FileJob = 'upload' | 'download' | 'compress' | 'extract'

// 文件面板和预览共用一次传输。关闭主窗口时也要统计独立面板中尚未结束的任务。
const active = new Set<{ kind: FileJob }>()
export const activeFileJobs = () => Array.from(active, x => x.kind)
export const fileEffect = (kind: FileJob, state: 'running' | 'canceling' | 'cancelled') =>
  cancelEffect({ operation: 'files ' + kind, status: state === 'cancelled' ? 'failed' : 'running',
    canceling: state === 'canceling', cancelled: state === 'cancelled' })

export function trackTransfer(kind: FileJob, what: string, run: Running<unknown>, onError: (message: string) => void) {
  const job = reactive({
    kind, what, file: '', done: 0, total: 0, canceling: false, killDelivered: false,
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
