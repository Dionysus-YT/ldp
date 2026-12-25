import { fileURLToPath, URL } from 'node:url'

import vue from '@vitejs/plugin-vue'
import { defineConfig } from 'vitest/config'

export default defineConfig({
  plugins: [
    vue(),
    {
      name: 'ldp-home-preload',
      apply: 'serve',
      transformIndexHtml(_, context) {
        // 仅首页并行加载路由模块，其他入口继续按路由加载。
        if (context.originalUrl?.split('?')[0] !== '/') return
        return [{ tag: 'link', attrs: { rel: 'modulepreload', href: '/src/views/HomeView.vue' }, injectTo: 'head' }]
      },
    },
  ],
  // 安装包下载由控制面按当前地址生成，网页构建不复制任何运行数据。
  publicDir: false,
  // 开发页面和 HMR 都经同源 HTTP 控制面访问，Vite 本身只监听回环。
  server: {
    host: '127.0.0.1',
    port: 15173,
    strictPort: true,
    // 登录前转换首页入口及其依赖，不预取任何业务数据。
    warmup: { clientFiles: ['./src/main.ts', './src/App.vue', './src/components/ProductShell.vue', './src/views/HomeView.vue', './src/workbench/overview/*.vue'] },
    hmr: { protocol: 'ws', host: '127.0.0.1', clientPort: 18443 },
  },
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  test: {
    environment: 'node',
    include: ['src/**/*.test.ts'],
  },
})
