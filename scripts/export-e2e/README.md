# MySQL 本地导出端到端用例

## Oracle 十类对象的固定真实验证

2026-11-02 增量见[真实验证证据](../../docs/03-technical/evidence/export-oracle-objects-2026-11-02.md)。`OracleExportObjectsFixture.java` 和 `fixture/oracle_objects.go` 只用于明确授权的既有 TEST Oracle / ODP 源；源码中固定源身份、连接器摘要和动作，不接收 SQL、端点或额外授权。夹具在当前 Schema 创建本轮独占前缀的十类对象、两行数据与所有权表；公共同义词全局检查冲突，清理同时验证所有权和目标。`-database` 仍采用统一 runId 格式作为本轮标识，不会创建 Oracle Schema。

Java 夹具使用 Java 8 `javac -encoding UTF-8 -source 8 -target 8` 编译至忽略目录 `artifacts/oracle-export-fixture-tools/classes`，Go 辅助进程以 `CGO_ENABLED=0 go build -trimpath -o artifacts/oracle-export-fixture-tools/fixture.exe ./scripts/export-e2e/fixture` 构建。新增固定动作如下：

- `oracle-export-create` / `oracle-export-inspect` / `oracle-export-cleanup`：创建、核对和清理当前所有权的固定对象，不替换既有对象。
- `oracle-export-jdbc`：使用当前内嵌产品探针读取十类目录、检查冻结对象及固定缺失对象；失败时只分解本轮对象，不输出其他目录。
- `oracle-export-component-{package,trigger,synonym,public-synonym,type,mixed-ddl,mixed-csv}`：七个串行固定工具场景，复用唯一命令生成器、私有加密材料、生产受控进程与脱敏采集；组件的启动截止点来自辅助进程两分钟时限，不形成平台租约/任务证明。

每个动作都必须使用新所有权 runId、匹配的 `odo_e2e_YYYYMMDD_<前12位>` 标识以及本机现有只读数据目录。输出为允许根目录下 `ob-data/odo-oracle-<前12位>/component-<场景>`；已存在的场景目录拒绝覆盖。密码不进入 argv 或环境。辅助输出必须先通过既有 `import-oracle-audit` 的匿名 stdin 核对，未知时不得落盘。

`oracle-objects-validate.mjs` 读取忽略的 `artifacts/oracle-export-current-run.txt` 指针、`run.json` 和 `fixture-component-*.json`，独立解析实际 CREATE 类型/名称及同义词目标，完整核对 CSV 表头和两行值，保存结果文件大小与 SHA-256。官方 `DELIMITER $$`、注释/字符串排除、包体与包定义、公共同义词边界由 `node --test scripts/export-e2e/oracle-objects-validate.test.mjs` 覆盖。`.MANIFEST.bin` 只记元数据；不会代替内容或结果文件。

该路径的证据 scope 是 `FIXED_TOOL_COMPONENT`，不能冒充本文件下面的真实浏览器草稿、七项平台预检查、提交和 Agent 领取链。2026-11-02 浏览器工具因 Work 本地浏览器访问关闭而拒绝访问，没有绕过登录或读取浏览器会话。内容核对和秘密扫描成功后，保存回执/摘要、核对所有权清理夹具，再清理精确所属的输出；清理后不能重跑内容检查器验证已不存在的文件。

## MySQL 既有矩阵

范围为用户授权的非生产 `test-mysql` / ODP / MySQL 数据源、Windows x86_64 节点及本地输出。矩阵覆盖普通 V1 的 CSV、CUT、SQL；POS、PARQUET、ORC、AVRO 只验证普通向导门控，不启动这些历史格式。对象存储不在本轮授权范围内。

`cases.mjs` 是 172 项用例输入与预期的唯一目录，`browser-batch.mjs` 通过真实控制面完成草稿、唯一命令生成器、七项预检查、提交、Agent 领取和终态。`collect-browser.mjs` 独立核对本机文件、清单及内容，`browser-lifecycle.mjs` 覆盖幂等、失效、过期、取消、派生、模板、日志及权限。五步界面、视口和键盘通过 CUA 实际操作。缺少外部条件必须记录 BLOCKED/PARTIAL，不能算 PASS；不拦截应用 API 或使用假 Agent。

历史 172 项全矩阵结果保留在 `docs/03-technical/evidence/export-mysql-e2e-2026-10-14.md`，不得覆盖。2026-10-26 的运行时复验、测试预期纠正和剩余阻断见 `docs/03-technical/evidence/export-runtime-acceptance-2026-10-26.md`；本轮只有选定的 20 个代表场景，不是全矩阵重新通过。用例覆盖不等于真实通过，合成证据不能替代真实记录。

2026-10-27 已通过新任务关闭上述 retain-schema 剩余失败，见[前缀修复验收](../../docs/03-technical/evidence/export-retain-schema-2026-10-26.md)。`validate.mjs` 的 `hasQualifiedCreateTable` 在 DDL_ONLY 及 DDL_AND_DATA 中核对实际 CREATE TABLE 的数据库/表目标，忽略注释和字符串中的同名文字，不能仅凭文件名或出现库名判通过。6 个新真实任务、3 个 API 反例与 1 个 Edge/CUA 联动场景独立计数，不把补测写入历史 172 项原始结果。清理前已经完成完整行集、DDL 目标、文件摘要和脱敏核对，清理后只复核保存的证据。

## 固定夹具

夹具库名为 `odo_e2e_YYYYMMDD_<runId前12位>`，`odo_owner` 保存本次所有权标识。包括特殊值表、空表、无主键表、生成列表、1024 行拆分表、50000 行取消表、日期时间/零日期表、BLOB 表、一级/复合分区，以及可创建的视图、函数、过程和序列。分区预期行集由固定查询读取实际夹具；不读取业务表。

零日期正例的 DATE/DATETIME 固定为 NOT NULL，`preserveZeroDatetime` 打开后必须保留零日期。检查器从本次自有库读取两列可空性，返回 `zeroColumnsNullable`；历史可空夹具必须另作为 NULL 分支核对，不能套用 NOT NULL 预期，也不能在缺少可空性证据时把 NULL 算通过。改变夹具定义后新建独立 owner 库，不修改既有夹具来掩盖初次结果。

`fixture/main.go` 只读已有 SQLite 密文和受保护根密钥，在短进程内解密该 TEST 数据源，通过匿名 stdin 交给固定 Python 夹具程序。不通过 argv、环境变量、文件或输出传递密码，不修改产品 JDBC 探针。依赖 PyMySQL 1.2.3（MIT、纯 Python）仅安装到忽略的 `artifacts/e2e-mysql-deps`；无需增加产品依赖或跨平台运行时要求。

```powershell
$env:CGO_ENABLED='0'
go build -trimpath -o artifacts/mysql-export-e2e/fixture.exe ./scripts/export-e2e/fixture
python -m pip install --target artifacts/e2e-mysql-deps -r scripts/export-e2e/requirements-fixtures.txt
node --test scripts/export-e2e/cases.test.mjs
```

构建后可运行 `fixture.exe -action catalog` 读取有效参数目录。真实 `create/augment/inspect/cleanup` 必须使用已授权部署的数据目录、独立库名与同一 runId；不得对生产源或已有数据库试运行。`create` 不使用 IF NOT EXISTS，`cleanup` 在精确核对所有权后才 DROP 本次库。

## 浏览器与执行

使用用户指定的内嵌浏览器。登录由正常页面和已有保存凭据完成，不读取密码或复制 cookie/CSRF。由 CUA 的开发者 CDP 能力在当前已登录应用源内加载 `browserBatch(input)` 或 `browserLifecycle(input)`；各请求在浏览器内读取当前 CSRF，保持正常权限和幂等检查。不得扩展到其他站点、凭据管理或任意 SQL 通道。运行期间不要导航或重载承载批次的页面；界面测试使用同浏览器的独立临时标签。

批次准备读取忽略目录中的 `run.json`（独立库名和所有权 runId）、`inspection.json`（授权源/节点引用）、固定夹具期待及 `fixture-current.json`。`prepare-browser-batch.mjs <options.json>` 的选项为 `cases` ID 列表和唯一 `suffix`；每次重新运行都使用新后缀，并在下一次准备前保存对应 `browser-contexts.json`。结果保存 `records` 后，以结果/上下文文件对运行 `collect-browser.mjs`。不要覆盖所有权日记，不跳过 TLS 警告，不保存登录 trace、storageState 或密码。

`prepare-command-coverage.mjs` 与 `browser-command-coverage.mjs` 核对实际脱敏命令参数及忽略输出目录后的业务命令摘要；`parameter-matrix.mjs` 生成 79 个目录定义的范围追踪。`audit-api-evidence.mjs` 把公共响应经匿名 stdin 交给固定 Go 辅助程序，只保存秘密核对布尔结果，未知脱敏状态的响应不落盘。`browser-evidence.mjs` 仅读取本轮任务的快照、脱敏命令与持久日志，不读取身份或凭据接口。

每次只运行一个真实导出。每个场景使用已登记允许根目录下的本次专用子目录和独立日志目录。`MX-001` 专门验证未指定日志目录的默认行为，其余场景隔离日志，避免一个默认配置缺陷阻断所有参数验证。输出目录的 Windows 原生路径只用于本机核对；请求按现役 `/E:/...` 形式填写。

SQL 非 SELECT、多语句、文件引用等负例止于草稿 API；即使服务端意外接受也不能继续预检查或提交。结果检查保留引用事实，区分 NULL 标记、字面字符串和空串，比较完整行集及重复行，核对真实清单/字节数，并解压后检查内容。不能只因退出码为 0 或文件非空就判成功。

默认不保留空表文件的 CUT/SQL 场景使用 `TASK_FAILED_NO_OUTPUT`：必须核对退出 0、`RESULT_VERIFICATION_FAILED`、零文件/零字节、无待核对；显式 `retainEmptyFiles` 则必须有实际文件并通过零行内容核对。Snappy 校验器区分实际 Xerial v1 与 Hadoop framing，并对版本、截断、块长度和解压总量失败关闭；不得用错误帧格式把可解压的结果误判为产品失败。

`--max-file-size` 按已确认契约验证进程总量上限与完整的源行子集，不误作分片；`--block-size` 独立验证文件拆分与全行集。`MX-002` 比较两个独立真实任务的业务命令摘要和完整内容摘要。未通过的整库任务不能只凭其中一张表或输出字节数宣称整库完成。

## 生命周期与人工条件

- 过期预检等待真实 TTL，不能改 SQLite 时间或复用伪造报告。
- 检查点继续需要同一真实失败任务的 `dump.ckpt`；没有真实检查点时保持 BLOCKED，禁止复制或伪造文件。
- Agent 活跃租约故障测试需要真实进程重新附着入口和独占任务窗口，保留身份/TLS/状态目录并记录重启前后和重复投递证据；当前 Worker 缺少该入口，保持 BLOCKED，闲置重启不替代此项。
- 跨主体越权需要第二个已授权测试身份；管理员的随机 404、缺失 CSRF 和未登录检查不能替代它。
- 本轮源码中的任务日志下载尚未实现；REST 分页不可冒充实时流或下载通过。

输出 PASS、FAIL、BLOCKED、PARTIAL、OBSERVED 分开统计。失败不能降低断言，脚本错误修复后须使用新场景目录复验，保留旧回执作为准备过程证据。测试结束后取消本次残留任务、删除本次模板、核对 owner 后清理夹具库及精确所属的输出文件；保留脱敏结果和必要文件摘要，不保留真实秘密或原始工具输出到 Git。

内容核对必须在文件清理前完成并保留 verified-results.json。`report.mjs` 只投影固定安全字段，读取实际清理与运行证明，生成 Markdown 和结果 JSON；清理后不能对旧输出再次运行 collect-browser，重新验证需新夹具、所有权日记和输出目录。
