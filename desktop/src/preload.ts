// 对话框、抽屉与次级工作台的代码是用到时才加载的（冷启动快）。
// 为消除首次点击打开时的现场加载与脚本编译掉帧，启动后按「高频轻浮层 → 常用抽屉/次级面板 → 重型编辑器/数据库」分级空闲预热；
// 窗口拖动缩放或正处于模态交互时自动顺延，绝不与前景动画抢帧。
import { viewport } from './glass/runtime'
import { scheduleIdle } from './idle'

const modules = [
  // 第一梯队：随时可能快捷键呼出或首屏切换的轻量高频模块
  () => import('./components/CommandPalette.vue'),
  () => import('./components/OverviewView.vue'),
  () => import('./components/TaskDrawer.vue'),
  () => import('./components/AiDrawer.vue'),
  // 第二梯队：项目页次级标签与常用操作弹窗
  () => import('./components/SoftwarePanel.vue'),
  () => import('./components/PortPanel.vue'),
  () => import('./components/RuntimePanel.vue'),
  () => import('./components/ServerInfoPanel.vue'),
  () => import('./components/SshPanel.vue'),
  () => import('./components/DeployDialog.vue'),
  () => import('./components/LogsDialog.vue'),
  () => import('./components/ReleasesDialog.vue'),
  () => import('./components/HistoryDialog.vue'),
  () => import('./components/SettingsDialog.vue'),
  () => import('./components/FilesDrawer.vue'),
  () => import('./components/FilePreviewDialog.vue'),
  () => import('./components/NewProjectDialog.vue'),
  () => import('./components/ConnectionDialog.vue'),
  // 第三梯队：体积较大的终端、YAML 编辑器与数据库工作台
  () => import('./components/TerminalHost.vue'),
  () => import('./components/TerminalView.vue'),
  () => import('./components/ConfigEditor.vue'),
  () => import('./components/db/DbDrawer.vue'),
  () => import('./components/KeygenDialog.vue'),
  () => import('./components/LocalDialog.vue'),
  () => import('./components/TemplateEditor.vue'),
  () => import('./components/CredentialDialog.vue'),
  () => import('./components/BusyDialog.vue'),
]

/** 启动 delay 毫秒后开始，每次浏览器空闲加载一个，缩放期间自动避让 */
export function preloadLater(delay = 1500) {
  let next = 0
  const one = () => {
    if (next >= modules.length) return
    if (viewport.resizing || viewport.modalOpen) {
      setTimeout(one, 350)
      return
    }
    scheduleIdle(() => {
      if (viewport.resizing || viewport.modalOpen) {
        setTimeout(one, 350)
        return
      }
      modules[next++]().catch(() => {}).finally(one)
    }, 5000)
  }
  setTimeout(one, delay)
}
