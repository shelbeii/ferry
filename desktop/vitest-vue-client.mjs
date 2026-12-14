// 使用 Vue 客户端渲染函数和测试自己的宿主渲染器，无需浏览器或 DOM 依赖。
export default {
  name: 'vue-client',
  viteEnvironment: 'client',
  setup() { return { teardown() {} } },
}
