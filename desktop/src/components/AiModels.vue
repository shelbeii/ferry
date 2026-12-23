<script setup lang="ts">
// 设置 → AI 的模型列表：可以配置多个模型（各自的服务商、地址、模型名、API Key、思考档位），选一个作为默认。
// API Key 存在系统凭据库，按模型 ID 区分；与设置一起提交，成功后才清理草稿。
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Close, Plus } from '@element-plus/icons-vue'
import { call, type AiEffort, type AiModel, type AppSettings } from '../ferry'
import { MAX_LEVELS, THINKING_STYLES, defaultEffort, defaultLevels, effortLabel, modelEffort, plainHttpOutside, supportsImages, thinkingStyle, validEffortValue } from '../ai'
import GlassButton from './glass/GlassButton.vue'
import { aiSecretChanges } from '../settingsSecrets'

const props = defineProps<{ ai: AppSettings['ai'] }>()

const keyStored = ref<Record<string, boolean>>({})
const pendingKeys = reactive<Record<string, string>>({}) // 保存时写入
const pendingDeletes = reactive(new Set<string>()) // 保存时删除

async function loadKeys() {
  try {
    keyStored.value = (await call<{ models: Record<string, boolean> }>(['ai-key', 'status'])).models ?? {}
  } catch {
    keyStored.value = {}
  }
}
onMounted(loadKeys)

const hasKey = (id: string) => !!pendingKeys[id] || (!!keyStored.value[id] && !pendingDeletes.has(id))

const providerLabel = (p: string) => (p === 'openai' ? 'OpenAI 兼容' : 'Anthropic')

// ---------------------------------------------------------------- 编辑

const editing = ref(false)
const editIndex = ref(-1) // -1 = 新加
const blank = (): AiModel => ({
  id: '',
  name: '',
  provider: 'openai',
  baseUrl: '',
  model: '',
  effort: '',
  levels: undefined,
  thinking: '',
  images: '',
  priceIn: 0,
  priceCache: 0,
  priceOut: 0,
  currency: '¥',
})
const draft = reactive<AiModel>(blank())
const draftKey = ref('')
const draftKeyDeleted = ref(false)
const draftHasKey = computed(() => !!draft.id && !draftKeyDeleted.value && hasKey(draft.id))
const testing = ref(false)
const testResult = ref<{ ok: boolean; msg: string }>()

// 思考档位：没自己改过时跟着服务商、思考参数用默认档位（保存成空，以后默认档位更新了也跟着变）；改过就存自己的
const levelRows = ref<AiEffort[]>([])
const levelsCustom = ref(false)
const draftStyle = computed(() => thinkingStyle(draft))
watch(draftStyle, () => {
  if (!levelsCustom.value) levelRows.value = defaultLevels(draft)
})
function customize() {
  levelsCustom.value = true
}
function addLevel() {
  levelRows.value.push({ label: '', value: '' })
  customize()
}
function removeLevel(i: number) {
  levelRows.value.splice(i, 1)
  customize()
}
function resetLevels() {
  levelsCustom.value = false
  levelRows.value = defaultLevels(draft)
}
const levelError = (l: AiEffort) => !!l.value.trim() && !validEffortValue(l.value.trim())
const draftEfforts = computed(() =>
  levelRows.value.filter((l) => validEffortValue(l.value.trim())).map((l) => ({ value: l.value.trim(), label: l.label.trim() || l.value.trim() })),
)
const LEVEL_HINTS: Record<string, string> = {
  anthropic: '值放在 effort 参数里：low、medium、high、xhigh、max；off = 关闭思考',
  effort: '值原样放在 reasoning_effort 里（常见 low、medium、high，有的模型还有 minimal、xhigh）；off = 传 none 关闭思考',
  deepseek: '值放在 reasoning_effort 里（DeepSeek 支持 low、high、max）；off = 关闭思考',
  qwen: 'off = 关闭思考；填数字 = 思考长度上限（thinking_budget），low、medium 分别是 2048、8192，其他的不限长度',
  none: '「思考参数」选了不传，这里的档位不会传给接口',
}
const autoStyle = computed(() => thinkingStyle({ ...draft, thinking: '' }))
const autoImages = computed(() => supportsImages({ ...draft, images: '' }))
// 下拉框里「自动识别」是 'auto'，存的是空字符串
const draftImages = computed({
  get: () => draft.images || 'auto',
  set: (v: string) => (draft.images = v === 'auto' ? '' : v),
})
// 下拉框里「自动识别」是 'auto'，存的是空字符串（空值会被当成没选，显示成「请选择」）
const draftThinking = computed({
  get: () => draft.thinking || 'auto',
  set: (v: string) => (draft.thinking = v === 'auto' ? '' : v),
})
// 默认档位总是一个具体的档位：选的那一档没有了（或还没选过）时显示 defaultEffort 挑的，保存时存下来
const draftEffort = computed({
  get: () => (draftEfforts.value.some((o) => o.value === draft.effort) ? draft.effort : defaultEffort(draftEfforts.value)),
  set: (v: string) => (draft.effort = v),
})

function newID(base: string): string {
  let s = base
    .toLowerCase()
    .replace(/[^a-z0-9-]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 24)
  if (!/^[a-z0-9]/.test(s)) s = 'm' + Date.now().toString(36).slice(-4)
  const taken = new Set(props.ai.models.map((m) => m.id))
  let id = s
  for (let i = 2; taken.has(id); i++) id = `${s}-${i}`
  return id
}

function openEdit(i: number) {
  editIndex.value = i
  Object.assign(draft, blank(), i >= 0 ? props.ai.models[i] : {})
  const own = i >= 0 ? props.ai.models[i].levels : undefined
  levelsCustom.value = !!own?.length
  levelRows.value = own?.length ? own.map((l) => ({ ...l })) : defaultLevels(draft)
  draftKey.value = ''
  draftKeyDeleted.value = false
  testResult.value = undefined
  editing.value = true
}

function saveEdit() {
  draft.name = draft.name.trim()
  draft.model = draft.model.trim()
  draft.baseUrl = draft.baseUrl.trim()
  if (draft.provider === 'openai' && (!draft.baseUrl || !draft.model)) {
    ElMessage.warning('OpenAI 兼容接口要填接口地址和模型')
    return
  }
  const rows = levelRows.value.map((l) => ({ label: l.label.trim(), value: l.value.trim() })).filter((l) => l.value || l.label)
  if (rows.some((l) => !validEffortValue(l.value))) {
    ElMessage.warning('思考档位的值只能是字母、数字和 . _ -，不能是 none')
    return
  }
  const values = rows.map((l) => l.value)
  if (new Set(values).size !== values.length) {
    ElMessage.warning('思考档位的值重复了')
    return
  }
  draft.levels = levelsCustom.value ? rows.map((l) => ({ label: l.label || l.value, value: l.value })) : undefined
  draft.effort = draftEffort.value // 没选过或选的那一档删了：存挑出来的那一档
  if (draft.provider !== 'openai') draft.thinking = ''
  if (editIndex.value < 0) {
    draft.id = newID(draft.model || draft.name || 'model')
    props.ai.models.push({ ...draft, name: draft.name || draft.model || draft.id })
    if (!props.ai.default) props.ai.default = draft.id
  } else {
    props.ai.models[editIndex.value] = { ...draft, name: draft.name || draft.model || draft.id }
  }
  if (draftKey.value.trim()) {
    pendingKeys[draft.id] = draftKey.value.trim()
    pendingDeletes.delete(draft.id)
  } else if (draftKeyDeleted.value && draft.id) {
    delete pendingKeys[draft.id]
    pendingDeletes.add(draft.id)
  }
  draftKeyDeleted.value = false
  editing.value = false
}

async function remove(i: number) {
  const m = props.ai.models[i]
  try {
    await ElMessageBox.confirm(`删除模型「${m.name}」？它的 API Key 也会从凭据库删除（点设置的「保存」后生效）。`, '删除模型', { type: 'warning' })
  } catch {
    return
  }
  props.ai.models.splice(i, 1)
  delete pendingKeys[m.id]
  pendingDeletes.add(m.id)
  if (props.ai.default === m.id) props.ai.default = props.ai.models[0]?.id ?? ''
}

function deleteDraftKey() {
  draftKeyDeleted.value = true
  draftKey.value = ''
}

// 用编辑框里（还没保存）的值测试
async function test() {
  const sequence = ++testSequence
  testing.value = true
  testResult.value = undefined
  const env: Record<string, string> = {
    FERRY_AI_PROVIDER: draft.provider,
    FERRY_AI_BASE_URL: draft.baseUrl.trim(),
    FERRY_AI_MODEL: draft.model.trim(),
    FERRY_AI_EFFORT: draftEffort.value,
    FERRY_AI_THINKING: draft.thinking,
  }
  const key = draftKey.value.trim() || (!draftKeyDeleted.value && draft.id ? pendingKeys[draft.id] : '')
  if (key) env.FERRY_AI_KEY = key
  else if (!draftKeyDeleted.value && draft.id && !pendingDeletes.has(draft.id)) env.FERRY_AI_MODEL_ID = draft.id
  try {
    const r = await call<{ reply: string; model: string; seconds: number }>(['ai-test'], env)
    if (sequence !== testSequence) return
    testResult.value = { ok: true, msg: `${r.model} 回复「${r.reply}」，用时 ${r.seconds.toFixed(1)} 秒` }
  } catch (e) {
    if (sequence === testSequence) testResult.value = { ok: false, msg: (e as Error).message }
  } finally {
    if (sequence === testSequence) testing.value = false
  }
}
let testSequence = 0
watch(() => [editing.value, JSON.stringify(draft), draftKey.value, draftKeyDeleted.value], () => { testSequence++; testing.value = false; testResult.value = undefined }, { flush: 'sync' })

function getSecretChanges() { return aiSecretChanges(pendingKeys, pendingDeletes) }
function acceptSecretChanges() {
  for (const id of pendingDeletes) {
    if (!pendingKeys[id]) keyStored.value[id] = false
  }
  for (const id of Object.keys(pendingKeys)) keyStored.value[id] = true
  pendingDeletes.clear()
  for (const k of Object.keys(pendingKeys)) delete pendingKeys[k]
}
defineExpose({ getSecretChanges, acceptSecretChanges })
</script>

<template>
  <div class="models">
    <div v-if="!ai.models.length" class="muted small empty">还没有模型。添加一个，项目和连接里的「AI 助手」就能用了。</div>
    <div v-for="(m, i) in ai.models" :key="m.id" class="model" :class="{ def: ai.default === m.id }">
      <el-radio :model-value="ai.default" :value="m.id" @change="ai.default = m.id">
        <span class="name">{{ m.name }}</span>
      </el-radio>
      <span class="muted small meta">{{ providerLabel(m.provider) }} · <span class="mono">{{ m.model || 'claude-opus-5-5' }}</span></span>
      <el-tag v-if="modelEffort(m)" size="small" effect="plain" disable-transitions>思考：{{ effortLabel(m, modelEffort(m)) }}</el-tag>
      <el-tag v-if="supportsImages(m)" size="small" effect="plain" disable-transitions>能看图片</el-tag>
      <el-tag v-if="m.priceIn || m.priceOut" size="small" effect="plain" type="info" disable-transitions>
        {{ m.currency }}{{ m.priceIn }} / {{ m.currency }}{{ m.priceOut }}
      </el-tag>
      <el-tag v-if="!hasKey(m.id)" size="small" type="warning" effect="plain" disable-transitions>没有 API Key</el-tag>
      <span class="spacer" />
      <el-button text size="small" @click="openEdit(i)">编辑</el-button>
      <el-button text size="small" type="danger" @click="remove(i)">删除</el-button>
    </div>
    <div class="add">
      <GlassButton size="small" :icon="Plus" @click="openEdit(-1)">添加模型</GlassButton>
      <span v-if="ai.models.length > 1" class="muted small">选中的是默认模型；对话时可以换。</span>
    </div>

    <el-dialog v-model="editing" :title="editIndex < 0 ? '添加模型' : '编辑模型'" width="560px" append-to-body>
      <el-form label-width="100px">
        <el-form-item label="名称">
          <el-input v-model="draft.name" placeholder="对话时显示，如 DeepSeek、Claude" />
        </el-form-item>
        <el-form-item label="服务商">
          <el-radio-group v-model="draft.provider">
            <el-radio value="anthropic">Anthropic（Claude）</el-radio>
            <el-radio value="openai">OpenAI 兼容接口</el-radio>
          </el-radio-group>
          <div v-if="draft.provider === 'openai'" class="muted small">DeepSeek、通义千问、Kimi，或内网用 vLLM、Ollama 部署的模型（模型要支持工具调用）</div>
        </el-form-item>
        <el-form-item label="接口地址">
          <el-input v-model="draft.baseUrl" class="mono" :placeholder="draft.provider === 'openai' ? '如 https://api.deepseek.com/v1' : '不填 = 官方地址'" />
          <div v-if="plainHttpOutside(draft.baseUrl)" class="warn-line small">
            这是 http（不加密）的外部地址：API Key 和对话内容会明文传输，能用 https 就用 https
          </div>
        </el-form-item>
        <el-form-item label="模型">
          <el-input v-model="draft.model" class="mono" :placeholder="draft.provider === 'openai' ? '如 deepseek-chat、qwen-plus' : '不填 = claude-opus-5-5'" />
        </el-form-item>
        <el-form-item label="API Key">
          <div class="row">
            <el-input
              v-model="draftKey"
              type="password"
              show-password
              class="mono"
              :placeholder="draftHasKey ? '已保存（填写则替换）' : '保存在系统凭据库'"
            />
            <GlassButton v-if="draftHasKey" @click="deleteDraftKey">删除</GlassButton>
          </div>
        </el-form-item>
        <el-form-item v-if="draft.provider === 'openai'" label="思考参数">
          <el-select v-model="draftThinking" style="width: 300px">
            <el-option v-for="o in THINKING_STYLES" :key="o.value" :value="o.value || 'auto'" :label="o.value ? o.label : `${o.label}（${THINKING_STYLES.find((x) => x.value === autoStyle)?.label}）`" />
          </el-select>
          <div class="muted small">各家开关思考的参数不一样；不确定就用「自动识别」，报错时改成「不传思考参数」</div>
        </el-form-item>
        <el-form-item label="思考档位">
          <div class="levels">
            <div v-for="(l, i) in levelRows" :key="i" class="level">
              <el-input v-model="l.label" size="small" placeholder="显示名，如 高" maxlength="12" style="width: 120px" @input="customize" />
              <span class="muted">→</span>
              <el-input v-model="l.value" size="small" class="mono" placeholder="传给接口的值，如 high" :class="{ 'is-bad': levelError(l) }" style="width: 180px" @input="customize" />
              <el-button text size="small" :icon="Close" title="删除这一档" @click="removeLevel(i)" />
            </div>
            <div class="level-ops">
              <GlassButton size="small" :icon="Plus" :disabled="levelRows.length >= MAX_LEVELS" @click="addLevel">添加档位</GlassButton>
              <el-button v-if="levelsCustom" text size="small" type="primary" @click="resetLevels">恢复默认档位</el-button>
              <span v-else class="muted small">现在是默认档位，可以直接改</span>
            </div>
            <div class="muted small">{{ LEVEL_HINTS[draftStyle] }}</div>
          </div>
        </el-form-item>
        <el-form-item v-if="draftEfforts.length" label="默认档位">
          <el-select v-model="draftEffort" style="width: 160px">
            <el-option v-for="o in draftEfforts" :key="o.value" :label="o.label" :value="o.value" />
          </el-select>
          <span class="muted small ml">对话时默认用这一档，可以另选</span>
        </el-form-item>
        <el-form-item label="图片">
          <el-select v-model="draftImages" style="width: 200px">
            <el-option value="auto" :label="`自动识别（${autoImages ? '能看' : '不能看'}）`" />
            <el-option value="on" label="能看图片" />
            <el-option value="off" label="不能看图片" />
          </el-select>
          <div class="muted small">能看图片的模型，对话时可以贴截图、附图片；按模型名识别不准时在这里改</div>
        </el-form-item>
        <el-form-item label="单价">
          <div class="prices">
            <span class="muted small">输入</span>
            <el-input-number v-model="draft.priceIn" :min="0" :precision="2" :step="0.5" :controls="false" size="small" />
            <span class="muted small">命中缓存</span>
            <el-input-number v-model="draft.priceCache" :min="0" :precision="2" :step="0.1" :controls="false" size="small" />
            <span class="muted small">输出</span>
            <el-input-number v-model="draft.priceOut" :min="0" :precision="2" :step="0.5" :controls="false" size="small" />
            <el-select v-model="draft.currency" size="small" style="width: 64px">
              <el-option value="¥" label="¥" />
              <el-option value="$" label="$" />
            </el-select>
          </div>
          <div class="muted small">每百万 tokens 的价格，可以不填；填了对话时显示大约花了多少钱</div>
        </el-form-item>
        <el-form-item>
          <GlassButton :loading="testing" @click="test">测试</GlassButton>
          <span v-if="testResult" class="small ml" :class="testResult.ok ? 'ok' : 'bad'">{{ testResult.msg }}</span>
        </el-form-item>
      </el-form>
      <template #footer>
        <GlassButton @click="editing = false">取消</GlassButton>
        <GlassButton tone="primary" @click="saveEdit">确定</GlassButton>
      </template>
    </el-dialog>
  </div>
</template>

<style scoped>
.models {
  margin: 4px 0 8px;
}
.empty {
  padding: 6px 0;
}
.model {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 4px 8px;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 6px;
  margin-bottom: 6px;
}
.model.def {
  border-color: var(--el-color-primary-light-5);
}
.model .el-radio {
  margin-right: 0;
}
.name {
  font-weight: 600;
}
.meta {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.spacer {
  flex: 1;
}
.add {
  display: flex;
  align-items: center;
  gap: 10px;
}
.small {
  font-size: 12px;
}
.ml {
  margin-left: 8px;
}
.row {
  display: flex;
  gap: 8px;
  width: 100%;
}
.warn-line {
  color: var(--el-color-warning);
  line-height: 1.6;
  margin-top: 4px;
}
.prices {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}
.prices .el-input-number {
  width: 76px;
}
.levels {
  display: flex;
  flex-direction: column;
  gap: 6px;
  width: 100%;
}
.level {
  display: flex;
  align-items: center;
  gap: 6px;
}
.level-ops {
  display: flex;
  align-items: center;
  gap: 8px;
}
.levels .muted.small {
  line-height: 1.6;
}
.is-bad :deep(.el-input__wrapper) {
  box-shadow: 0 0 0 1px var(--el-color-danger) inset;
}
.ok {
  color: var(--el-color-success);
}
.bad {
  color: var(--el-color-danger);
}
</style>
