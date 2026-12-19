<script setup lang="ts">
// 玻璃材质本身。分四层：光学层（对背后的真实内容做磨砂 + 折射 + 提饱和）、染色层、
// 边缘高光层、内容。内容是普通 DOM，不经过任何滤镜，文字始终清晰。
// 设置里关掉「液态玻璃效果」时（glass.enabled 为 false）变成普通的实心底，不做任何计算和监听。
import { computed, inject, onActivated, onBeforeUnmount, onDeactivated, onMounted, ref, watch } from 'vue'
import { cancelIdle, scheduleIdle, type IdleHandle } from '../../idle'
import { acquireLensFilter, cachedLensImage, glass, invalidateLightRect, lensImage, notifyLayoutChanged, setVar, svgBackdropSupported, themeVersion, trackLight, trackTone, viewport, type LensImage } from '../../glass/runtime'
import { glassMotionKey } from '../../glass/context'
import type { LensSpec } from '../../glass/optics'

const props = withDefaults(defineProps<{
  as?: string
  /** regular：面板、导航，带磨砂；clear：按钮、液滴，几乎透明 */
  variant?: 'regular' | 'clear'
  radius?: number | 'pill'
  /** 边缘弧面宽度，默认按短边算 */
  bezel?: number
  magnify?: number
  /** 根据背后内容的明暗换深浅；液滴这类附在别的玻璃上的不需要 */
  adaptive?: boolean
  /** 边缘色散：要多算两遍折射。不填时只有 clear（按钮这类小块）有；regular 的大面板（工具栏条、标签栏）没有，
   *  列表在它们下面滚动时每帧都要重算，色散让滚动的开销多一半，而磨砂后彩边也看不太出来。液滴上关掉：文字边上出彩边会显得糊 */
  dispersion?: boolean
  /** 边缘高光跟着指针转；被别的东西盖住的（开关的滑块静止时盖着白色的面）不需要 */
  lit?: boolean
}>(), { as: 'div', variant: 'regular', radius: 20, magnify: 0, adaptive: true, dispersion: undefined, lit: true })

const root = ref<HTMLElement>()
const beam = ref<HTMLElement>()
const size = ref({ width: 0, height: 0 })
const image = ref<LensImage | null>(null)
const sharedFilterId = ref('')
let releaseSharedFilter: (() => void) | undefined
const moving = inject(glassMotionKey, ref(false))
const paused = computed(() => moving.value || viewport.resizing)

const radius = computed(() => {
  const { width, height } = size.value
  return props.radius === 'pill' ? Math.min(width, height) / 2 : Math.min(props.radius, width / 2, height / 2)
})
// 动画期间只暂停新贴图的计算，已有滤镜始终保留，避免每次打开都从磨砂切回折射。
const scale = computed(() => (glass.enabled ? image.value?.scale ?? 0 : 0) * glass.refraction)
const dispersed = computed(() => glass.dispersion && (props.dispersion ?? props.variant === 'clear'))
// 不通过 Vue :style 绑定自定义属性：Vue patchStyle 对 --* 不做旧值去重，缩放期间每次 size 变化都会重写全部变量，
// 触发 WebView2 131 在 StyleCascade::Apply 中的崩溃风险；改为仅在字符串值真正变化时经 setVar 写入。
const radiusCss = computed(() => (props.radius === 'pill' && !size.value.height ? '999px' : `${radius.value}px`))
const frostCss = computed(() => String(glass.frost))
const lensCss = computed(() => (sharedFilterId.value && scale.value > 0 ? `url(#${sharedFilterId.value})` : ''))

function syncSharedFilter() {
  releaseSharedFilter?.()
  releaseSharedFilter = undefined
  if (!active || !glass.enabled || !image.value || scale.value <= 0) {
    sharedFilterId.value = ''
    return
  }
  const spec = lensSpec()
  const handle = spec && acquireLensFilter(spec, image.value, scale.value, dispersed.value)
  if (!handle) {
    sharedFilterId.value = ''
    return
  }
  sharedFilterId.value = handle.id
  releaseSharedFilter = handle.release
}
function syncStyle() {
  const element = root.value
  if (!element) return
  setVar(element, '--cg-r', radiusCss.value)
  setVar(element, '--cg-frost-k', frostCss.value)
  if (lensCss.value) setVar(element, '--cg-lens', lensCss.value)
  else if (element.style.getPropertyValue('--cg-lens')) element.style.removeProperty('--cg-lens')
}

function lensSpec(): LensSpec | null {
  const { width, height } = size.value
  if (!glass.enabled || !svgBackdropSupported || width < 2 || height < 2) return null
  const bezel = props.bezel ?? Math.max(6, Math.min(26, Math.min(width, height) * .32))
  return { width, height, radius: radius.value, bezel, edge: bezel * .85, magnify: props.magnify }
}
function refresh() {
  const spec = lensSpec()
  image.value = spec && lensImage(spec)
}
// 生成位移图要逐像素计算，不放在抽屉滑出、拖动窗口的那几帧里：生成过的直接用；没生成过的等浏览器空下来
// （最多等 0.3 秒）再算，这期间先只有磨砂、或拉伸着用旧图。尺寸还在变时等它停下来
let pending: number | undefined
let idle: IdleHandle | undefined
function cancelRefresh() {
  clearTimeout(pending)
  cancelIdle(idle)
  pending = idle = undefined
}
function queueRefresh() {
  cancelRefresh()
  const spec = lensSpec()
  const hit = spec && cachedLensImage(spec)
  if (!spec || hit) { image.value = hit ?? null; return }
  if (paused.value) return
  pending = window.setTimeout(() => {
    pending = undefined
    idle = scheduleIdle(() => { idle = undefined; refresh() }, 300)
  }, image.value ? 150 : 0)
}

let observer: ResizeObserver | undefined
let untrack: (() => void) | undefined
let active = true
let seenTheme = themeVersion.value
function start() {
  const element = root.value
  if (!active || !element || untrack || !glass.enabled) return
  const unlight = props.lit ? trackLight(element) : () => {}
  const untone = props.adaptive ? trackTone(element) : () => {}
  untrack = () => { unlight(); untone() }
}
function stop() {
  untrack?.()
  untrack = undefined
}
onMounted(() => {
  const element = root.value!
  syncStyle()
  observer = new ResizeObserver((entries) => {
    // 优先读取精确 borderBoxSize 并向上取整，消除 Windows 125%/150%/175% 分数倍 DPI 下 feImage 差 1px 产生的接缝；
    // 同时保持布局尺寸语义（按压、液滴放大用的是 transform，不触发重算）
    const box = entries[0]?.borderBoxSize?.[0]
    const width = Math.ceil(box?.inlineSize || element.offsetWidth)
    const height = Math.ceil(box?.blockSize || element.offsetHeight)
    // 抽屉用 display:none 隐藏时保留最后一次有效尺寸，滤镜和圆角下次打开可以直接复用。
    if (width < 2 || height < 2) return
    invalidateLightRect(element)
    if (width !== size.value.width || height !== size.value.height) {
      size.value = { width, height }
      if (props.adaptive) notifyLayoutChanged()
    }
  })
  observer.observe(element)
  start()
})
// 项目页切走后组件还在（KeepAlive），不再跟着指针、滚动更新，也不参与全局开关重算；切回时如主题已变先清过期明暗
onActivated(() => {
  active = true
  if (seenTheme !== themeVersion.value) {
    seenTheme = themeVersion.value
    delete root.value?.dataset.tone
  }
  start()
  queueRefresh()
  syncSharedFilter()
  notifyLayoutChanged()
})
onDeactivated(() => {
  active = false
  cancelRefresh()
  releaseSharedFilter?.()
  releaseSharedFilter = undefined
  sharedFilterId.value = ''
  stop()
})
onBeforeUnmount(() => {
  active = false
  observer?.disconnect()
  cancelRefresh()
  releaseSharedFilter?.()
  releaseSharedFilter = undefined
  sharedFilterId.value = ''
  stop()
})
watch(size, ({ width, height }) => {
  // 高光的锥形渐变要盖住整块玻璃：边长取对角线（尺寸变化时才改，不是每帧）
  const side = `${Math.ceil(Math.hypot(width, height)) + 2}px`
  if (beam.value && beam.value.style.width !== side) beam.value.style.width = beam.value.style.height = side
  // 优先复用已有贴图，未缓存的尺寸等滑动抽屉或拖动窗口结束再计算。
  if (active) queueRefresh()
})
watch(paused, (value) => {
  if (value) cancelRefresh()
  else if (active) queueRefresh()
})
watch([image, scale, dispersed], syncSharedFilter)
watch([radiusCss, frostCss, lensCss], syncStyle)
watch(() => [props.radius, props.bezel, props.magnify], () => { if (active) queueRefresh() })
watch(() => [props.adaptive, props.lit], () => {
  stop()
  if (!props.adaptive) delete root.value?.dataset.tone
  start()
})
watch(() => glass.enabled, (on) => {
  if (!on) {
    cancelRefresh()
    releaseSharedFilter?.()
    releaseSharedFilter = undefined
    sharedFilterId.value = ''
    stop()
    delete root.value?.dataset.tone
    return
  }
  if (!active) return
  queueRefresh()
  syncSharedFilter()
  start()
})

defineExpose({ el: root })
</script>

<template>
  <component :is="as" ref="root" class="cg" :class="[`cg-${variant}`, { 'cg-plain': !glass.enabled }]">
    <span class="cg-layer cg-optic" aria-hidden="true" />
    <span class="cg-layer cg-tint" aria-hidden="true" />
    <span class="cg-layer cg-rim" aria-hidden="true"><span class="cg-sheen"><span ref="beam" class="cg-beam" /></span></span>
    <slot />
  </component>
</template>

<style>
/* 注意：不要用 @property 注册变量、不要给 CSS 变量做过渡、不要每帧用 JS 改 CSS 变量——
   WebView2 131 在拖动窗口（大量重算样式）时会在 CSS 变量的处理里崩溃（STATUS_ACCESS_VIOLATION，
   崩在 StyleCascade::Apply / CSSVariableParser）。跟着指针、按压这类每帧变化的只改 transform、opacity */
.cg {
  --cg-blur: calc(var(--cg-frost) * var(--cg-frost-k, 1) * var(--cg-blur-k, 1));
  /* 高光强度的上限；离指针远近由 .cg-sheen 的 opacity 调 */
  --cg-rim-hi: 1;
  --cg-rim-back: .45;
  --cg-rim-lo: .16;
  position: relative;
  /* 自成一层：材质层放在 z-index -1，任何内容（包括直接写的文字）都画在它上面 */
  isolation: isolate;
  border-radius: var(--cg-r);
  color: var(--el-text-color-primary);
  /* 最后一道是极细的外沿：浅色主题里白玻璃压在浅色底上，靠它和阴影把轮廓勾出来 */
  box-shadow: 0 10px 30px -12px rgb(16 24 40 / .28), 0 2px 6px -2px rgb(16 24 40 / .1), 0 0 0 .5px rgb(16 24 40 / .07);
}
/* 饱和度提得比实际颜色高一些：透过玻璃看到的背景颜色更鲜，像真的液体（苹果原生也这样） */
.cg-regular { --cg-frost: 7px; --cg-sat: 1.6; --cg-bright: 1.05; --cg-fill: linear-gradient(180deg, rgb(255 255 255 / calc(.5 * var(--cg-k, 1))), rgb(255 255 255 / calc(.32 * var(--cg-k, 1)))); }
.cg-clear { --cg-frost: .5px; --cg-sat: 1.5; --cg-bright: 1.08; --cg-fill: linear-gradient(180deg, rgb(255 255 255 / calc(.14 * var(--cg-k, 1))), rgb(255 255 255 / calc(.05 * var(--cg-k, 1)))); }
/* 深色主题：暗色磨砂底随透明度（--cg-k，最大 4）加实；顶层的浅色反光必须封顶，避免低透明度时把深色玻璃洗成亮灰块 */
html.dark .cg { --cg-rim-hi: .62; --cg-rim-back: .26; --cg-rim-lo: .06; box-shadow: 0 12px 34px -12px rgb(0 0 0 / .6), 0 2px 6px -2px rgb(0 0 0 / .35), 0 0 0 .5px rgb(255 255 255 / .06); }
html.dark .cg-regular { --cg-bright: .94; --cg-sat: 1.5; --cg-fill: linear-gradient(180deg, rgb(255 255 255 / min(.1, calc(.07 * var(--cg-k, 1)))), rgb(255 255 255 / min(.03, calc(.025 * var(--cg-k, 1))))), linear-gradient(rgb(20 28 43 / min(.92, calc(.46 * var(--cg-k, 1)))), rgb(15 22 36 / min(.88, calc(.38 * var(--cg-k, 1))))); }
html.dark .cg-clear { --cg-bright: 1.06; --cg-fill: linear-gradient(180deg, rgb(255 255 255 / min(.12, calc(.08 * var(--cg-k, 1)))), rgb(255 255 255 / min(.04, calc(.025 * var(--cg-k, 1))))); }

/* 四套主题的液态玻璃专属着色 */
html[data-theme="warm-paper"] .cg { box-shadow: 0 10px 28px -12px rgb(68 52 32 / .22), 0 2px 6px -2px rgb(68 52 32 / .09), 0 0 0 .5px rgb(105 84 54 / .12); }
html[data-theme="warm-paper"] .cg-regular { --cg-fill: linear-gradient(180deg, rgb(255 252 245 / min(.95, calc(.58 * var(--cg-k, 1)))), rgb(248 242 229 / min(.9, calc(.38 * var(--cg-k, 1))))); }
html[data-theme="warm-paper"] .cg-clear { --cg-fill: linear-gradient(180deg, rgb(255 253 248 / min(.72, calc(.2 * var(--cg-k, 1)))), rgb(250 244 232 / min(.5, calc(.08 * var(--cg-k, 1))))); }
html.dark[data-theme="warm-dusk"] .cg { --cg-rim-hi: .56; --cg-rim-back: .22; box-shadow: 0 12px 34px -12px rgb(0 0 0 / .68), 0 2px 6px -2px rgb(0 0 0 / .4), 0 0 0 .5px rgb(255 224 186 / .08); }
html.dark[data-theme="warm-dusk"] .cg-regular { --cg-fill: linear-gradient(180deg, rgb(255 232 200 / min(.09, calc(.065 * var(--cg-k, 1)))), rgb(255 220 180 / min(.025, calc(.02 * var(--cg-k, 1))))), linear-gradient(rgb(34 28 23 / min(.93, calc(.5 * var(--cg-k, 1)))), rgb(24 19 16 / min(.9, calc(.42 * var(--cg-k, 1))))); }
html.dark[data-theme="warm-dusk"] .cg-clear { --cg-fill: linear-gradient(180deg, rgb(255 232 200 / min(.11, calc(.075 * var(--cg-k, 1)))), rgb(255 224 185 / min(.035, calc(.025 * var(--cg-k, 1))))); }
html.dark[data-theme="dimmed-sage"] .cg { --cg-rim-hi: .56; --cg-rim-back: .22; box-shadow: 0 12px 32px -12px rgb(6 12 14 / .55), 0 2px 6px -2px rgb(6 12 14 / .32), 0 0 0 .5px rgb(195 235 224 / .08); }
html.dark[data-theme="dimmed-sage"] .cg-regular { --cg-fill: linear-gradient(180deg, rgb(215 245 236 / min(.09, calc(.065 * var(--cg-k, 1)))), rgb(190 230 220 / min(.025, calc(.02 * var(--cg-k, 1))))), linear-gradient(rgb(37 49 54 / min(.93, calc(.5 * var(--cg-k, 1)))), rgb(28 38 42 / min(.9, calc(.42 * var(--cg-k, 1))))); }
html.dark[data-theme="dimmed-sage"] .cg-clear { --cg-fill: linear-gradient(180deg, rgb(215 245 236 / min(.11, calc(.075 * var(--cg-k, 1)))), rgb(190 230 220 / min(.035, calc(.025 * var(--cg-k, 1))))); }
html.dark[data-theme="obsidian"] .cg { --cg-rim-hi: .52; --cg-rim-back: .2; --cg-rim-lo: .05; box-shadow: 0 14px 38px -10px rgb(0 0 0 / .85), 0 2px 8px -2px rgb(0 0 0 / .6), 0 0 0 .5px rgb(226 240 255 / .09); }
html.dark[data-theme="obsidian"] .cg-regular { --cg-fill: linear-gradient(180deg, rgb(255 255 255 / min(.08, calc(.06 * var(--cg-k, 1)))), rgb(255 255 255 / min(.02, calc(.018 * var(--cg-k, 1))))), linear-gradient(rgb(18 20 27 / min(.95, calc(.56 * var(--cg-k, 1)))), rgb(10 12 16 / min(.92, calc(.48 * var(--cg-k, 1))))); }
html.dark[data-theme="obsidian"] .cg-clear { --cg-fill: linear-gradient(180deg, rgb(255 255 255 / min(.1, calc(.07 * var(--cg-k, 1)))), rgb(255 255 255 / min(.03, calc(.02 * var(--cg-k, 1))))); }

/* 浮起的液滴：置于全部主题规则之后并以更高优先级声明，防止 warm-paper / 暗色主题把透明水滴覆写成乳白块 */
html .cg.cg-clear.cg-drop {
  --cg-frost: 0px;
  --cg-sat: 1.15;
  --cg-bright: 1.02;
  --cg-fill: radial-gradient(120% 90% at 50% 0%, rgb(255 255 255 / min(.16, calc(.1 * var(--cg-k, 1)))), transparent 60%);
  --cg-rim-hi: .95;
  --cg-rim-back: .55;
  --cg-rim-lo: .18;
}
html.dark .cg.cg-clear.cg-drop {
  --cg-bright: 1.04;
  --cg-fill: radial-gradient(120% 90% at 50% 0%, rgb(255 255 255 / min(.14, calc(.09 * var(--cg-k, 1)))), transparent 60%);
  --cg-rim-hi: .78;
  --cg-rim-back: .38;
  --cg-rim-lo: .12;
}
html .cg.cg-drop > .cg-rim > .cg-sheen { opacity: 1 !important; }

/* 自适应：浅色主题里压在深色内容上，或深色主题里压在浅色内容上，玻璃和文字一起反过来 */
html:not(.dark) .cg[data-tone="dark"] {
  --el-text-color-primary: #fff; --el-text-color-regular: rgb(255 255 255 / .88); --el-text-color-secondary: rgb(255 255 255 / .68);
  --el-color-primary: color-mix(in srgb, var(--el-color-primary) 55%, #fff); --cg-rim-hi: .76; --cg-rim-back: .26; --cg-rim-lo: .09;
}
html:not(.dark) .cg-regular[data-tone="dark"] { --cg-bright: .82; --cg-fill: linear-gradient(180deg, rgb(30 32 44 / min(.92, calc(.34 * var(--cg-k, 1)))), rgb(20 22 30 / min(.88, calc(.26 * var(--cg-k, 1))))); }
html:not(.dark) .cg-clear[data-tone="dark"] { --cg-fill: linear-gradient(180deg, rgb(255 255 255 / min(.12, calc(.08 * var(--cg-k, 1)))), rgb(255 255 255 / min(.03, calc(.02 * var(--cg-k, 1))))); }
html.dark .cg[data-tone="light"] {
  --el-text-color-primary: #111827; --el-text-color-regular: rgb(17 24 39 / .85); --el-text-color-secondary: rgb(17 24 39 / .6);
  --el-color-primary: color-mix(in srgb, var(--el-color-primary) 75%, #111827);
}
html.dark .cg-regular[data-tone="light"] { --cg-bright: 1.05; --cg-fill: linear-gradient(180deg, rgb(255 255 255 / calc(.42 * var(--cg-k, 1))), rgb(255 255 255 / calc(.26 * var(--cg-k, 1)))); }
html.dark .cg-clear[data-tone="light"] { --cg-fill: linear-gradient(180deg, rgb(255 255 255 / calc(.16 * var(--cg-k, 1))), rgb(255 255 255 / calc(.06 * var(--cg-k, 1)))); }

.cg-defs { position: absolute; width: 0; height: 0; pointer-events: none; }
.cg-layer { position: absolute; inset: 0; z-index: -1; border-radius: inherit; pointer-events: none; }
.cg-optic {
  -webkit-backdrop-filter: blur(var(--cg-blur)) saturate(var(--cg-sat)) brightness(var(--cg-bright));
  backdrop-filter: blur(var(--cg-blur)) var(--cg-lens,) saturate(var(--cg-sat)) brightness(var(--cg-bright));
}
/* 工具栏下面垫的玻璃条（项目页的工具栏、软件页和端口页贴在顶上的工具栏都用）：列表从它下面滑过，
   滚过去的行被磨砂、折射，只透出颜色，不和按钮、输入框的字混在一起；底色淡，按钮少时也不像一条空白条。
   放在工具栏里第一个、铺满工具栏，工具栏要自成一层（position + z-index） */
.cg.cg-strip {
  position: absolute;
  inset: 0;
  z-index: -1;
  --cg-frost: 16px;
  --cg-fill: linear-gradient(180deg, rgb(255 255 255 / calc(.34 * var(--cg-k, 1))), rgb(255 255 255 / calc(.22 * var(--cg-k, 1))));
  box-shadow: none;
}
html.dark .cg.cg-strip { --cg-rim-hi: .34; --cg-rim-back: .14; --cg-fill: linear-gradient(180deg, rgb(24 30 44 / min(.92, calc(.5 * var(--cg-k, 1)))), rgb(18 24 36 / min(.88, calc(.4 * var(--cg-k, 1))))); box-shadow: none; }
html[data-theme="warm-paper"] .cg.cg-strip { --cg-fill: linear-gradient(180deg, rgb(255 251 243 / min(.92, calc(.44 * var(--cg-k, 1)))), rgb(248 242 229 / min(.88, calc(.3 * var(--cg-k, 1))))); box-shadow: none; }
html.dark[data-theme="warm-dusk"] .cg.cg-strip { --cg-rim-hi: .32; --cg-rim-back: .12; --cg-fill: linear-gradient(180deg, rgb(34 28 23 / min(.92, calc(.54 * var(--cg-k, 1)))), rgb(25 20 16 / min(.88, calc(.44 * var(--cg-k, 1))))); box-shadow: none; }
html.dark[data-theme="dimmed-sage"] .cg.cg-strip { --cg-rim-hi: .32; --cg-rim-back: .12; --cg-fill: linear-gradient(180deg, rgb(37 49 54 / min(.92, calc(.54 * var(--cg-k, 1)))), rgb(29 39 43 / min(.88, calc(.44 * var(--cg-k, 1))))); box-shadow: none; }
html.dark[data-theme="obsidian"] .cg.cg-strip { --cg-rim-hi: .28; --cg-rim-back: .1; --cg-fill: linear-gradient(180deg, rgb(16 18 24 / min(.94, calc(.58 * var(--cg-k, 1)))), rgb(10 11 16 / min(.9, calc(.48 * var(--cg-k, 1))))); box-shadow: none; }
/* 拖动窗口改大小期间不做折射、只留磨砂（见 runtime.ts 的 viewport） */
html.cg-resizing .cg-optic {
  -webkit-backdrop-filter: blur(var(--cg-blur)) saturate(var(--cg-sat)) brightness(var(--cg-bright));
  backdrop-filter: blur(var(--cg-blur)) saturate(var(--cg-sat)) brightness(var(--cg-bright));
}
/* 模态弹窗 / 抽屉打开期间，仅冻结底层 #app 与被压在下面的非顶层弹层（:not(.cg-top-overlay)）的玻璃；
   顶层弹层（.cg-top-overlay）与挂在 body 下的 .el-popper 保持完整折射与过渡 */
html.cg-modal-open #app .cg:not(.cg-top-overlay *) > .cg-optic,
html.cg-modal-open .el-overlay:not(.cg-top-overlay) .cg > .cg-optic {
  -webkit-backdrop-filter: none;
  backdrop-filter: none;
}
html.cg-modal-open #app .cg:not(.cg-top-overlay *) > .cg-rim > .cg-sheen,
html.cg-modal-open #app .cg:not(.cg-top-overlay *) > .cg-rim > .cg-sheen > .cg-beam,
html.cg-modal-open .el-overlay:not(.cg-top-overlay) .cg > .cg-rim > .cg-sheen,
html.cg-modal-open .el-overlay:not(.cg-top-overlay) .cg > .cg-rim > .cg-sheen > .cg-beam {
  transition: none;
}
.cg-tint { background: var(--cg-fill); }
/* 玻璃的厚度感：内沿一圈亮边，左上更亮；底部一点暗影 */
.cg-rim {
  box-shadow:
    inset 1.5px 2px 1px -1.5px rgb(255 255 255 / .75),
    inset -1px -1.5px 1px -1px rgb(255 255 255 / .35),
    inset 0 0 10px 1px rgb(255 255 255 / .1),
    inset 0 -8px 16px -12px rgb(16 24 40 / .12);
}
html.dark .cg-rim {
  box-shadow:
    inset 1.5px 2px 1px -1.5px rgb(255 255 255 / .28),
    inset -1px -1.5px 1px -1px rgb(255 255 255 / .11),
    inset 0 0 12px 1px rgb(255 255 255 / .03),
    inset 0 -8px 16px -12px rgb(0 0 0 / .4);
}
html.dark[data-theme="obsidian"] .cg-rim {
  box-shadow:
    inset 1.5px 2px 1px -1.5px rgb(226 242 255 / .2),
    inset -1px -1.5px 1px -1px rgb(226 242 255 / .08),
    inset 0 0 12px 1px rgb(226 242 255 / .02),
    inset 0 -8px 16px -12px rgb(0 0 0 / .5);
}
html.dark .cg.cg-strip > .cg-rim {
  box-shadow:
    inset 0 1px 0 rgb(255 255 255 / .1),
    inset 0 -1px 0 rgb(0 0 0 / .28);
}
/* 外沿的镜面高光：朝向光源（指针）的一侧最亮，对侧有一道较弱的反光。
   .cg-sheen 是 1px 的圆角环（遮罩出来），里面的 .cg-beam 是一块以玻璃中心为圆心的锥形渐变，
   转动它（transform）改高光方向，改 .cg-sheen 的 opacity 表示指针远近 */
.cg-sheen {
  position: absolute;
  inset: 0;
  padding: 1px;
  border-radius: inherit;
  overflow: hidden;
  opacity: .62;
  transition: none;
  -webkit-mask: linear-gradient(#000 0 0) content-box, linear-gradient(#000 0 0);
  -webkit-mask-composite: xor;
  mask: linear-gradient(#000 0 0) content-box exclude, linear-gradient(#000 0 0);
}
.cg-sheen.cg-rest {
  transition: opacity .4s ease-out;
}
.cg-beam {
  position: absolute;
  left: 50%;
  top: 50%;
  width: 200px;
  height: 200px;
  translate: -50% -50%;
  transform: rotate(-45deg);
  transition: none;
  background: conic-gradient(
    rgb(255 255 255 / var(--cg-rim-hi)) 0deg,
    rgb(255 255 255 / var(--cg-rim-lo)) 55deg,
    rgb(255 255 255 / var(--cg-rim-lo)) 125deg,
    rgb(255 255 255 / var(--cg-rim-back)) 180deg,
    rgb(255 255 255 / var(--cg-rim-lo)) 235deg,
    rgb(255 255 255 / var(--cg-rim-lo)) 305deg,
    rgb(255 255 255 / var(--cg-rim-hi)) 360deg);
}
.cg-sheen.cg-rest > .cg-beam {
  transition: transform .4s cubic-bezier(.2, .8, .2, 1);
}
/* 内容叠放顺序：子元素按出现先后排，后面的（如液滴）盖住前面的 */
:where(.cg) > :where(:not(.cg-layer, .cg-defs)) { position: relative; }

/* 关掉液态玻璃：普通的实心底和细边框 */
.cg.cg-plain { box-shadow: var(--ferry-shadow, none); }
.cg-plain > .cg-optic, .cg-plain > .cg-rim { display: none; }
.cg-plain > .cg-tint { background: var(--ferry-surface, var(--el-bg-color)); box-shadow: inset 0 0 0 1px var(--ferry-stroke, var(--el-border-color)); }

@media (prefers-reduced-transparency: reduce), (forced-colors: active) {
  .cg-optic, html.cg-resizing .cg-optic, html.cg-modal-open #app .cg > .cg-optic, html.cg-modal-open .el-overlay:not(.cg-top-overlay) .cg > .cg-optic {
    backdrop-filter: none !important;
    -webkit-backdrop-filter: none !important;
  }
  .cg-tint { background: var(--el-bg-color); }
}
</style>
