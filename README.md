# Agent Evolver

Agent Evolver 是 Light Agent 的自进化控制面。它从真实任务轨迹发现重复故障和性能变化，用独立证据评估改进，再按配置签名启用能力或交付候选代码。Light Agent 的「进化记录」显示每日运行、验证结果和已生效的变化。

[自进化截图](#桌面每日自进化) · [源码进化与自动编译](#源码进化与自动编译) · [DeepSeek 实录](#windows-原生桌面实录) · [快速开始](#快速开始) · [设计文档](DESIGN.md) · [接入与运维](docs/operations.md) · [实验与发布](docs/research.md)

## 桌面每日自进化

**同一条读取 `checklist.txt` 的请求，第一次报错，第二次读出了清单。** 两次都遇到了临时文件锁。两次请求之间，Evolver 通过每日评估启用了自动重试。点击截图可查看原图。

| 21:05 · 进化前 | 21:07 · 进化后 |
| --- | --- |
| [![第一次读取 checklist.txt，聊天显示任务未完成](docs/demos/windows-retry-2026-12-06-before.png)](docs/demos/windows-retry-2026-12-06-before.png) | [![再次发送相同请求，Light Agent 返回发布验收清单，并标明自动重试成功](docs/demos/windows-retry-2026-12-06-after.png)](docs/demos/windows-retry-2026-12-06-after.png) |
| 回复「File checklist.txt is not available.」 | 读出清单，回复下方显示「本次任务自动重试后成功读取文件」。 |

<details>
<summary>查看两次请求之间的进化记录 · 4 个失败样本全部恢复，自动重试已开启</summary>

2026 年 12 月 6 日 21:07，每日评估回放了 4 个同类失败样本，全部恢复成功。Evolver 随后自动签名并启用重试策略。符合条件的文件读取遇到临时错误时，Light Agent 最多再试一次。

![进化记录显示文件读取自动重试已开启，4/4 个同类失败样本恢复成功，每日评估完成 10/10 个阶段](docs/demos/windows-retry-2026-12-06-enabled.png)

</details>

这组 Windows 桌面截图来自[受控演示](examples/desktop/retry.py)。脚本通过本地测试规划器发起读取，用文件锁复现临时错误，获准重试后释放锁。

## 系统如何运行

```mermaid
flowchart LR
    LA["Light Agent"] -->|任务轨迹| EVO["Agent Evolver"]
    SP["Super Agent Platform"] -->|租户任务摘要| EVO
    EVO -->|已验证能力和经验| LA
    EVO -->|基线和候选| VM["Linux Firecracker / KVM"]
    VM -->|独立测量| EVO
    EVO -->|签名制品和发布请求| PUB["发布与流量驱动"]
    PUB -->|版本路由| INST["Light Agent 运行实例"]
```

- **Light Agent** 执行聊天和工具任务，汇报任务轨迹，展示能力生效和单次任务的恢复结果。[原生接入分支](https://github.com/LeonQin-ai/light-agent/tree/feat/agent-evolver-integration)
- **Agent Evolver** 通过 PostgreSQL 保存调度、预算、证据、版本与审计。每日运行可以拟合已启用的文本工作流、验证并发布文件读取恢复能力，以及发起受控代码实验。[运维说明](docs/operations.md)
- **Super Agent Platform** 提供只读的租户任务采集桥。发布侧可接入预置版本与实际流量驱动，经影子验证、灰度和健康检查切换版本或回滚。[平台采集桥](https://github.com/LeonQin-ai/super-agent-bot-plantform/blob/feat/agent-evolver-telemetry/docs/evolver-bridge.md) · [发布部署](deployment/README.md)

## 快速开始

### Windows 一键安装预览版

从 [GitHub Releases](https://github.com/LeonQin-ai/agent-evolver/releases) 下载 Windows 桌面安装包。

双击 `Light-Agent-Evolver-Windows-x64-Setup.exe`，打开 **Light Agent Evolver**，等待首次数据库初始化，再点左侧「进化记录」。预览包包含原生桌面、控制面和 PostgreSQL。首次聊天在「模型」里配置凭据。

需要 Windows x64、Edge WebView2 Runtime 和 Visual C++ v14 x64 Runtime。预览包当前未做 Authenticode 签名，可核对同目录的 `.sha256`。源码构建产物在 `dist/windows`，安装目录与数据目录独立，卸载保留数据。[构建与安装说明](docs/operations.md#windows-本地预览版)

### Linux 容器部署

[GitHub Packages](https://github.com/LeonQin-ai/agent-evolver/pkgs/container/agent-evolver) 提供 Linux amd64 控制面镜像。使用已有的 PostgreSQL，先在宿主机设置 `DATABASE_URL`，再运行以下命令。

```sh
docker pull ghcr.io/leonqin-ai/agent-evolver:0.1.2-preview
docker run -d --name agent-evolver --network host -e DATABASE_URL \
  ghcr.io/leonqin-ai/agent-evolver:0.1.2-preview
curl -fsS http://127.0.0.1:8085/health
```

控制面只监听回环地址。这里使用 Linux 主机网络，方便同机的 Light Agent 访问。镜像仅包含控制面和 CA 证书，桌面客户端、数据库和代码实验工具需独立部署。[镜像构建与验证](.github/workflows/container.yml)

### 启动

从源码运行需要 Go 1.26.12 和一个可初始化表的 PostgreSQL 库。将 `DATABASE_URL` 设置为实际连接字符串，使用下面的命令在仓库根目录启动。

```sh
go run .
```

控制面默认监听 `127.0.0.1:8085`，在北京时间 03:00 创建每日运行。通过 `GET /health` 检查数据库连通，通过 `GET /v1/runs` 查询运行。可用 `EVOLUTION_TZ` 和 `EVOLUTION_DAILY_AT` 修改计划。[启动与手动运行](docs/operations.md#启动控制面)

<a name="手动跑一次"></a>

[查看触发一次本地运行的完整示例](docs/operations.md#手动跑一次)。

| 平台 | 接入方式 |
| --- | --- |
| Windows | 一键安装预览包或从源码启动控制面，原生桌面展示进化 |
| Linux | 从源码运行控制面和原生 Runtime，Linux x86_64 / KVM 主机可以承载 Firecracker |
| macOS | 从源码运行控制面和原生 Runtime，通过 HTTPS 连接 Linux/KVM 执行节点 |

[三端及 HTTPS 网关配置](sandbox/README.md#windowslinux-和-macos-接入)

## Demo

### Windows 原生桌面实录

**Light Agent 学会了怎样规范标签。** 发布前，`deepseek-flash` 在 Windows 桌面调用 `normalize-label` 工作流时任务失败（`FAILED`）。2026 年 12 月 10 日 22:02（北京时间），Evolver 在每日评估中从 4 个训练样例学到两个步骤，先去掉首尾空格，再转成小写。

| 00:03 · 评估前待启用 | 00:27 · 评估后自动发布 |
| --- | --- |
| [![进化记录中 normalize-label 待启用，尚无每日评估记录](docs/demos/windows-native-deepseek-2026-12-10.png)](docs/demos/windows-native-deepseek-2026-12-10.png) | [![进化记录显示 normalize-label 已启用，独立验证原方案匹配 0/4，候选方案匹配 4/4](docs/demos/windows-native-deepseek-2026-12-10-enabled.png)](docs/demos/windows-native-deepseek-2026-12-10-enabled.png) |

另外 4 个独立验证样例中，原方案匹配 **0/4**，新工作流匹配 **4/4**。Evolver 随后自动签名发布了新工作流。

**01:11 · 回到聊天验证。** 再次调用同一工作流，任务完成（`DONE`）。带首尾空格的「Daily REVIEW」变成了 `daily review`，回复中的 `release_id` 与[本机验收报告](docs/demos/local-windows-deepseek-2026-12-10.json)中的发布 ID 一致。

![Light Agent 聊天中 deepseek-flash 调用 normalize-label，输入带首尾空格的 Daily REVIEW，输出 daily review 和发布 ID](docs/demos/windows-native-deepseek-2026-12-10-chat.png)

[观看 73 秒 Windows 桌面实录](docs/demos/windows-native-deepseek-2026-12-10.mp4)（剪去了部分等待时间）

### 源码进化与自动编译

下面三组终端截图分别来自本地代码实验、GitHub Actions 和 Windows 打包测试。它们各自验证一个环节，使用不同的代码版本。

**候选代码改变了什么？** 从空队列取值时，原代码保留上一次的输出。实验要求清空输出指针。[对比脚本](evaluation/guest/ringbuf/compare_local.py)在临时目录加入预设的 `*out = NULL`，自动编译两个版本，运行同一组 C11 测试。空队列用例从 `FAIL` 变为 `PASS`，其余三项保持通过，总计 **3/4 → 4/4**。

![Light Agent 环形队列原版和候选版编译、链接成功，空队列测试由失败变为通过](docs/demos/ringbuf-candidate-comparison.png)

<details>
<summary>复现本地编译对比</summary>

在仓库根目录运行，使用可信的 [Light Agent 源码](https://github.com/LeonQin-ai/light-agent/tree/4e0ad28f9899496e76fd8c52efca7e0f5000c3ae) 和本机编译器。截图使用 Windows 上的 Zig 0.14.1。有系统 `cc` 时可以省略 `--zig` 及其路径。

```powershell
python evaluation/guest/ringbuf/compare_local.py --source ../light-agent --zig ../light-agent/backend/tools/zig/zig.exe
```

该实验只验证预设的接口变更，保留原始工作区。它不执行模型生成的补丁，也不授权发布。正式候选需经过[隔离评测和独立审批](docs/research.md)。

</details>

**三平台自动编译。** [GitHub Actions 运行记录 #50485703092](https://github.com/LeonQin-ai/agent-evolver/actions/runs/50485703092)对提交 `86ebf58` 执行了 Go 测试、控制面编译和 Light Agent 原生构建验证。下图通过 GitHub CLI 提取这三项结果，Windows、macOS 和 Linux 均通过。

![GitHub Actions 的 Windows、macOS、Ubuntu 三个平台测试和构建步骤全部成功](docs/demos/github-verify-50485703092.png)

**Windows 安装包校验。** 本地打包样例 `local-package-smoke` 只修改了注释。安装包版本号包含源码 ID 的前 16 位，源码归档和安装包的 SHA-256 均与各自记录一致。这个测试包未发布到 GitHub，也不包含上面的队列改动。[自动发版条件](docs/research.md#从每日源码实验自动发布-github-版本)

![本地 Windows 安装包版本与源码 ID 对应，源码归档及安装包校验均为 MATCH](docs/demos/windows-installer-local-check.png)

### 远端 Linux 与 DeepSeek 原生聊天

2026 年 12 月 10 日 21:48（北京时间），远端 Linux 实例使用 `deepseek-flash` 完成了 Light Agent 原生聊天验收。同一条任务在工作流发布前为 `FAILED`。每日调度自动完成学习和独立回放，4 条留出样本全部匹配，工作流签名生效后，重新发送的任务达到 `DONE`。[验收报告](docs/demos/remote-linux-deepseek-2026-12-10.json)

### 复现每日自进化

用 `python -m examples.desktop.retry --help` 查看[桌面文件恢复脚本](examples/desktop/retry.py)的参数。演示使用独立 PostgreSQL 测试 schema 和隔离工作区。对照[进化前后的聊天截图](#桌面每日自进化)，在「进化记录」里核对生效时间、回放样本数和过程归档。

| 复现场景 | 验证入口 |
| --- | --- |
| 日常聊天、每日运行与归档 | [每日使用演示](examples/evolution/daily_usage.py) |
| 样本拟合、独立留出验证、签名启用工作流 | [工作流演示](examples/evolution/learned_workflow.py) |
| 策略自动晋升、回滚与重启恢复 | [策略演示](examples/evolution/strategy.py) |

### 远端实验与发布

控制面通过 HTTPS 提交候选归档给远端 Linux/KVM 网关，执行节点在隔离 Guest 内运行可信套件并返回测量。实验使用 S0–S5 检查点恢复阶段结果，S0 MicroVM 快照可在同一宿主的同一次启动周期内消费一次。[远端执行配置](sandbox/README.md#windowslinux-和-macos-接入)

GitHub Actions 在临时 Linux/KVM 主机验证了冷启动、手动和按需恢复，以及对篡改或重复消费的拒绝。[KVM 实机验收](https://github.com/LeonQin-ai/agent-evolver/actions/runs/47716157952)

签名发布从已审批的源码制品开始。关于两个运行实例如何验证构建签名、持续提供就绪信息以及如何执行真实流量切换，见 [运行实例适配器](deployment/cmd/evolver-origin/README.md) 和 [流量部署](deployment/README.md)。

已通过独立签字的源码候选可自动触发 Windows 安装包构建。GitHub Actions 通过集成测试并核对发布资源后发布预览版本。[自动发版配置](docs/research.md#从每日源码实验自动发布-github-版本)

## 能力与运维

<a name="接入-light-agent"></a>
<a name="在-light-agent-桌面查看进化"></a>
<a name="每日运行与过程记录"></a>
<a name="写入-memory-os"></a>
<a name="每日自动启用文件读取恢复"></a>
<a name="本地发布和回滚"></a>
<a name="自动学习本地工作流"></a>
<a name="在线调整发现策略"></a>
<a name="生成-c11-格式候选"></a>
<a name="研究代码实验和独立签字"></a>
<a name="影子部署灰度和回滚"></a>

| 要做什么 | 文档 |
| --- | --- |
| 接入 Light Agent、检查进化记录与归档、同步验证经验到 Memory OS | [接入与运维](docs/operations.md#接入-light-agent) |
| 配置文件读取恢复，手动发布或回滚 | [每日文件读取恢复](docs/operations.md#每日自动启用文件读取恢复) · [发布和回滚](docs/operations.md#本地发布和回滚) |
| 用训练及留出样本启用工作流学习，或更新诊断阈值 | [工作流](docs/operations.md#自动学习本地工作流) · [发现策略](docs/operations.md#在线调整发现策略) |
| 生成补丁、恢复实验阶段、配置实验预算及独立签字 | [实验与发布](docs/research.md) · [独立评测合同](evaluation/README.md) |
| 启动运行实例、验证构建或接入真实流量 | [部署文档](deployment/README.md) |

## 验证

运行集成测试前，将 `EVOLVER_TEST_DATABASE_URL` 设置为可创建隔离 schema 的测试库。命令在仓库根目录运行。

```sh
go test -mod=readonly -count=1 ./...
go vet -mod=readonly ./...
python -B -m unittest discover -s evaluation -v
cargo test --locked --manifest-path sandbox/Cargo.toml
python -B -m unittest discover -s sandbox/guest -v
python -B -m unittest discover -s sandbox/systemd -v
```

[Verify 工作流](https://github.com/LeonQin-ai/agent-evolver/actions/workflows/verify.yml) 在 Windows、Linux 和 macOS 构建并验证控制面及原生接入，另有真实 Linux/KVM 验收任务。[Go 供应链工作流](https://github.com/LeonQin-ai/agent-evolver/actions/workflows/supply-chain.yml) 核对二进制的提交号与可复现性，归档 SHA-256、SPDX SBOM 和漏洞扫描报告。

## 仓库结构

| 目录 | 职责 |
| --- | --- |
| [internal/controlplane](internal/controlplane/) | Go 控制面、调度、证据、实验、工作流和版本 |
| [cmd](cmd/) | 命令行入口与 Windows 桌面启动器 |
| [sandbox](sandbox/) | Rust Firecracker 执行器、Guest 和 HTTPS 网关 |
| [evaluation](evaluation/) | Python 独立评测器与可信 Guest 套件 |
| [deployment](deployment/) | 平台桥接、流量代理、构建签名和运行实例 |
| [examples/desktop](examples/desktop/) · [examples/evolution](examples/evolution/) · [examples/native](examples/native/) | 桌面演示、进化验收与原生联调 |
| [installer](installer/) | Windows 安装包构建 |
