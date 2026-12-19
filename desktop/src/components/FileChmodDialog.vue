<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { filePermissions } from '../filePermissions'

const props = defineProps<{
  paths: string[]
  initialMode?: string
  dir?: boolean
  saving?: boolean
}>()
const emit = defineEmits<{ confirm: [octal: string]; close: [] }>()

function parseInitial(mode?: string): number {
  if (!mode) return props.dir ? 0o755 : 0o644
  const info = filePermissions({ mode, dir: !!props.dir })
  if (info.octal && /^[0-7]{3,4}$/.test(info.octal)) {
    return parseInt(info.octal, 8)
  }
  return props.dir ? 0o755 : 0o644
}

const bits = ref(parseInitial(props.initialMode))
const octalInput = ref('')
const visible = ref(true)

function formatOctal(val: number): string {
  return val > 0o777 ? val.toString(8).padStart(4, '0') : val.toString(8).padStart(3, '0')
}

watch(() => [props.paths, props.initialMode, props.dir], () => {
  bits.value = parseInitial(props.initialMode)
  octalInput.value = formatOctal(bits.value)
}, { immediate: true })

const validOctal = computed(() => /^[0-7]{3,4}$/.test(octalInput.value.trim()))

function onOctalInput(value: string) {
  octalInput.value = value
  const s = value.trim()
  if (/^[0-7]{3,4}$/.test(s)) {
    bits.value = parseInt(s, 8)
  }
}

function hasBit(mask: number): boolean {
  return (bits.value & mask) !== 0
}

function toggleBit(mask: number) {
  bits.value ^= mask
  octalInput.value = formatOctal(bits.value)
}

const previewMode = computed(() => {
  const v = bits.value
  let prefix = props.dir ? 'd' : '-'
  if (v & 0o4000) prefix += 'u'
  if (v & 0o2000) prefix += 'g'
  if (v & 0o1000) prefix += 't'
  const triplet = (shift: number) =>
    ((v >> shift) & 4 ? 'r' : '-') +
    ((v >> shift) & 2 ? 'w' : '-') +
    ((v >> shift) & 1 ? 'x' : '-')
  return prefix + triplet(6) + triplet(3) + triplet(0)
})

const previewInfo = computed(() => filePermissions({ mode: previewMode.value, dir: !!props.dir }))
const targetLabel = computed(() => (props.paths.length === 1 ? props.paths[0] : `${props.paths.length} 个项目`))
const execLabel = computed(() => (props.dir ? '进入 (x)' : '执行 (x)'))

function submit() {
  if (!visible.value || !validOctal.value || props.saving) return
  visible.value = false
  emit('confirm', octalInput.value.trim())
}
</script>

<template>
  <el-dialog v-model="visible" title="修改权限（chmod）" width="min(520px, 94vw)" append-to-body :close-on-click-modal="false" @closed="emit('close')">
    <div class="chmod-target mono" :title="paths.join('\n')">{{ targetLabel }}</div>
    <div class="chmod-grid">
      <div class="chmod-head">
        <span>角色</span>
        <span>读取 (r)</span>
        <span>写入 (w)</span>
        <span>{{ execLabel }}</span>
      </div>
      <div class="chmod-row">
        <span>所有者</span>
        <el-checkbox :model-value="hasBit(0o400)" @change="toggleBit(0o400)" />
        <el-checkbox :model-value="hasBit(0o200)" @change="toggleBit(0o200)" />
        <el-checkbox :model-value="hasBit(0o100)" @change="toggleBit(0o100)" />
      </div>
      <div class="chmod-row">
        <span>同组用户</span>
        <el-checkbox :model-value="hasBit(0o040)" @change="toggleBit(0o040)" />
        <el-checkbox :model-value="hasBit(0o020)" @change="toggleBit(0o020)" />
        <el-checkbox :model-value="hasBit(0o010)" @change="toggleBit(0o010)" />
      </div>
      <div class="chmod-row">
        <span>其他人</span>
        <el-checkbox :model-value="hasBit(0o004)" @change="toggleBit(0o004)" />
        <el-checkbox :model-value="hasBit(0o002)" @change="toggleBit(0o002)" />
        <el-checkbox :model-value="hasBit(0o001)" @change="toggleBit(0o001)" />
      </div>
    </div>
    <div class="chmod-special">
      <span class="muted">特殊位</span>
      <el-checkbox :model-value="hasBit(0o4000)" @change="toggleBit(0o4000)">setuid (4)</el-checkbox>
      <el-checkbox :model-value="hasBit(0o2000)" @change="toggleBit(0o2000)">setgid (2)</el-checkbox>
      <el-checkbox :model-value="hasBit(0o1000)" @change="toggleBit(0o1000)">sticky (1)</el-checkbox>
    </div>
    <div class="chmod-octal">
      <span>八进制权限</span>
      <el-input :model-value="octalInput" size="small" class="chmod-input mono" maxlength="4" placeholder="如 644 或 755" @update:model-value="onOctalInput" @keyup.enter="submit" />
      <el-button size="small" text @click="onOctalInput('644')">644</el-button>
      <el-button size="small" text @click="onOctalInput('660')">660</el-button>
      <el-button size="small" text @click="onOctalInput('755')">755</el-button>
    </div>
    <div v-if="validOctal" class="chmod-preview">
      <span class="mono">{{ previewMode }}</span>
      <span class="muted">{{ previewInfo.compact }}</span>
    </div>
    <el-alert v-else type="warning" :closable="false" title="请输入 3~4 位八进制数字（0-7），例如 644、755" />
    <template #footer>
      <el-button :disabled="saving" @click="visible = false">取消</el-button>
      <el-button type="primary" :loading="saving" :disabled="!validOctal || saving" @click="submit">应用权限</el-button>
    </template>
  </el-dialog>
</template>

<style scoped>
.chmod-target { margin-bottom: 12px; color: var(--el-text-color-secondary); font-size: 13px; overflow-wrap: anywhere; }
.chmod-grid { border: 1px solid var(--el-border-color-lighter); border-radius: 6px; overflow: hidden; margin-bottom: 12px; }
.chmod-head, .chmod-row { display: grid; grid-template-columns: 110px repeat(3, 1fr); align-items: center; padding: 8px 12px; text-align: center; font-size: 13px; }
.chmod-head { background: var(--el-fill-color-light); color: var(--el-text-color-secondary); font-weight: 500; }
.chmod-head > :first-child, .chmod-row > :first-child { text-align: left; }
.chmod-row { border-top: 1px solid var(--el-border-color-lighter); }
.chmod-special { display: flex; align-items: center; flex-wrap: wrap; gap: 12px; margin-bottom: 12px; font-size: 13px; }
.chmod-octal { display: flex; align-items: center; gap: 8px; margin-bottom: 12px; font-size: 13px; }
.chmod-input { width: 110px; }
.chmod-preview { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 8px 10px; border-radius: 6px; background: var(--el-fill-color-lighter); font-size: 13px; }
</style>
