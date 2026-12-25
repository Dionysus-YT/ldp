# LDP

> **当前源码按独立新装设计。** 工作台、服务端和执行端须配套使用 v2。请使用独立空目录，新程序会拒绝旧库。不要覆盖旧安装、身份或密钥文件。详见[兼容边界](docs/03-technical/architecture.md#任务编排重构基线)。

LDP（Loader & Dumper Platform）是 **OB Loader/Dumper 4.3.5 的轻量可视化编排平台**，用于配置数据任务、管理执行节点，以及查看任务状态、日志和结果证据。平台沿用官方工具能力，支持范围与真实验证状态以[开发任务地图](docs/03-technical/development-task-map.md)为准。

## 部署方式

一台服务端连接一台或多台 Agent：

- **服务端**提供网页、HTTP API 和任务编排，使用本机 SQLite 保存元数据。
- **Agent**安装在执行机器，主动连接服务端；Java 8 和 OB Loader/Dumper 4.3.5 安装在这台机器。
- **浏览器**访问服务端的 HTTP 地址。前端随包发布，无需另起 Vite 或 Node.js 服务。

运行机器不需要 Go、Node.js 或 npm。服务端与 Agent 可以位于同一机器，也可以分开部署；分开时，服务端地址必须能从 Agent 机器访问，不能使用 `localhost` 或 `127.0.0.1`。

## 使用安装包

以下步骤仅适用于配套的新装包。先核对[安装与恢复边界](docs/03-technical/deployment-operations.md)，开发和构建见[开发指南](DEVELOPMENT.md)。

### 1. 准备安装包

使用与服务端机器匹配的完整安装包，解压到固定的本机磁盘目录：

| 包名 | 目标 |
|---|---|
| `ldp_server-windows-x86_64.zip` | Windows · x86_64 |
| `ldp_server-linux-x86_64.zip` | 指定麒麟目标 · x86_64 |
| `ldp_server-linux-aarch64.zip` | 指定麒麟目标 · aarch64 |

Linux 包仅对应[技术栈列明的三个麒麟目标](docs/03-technical/technology-stack.md)，不代表任意 Linux 发行版均受支持；目标机原生认证仍待完成。没有成品包时，按[源码构建](DEVELOPMENT.md#从源码构建)生成。

### 2. 启动服务端

- **Windows**：右键包内 `启动.cmd`，选择“以管理员身份运行”。
- **Linux**：在解压目录执行 `chmod +x ldp_server start.sh`，再执行 `sudo ./start.sh`。

选择 **1 启动**，按提示填写固定 HTTP 地址（例如 `http://ldp.internal:8080`）并设置 `admin` 密码。Windows 首次安装还需当前 Windows 账户的密码，不能使用 PIN；后续维护须使用同一账户。Linux 入口创建固定专用服务账户。

启动检查通过后，在浏览器打开所填地址并登录。仅在可信隔离网络中使用：HTTP 不加密登录密码、会话和 Agent 通信，禁止直接暴露到公网。详见[首次安装](docs/03-technical/deployment-operations.md#首次安装)。

### 3. 关联 Agent

1. 在工作台「执行节点」下载目标平台的 Agent 原始安装包。包内已有服务端地址，同平台机器可以共用原始包，不能复制运行后的 `data/`。
2. 在目标机器解压到独立目录。Windows 以管理员身份运行 `启动.cmd`，Linux 执行 `sudo ./start.sh`，选择 **1 启动**，保持窗口打开。
3. 节点管理员在「待接入」核对机器名、来源 IP、平台和终端识别码。名称默认使用机器名，可修改。确认无误后点 **确认接入**，新节点默认禁用。
4. 在自动打开的编辑页填写 OB Loader/Dumper 安装目录、Java 8 可执行文件路径和任务数据目录白名单，保存。确认 Agent 在线、环境检查通过后再启用。

[Agent 安装与接入详解](docs/03-technical/deployment-operations.md#关联-agent)

### 4. 使用网页

先准备可用执行节点，再在“数据源”维护连接信息。获准进行真实验证后，使用连接测试和导出向导完成参数配置、预检查、提交；随后在任务中心查看状态、日志与结果证据。

安装包可能启用真实能力。先核对两端配置和授权，不能把启动成功当作真实任务已通过。日常启停、状态检查与回退见[运维手册](docs/03-technical/deployment-operations.md)。

## 文档与源码

- [开发指南](DEVELOPMENT.md)涵盖环境、目录、联调、验证和构建。
- [文档导航](docs/README.md)按业务、界面与技术问题查阅。
- [任务地图](docs/03-technical/development-task-map.md)区分已实现能力与尚未验收的范围。
