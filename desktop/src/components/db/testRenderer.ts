import { createRenderer } from 'vue'

// 运行真实 Vue 生命周期、事件和响应式更新，宿主仅保留标签、文本和事件处理器。
interface Node {
  tag: string; text: string; props: Record<string, unknown>; children: Node[]; parent?: Node
  style: Record<string, string>; querySelector: () => null
}
export const node = (tag: string, text = ''): Node => ({
  tag, text, props: {}, children: [], style: {}, querySelector: () => null,
})
function insert(n: Node, p: Node, before?: Node | null) {
  // KeepAlive 在容器之间移动原节点。
  if (n.parent) n.parent.children = n.parent.children.filter(c => c !== n)
  n.parent = p
  p.children.splice(before ? p.children.indexOf(before) : p.children.length, 0, n)
}
export const renderer = createRenderer<Node, Node>({
  createElement: tag => node(tag), createText: text => node('text', text), createComment: () => node('comment'),
  setText(n, t) { n.text = t }, setElementText(n, t) { n.text = t; n.children = [] },
  patchProp(n, k, _old, value) { n.props[k] = value },
  insert,
  insertStaticContent(content, parent, anchor) {
    const n = node('static', content)
    insert(n, parent, anchor)
    return [n, n]
  },
  remove(n) { if (n.parent) n.parent.children = n.parent.children.filter(c => c !== n) },
  parentNode: n => n.parent ?? null, nextSibling: n => n.parent?.children[n.parent.children.indexOf(n) + 1] ?? null,
})
export function all(n: Node): Node[] { return [n, ...n.children.flatMap(all)] }
export function text(n: Node) { return all(n).map(c => c.text).join('') }
