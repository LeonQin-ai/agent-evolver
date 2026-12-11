# 实验与发布

从固定的 Git 提交出发，Agent Evolver 将基线和候选送入同一可信评测合同下的隔离执行环境。独立评测方审批证据后，发布操作员签名并登记制品。运行和权限配置见[接入与运维](operations.md)。

## 生成 C11 格式候选

需要 Git 和 `clang-format`。在可信的本地 Light Agent 仓库上运行以下命令，会以当前提交为基线，在临时 Git worktree 生成补丁和检查结果。

```powershell
go run . format-patch -repo ../light-agent -path backend/src/runtime/tasklog.c
```

## 研究、代码实验和独立签字

正式实验需要按 [沙箱说明](../sandbox/README.md) 部署 Linux/KVM 执行机、不可变 Guest 镜像和无特权客户端。候选仅可修改配置中允许的源文件，变更通过临时 Git worktree 检查。以受控的 C11 环形队列为例，见 [Guest 套件](../evaluation/guest/ringbuf/README.md)。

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

直连 DeepSeek 时，研究配置可使用 `{"protocol":"openai","endpoint":"https://api.deepseek.com/chat/completions","model":"deepseek-flash","references":[]}`。`EVOLVER_RESEARCH_TOKEN` 从进程环境提供。控制面请求 JSON 方案并逐项校对提交、文件摘要、可修改范围和参考资料。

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

实验保留基线、候选归档、补丁、执行结果和独立评测报告。合法实验可以得出没有合格候选的结果。演示套件无法覆盖独立安全和权限验收，因此保留失败门禁。正式套件需通过 [评测合同](../evaluation/README.md) 提供真实、独立的观测。

需要每日自动提交代码实验时，将 `EVOLVER_AUTOMATIC_RESEARCH` 指向包含 `trial_config`、`research_config` 和 `artifact_root` 三个绝对路径的 JSON。每日 DAG 完成后，从证据最多的故障类别创建一个研究任务，任务通过 PostgreSQL 租约恢复。操作员可查询 `GET /v1/runs/{id}/research-job`；自动实验产物仍走独立签字和发布。

控制面在创建进化运行时把预算写入 PostgreSQL。可用 `EVOLVER_RUN_MAX_SECONDS` 设置从入队起计算的期限（默认 14,400 秒），也可用 `EVOLVER_RUN_MAX_CANDIDATES`、`EVOLVER_RUN_MAX_SANDBOXES` 和 `EVOLVER_RUN_MAX_ARCHIVE_BYTES` 限制代码候选版本、Sandbox 派发次数和派发归档总字节数（默认 3 个、8 次和 512 MiB）。同一运行至多有一个实验在途。重新领租约时已派发的 Sandbox 仍计入预算，复用已验证的检查点和相同候选计划沿用原有计数。运行进度和每日归档包含预算及已用额度。

自动研究会保留已完成实验的评测摘要。后续请求在同一仓库、研究服务和评测配置下最多携带六条已检查的 `prior_findings`。摘要只含评测和套件摘要、候选数量，以及选中候选的延迟、恢复率和回归率。控制面将原始摘要随计划和架构决策记录固化，发布仍需独立审批。

同一来源的新旧任务时间窗均有至少 20 条耗时样本且 p95 明显恶化时，自动研究可生成带实际样本数的性能目标。研究接口还会收到固定提交上批准文件的 Go/C11 静态索引。可在研究配置中启用 `architecture: true`，要求至少两个可比较原型。自动实验会把候选、基线、评测摘要和来源写入 `architecture-decision.json`，候选仍需独立审批。

实验在 `checkpoints/` 按 S0–S5 写入摘要链，用于恢复输入、基线、补丁、沙箱测量、评测及报告。手动恢复使用相同参数加 `-resume`。配置、评测器或制品摘要不匹配时停止恢复。Linux/KVM 执行节点另外支持同一宿主一次启动周期内的 S0 内存快照，每份快照只恢复一次，恢复时为本次调用分配新输入盘和结果盘。[S0 快照配置](../sandbox/README.md#准备并恢复-s0-microvm-快照)

评测器选出合格候选时，实验生成 `approval.json`。独立评测方复核真实证据后，用自己的 Ed25519 密钥对该文件的原始字节签名，把 Base64 编码的分离签名交给发布操作员。操作者设置 `EVOLVER_EVALUATION_PUBLIC_KEY`、`EVOLVER_RELEASE_SEED` 和预先创建的绝对 `EVOLVER_CODE_RELEASE_DIR`，然后执行：

```sh
agent-evolver publish-experiment -config trial.json -out trial-result -signature approval.sig
```

发布时重新运行评测、校验独立签名，并确认拟发布归档的摘要与评测证据一致。配置同一制品库的控制面通过 `GET /v1/code-releases/{id}` 提供签名清单，通过 `GET /v1/code-releases/{id}/artifact` 提供源码归档。受控构建流程从已验签归档构建目标可执行文件。独立构建签名可以绑定源制品、可执行文件和目标平台。运行实例在启动前校验实际二进制，并通过就绪接口提供签名和制品摘要。[运行实例与独立构建签名](../deployment/cmd/evolver-origin/README.md)

## 从每日源码实验自动发布 GitHub 版本

1. 在 Evolver 设置 `EVOLVER_GITHUB_RELEASE_REPOSITORY=LeonQin-ai/agent-evolver`，用 `EVOLVER_GITHUB_RELEASE_TOKEN` 提供仅对目标仓库具有 Actions 写入权限的令牌。成功签名登记的候选会触发 `main` 上的 `evolved-release.yml`。
2. 通过 HTTPS 代理向 GitHub runner 提供源码制品库的两个 `GET /v1/code-releases/…` 接口。把代理基址和制品库的 Base64 Ed25519 公钥分别写入仓库变量 `EVOLVER_SOURCE_REGISTRY_URL` 和 `EVOLVER_SOURCE_RELEASE_PUBLIC_KEY`。在仓库 Secret `EVOLVER_SOURCE_REGISTRY_TOKEN` 保存与控制面 `EVOLVER_SOURCE_REGISTRY_READ_TOKEN` 一致的独立只读令牌。
3. 要让每日研究在获得独立签名后自动入队，在 `EVOLVER_AUTOMATIC_RESEARCH` 配置中添加 `approval_inbox`，指向一个已存在的绝对目录。独立评测方将 Base64 分离签名写成 `run-<run_id>.sig`。签名对应该次实验的 `approval.json` 原始字节。`GET /v1/runs/{id}/research-job` 的 `source_publication` 可查看候选 ID、触发与重试状态。

独立评测主机可以用系统定时任务运行下面的单次扫描。为该进程设置 `EVOLVER_EVALUATOR_SIGNING_SEED`，并在控制面通过 `EVOLVER_EVALUATION_PUBLIC_KEY` 固定对应公钥。评测主机读取已完成的研究归档，使用自己的可信配置启动新的沙箱复测。候选再次达标、源码及套件摘要一致时才写入签名。控制面收到签名后登记源码并触发 Actions，GitHub 发布结果可在对应工作流运行中确认。

```sh
agent-evolver approve-experiment -config /etc/evolver/independent-trial.json \
  -watch-root /srv/evolver/research -inbox /srv/evolver/approvals
```

Actions 验签并校验源码归档，在固定的 Light Agent 基线提交上应用已批准的 C 源码变更。Windows 构建任务运行控制面和原生集成测试，构建安装器并计算 SHA-256。发布任务验证上传资源的摘要，再把草稿公开为 GitHub 预发布。标签包含完整源码发布 ID，安装包内显示该 ID 的短版本。GitHub 标签指向受信 Evolver 构建提交，发布资源里的 `artifact.tar`、`release.json` 和 `release-provenance.json` 标识安装器实际使用的 Light Agent 源码。

可从 GitHub Actions 手动运行 `Evolved Windows release`，传入已登记的 `source_id` 并关闭 `publish`，验证候选、测试和打包。需要重试时使用同一 `source_id`，发布步骤会核对已有标签和资源摘要。Windows 安装器当前未做 Authenticode 签名。

## 影子部署、灰度和回滚

配置平台桥接、流量驱动、预置制品和实际遥测。在控制面设置 `EVOLVER_PLATFORM_URL`、独立的 `EVOLVER_PLATFORM_TOKEN` 和发布操作员 token 后，可以通过 `/v1/deployments` 创建影子发布。部署状态持久化，健康门禁通过后可由操作员推进至 5% 灰度和稳定。使用 `EVOLVER_AUTO_SHADOW_DWELL` 和 `EVOLVER_AUTO_CANARY_DWELL` 配置观察时间，并在创建部署时提供 `auto_promote: true`，可让健康门禁决定何时推进。指标异常时可自动切回基线。配置源码制品库后，平台部署只接受该制品库的验签结果。[部署配置](../deployment/README.md)
