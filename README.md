# Agent Evolver

Agent Evolver 是独立于 Light Agent 和 Super Agent Platform 的进化控制面。能力流水线从执行轨迹生成、评估和发布声明式策略。代码流水线从已固定的 Git 提交生成研究方案，在 Firecracker 中分别执行基线和候选的可信套件，结合独立评测与签字发布制品。完整设计见 [DESIGN.md](DESIGN.md)。

## Windows 一键安装预览版

双击 `Light-Agent-Evolver-Windows-x64-Setup.exe`，完成安装后打开 **Light Agent Evolver**。安装包内含桌面、Evolver 控制面和 PostgreSQL 17.12。首次启动需等待数据库自动初始化。进入左下角「进化记录」可检查连接。首次聊天可在「模型」里配置自己的模型凭据。

预览版安装在独立的 `%LOCALAPPDATA%\LightAgentEvolver` 目录，数据保存在 `%LOCALAPPDATA%\LightAgentEvolverData`。它可与原版 Light Agent 一起安装。后端、Evolver 和数据库使用 `127.0.0.1:18431`、`:18432`、`:18433`。桌面关闭后本地服务退出，下次启动会检查当天的计划。卸载保留数据目录。自动发布文件读取能力仍需要可信回放证据和[自动启用配置](#每日自动启用文件读取恢复)。

此预览安装程序未做 Authenticode 签名。需要 Windows x64、Microsoft Edge WebView2 Runtime 和 Microsoft Visual C++ v14 x64 Runtime。可核对同目录 `.sha256` 后再运行。如果系统禁用了 Windows 短文件名且 PostgreSQL 提示路径不兼容，可选择英文安装目录并将 `LIGHT_AGENT_EVOLVER_DATA_DIR` 指向当前用户拥有的英文绝对路径。

重新生成安装包时，准备相邻的 Light Agent 接入分支工作区，以及 Go、Python（含 Pillow）和 Inno Setup 6.3+。构建脚本会校验构建用 PostgreSQL 二进制和中文语言文件的 SHA‑256。产物写入 `dist/windows`。

```powershell
.\installer\windows\build.ps1
```

## 启动

需要 Go 1.26 与 PostgreSQL。源码构建使用 `go.mod` 声明的补丁版本。建一个专用空库，并为连接账户授予创建表的权限。启动时服务会初始化数据库结构。

```powershell
$env:DATABASE_URL = 'postgres://evolver:password@127.0.0.1:5432/evolver'
go run .
```

默认在 `127.0.0.1:8085` 提供本地 HTTP API。默认每天北京时间 03:00 创建一次进化任务，启动晚于当天计划时间时会补建当天任务。可通过 `EVOLUTION_TZ` 和 `EVOLUTION_DAILY_AT` 修改。数据库保证同一日的自动任务只创建一次。重启后继续执行未完成节点。

`EVOLUTION_DAG_WORKERS` 默认 `2`，可设为 `1` 至 `8`。依赖满足的节点可以并行执行，事务锁负责去重。节点保存执行次数和重试时间，默认最多执行三次，数据库语句受节点超时控制。达到尝试上限后记录失败并释放后续任务的执行资源。每日归档涵盖完成、失败和取消的轮次。

控制面、Light Agent 原生接入及流量组件可在 Windows、Linux 和 macOS 运行。Firecracker 执行节点使用 Linux x86_64 和 KVM。Windows、macOS 以及其他 Linux 控制面可通过 HTTPS 连接同一个实验节点；配置及 CI 验收见 [三端接入说明](sandbox/README.md)。

## 手动跑一次

先提交带有首轮和历史重试结果的样例，再触发并查询一次运行。

```powershell
$base = 'http://127.0.0.1:8085'
1..60 | ForEach-Object {
    $trace = @{id="demo-$_"; category='timeout'; succeeded=$false; retry_succeeded=$true}
    Invoke-RestMethod -Method Post "$base/v1/traces" -ContentType 'application/json' -Body ($trace | ConvertTo-Json)
}
$run = Invoke-RestMethod -Method Post "$base/v1/runs" -Headers @{'Idempotency-Key'='demo-1'}
Invoke-RestMethod "$base/v1/runs/$($run.id)" | ConvertTo-Json -Depth 10
```

`GET /health` 检查数据库连通性。`GET /v1/runs` 返回最近 100 次运行。重复轨迹或运行键具有幂等性，复用轨迹 ID 但证据不同会返回 HTTP 409。设置操作员 token 后，可向 `POST /v1/events` 提交 `{"event_id":"api-171","type":"runtime_failure"}`，也可使用 `performance_regression`、`capability_gap` 或 `defensive_review`。事件按优先级调度，使用 `POST /v1/runs/{id}/cancel` 取消未完成的运行。

DAG 采集运行创建前收到的最近 2,000 条轨迹，诊断重复失败，生成带证据 ID 的研究假设，并在留出集回放策略。候选至少需要三条已观测的重试结果，且超过一半成功恢复。筛选通过后生成 Skill、只读 Tool、工作流和 Prompt，并在 `GET /v1/lessons` 提供带来源和回放结果的经验。该指标衡量所观测的重试恢复率，线上收益需对照实验验证。任务与结果随事务提交，进程中断时未提交节点可重新执行。

## 接入 Light Agent

原生接入代码位于 Light Agent 的 `feat/agent-evolver-integration` 分支。 [Light Agent 接入分支](https://github.com/LeonQin-ai/light-agent/tree/feat/agent-evolver-integration)

将 `LIGHT_AGENT_URL` 设置为服务基地址，`LIGHT_AGENT_SOURCE` 设置为该实例的稳定标识。如果服务启用了认证，通过 `LIGHT_AGENT_TOKEN` 提供 Bearer token。适配器每 30 秒读取一次分页日志，每个来源的游标与证据在同一事务提交。日志被截断或轮换时会明确报告游标失效。尚未支持分页的旧版 Light Agent 继续使用最近 100 条的历史接口。启用原生文件读取重试后，终止任务轨迹还会携带重试结果。回放数据可另外通过 `POST /v1/traces` 导入。

设置 `LIGHT_AGENT_SOURCES_FILE` 可以增加来源。配置文件填写实例标识、基地址和可选的令牌环境变量名。每个实例保留自己的游标和去重范围。

```json
[
  {"id":"team-a","url":"https://light-agent.example.com","token_env":"TEAM_A_LIGHT_AGENT_TOKEN"}
]
```

新版本兼容原有分页游标并使用轨迹 V2，以不透明任务和节点标识关联工具结果、流程节点、耗时及模型报告的 token 用量。整体任务成功时也保留其中的工具失败。操作员可读取 `GET /v1/observations` 查看阶段样本数、p50/p95/p99 和已测量的 token 汇总。可用 `since` 请求最近 30 天内的一段时间。

Super Agent Platform 提供单租户、只读的 [终态任务采集桥](https://github.com/LeonQin-ai/super-agent-bot-plantform/blob/feat/agent-evolver-telemetry/docs/evolver-bridge.md)。其普通摘要可参与趋势识别，回放验证继续使用独立证据入口。

### 每日运行与过程记录

到达每日调度时间时，控制面先尝试补采一次 Light Agent 轨迹，再创建 `daily:YYYY-MM-DD` 运行。暂时无法采集时，当天的流程继续使用已有证据。

运营端可携带发布操作员令牌读取 `GET /v1/runs/{id}/progress`。记录来源是 PostgreSQL 中实际发生的运行、任务和实验状态变更。支持用 `after` 游标分页补读，可选 `since` 采用 RFC3339 格式。记录中只有阶段、状态和时间等进度字段。

将 `EVOLVER_DAILY_RECORD_DIR` 指向支持硬链接的已存在绝对目录，可自动保存每天完成的运行记录。异步研究随后有进展时会留下新的快照。文件按内容区分，重启后可补录，既有文件不会被覆盖。为目录设置适合运营记录的访问权限。

在本地测试数据库中，下面的命令会用 Light Agent 的正常聊天 API 运行文件任务，根据真实文件工具结果形成回放证据，等待下一次日程到时并观看自动晋升。默认使用本地可控规划器。可用 `--model-config` 选择明确配置的模型。

```powershell
$env:EVOLVER_TEST_DATABASE_URL = 'postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable'
go build -o agent-evolver.exe .
python examples/daily_usage_demo.py --evolver ./agent-evolver.exe --light-agent ../light-agent/backend/build/light-agent.exe --archive-dir ./daily-demo-records
```

### 写入 Memory OS

在 Light Agent 进程设置 `COA_EVOLVER_LESSON_TOKEN`，并在 Evolver 设置同一密钥作为 `LIGHT_AGENT_LESSON_TOKEN`。该凭据独立于普通 Light Agent API 凭据。可用 `LIGHT_AGENT_LESSON_URL` 单独指定记忆服务地址，默认使用 `LIGHT_AGENT_URL`。Evolver 从已验证的经验记录发送结构化回放证据，Light Agent 按来源和运行 ID 将其持久化为语义记忆。确认和重试状态可通过操作员接口 `GET /v1/lessons/delivery` 查看。若为同一接收端重新初始化数据库并重新使用运行 ID，应同时更新接收端的来源命名空间。 [Light Agent 记忆接入说明](https://github.com/LeonQin-ai/light-agent/blob/feat/agent-evolver-integration/backend/docs/evolver-memory.md)

只有在运行快照中经独立凭据认证的留出样本能支持验证经验或新签发的手动能力。升级前缺少认证证明的经验保留审计记录并停止投递。新版接收端会撤销已投递的旧经验，也支持通过操作员接口 `POST /v1/lessons/{id}/revoke` 撤销指定经验，原因可用 `invalid_evidence`、`superseded` 或 `operator_review`。`GET /v1/lessons/revocations` 查看撤销回执和重试。

## 本地发布和回滚

通过 `EVOLVER_RELEASE_SEED` 为控制面配置独立保管的、Base64 编码的 32 字节 Ed25519 seed，同时通过 `EVOLVER_RELEASE_TOKEN` 配置至少 32 字节的发布操作员 token。未配置签名 seed 时，发布接口关闭。用下面的命令把筛选通过的策略签成声明式能力清单，并切换本地注册表的活动指针。

```powershell
$operator = @{Authorization="Bearer $env:EVOLVER_RELEASE_TOKEN"}
$release = Invoke-RestMethod -Method Post "$base/v1/runs/$($run.id)/release" -Headers $operator -ContentType 'application/json' -Body '{"confirm":true}'
$activate = @{expected=''; target=$release.id} | ConvertTo-Json
Invoke-RestMethod -Method Post "$base/v1/releases/activate" -Headers $operator -ContentType 'application/json' -Body $activate
$rollback = @{expected=$release.id} | ConvertTo-Json
Invoke-RestMethod -Method Post "$base/v1/releases/rollback" -Headers $operator -ContentType 'application/json' -Body $rollback
```

`expected` 是调用者观察到的当前活动版本 ID。首次激活用空字符串。每次切换到已有制品时都会验证签名。发布操作员可通过 `GET /v1/releases/events` 查看最近 100 条切换记录。`POST /v1/capabilities/retry-eligibility` 返回活动能力的重试决策。设置 Light Agent 的 `LIGHT_AGENT_EVOLVER_RETRY_URL=http://127.0.0.1:8085` 并激活 `tool` 类策略后，原生文件读取可在特定瞬时错误时对同一个已验证的句柄重试一次。回退活动策略会立即影响后续决策。

## 自动学习本地工作流

配置发布签名种子、操作员令牌、`EVOLVER_WORKFLOW_TRAINING_TOKEN` 和 `EVOLVER_WORKFLOW_HOLDOUT_TOKEN`。训练与留出验证各使用独立凭据。由操作员使用 `PUT /v1/workflows/{name}` 提交 `{"confirm":true}`，启用指定名称的学习。样本使用 `POST /v1/evidence/workflows/{name}/training` 或 `.../holdout` 提交 `id`、`input` 和 `expected`。使用获准录入的样本，每项输入和期望值上限为 1024 字节。相同输入只能出现在一组样本中。

每日任务从训练样本拟合最多两步的文本工作流，支持大小写与空白规范化、slug、JSON 压缩与字段提取、CSV 列提取。至少四条训练样本和四条新留出样本参与首次评估。候选在独立回放中全部匹配且得分超过当前版本才签名生效。当新的独立回放显示当前版本最多匹配一半，系统回滚并暂停后续晋升。`GET /v1/workflows/{name}/reviews` 查看审计，`/rollback` 和 `/resume` 使用 `expected_generation` 管理单个能力。

Light Agent 设置 `LIGHT_AGENT_EVOLVER_WORKFLOW_URL` 指向本机控制面后，`evolved_workflow` 工具可运行已发布的工作流并返回版本 ID。工具只处理调用提供的文本。能力清单通过 `GET /v1/workflows/{name}/versions/{id}` 提供带签名的 Skill、Tool、Prompt 和步骤。运行 `examples/learned_workflow_demo.py --help` 可查看原生聊天的验收参数。`--deepseek` 从进程环境读取 `DEEPSEEK_API_KEY` 并使用官方 `deepseek-flash`，`--desktop-source` 在 Windows 隔离配置下打开原生桌面。验收报告只记录模型名称、任务结果和发布证据。

## 在线调整发现策略

在生产者和 Evolver 之间配置独立的 `EVOLVER_EVIDENCE_TOKEN`，由受信回放服务通过 `POST /v1/evidence/traces` 提交成对证据。普通轨迹及 Light Agent 自动上报的数据仍可用于候选评估。策略晋升使用独立的、未消费的认证证据。控制面比较允许的阈值 2、3、5，要求至少八条受策略影响的样本、净恢复收益至少三条，并保持基线的已恢复案例。晋升事务提交后，新运行开始使用新版本，已有运行遵守创建时固定的版本。

`GET /v1/strategy` 返回版本、代数和审计记录。操作员可携带 `{"expected_generation":1}` 调用 `POST /v1/strategy/rollback`，恢复上个版本并冻结自动晋升。使用最新代数调用 `POST /v1/strategy/resume` 解除冻结。在线替换的对象是受限的发现策略，控制面可执行文件仍采用独立的源码实验、签字和部署流程。

可在专用测试数据库中复现完整策略晋升。测试自动创建并清理隔离 schema，验证策略确实改变下一次运行的候选、旧运行保持固定版本、回滚恢复初始版本，以及同一批评测证据无法再次触发晋升。

```powershell
$env:EVOLVER_TEST_DATABASE_URL = 'postgres://evolver:password@127.0.0.1:5432/evolver_test'
go test -count=1 -run 'TestPersistentDAG/online_discovery_strategy' -v .
```

在 8085 端口空闲且 `go`、`psql` 已在 PATH 中时，运行 `python examples/strategy_demo.py` 可启动真实 HTTP 进程并完整重复晋升、下一次候选变化、回滚及服务重启后的恢复验证。可使用 `--port` 指定另一环回端口。录制时使用 `--events demo.jsonl --step-pause 4` 将实时 API 验收结果写入新文件并留出展示时间。脚本自行清理临时服务和数据库 schema。

## 在 Light Agent 桌面查看进化

桌面同机部署时，Light Agent 后端在 `127.0.0.1:18300` 提供聊天和任务，Evolver 在 `127.0.0.1:8085` 采集轨迹、按日程评估，并把结果存入 PostgreSQL。Windows 桌面壳随应用启动本地后端。Evolver 和 PostgreSQL 需要在评估时运行。

先在 Evolver 仓库启动控制面。使用已创建的 PostgreSQL 库替换连接字符串。

```powershell
$env:DATABASE_URL = 'postgres://evolver:password@127.0.0.1:5432/evolver?sslmode=disable'
$env:LIGHT_AGENT_URL = 'http://127.0.0.1:18300'
$env:LIGHT_AGENT_SOURCE = 'desktop-local'
$env:EVOLUTION_TZ = 'Asia/Shanghai'
$env:EVOLUTION_DAILY_AT = '03:00'
$env:EVOLVER_DAILY_RECORD_DIR = (New-Item -ItemType Directory -Force ./daily-records).FullName
go build -o agent-evolver.exe .
.\agent-evolver.exe
```

再用另一个 PowerShell 打开从接入分支构建或打包的 Light Agent。在 Light Agent 安装目录执行下列命令，启动后可从「进化记录」确认连接。服务健康可通过 `Invoke-RestMethod http://127.0.0.1:8085/health` 查看。

```powershell
$env:LIGHT_AGENT_EVOLVER_STATUS_URL = 'http://127.0.0.1:8085'
.\light-agent-desktop.exe
```

更新 Light Agent 和 Evolver 后，设置 `LIGHT_AGENT_EVOLVER_STATUS_URL=http://127.0.0.1:8085` 并重启 Light Agent 的本地后端。使用本地桌面启动器时，可先退出旧桌面和旧后端，再从设置了该环境变量的会话打开桌面。已设置 `LIGHT_AGENT_EVOLVER_RETRY_URL` 时，桌面状态默认使用它。单独配置状态地址只开启查看。

从桌面侧栏打开「进化记录」，可查看当前发现策略、最近一次每日评估和最近一次策略切换。发现阈值决定同类失败积累到几次后才进入改进评估。冻结和回退也会显示在记录中。历史回放与单条任务中实际恢复的文件读取有各自的说明。

桌面通过 Light Agent 本地后端访问 Evolver 的 `GET /v1/evolution/overview`。这个只读摘要提供版本、时间、阶段进度和汇总计数，省略任务内容、模型响应、轨迹 ID 和操作员令牌。默认只连接本机 Evolver，部署时由网络边界控制控制面访问。

在有 WebView2 的 Windows 桌面上，可用 `examples/desktop_daily_demo.py` 启动隔离的 Light Agent 桌面和 Evolver，验证从初始版本到每日自动切换。使用测试 PostgreSQL、已构建的两个二进制以及 Zig 0.14.1，运行脚本的 `--help` 可查看参数。示例使用本地测试规划器和受控文件任务，独立保存运行数据。

### 每日自动启用文件读取恢复

在 Evolver 启动环境同时设置 `EVOLVER_AUTO_LOCAL_RETRY=1`、`EVOLVER_RELEASE_SEED`、`EVOLVER_RELEASE_TOKEN` 和独立的 `EVOLVER_EVIDENCE_TOKEN`，并给 Light Agent 本地后端设置 `LIGHT_AGENT_EVOLVER_RETRY_URL=http://127.0.0.1:8085`。可信回放服务应测量同一临时读取故障在基线和最多一次重试下的成对结果，然后通过 `POST /v1/evidence/traces` 提交 `category:"tool"`、`operation:"file_read_retry"`、`succeeded:false` 和实测的 `retry_succeeded`。每日评估使用独立保留集，至少需要 4 个样本且全部恢复。

本地发布通道首次通过评估时会签名并启用该能力。桌面会显示生效来源和样本数，实际因这项能力恢复的文件读取会在对应回答下方留下记录。运行进度里也会保存 `local_retry_release` 事件。操作员可用现有回退接口停用这项能力。关闭自动启用开关会停止自动发布，现有活动发布可通过回退接口停用。

自动启用后的每日复核只使用启用之后的新认证留出样本。至少四个样本才能作出结论，恢复率降到一半或以下会自动回退并归档。已评估样本不会再次参与健康门槛。操作员可通过 `GET /v1/releases/health` 核对证据汇总。

在具备 WebView2 的 Windows 上，`examples/desktop_retry_demo.py` 可用隔离的数据库 schema、桌面配置和工作区复现自动发布。它使用真实 Windows 字节锁测量基线失败和同一文件句柄重试恢复，等待 Go 的每日调度签名启用能力，再比较启用前后的实际任务。使用 `--interactive` 可以在原生桌面窗口手动发送脚本提示的两条消息。运行 `--help` 查看测试数据库和二进制参数。

## 生成 C11 格式候选

需要 Git 和 `clang-format`。在可信的本地 Light Agent 仓库上运行以下命令，会以当前提交为基线，在临时 Git worktree 生成补丁和检查结果。

```powershell
go run . format-patch -repo ../light-agent -path backend/src/runtime/tasklog.c
```

## 研究、代码实验和独立签字

正式实验需要按 [沙箱说明](sandbox/README.md) 部署 Linux/KVM 执行机、不可变 Guest 镜像和无特权客户端。候选仅可修改配置中允许的源文件，变更通过临时 Git worktree 检查。以受控的 C11 环形队列为例，见 [Guest 套件](evaluation/guest/ringbuf/README.md)。

可信实验配置存放在候选目录之外。所有工具路径、代码库和套件路径使用绝对路径。

```json
{
  "git_repository": "/srv/evolver/checkouts/light-agent",
  "editable_paths": ["backend/src/infra/ringbuf.c"],
  "archive_paths": ["backend/src/infra/ringbuf.c", "backend/include/infra/ringbuf.h"],
  "sandbox_binary": "/usr/local/libexec/evolver-sandbox-proxy",
  "sandbox_config": "/etc/evolver/sandbox-client.json",
  "sandbox_input_dir": "/srv/evolver/inbox",
  "python_binary": "/usr/bin/python3",
  "evaluator": "/opt/agent-evolver/evaluation/evaluate.py",
  "suite": "/opt/agent-evolver/evaluation/guest/ringbuf/suite.json"
}
```

可以手写 `plan.json`，或连接一个研究服务生成方案。可选的研究配置包括 `endpoint`、`model` 以及 `references` HTTPS 地址列表。控制面将固定提交、批准的文件内容及其摘要、目标和参考资料发送到配置的服务。可通过 `EVOLVER_RESEARCH_TOKEN` 提供 Bearer token。研究服务需接受 JSON POST，直接返回以下格式，`references` 需回显请求的 `reference_pins`。

```json
{
  "schema": 1,
  "commit": "<Git commit>",
  "objective": "Clarify the empty-pop result in the ring buffer",
  "references": [],
  "alternatives": [{
    "id": "clear-output",
    "rationale": "Clear stale output when no item was returned.",
    "edits": [{"path": "backend/src/infra/ringbuf.c", "base_sha256": "<original file SHA-256>", "content": "<complete C file>"}]
  }]
}
```

```sh
agent-evolver research-plan -config trial.json -research provider.json -objective 'Clarify the empty-pop result in the ring buffer' > plan.json
agent-evolver experiment -config trial.json -plan plan.json -out trial-result
```

实验保留基线、候选归档、补丁、执行结果和独立评测报告。合法实验可以得出没有合格候选的结果。演示套件无法覆盖独立安全和权限验收，因此保留失败门禁。正式套件需通过 [评测合同](evaluation/README.md) 提供真实、独立的观测。

需要每日自动提交代码实验时，将 `EVOLVER_AUTOMATIC_RESEARCH` 指向包含 `trial_config`、`research_config` 和 `artifact_root` 三个绝对路径的 JSON。每日 DAG 完成后，从证据最多的故障类别创建一个研究任务，任务通过 PostgreSQL 租约恢复。操作员可查询 `GET /v1/runs/{id}/research-job`；自动实验产物仍走独立签字和发布。

控制面在创建进化运行时把预算写入 PostgreSQL。可用 `EVOLVER_RUN_MAX_SECONDS` 设置从入队起计算的期限（默认 14,400 秒），也可用 `EVOLVER_RUN_MAX_CANDIDATES`、`EVOLVER_RUN_MAX_SANDBOXES` 和 `EVOLVER_RUN_MAX_ARCHIVE_BYTES` 限制代码候选版本、Sandbox 派发次数和派发归档总字节数（默认 3 个、8 次和 512 MiB）。同一运行至多有一个实验在途。重新领租约时已派发的 Sandbox 仍计入预算，复用已验证的检查点和相同候选计划沿用原有计数。运行进度和每日归档包含预算及已用额度。

自动研究会保留已完成实验的评测摘要。后续请求在同一仓库、研究服务和评测配置下最多携带六条已检查的 `prior_findings`。摘要只含评测和套件摘要、候选数量，以及选中候选的延迟、恢复率和回归率。控制面将原始摘要随计划和架构决策记录固化，发布仍需独立审批。

同一来源的新旧任务时间窗均有至少 20 条耗时样本且 p95 明显恶化时，自动研究可生成带实际样本数的性能目标。研究接口还会收到固定提交上批准文件的 Go/C11 静态索引。可在研究配置中启用 `architecture: true`，要求至少两个可比较原型。自动实验会把候选、基线、评测摘要和来源写入 `architecture-decision.json`，候选仍需独立审批。

实验在 `checkpoints/` 按 S0–S5 写入摘要链，用于恢复输入、基线、补丁、沙箱测量、评测及报告。手动恢复使用相同参数加 `-resume`。配置、评测器或制品摘要不匹配时停止恢复。该记录恢复的是实验阶段和测量文件，MicroVM 内存和运行中进程保持独立。

评测器选出合格候选时，实验生成 `approval.json`。独立评测方复核真实证据后，用自己的 Ed25519 密钥对该文件的原始字节签名，把 Base64 编码的分离签名交给发布操作员。操作者设置 `EVOLVER_EVALUATION_PUBLIC_KEY`、`EVOLVER_RELEASE_SEED` 和预先创建的绝对 `EVOLVER_CODE_RELEASE_DIR`，然后执行：

```sh
agent-evolver publish-experiment -config trial.json -out trial-result -signature approval.sig
```

发布时重新运行评测、校验独立签名，并确认拟发布归档的摘要与评测证据一致。配置同一制品库的控制面通过 `GET /v1/code-releases/{id}` 提供签名清单，通过 `GET /v1/code-releases/{id}/artifact` 提供源码归档。部署运行时仍需用受控流程把归档构建成平台可部署的产物。

## 影子部署、灰度和回滚

根据 [部署文档](deployment/README.md) 配置平台桥接、流量驱动、预先部署的制品和实际遥测。在控制面设置 `EVOLVER_PLATFORM_URL`、独立的 `EVOLVER_PLATFORM_TOKEN` 和发布操作员 token 后，可以通过 `/v1/deployments` 创建影子发布。部署状态持久化，健康门禁通过后由操作员推进至 5% 灰度或稳定，指标异常可自动回退。配置源码制品库后，平台部署只接受该制品库的验签结果。

## 验证

```powershell
$env:EVOLVER_TEST_DATABASE_URL = $env:DATABASE_URL
go test -v ./...
go vet ./...
python -B -m unittest discover -s evaluation -v
```

Go 集成测试使用 PostgreSQL 和本地测试服务验证调度、Memory OS 投递、能力发布、候选实验协议、独立审批、验签、策略晋升和灰度回滚。Rust、Linux guest 和真实平台验证见各模块说明。外部研究服务、正式 Guest 镜像、实际平台遥测和在线 Light Agent 由部署环境提供。

GitHub Actions 的 `Go supply chain` 作业在 Linux 上独立构建并逐字节比较控制面及部署工具，核对二进制内的提交号，并归档 SHA-256、SPDX SBOM 和 `govulncheck` 报告。扫描发现可达漏洞时作业失败，报告仍可下载。
