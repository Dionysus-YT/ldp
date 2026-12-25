# 参数元数据资源

正式构建只嵌入 [export-4.3.5.json](../export-4.3.5.json)。下列导出切片仅供测试复核各版本的有序定义，不能据此启用停用版本。

- `obdumper-4.3.5-slice-v13-oracle-objects.json`：继承 v12，共 84 项；新增五个 Oracle DDL 对象参数，公共同义词对应独立 `--public-synonym`。模式与对象可见性由领域层和固定探针复验，新参数只能参与包含 DDL 的四种能力并依赖 `--ddl`；历史版本与包体/类型体边界不变。见[契约](../../../docs/03-technical/export-general-contract.md#2026-11-02-oracle-指定对象补齐)。

本目录保存首条切片的不可变参数元数据及兼容修订：

- `obdumper-4.3.5-slice-v1.json`：DEV-02 发布的原始基线，不再原地修改；
- `obdumper-4.3.5-slice-v2.json`：历史修订清单，以 SHA-256 固定 `v1`，只把数据库密码的发射目标从 argv 改为官方安全文件属性 `oceanbase.jdbc.password`。
- `obdumper-4.3.5-slice-v3.json`：历史修订清单，以 SHA-256 固定 `v1`，保留 v2 的密码安全覆盖，并将首条切片能力版本切换为仅私有 ODP。
- `obdumper-4.3.5-slice-v4.json`：历史修订清单，保留私有 ODP 与密码安全文件边界，并以本机 4.3.5 帮助核验的短参数生成连接预览。
- `obdumper-4.3.5-slice-v5.json`～`v7.json`：当前 Export 泛化能力链，覆盖格式、对象范围、输出、过滤、DDL、性能和风险门禁的版本化映射；旧版本不可原地修改。
- `obdumper-4.3.5-slice-v12-schema-boolean.json`：继承 v11 专家参数版本，共 79 项；仅 compact-schema 启用显式 boolean 单令牌语法，为 MySQL retain-schema 派生 false。未配置与 false 区分，旧版本原语法/指纹保留，独立 false 不作为新产品模式开放。规则及真实证据见[契约](../../../docs/03-technical/parameter-command-contract.md#2026-10-27-v12-结构策略布尔值)和[验收](../../../docs/03-technical/evidence/export-retain-schema-2026-10-26.md)。

早期 v6/v8 参数设计稿可按[历史资料索引](../../../docs/README.md#history)查阅。运行时目录只收录已发布的版本资源。

新增修订时必须创建新版本资源并保留历史文件。不得改写旧资源以改变历史任务语义，也不得在修订清单中放入任务值或秘密原值。
