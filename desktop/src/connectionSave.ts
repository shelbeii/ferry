interface SavedConnection { name: string; path: string; passwordEnv: string }
interface Credentials { password: string; remember: boolean; sudoPassword: string }
interface Steps {
  settings: (json: string) => Promise<SavedConnection>
  login: (saved: SavedConnection, password: string, remember: boolean) => Promise<void>
  sudo: (saved: SavedConnection, password: string) => Promise<void>
  refresh: () => Promise<void>
  connect: (name: string) => Promise<void>
}

// 仅在当前对话框内保留进度。服务器设置变化后，已验证的凭据不能带到新主机。
export function connectionSaver(name: string, steps: Steps) {
  let progress: { settings: string; saved: SavedConnection; login?: string; remember?: boolean; sudo?: string; refreshed?: boolean } | undefined
  let busy = false
  return async (settings: object, credentials: Credentials, connect: boolean) => {
    if (busy) return
    const signature = JSON.stringify(settings)
    const json = JSON.stringify({ ...settings, name })
    const { password, remember, sudoPassword } = credentials
    busy = true
    let stage = '连接设置'
    try {
      if (!progress || progress.settings !== signature) {
        const saved = await steps.settings(json)
        name = saved.name
        progress = { settings: signature, saved }
      }
      const p = progress
      if (password && (password !== p.login || remember !== p.remember)) {
        stage = '登录密码'
        await steps.login(p.saved, password, remember)
        p.login = password
        p.remember = remember
        p.sudo = undefined
        p.refreshed = false
      }
      if (sudoPassword && sudoPassword !== p.sudo) {
        stage = 'sudo 密码验证与保存'
        await steps.sudo(p.saved, sudoPassword)
        p.sudo = sudoPassword
        p.refreshed = false
      }
      if (!p.refreshed) {
        stage = '连接列表刷新'
        await steps.refresh()
        p.refreshed = true
      }
      if (connect) {
        stage = '打开连接'
        await steps.connect(name)
      }
      progress = undefined
      return name
    } catch (e) {
      if (stage === '连接设置') throw e
      throw new Error('连接「' + name + '」设置已保存，' + stage + '失败。再次保存将从未完成的步骤继续。' + (e as Error).message)
    } finally {
      busy = false
    }
  }
}
