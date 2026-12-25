import base from './vite.config'

// 隔离夹具持有动态回环端口；HMR 与测试页面复用同一监听器。
export default { ...base, server: { host: '127.0.0.1' } }
