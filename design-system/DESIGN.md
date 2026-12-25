# OB Data Orch · Frontend UI Design & Implementation Contract

> 状态：**P0 Visual / Implementation Contract**
>
> 版本：4.1 · 2026-10-19
>
> 适用范围：OB Data Orch 前端视觉语言、token、Ant Theme、Product CSS Variables、组件语义与页面实现约束。

## 1. 定位与阅读顺序

`DESIGN.md` 回答“产品整体长什么样、为什么这样设计、怎么落到 Ant Design Vue 与 Product CSS”。`MASTER.md` 只负责 Product IA、Global Shell、Page Archetype、Navigation 和重大结构；Pattern 文件负责复用 UI 的实现规则；Page Spec 只记录页面或 archetype 的收窄规则。

开发任何前端页面前按以下顺序阅读：

```text
design-system/MASTER.md
design-system/DESIGN.md
design-system/patterns/<relevant>.md
design-system/pages/<page>.md（存在时）
适用 P3 产品 / API / 安全 / 验证契约
```

实现权威链路固定为：

```text
Design Direction
  ↓
DESIGN.md
  ↓
Design Tokens
  ↓
Ant Design Vue Theme Tokens
  + Product Layout CSS Variables
  ↓
Patterns / Reference Pages
  ↓
Feature Pages
```

## 2. UI/UX Pro Max Mapping

采用：

- **Minimalism & Swiss Style**：clean、functional、grid-based、precise hierarchy、restrained color、strong typography hierarchy。
- **Data-Dense Dashboard**：只补充中高信息密度、Table scanability、runtime visibility、diagnostic information 和 comparison。
- **Adobe Spectrum principle**：Precise、Dense、Legible、Strong focus states、Professional。
- **B2B Service palette**：neutral first，蓝色只承担交互和重要状态锚点。
- **Chinese Simplified typography**：中文 UI 优先，技术 identifier 使用等宽字体。

修改：

- 不照搬 UI/UX Pro Max 的组件、模板、marketing composition 或英文品牌字体。
- 不把 Pro Max 的 `Primary` 字段机械映射为大面积蓝色背景；`#0B6BFF` 只作为 Action / Link / Focus / Selected / Processing。
- 不引入 Spectrum CSS 或组件库；Generic UI 继续由 Ant Design Vue 负责。
- 不做 ultra-dense dashboard；本产品密度为 medium-high，中文正文必须保持可读。

拒绝：

- Glassmorphism、Neumorphism、Aurora、Glow、AI 蓝紫渐变、Bento everywhere、Card wall、Dark IDE skin、Gold banking theme、Huge hero typography、decorative motion。
- 传统 Ant Demo 后台的默认拼装感。
- 营销型 SaaS Dashboard 与银行品牌门户视觉。

## 3. Final Design Profile

| 项目 | 结论 |
| --- | --- |
| Product Type | Enterprise Database Operations Workspace |
| Primary Style | Minimalism & Swiss Style |
| Secondary Style | Data-Dense Dashboard |
| Professional Principle | Precise / Dense / Legible |
| Color | OCP-inspired light blue-gray operational canvas + restrained enterprise blue |
| Typography | Chinese Simplified |
| UI Font | `"Noto Sans SC", "PingFang SC", "Microsoft YaHei", system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif` |
| Technical Font | `"JetBrains Mono", "Cascadia Mono", Consolas, "SFMono-Regular", ui-monospace, monospace` |
| Component System | Ant Design Vue |
| Icons | `@ant-design/icons-vue`。操作图标采用 Outlined，导航按已确认 OCP 风格优先 Filled。导出任务与普通导入沿用 Ant Icon 容器和实心文件轮廓，以向外和向内的镂空箭头区分。其他无对应实心图标的导航保留 Outlined。 |
| Visual Mode | Light-first |
| Density | Medium-high |
| Motion | Low |
| Decoration | Very low |
| Qualities | Precise, Calm, Professional, Technical, Dense but legible, Trustworthy |

## 4. Color Contract

核心语义：

| Semantic | Value | Usage |
| --- | --- | --- |
| Text Strong | `#132039` | 页面标题、主要事实、重要标签 |
| Foreground | `#132039` | 表单与 Ant 基础正文 |
| Text Secondary | `#5F6B7A` | 说明、metadata、低权重事实 |
| Page BG | `#F3F6FC` | 全局页面底色 |
| Surface | `#FFFFFF` | 工作面、Drawer、弹层 |
| Muted Surface | `#F8FAFD` | 辅助面、轻量背景 |
| Border | `#E5EAF2` | hairline、表格线、分区线 |
| Action Primary | `#0B6BFF` | Primary action、link、selected、focus、processing |
| Destructive | `#DC2626` | danger action、error semantic |

蓝色只用于 Primary Action、Selected、Link、Focus、Processing 和重要交互状态。禁止大面积蓝色背景、蓝色 card wall、全部 icon 蓝色、蓝紫渐变、glow 和 aurora。

Success / Warning / Error 继续通过 Ant semantic token 表达；业务页面不得建立第二套状态色，也不得把环境、资格和连接结果混成同一个 badge。

## 5. Typography Contract

中文 UI 使用 sans，技术 identifier 使用 mono。不得为了“技术感”把普通中文说明、整张表格或整块 Drawer 改成 mono。

推荐尺度：

| Role | Size / Line / Weight |
| --- | --- |
| Page Title | `24 / 32 / 600` |
| Section Title | `16 / 24 / 600` |
| Subsection | `14 / 22 / 500` |
| Body | `14 / 22 / 400` |
| Control | `14 / 20-22 / 400` |
| Table | `13-14 / 20-22` |
| Metadata | `12 / 18-20` |

中文默认 `letter-spacing: normal`。禁止为中文标题、按钮、表格或导航使用 `-0.02em`、`-0.04em` 等拉丁字形负字距。

技术等宽字体只用于 SQL、IP、Endpoint、Tenant、Cluster、SCN、Job ID、Plan UID、文件路径、命令、日志字段和错误证据。

## 6. Density, Surface and Motion

默认密度：

| Role | Value |
| --- | --- |
| Page Padding | `20-24px`，当前产品壳使用 `24px` |
| Section Gap | `16 / 24 / 32px` |
| Control Height | `36px` |
| Table Header | 管理表格 `36px`；向导预检查结果表 `44px` |
| Table Row | `40-44px`，当前基线 `42px` |
| Body | `14px` |
| Metadata | `12px` |

页面层级优先使用 Page Background、Surface、Spacing、Typography 和 Hairline Border。Card 只用于真正独立的信息单元；Table 不默认包大型 Card。按 2026-10-19 用户要求以现有页面更新规范，管理主工作面 `.orch-management`、向导主工作面 `.orch-task-workspace`、设置主工作面 `.settings-main` 允许使用现有 `foundation.surfaceShadow`；内部表单分组、普通分区与嵌套 Card 保持平面，不叠加阴影。现役占位页 `.empty-state` 的阴影作为兼容例外保留，不复制到新页面内部分区。浮层 Drawer、Modal、Dropdown、Popover、Tooltip 使用现有 overlay / drawer shadow。

表格密度按用途区分：管理列表继续消费 `component.table.headerHeight = 36` 和 `rowHeight = 42`；导出与普通导入的预检查结果表保留已验证的 `44px` 表头，多行检查结果按内容自然增高。不得将预检查的例外扩展到所有管理列表，具体边界见 [Tables Pattern](patterns/tables.md)。

Radius：control `4-6px`，surface `6-8px`。禁止 `16px+` 圆角、pill everywhere 和装饰性大圆角。

Motion：Low Motion。优先 Ant 原生 motion；允许 Drawer、Collapse、Dropdown、Button wave 和 180-240ms 的 opacity / border / background 反馈。禁止 hover scale、全页 fade、staggered card、floating animation、parallax 和 glow pulse。

2026-10-28 首页布局修订：按 DEC-066 / DEC-068，四项固定任务指标各自构成独立卡片，数值使用页标题字号的 1.5 倍。仅四卡允许同视角、透明背景的等距立体插画及既有 `foundation.surfaceShadow`，不将插画材质色变为业务状态色或全局 Token；其余分区保持平面。趋势使用细线、浅网格、底部图例，真实点仅在悬停/聚焦时强调；放大和只读任务分析使用 Ant Modal，图形和精确时间口径保持一致。不新增共享控件样式，其他页面继续按各自 Archetype 排版。

2026-10-31 用户要求四卡贴合产品主色调：仅该静态图集统一为蓝白材质，依靠四种造型、符号与真实名称区分指标；取代原蓝/紫/绿/红装饰。业务 Badge、风险反馈与趋势系列继续消费原语义色，不将素材蓝扩展成公共图标规则。首页紧凑空态只限定 `overview.css` 的 `.overview-empty > .ant-empty` / `margin-block` / `var(--ob-foundation-space-2)` 及 `.overview-empty .ant-empty-description` / `margin-block-end` / `0`：Ant Empty 无该间距 Token，以限定容器收紧默认外边距，不改图案、字体或反馈状态。

## 7. Ant Ownership

Ant Design Vue 是唯一 Generic UI Component System。以下状态由 Ant 原生负责：

```text
hover / focus / focus-visible / active / loading / disabled /
validation / open / motion / wave
```

禁止通过 Feature CSS 重绘 `OrchButton hover`、`OrchInput focus`、`OrchForm error` 等第二套基础状态。页面如需调整 Ant 组件视觉，优先使用：

```text
ConfigProvider
Ant Global Token
Ant Component Token
```

长期 `.ant-*` selector 只能作为已登记例外：Ant Vue 4.2.6 暂无 token API 的表格几何、Form 标签/帮助布局、确认弹层 footer、产品布局宽度和 reduced-motion 覆盖。升级 Ant 后优先删除例外。

## 8. Product CSS Variables

CSS Variables 只负责 Ant 不应知道的产品布局、密度与证据结构：

```text
--ob-product-shell-navigation-width
--ob-product-shell-header-height
--ob-product-shell-workspace-padding
--ob-product-task-rail-width
--ob-product-inspector-width
--ob-component-table-row-height
--ob-component-table-header-height
```

禁止新增：

```text
--orch-button-hover
--orch-input-error
--orch-form-focus
--orch-select-open
```

Design Token taxonomy 见 [tokens/README.md](tokens/README.md)。实现唯一值源为 [tokens.ts](../web/src/platform/tokens.ts)。

现役图标字形及选择项中的视觉例外按下表限定，不新增全局 Token。审计只认可对应文件、选择器、属性与值同时匹配的声明；其他裸颜色、裸字号继续阻断。后续修改这些元素时优先复用已有 Token 或 Ant 主题能力。

| 文件 | 选择器 / 属性 / 值 | 范围与理由 |
| --- | --- | --- |
| `web/src/platform/shell.css` | `.nav-icon` / `font-size` / `16px` | 与现役 16px 导航 SVG 对齐的图标几何，不改变 UI 正文字号 |
| `web/src/workbench/export/components/SqlQueryEditor.vue` | `.sql-query-in-icon` / `font-size` / `8px` | SQL 工具栏 IN 图形中的字形；不用于普通文本或输入区 |
| `web/src/workbench/sources/SourceEditor.vue` | `.orch-environment-chip` / `font-size` / `12px` | Ant Select 选项内部的静态环境标记；元信息密度与现役页面一致 |
| 同上 | `.orch-environment-chip--default` / `background` / `#f0f0f0` | 仅禁选的“默认”提示；不是已保存环境值或状态色 |
| `internal/server/deployment/loginpage/` | 去白底的客户标识、用户定稿的浅蓝等距场景与 LD 字形图片；登录控件 40px 及手写输入/按钮/提示状态 | 认证前无 Ant 与前端资源；素材通过 `data:` URL 内嵌，仅承担登录品牌装饰，不引入全局颜色、业务状态或公共控件体系；字号与交互仍消费既有 Token（[DEC-067](../docs/01-product/decisions.md#dec-067-登录页采用客户品牌标识)、[登录页 P1](pages/login.md)）。2026-10-31 定稿及最终注释修订取代旧蓝绿轨道纹样例外 |
| `web/src/components/ProductHeader.vue` | 与登录页相同的静态 LD 图标 | 2026-10-31 按用户要求延伸至登录后品牌链接；同源素材由 Vite 打包，32px 图标盒、18px 品牌字与间距消费现有 Token，不延伸登录插画或客户配色到工作区 |

## 9. Component Semantics

组件按用户意图选择，而不是按外观选择。基础映射：

| Intent | Component |
| --- | --- |
| 固定值单选 | Select / Radio |
| 多选 | Checkbox / Select multiple |
| 大量候选值搜索选择 | Searchable Select / AutoComplete |
| 命令集合 | Dropdown Menu |
| 行级更多操作 | More Dropdown |
| 同级内容切换 | Tabs |
| 线性任务流程 | Steps / Product Task Step Rail |
| 保持当前页面上下文的编辑 | Drawer |
| 必须阻断当前流程的确认 | Modal |
| 简短危险确认 | Popconfirm / Product Danger Confirm |
| 短状态 | Badge |
| 主动操作的短时结果 | Message |
| 分类属性 | Tag |
| 持续说明、风险与需要解释的异常 | Alert |
| 执行进度 | Progress |

详细规则见 [component-semantics.md](patterns/component-semantics.md)。

节点执行额度的 SVG 分段及只用于键盘聚焦 Tooltip 的原生 `button` 是已登记领域图形例外，详见该 Pattern 与 [执行节点 P1](pages/execution-nodes.md)。不据此允许自建通用按钮或复制 Ant 交互状态。

## 10. Action Hierarchy

一个操作上下文通常只有一个 Primary Action。Primary、Default / Secondary、Text / Tertiary、Danger、Icon Action 必须可区分。

示例：

- Page Toolbar：`新建数据源` 是 Primary，`刷新` 是 Utility。
- Drawer Footer：`保存` 是 Primary，`取消` 是 Default / Text。
- Save 与 Test 是独立业务动作，不自动合并成 `Save & Test`，除非 P3 明确授权 Composite Action。

详细规则见 [action-hierarchy.md](patterns/action-hierarchy.md)。

## 11. Long Technical Token Rule

长技术值必须可缩、可换行、可查看完整值。覆盖 Endpoint、Tenant、Cluster、URL、NFS Path、Backup Path、SQL ID、Plan UID、Job ID、Object Name、Error Message。

实现要求：

```css
min-inline-size: 0;
overflow-wrap: anywhere;
```

使用 ellipsis 时必须提供完整值访问路径：Tooltip、Popover、Copy 或 Detail。禁止长值撑爆 Grid，禁止 flex child 因缺少 `min-width: 0` 而无法 shrink。

## 12. Accessibility and Feedback

Accessibility 是 P0：

- visible focus、keyboard navigation、contrast、semantic label、ARIA、form association、Drawer / Modal focus safety。
- 状态不能只靠 red / green / yellow，必须有 text、icon 或 label 辅助表达。
- icon-only action 必须有 accessible name。

异步反馈：

- Click 后立即有状态变化。
- Async 有 loading。
- Loading 阶段按需要防止重复提交。
- Success 使用短时 Ant Message 确认已完成动作，默认 3 秒；行内开关与刷新保留原位反馈，不重复弹出。
- 持续说明、风险与 Failure 使用 Ant Alert；Failure 有可行动解释，字段错误跟随 Form.Item。
- Retryable 提供恢复动作。

严重程度、领域检查结果、会话清理和迟到反馈遵守 [Status and Feedback Pattern](patterns/status-feedback.md)，全平台不保留自绘成功横幅或错误框。

## 13. Reference Pages

四个 Reference Page 继续作为视觉和 pattern 验证对象：

| Reference | Archetype |
| --- | --- |
| Overview | Overview |
| Data Sources | Management / Table |
| Export Builder | Task Builder |
| Task Detail | Diagnostic / Detail |

新页面必须先选择最接近的 Reference / Archetype，再使用对应 pattern。禁止直接照 Ant Demo 页面开发。
