<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { CopyDocument, Download, EditPen, Finished, Picture, Refresh, Search } from '@element-plus/icons-vue'
import { Compartment, EditorState } from '@codemirror/state'
import { EditorView, drawSelection, highlightSpecialChars, keymap, lineNumbers, tooltips } from '@codemirror/view'
import { defaultKeymap, history, historyKeymap } from '@codemirror/commands'
import { highlightSelectionMatches, openSearchPanel, searchKeymap } from '@codemirror/search'
import { ferrySearch } from '../editor/searchPanel'
import { bytes, ferry, FerryError, isSecretKind, type FilePreview, type Running } from '../ferry'
import { fileHighlightExtensions } from '../fileHighlight'
import { diffHunks } from '../editor/configDoc'
import { secretRequest, trustRequest, trustedTick } from '../state'
import { readCall, ReadCanceled, useReadRequests } from '../readRequests'

import { fileEffect } from '../fileTransfer'

export interface PreviewTransfer {
  canceling?: boolean
  singleFile?: boolean
  what: string
  file: string
  done: number
  total: number
  speed?: number
  eta?: string
  kill: () => Promise<void>
}

const props = withDefaults(
  defineProps<{ config: string; target: string; path: string; line?: number; readArgs?: string[]; saveArgs?: string[]; downloadable?: boolean; asSudo?: boolean; transfer?: PreviewTransfer }>(),
  { downloadable: true },
)
const readAsSudo = ref(false)
const elevated = computed(() => props.asSudo || readAsSudo.value)
const tailMode = ref(false)
const canTail = computed(() => !props.readArgs)
const transferPercent = computed(() => (props.transfer && props.transfer.total > 0 ? Math.min(100, Math.round((props.transfer.done / props.transfer.total) * 100)) : 0))
const fileArgs = (args: string[]) => [...args, '-c', props.config, ...(elevated.value ? ['--as-sudo'] : [])]
const emit = defineEmits<{ close: []; download: [asSudo: boolean]; saved: []; reviewed: [doc: FilePreview] }>()
const visible = ref(true)
const name = computed(() => props.path.split('/').pop() || props.path)
const loading = ref(false)
const error = ref('')
const canReadAsSudo = ref(false)
const data = ref<FilePreview>()
const host = ref<HTMLElement>()
const wrap = ref(false)
const editing = ref(false)
const draft = ref('')
const saving = ref(false)
const auditing = ref(false)
const saveError = ref('')
const saved = ref(false)
const isImage = computed(() => !!data.value?.imageMime && !!data.value?.imageData && !loading.value)
const imageSrc = computed(() => (isImage.value ? `data:${data.value!.imageMime};base64,${data.value!.imageData}` : ''))
const imageZoom = ref<'fit' | '100%' | '50%' | '150%'>('fit')
const isSvg = computed(() => props.path.toLowerCase().endsWith('.svg'))
const svgPreview = ref(false)
const svgDataUrl = computed(() => {
  if (!isSvg.value || !canRead.value) return ''
  const src = editing.value ? draft.value : (data.value?.content ?? '')
  try {
    const bytes = new TextEncoder().encode(src)
    let bin = ''
    for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i])
    return `data:image/svg+xml;base64,${btoa(bin)}`
  } catch {
    return ''
  }
})
const canRead = computed(() => !!data.value && !data.value.unsupported && !isImage.value && !loading.value)
const canEdit = computed(() => canRead.value && !data.value!.truncated && !!data.value!.revision && !data.value!.readOnly)
const comparing = ref(false)
const compareMode = ref<'diff' | 'side'>('diff')
const normalize = (text: string) => text.replace(/\r\n?/g, '\n')
const normalizedOriginal = computed(() => normalize(data.value?.content ?? ''))
const dirty = computed(() => editing.value && draft.value !== normalizedOriginal.value)
const hunks = computed(() => (comparing.value ? diffHunks(normalizedOriginal.value, draft.value) : []))
const diffStats = computed(() => {
  let added = 0
  let removed = 0
  for (const h of hunks.value) {
    for (const l of h.lines) {
      if (l.t === '+') added++
      else if (l.t === '-') removed++
    }
  }
  return { added, removed }
})
const wrapping = new Compartment()
const editMode = new Compartment()
const highlightMode = new Compartment()
const isDark = () => typeof document !== 'undefined' && document.documentElement.classList.contains('dark')
let themeObserver: MutationObserver | undefined
let editor: EditorView | undefined
const reads = useReadRequests()
let writing: Running<FilePreview> | undefined
let seq = 0
let disposed = false
let waitTrust = false

function cancel() {
  seq++
  waitTrust = false
  reads.cancelAll()
  writing?.kill()
  writing = undefined
  saving.value = false
  auditing.value = false
  comparing.value = false
  editor?.destroy()
  editor = undefined
  data.value = undefined
  editing.value = false
  draft.value = ''
  saved.value = false
  saveError.value = ''
  svgPreview.value = false
  imageZoom.value = 'fit'
}

async function load(keepExisting = false) {
  if (disposed || !visible.value) return
  if (keepExisting && data.value) {
    seq++
    waitTrust = false
    reads.cancelAll()
  } else {
    cancel()
  }
  const at = seq
  loading.value = true
  error.value = ''
  canReadAsSudo.value = false
  try {
    const baseArgs = props.readArgs ?? ['files', 'preview', props.target, props.path, ...(tailMode.value ? ['--tail'] : [])]
    const result = await reads.run('preview', (s) => readCall<FilePreview>(fileArgs(baseArgs), s))
    if (at !== seq) return
    if (!result) throw new Error('文件读取失败')
    if (keepExisting) {
      editor?.destroy()
      editor = undefined
      editing.value = false
      comparing.value = false
      saved.value = false
      saveError.value = ''
    }
    data.value = result
    emit('reviewed', result)
    draft.value = normalize(result.content)
  } catch (e) {
    if (at !== seq || e instanceof ReadCanceled) return
    const msg = (e as Error).message
    if (keepExisting && data.value) {
      ElMessage.error(msg)
    } else {
      error.value = msg
    }
    const detail = e instanceof FerryError ? e.detail : undefined
    if (detail?.kind === 'unknown-host' || (e instanceof FerryError && e.unknownHost)) {
      waitTrust = true
      trustRequest.value = { target: props.target, config: props.config }
    } else if (detail && isSecretKind(detail.kind)) {
      secretRequest.value = { detail, config: props.config, retry: () => { if (at === seq) load(keepExisting) } }
    } else if (!props.readArgs && !elevated.value && detail?.kind === 'files-permission') {
      canReadAsSudo.value = !!detail.canSudo
    }
    if (keepExisting && data.value) return
  } finally {
    if (at === seq) {
      loading.value = false
    }
  }
  await nextTick()
  if (at !== seq || !canRead.value || !host.value) return
  editor = new EditorView({
    parent: host.value,
    state: EditorState.create({
      doc: draft.value,
      extensions: [
        editMode.of(editExtensions()),
        history(),
        EditorView.updateListener.of((update) => {
          if (update.docChanged) { draft.value = update.state.doc.toString(); saved.value = false }
        }),
        lineNumbers(), drawSelection(), highlightSpecialChars(), highlightSelectionMatches(),
        tooltips({ parent: document.body }),
        keymap.of([{ key: 'Mod-s', run: () => { save(); return true } }, ...searchKeymap, ...defaultKeymap, ...historyKeymap]),
        ferrySearch(),
        wrapping.of(wrap.value ? EditorView.lineWrapping : []),
        EditorView.theme({
          '&': { height: '100%', color: 'var(--el-text-color-primary)', backgroundColor: 'var(--el-bg-color)' },
          '&.cm-focused': { outline: 'none' },
          '.cm-scroller': { overflow: 'auto', fontFamily: "'SF Mono', Menlo, Monaco, 'Cascadia Mono', Consolas, monospace", fontSize: '13px', lineHeight: '1.65' },
          '.cm-content': { padding: '10px 0' },
          '.cm-gutters': { backgroundColor: 'var(--el-fill-color-lighter)', color: 'var(--el-text-color-secondary)', borderRight: '1px solid var(--ferry-stroke)' },
          '.cm-panels': { backgroundColor: 'var(--el-fill-color-light)', color: 'var(--el-text-color-primary)' },
          // CodeMirror 基础主题的光标写死黑色，深色主题下看不见
          '.cm-cursor, .cm-dropCursor': { borderLeftColor: 'var(--el-text-color-primary)' },
        }),
        highlightMode.of(fileHighlightExtensions(props.path, isDark())),
      ],
    }),
  })
  if (data.value?.tail && editor.state.doc.length > 0) {
    editor.dispatch({ effects: EditorView.scrollIntoView(editor.state.doc.length) })
  } else if (props.line && props.line > 0 && editor.state.doc.lines > 0) {
    if (props.line > editor.state.doc.lines && data.value?.truncated) {
      ElMessage.info(`第 ${props.line} 行超出前 ${bytes(data.value.limit)} 预览范围，可切换「看末尾」或下载完整文件查看`)
    }
    const targetLine = Math.min(props.line, editor.state.doc.lines)
    const lineInfo = editor.state.doc.line(targetLine)
    editor.dispatch({
      selection: { anchor: lineInfo.from, head: lineInfo.to },
      effects: EditorView.scrollIntoView(lineInfo.from, { y: 'center' }),
    })
  }
}

function toggleTail() {
  if (!canTail.value || loading.value || saving.value) return
  tailMode.value = !tailMode.value
  void load()
}

function retryWithSudo() {
  if (!canReadAsSudo.value || loading.value) return
  readAsSudo.value = true
  void load()
}

function editExtensions() {
  const writable = editing.value && !saving.value
  return [
    EditorState.readOnly.of(!writable),
    EditorView.editable.of(writable),
    EditorView.contentAttributes.of({ 'aria-label': writable ? '文件内容（可编辑）' : '文件内容（只读）', 'aria-readonly': String(!writable), tabindex: '0' }),
  ]
}

async function confirmDiscard(action: string): Promise<boolean> {
  if (!dirty.value) return true
  try {
    await ElMessageBox.confirm(`有未保存的修改，${action}将放弃这些修改。`, '未保存的修改', { type: 'warning', confirmButtonText: '放弃修改', cancelButtonText: '继续编辑' })
    return !disposed && visible.value
  } catch {
    return false
  }
}

async function toggleEdit() {
  if (!canEdit.value || saving.value) return
  if (editing.value) {
    if (!(await confirmDiscard('退出编辑'))) return
    editor?.dispatch({ changes: { from: 0, to: editor.state.doc.length, insert: normalize(data.value!.content) } })
    saveError.value = ''
  }
  editing.value = !editing.value
  await nextTick()
  editor?.focus()
}

async function refresh() {
  if (!saving.value && await confirmDiscard('重新读取')) load(true)
}

async function save() {
  if (!canEdit.value || !dirty.value || saving.value) return
  const at = seq
  const revision = data.value!.revision
  const content = draft.value
  const value = JSON.stringify({ revision, content })
  saving.value = true
  auditing.value = false
  saveError.value = ''
  const args = props.saveArgs ?? ['files', 'save', props.target, props.path, '--sudo-if-needed']
  const proc = ferry<FilePreview>(fileArgs(args), (line) => {
    if (at === seq && line.kind === 'step' && line.msg === '文件已写入，正在记录审计') auditing.value = true
  }, { FERRY_FILE_VALUE: value })
  writing = proc
  try {
    const result = await proc.done
    if (at !== seq) return
    if (!result.ok || !result.data) throw new FerryError(result.error || '保存失败', result.detail)
    data.value = result.data
    emit('reviewed', result.data)
    // 保存保留原文件的编码和换行；编辑器内部统一用 LF。
    draft.value = normalize(result.data.content)
    saved.value = true
    ElMessage.success(result.data.identity === 'sudo:root' ? '已以 sudo 保存到服务器' : '文件已保存到服务器')
    emit('saved')
  } catch (e) {
    if (at !== seq) return
    saveError.value = (e as Error).message
    const detail = e instanceof FerryError ? e.detail : undefined
    const needsTrust = detail?.kind === 'unknown-host' || (e instanceof FerryError && e.unknownHost)
    const needsSecret = detail && isSecretKind(detail.kind)
    const retry = () => {
      if (visible.value && at === seq && data.value?.revision === revision && draft.value === content) void save()
    }
    if (needsSecret) {
      secretRequest.value = { detail, config: props.config, retry }
    } else if (needsTrust) {
      trustRequest.value = { target: props.target, config: props.config, retry }
    }
  } finally {
    if (at === seq) { saving.value = false; writing = undefined }
  }
}

async function beforeClose(done: () => void) {
  if (saving.value) { ElMessage.info('正在保存，请稍候'); return }
  if (await confirmDiscard('关闭窗口')) done()
}

function close() { beforeClose(() => { visible.value = false }) }

function find() {
  if (editor) { editor.focus(); openSearchPanel(editor) }
}

async function copy() {
  if (!canRead.value) return
  const preview = data.value!
  const text = editing.value ? draft.value : preview.content
  const message = editing.value ? '已复制当前编辑内容' : preview.truncated ? '已复制当前预览内容' : '已复制文件内容'
  try {
    await navigator.clipboard.writeText(text)
    ElMessage.success(message)
  } catch {
    ElMessage.error('复制失败，请手动选择内容复制')
  }
}

async function copyPath() {
  try {
    await navigator.clipboard.writeText(props.path)
    ElMessage.success('已复制完整路径')
  } catch {
    ElMessage.error('复制失败，请手动选择路径复制')
  }
}

watch(wrap, (value) => editor?.dispatch({ effects: wrapping.reconfigure(value ? EditorView.lineWrapping : []) }))
watch([editing, saving], () => editor?.dispatch({ effects: editMode.reconfigure(editExtensions()) }), { flush: 'sync' })
watch(() => [props.config, props.target, props.path, props.asSudo], () => {
  readAsSudo.value = false
  tailMode.value = false
  void load()
}, { immediate: true })
watch(trustedTick, () => { if (waitTrust) load() })
onMounted(() => {
  if (typeof MutationObserver === 'undefined') return
  themeObserver = new MutationObserver(() => {
    editor?.dispatch({ effects: highlightMode.reconfigure(fileHighlightExtensions(props.path, isDark())) })
  })
  themeObserver.observe(document.documentElement, { attributes: true, attributeFilter: ['class'] })
})
onBeforeUnmount(() => {
  disposed = true
  themeObserver?.disconnect()
  cancel()
})
</script>

<template>
  <el-dialog v-model="visible" :title="`${editing ? '编辑内容' : '查看内容'} · ${name}${dirty ? ' *' : ''}`" width="min(1040px, 94vw)" top="5vh" append-to-body class="file-preview-dialog" :before-close="beforeClose" :close-on-click-modal="false" :close-on-press-escape="false" @opened="editor?.requestMeasure()" @close="cancel" @closed="emit('close')">
    <div class="preview-path-row">
      <div class="preview-path mono" :title="path">{{ path }}</div>
      <el-button size="small" text :icon="CopyDocument" title="复制完整路径" @click="copyPath">复制路径</el-button>
    </div>
    <el-tag v-if="elevated" type="warning" size="small">此文件以 sudo 操作</el-tag>
    <div class="preview-toolbar">
      <template v-if="isImage">
        <el-radio-group v-model="imageZoom" size="small">
          <el-radio-button value="fit">自适应</el-radio-button>
          <el-radio-button value="50%">50%</el-radio-button>
          <el-radio-button value="100%">100%</el-radio-button>
          <el-radio-button value="150%">150%</el-radio-button>
        </el-radio-group>
        <el-tag size="small" type="info">{{ data?.imageMime }}</el-tag>
      </template>
      <template v-else>
        <el-button size="small" :icon="EditPen" :disabled="!canEdit || saving" @click="toggleEdit">{{ editing ? '取消编辑' : '编辑' }}</el-button>
        <el-button v-if="editing" size="small" type="primary" :icon="Finished" :loading="saving" :disabled="!dirty || saving" title="Ctrl+S / ⌘S" @click="save()">保存</el-button>
        <el-button v-if="editing" size="small" :disabled="!dirty || saving" @click="comparing = true">对比改动</el-button>
        <el-button v-if="isSvg && canRead" size="small" :icon="Picture" :type="svgPreview ? 'primary' : undefined" @click="svgPreview = !svgPreview">{{ svgPreview ? '源码' : '预览 SVG' }}</el-button>
        <el-button size="small" :icon="Search" :disabled="!canRead || svgPreview" @click="find">查找</el-button>
        <el-button size="small" :icon="CopyDocument" :disabled="!canRead" @click="copy">复制内容</el-button>
        <el-checkbox v-model="wrap" :disabled="!canRead || svgPreview">自动换行</el-checkbox>
      </template>
      <span class="preview-spacer" />
      <el-button v-if="canTail && data?.truncated && !data.unsupported" size="small" :disabled="loading || saving" @click="toggleTail">{{ data.tail ? '查看开头' : '查看末尾' }}</el-button>
      <el-button size="small" :icon="Refresh" :loading="loading" :disabled="saving" @click="refresh">刷新</el-button>
      <el-button v-if="downloadable" size="small" :icon="Download" :disabled="saving || !!transfer" title="下载服务器上已保存的文件" @click="emit('download', !!elevated)">下载</el-button>
    </div>
    <el-alert v-if="data?.truncated && !data.unsupported" type="warning" :closable="false" show-icon :title="data.tail ? `文件较大，当前预览末尾 ${bytes(data.limit)}，无法在此编辑；请下载后编辑并上传。` : `文件较大，当前预览前 ${bytes(data.limit)}，无法在此编辑；请下载后编辑并上传。`" class="preview-notice">
      <el-button v-if="canTail" link type="primary" :disabled="loading || saving" @click="toggleTail">{{ data.tail ? '切换到开头' : '切换到末尾' }}</el-button>
    </el-alert>
    <el-alert v-if="saveError" type="error" :closable="false" show-icon :title="saveError" class="preview-notice">
      <el-button link type="primary" :disabled="saving" @click="refresh">重新读取</el-button>
    </el-alert>
    <el-alert v-if="data?.readOnly" :title="data.readOnly" type="info" :closable="false" class="preview-notice" />
    <div v-loading="loading && !data" class="preview-body ferry-refresh-host" :class="{ 'ferry-refresh-shimmer': loading && !!data }" element-loading-text="正在读取文件…">
      <div v-if="error" class="preview-message" role="alert"><el-alert :title="error" type="error" :closable="false" show-icon /><el-button v-if="canReadAsSudo" type="primary" @click="retryWithSudo">以 sudo 查看</el-button><el-button v-else @click="load">重试</el-button></div>
      <div v-else-if="data?.unsupported" class="preview-message"><el-empty description="暂不支持预览此文件"><p class="muted">{{ data.unsupported }}</p><el-button v-if="downloadable" :icon="Download" :disabled="!!transfer" @click="emit('download', !!elevated)">下载文件</el-button></el-empty></div>
      <div v-else-if="isImage" class="preview-image-wrap">
        <img :src="imageSrc" :alt="name" class="preview-image" :class="{ fit: imageZoom === 'fit' }" :style="imageZoom !== 'fit' ? { width: imageZoom } : undefined" />
      </div>
      <div v-else-if="canRead && isSvg && svgPreview" class="preview-image-wrap">
        <img :src="svgDataUrl" :alt="name" class="preview-image fit" />
      </div>
      <div v-show="canRead && !(isSvg && svgPreview)" ref="host" class="preview-editor" />
    </div>
    <div v-if="transfer" class="preview-xfer">
      <div class="preview-xfer-head">
        <span>{{ transfer.what }}</span>
        <el-button link size="small" :disabled="transfer.canceling" @click="transfer.kill()">{{ transfer.canceling ? '正在取消…' : '取消下载' }}</el-button>
      </div>
      <div class="muted small" role="status">{{ fileEffect('download', transfer.canceling ? 'canceling' : 'running', transfer.singleFile) }}</div>
      <el-progress :percentage="transferPercent" :stroke-width="6" />
      <div class="muted small mono">{{ transfer.file }} {{ transfer.total ? `${bytes(transfer.done)} / ${bytes(transfer.total)}` : '' }}{{ transfer.speed && transfer.speed > 0 && !transfer.canceling ? ` · ${bytes(transfer.speed)}/s` : '' }}{{ transfer.eta && !transfer.canceling ? ` · ${transfer.eta}` : '' }}</div>
    </div>
    <template #footer>
      <div class="preview-footer"><span class="muted"><span :class="{ 'preview-dirty': dirty && !auditing }">{{ saving ? (auditing ? '文件已写入，正在记录审计…' : '正在保存…') : dirty ? '未保存' : saved ? '已保存' : editing ? '编辑中' : isImage ? '图片预览' : '只读' }}</span><span v-if="data"> · {{ bytes(data.size) }}<span v-if="data.encoding"> · {{ data.encoding }}</span><span v-if="data.imageMime"> · {{ data.imageMime }}</span><span v-if="data.truncated"> · {{ data.tail ? '末尾预览' : '开头预览' }}</span><span v-if="saved && data.identity"> · {{ data.identity }}</span><span v-if="canRead && !draft"> · 空文件</span></span></span><el-button :disabled="saving" @click="close">关闭</el-button></div>
    </template>
  </el-dialog>
  <el-dialog v-model="comparing" title="对比改动" width="min(1180px, 94vw)" append-to-body top="5vh">
    <div class="compare-head">
      <div class="compare-stats">
        <span class="diff-stat-add">+{{ diffStats.added }} 行</span>
        <span class="diff-stat-del">-{{ diffStats.removed }} 行</span>
      </div>
      <el-radio-group v-model="compareMode" size="small">
        <el-radio-button value="diff">差异高亮</el-radio-button>
        <el-radio-button value="side">左右全文</el-radio-button>
      </el-radio-group>
    </div>
    <div v-if="compareMode === 'diff'" class="diff-box">
      <el-empty v-if="!hunks.length" description="没有内容变动" :image-size="50" />
      <div v-for="(h, hi) in hunks" :key="hi" class="diff-hunk">
        <div v-if="hi > 0" class="diff-sep">···</div>
        <div v-for="(l, li) in h.lines" :key="li" class="diff-line" :class="l.t === '+' ? 'add' : l.t === '-' ? 'del' : 'ctx'">
          <span class="diff-no">{{ l.no }}</span>
          <span class="diff-mark">{{ l.t }}</span>
          <span class="diff-text">{{ l.text }}</span>
        </div>
      </div>
    </div>
    <div v-else class="compare"><section><strong>服务器原内容</strong><pre>{{ normalize(data?.content ?? '') }}</pre></section><section><strong>当前编辑内容</strong><pre>{{ draft }}</pre></section></div>
  </el-dialog>
</template>

<style scoped>
.preview-path-row { display: flex; align-items: flex-start; gap: 8px; }
.preview-path { flex: 1; min-width: 0; overflow-wrap: anywhere; max-height: 56px; overflow-y: auto; color: var(--el-text-color-secondary); }
.preview-toolbar { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; margin: 12px 0; }
.preview-toolbar .el-button + .el-button { margin-left: 0; }
.preview-toolbar .el-checkbox { height: 24px; margin: 0 8px; }
.preview-spacer { flex: 1; }
.preview-notice { margin-bottom: 10px; }
.preview-body { height: min(62vh, 680px); min-height: 220px; border: 1px solid var(--el-border-color); border-radius: 6px; overflow: hidden; }
.preview-editor { height: 100%; }
.preview-image-wrap {
  height: 100%;
  overflow: auto;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
  box-sizing: border-box;
  background-image: linear-gradient(45deg, var(--el-fill-color-light) 25%, transparent 25%),
    linear-gradient(-45deg, var(--el-fill-color-light) 25%, transparent 25%),
    linear-gradient(45deg, transparent 75%, var(--el-fill-color-light) 75%),
    linear-gradient(-45deg, transparent 75%, var(--el-fill-color-light) 75%);
  background-size: 16px 16px;
  background-position: 0 0, 0 8px, 8px -8px, -8px 0;
}
.preview-image { display: block; border-radius: 4px; box-shadow: 0 2px 12px rgba(0, 0, 0, 0.14); }
.preview-image.fit { max-width: 100%; max-height: 100%; object-fit: contain; }
.preview-message { height: 100%; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 16px; box-sizing: border-box; padding: 24px; overflow-y: auto; }
.preview-message p { max-width: 540px; line-height: 1.7; }
.preview-message :deep(.el-alert__title) { overflow-wrap: anywhere; }
.preview-xfer { margin-top: 10px; padding: 8px 10px; border: 1px solid var(--el-border-color-lighter); border-radius: 6px; background: var(--el-fill-color-lighter); }
.preview-xfer-head { display: flex; align-items: center; justify-content: space-between; gap: 8px; font-size: 13px; margin-bottom: 4px; }
.preview-footer { display: flex; align-items: center; justify-content: center; flex-wrap: wrap; gap: 12px; font-size: 12px; }
.preview-footer > span { flex-basis: 100%; text-align: center; }
.preview-dirty { color: var(--el-color-warning); }
.compare-head { display: flex; align-items: center; justify-content: space-between; margin-bottom: 10px; }
.compare-stats { display: flex; gap: 12px; font-family: Consolas, monospace; font-size: 13px; font-weight: 600; }
.diff-stat-add { color: var(--el-color-success); }
.diff-stat-del { color: var(--el-color-danger); }
.diff-box { max-height: 66vh; overflow: auto; border: 1px solid var(--el-border-color); border-radius: 6px; background: var(--el-bg-color); font: 12.5px/1.6 'SF Mono', Menlo, Consolas, monospace; }
.diff-sep { padding: 2px 12px; background: var(--el-fill-color-light); color: var(--el-text-color-secondary); text-align: center; }
.diff-line { display: flex; white-space: pre-wrap; word-break: break-all; padding: 0 8px; }
.diff-line.add { background: color-mix(in srgb, var(--el-color-success) 16%, transparent); }
.diff-line.del { background: color-mix(in srgb, var(--el-color-danger) 16%, transparent); }
.diff-no { width: 44px; flex-shrink: 0; text-align: right; padding-right: 10px; color: var(--el-text-color-secondary); user-select: none; }
.diff-mark { width: 16px; flex-shrink: 0; font-weight: 700; user-select: none; }
.diff-line.add .diff-mark { color: var(--el-color-success); }
.diff-line.del .diff-mark { color: var(--el-color-danger); }
.diff-text { flex: 1; min-width: 0; }
.compare { display: grid; grid-template-columns: 1fr 1fr; gap: 16px; }
.compare section { min-width: 0; }
.compare pre { max-height: 65vh; overflow: auto; padding: 12px; background: var(--el-fill-color-light); font: 12px/1.6 Consolas, monospace; }
</style>
