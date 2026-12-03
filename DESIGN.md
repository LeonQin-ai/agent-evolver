# Agent Evolver

## L4 Autonomous Evolution System — 完整架构设计文档

**项目名称：** Agent Evolver\
**Repository：** `agent-evolver`\
**目标自治等级：** L4 — Autonomous Research & Evolution\
**架构版本：** V1.0\
**设计日期：** 2026-12-01\
**技术栈：** Go + Rust + C11 + Python\
**核心目标：** Agent 自主研究、自主编程、自主学习、自主优化、自主验证和持续进化。

---

# 1. 项目概述

## 1.1 项目定位

Agent Evolver 是一个面向 Agent Runtime 的自主进化系统。

它不只是一个 Reflection Agent，也不只是一个自动代码生成工具，而是一套能够持续观察 Agent 运行状态、自主发现问题、研究解决方案、修改代码、扩展能力、执行实验、评估改进效果并管理版本发布的完整基础设施。

核心目标：

**让 Agent 不仅能够执行任务，还能够持续改进执行任务的系统本身。**

Agent Evolver 包含两个相互关联的进化方向：

### A. Agent Code Evolution

让 Agent 能够自主改进自身代码。

- 自动理解代码仓库。
- 自动分析代码缺陷。
- 自动发现性能瓶颈。
- 自主研究新的算法和架构。
- 自主生成代码补丁。
- 自主修改和重构代码。
- 自动编译和执行测试。
- 自动进行性能优化。
- 自动生成新版本。
- 自动管理版本和回滚。

### B. Agent Capability Evolution

让 Agent 能够持续扩展自身能力。

- 自动积累任务经验。
- 自动分析成功和失败案例。
- 自动生成 Skill。
- 自动创建 Tool。
- 自动优化 Prompt。
- 自动优化 Memory。
- 自动优化 Planner。
- 自动优化 DAG。
- 自动优化多 Agent 协作。
- 自动形成可复用的能力体系。

两条进化主线最终通过统一的 Evolution Engine 协调。

## 1.2 L4 自治等级定义

| 等级 | 能力                              | 自治程度                 |
| -- | ------------------------------- | -------------------- |
| L1 | Experience Learning             | 自动积累经验               |
| L2 | Code & Capability Evolution     | 自动修改代码和能力            |
| L3 | Autonomous Optimization         | 自动实验、评估、发布和回滚        |
| L4 | Autonomous Research & Evolution | 自主研究、自主设计、自主进化进化系统本身 |

L4 的核心能力是：

1. 自主发现尚未被明确指定的问题。
2. 自主研究技术方案。
3. 自主提出算法和架构改进。
4. 自主生成多个候选实现。
5. 自主开展对比实验。
6. 自主选择有效方案。
7. 自主改进 Evolution Engine 自身。
8. 在安全策略约束下持续进化。

L4 不代表无限制自主权限。身份认证、信任根、权限边界和发布策略不能由候选版本自行修改。

---

# 2. 三大项目整体架构

Agent Evolver 不是独立运行的 Agent，而是 Cognitive OS 体系中的自主进化子系统。

整个系统由三个独立项目组成。

| Repository                  | 项目名称                 | 核心定位                 |
| --------------------------- | -------------------- | -------------------- |
| `light-agent`               | Light Agent          | Agent Runtime        |
| `agent-evolver`             | Agent Evolver        | Autonomous Evolution |
| `super-agent-bot-plantform` | Super Agent Platform | Agent Platform       |

## 2.1 Light Agent

Repository: `light-agent`

负责 Agent 的正常运行。

主要职责：

- Agent 生命周期管理。
- Agent 执行引擎。
- 任务调度。
- Tool 调用。
- MCP 接入。
- Skill 管理。
- Memory 管理。
- Agent 协作。
- 上下文管理。
- 执行轨迹采集。
- Runtime 状态管理。

Light Agent 是 Agent Evolver 的主要进化对象。

Agent Evolver 可以在隔离环境中修改 Light Agent 的代码和能力，但不能直接修改生产环境中的运行实例。

## 2.2 Agent Evolver

Repository: `agent-evolver`

负责整个系统的持续进化。

主要职责：

- Experience Collection。
- Failure Diagnosis。
- Autonomous Research。
- Evolution Planning。
- Code Evolution。
- Capability Evolution。
- Architecture Evolution。
- Experiment Management。
- Benchmark Evaluation。
- Candidate Selection。
- Version Management。
- Release / Rollback。

Agent Evolver 自身也属于可进化对象，但受到 Trust Kernel 约束。

## 2.3 Super Agent Platform

Repository: `super-agent-bot-plantform`

负责 Agent 的规模化管理。

主要职责：

- 多租户管理。
- 多飞书平台接入。
- Agent 分发。
- 物理机和虚拟机管理。
- Agent 弹性调度。
- Agent 实例生命周期管理。
- 休眠与唤醒。
- 资源配额。
- 多租户隔离。

Agent Evolver 可以接收平台提供的运行数据，但不应该绕过平台的资源管理和租户权限。

## 2.4 三个项目的关系

```
                 Super Agent Platform
                          |
                  Agent Distribution
                          |
             +------------+------------+
             |                         |
             v                         v
         Light Agent              Agent Pool
             |
             v
       Production Execution
             |
             v
       Execution Traces
             |
             v
        Agent Evolver
             |
       +-----+------+
       |            |
       v            v
   Code Evolution  Capability Evolution
       |            |
       +------+-----+
              |
              v
        Evolution Sandbox
              |
              v
       Build / Test / Benchmark
              |
              v
        Candidate Selection
              |
              v
        Release Manager
              |
              v
        New Light Agent Version
```

三个项目独立维护、独立发布、通过稳定 API 集成。

---

# 3. 总体技术架构

## 3.1 三个核心 Plane

Agent Evolver 与 Light Agent 之间采用控制面和执行面的分离架构。

### Production Plane

负责正常 Agent 任务执行。

组件：

- Light Agent Runtime。
- Agent Orchestrator。
- DAG Scheduler。
- Memory OS。
- Context MMU。
- Tool Runtime。
- Execution Trace。

### Evolution Plane

负责自主进化。

组件：

- Evolution Scheduler。
- Experience Collector。
- Evolution Analyzer。
- Research Agent。
- Architecture Agent。
- Code Agent。
- Capability Agent。
- Experiment Manager。
- Evaluation Engine。
- Evolution Manager。

### Trust & Execution Plane

负责隔离执行和安全控制。

组件：

- Rust Sandbox Runtime。
- Firecracker MicroVM。
- Artifact Registry。
- Policy Engine。
- Trust Kernel。
- Snapshot Manager。
- Release Manager。
- Rollback Manager。

三个 Plane 使用独立身份和权限。

Evolution Agent 不能直接访问 Production Agent 的宿主机权限。

## 3.2 核心架构图

```
                         Agent Evolver
                              |
              +---------------+----------------+
              |               |                |
              v               v                v
        Evolution        Research          Evolution
        Scheduler        Engine            Planner
              |               |                |
              +---------------+----------------+
                              |
                     Evolution DAG
                              |
         +--------------------+-------------------+
         |                    |                   |
         v                    v                   v
    Code Evolution      Capability Evolution   Architecture
         |                    |                 Evolution
         |                    |                   |
         +--------------------+-------------------+
                              |
                       Experiment Manager
                              |
                       Evolution Sandbox
                              |
                    Rust + Firecracker
                              |
                   Build / Test / Benchmark
                              |
                       Evaluation Engine
                              |
                       Candidate Selector
                              |
                       Release Manager
                              |
                     Artifact Registry
                              |
                       Light Agent
                              |
                      Production Pool
```

---

# 4. 核心模块设计

Agent Evolver 划分为 12 个核心模块。

| 模块                   | 职责                   | 技术          |
| -------------------- | -------------------- | ----------- |
| Evolution Scheduler  | 每日和事件驱动调度            | Go          |
| Experience Collector | 收集运行轨迹和指标            | Go + C11    |
| Evolution Analyzer   | 问题识别、失败归因            | Go + LLM    |
| Research Engine      | 自主技术研究               | Go + LLM    |
| Evolution Planner    | 进化目标和 DAG 生成         | Go          |
| Code Evolution       | 代码分析、修改和重构           | Go + LLM    |
| Capability Evolution | Skill、Tool、Prompt 进化 | Go          |
| Experiment Manager   | 实验管理和候选版本管理          | Go          |
| Sandbox Runtime      | 隔离执行                 | Rust        |
| Evaluation Engine    | 测试和 Benchmark        | Python + Go |
| Candidate Selector   | 候选版本选择               | Go          |
| Evolution Manager    | 发布、灰度和回滚             | Go          |

另设三个横向系统：

- Evolution Memory。
- Evolution Policy。
- Trust Kernel。

## 4.1 Evolution Scheduler

负责每日进化和事件驱动进化。

触发方式：

1. Daily Scheduled Evolution。
2. Production Failure Trigger。
3. Performance Regression Trigger。
4. Security Issue Trigger。
5. Capability Gap Trigger。
6. Manual Evolution Trigger。

调度器支持：

- 定时触发。
- 任务优先级。
- DAG 并行执行。
- Worker 资源分配。
- 失败重试。
- 任务恢复。
- 任务取消。
- 幂等执行。

## 4.2 Experience Collector

负责收集生产环境中的 Agent 执行数据。

采集内容：

- Task Input。
- Task Output。
- Execution DAG。
- Tool Calls。
- Tool Results。
- Error Trace。
- Execution Status。
- Resource Usage。
- Latency。
- Token Cost。
- User Feedback。

不要求记录模型内部完整思维链。

重点记录可审计、可复现的执行证据。

## 4.3 Evolution Analyzer

负责发现 Agent 的问题。

问题类型：

| 类型                 | 说明       |
| ------------------ | -------- |
| Planning Error     | 任务规划错误   |
| Context Error      | 上下文缺失    |
| Memory Error       | 记忆检索错误   |
| Tool Error         | 工具调用错误   |
| Skill Error        | 能力不足     |
| Workflow Error     | DAG 执行错误 |
| Recovery Error     | 故障恢复失败   |
| Performance Error  | 性能下降     |
| Architecture Error | 架构瓶颈     |

输出标准化 Diagnosis。

## 4.4 Research Engine

负责自主研究。

研究来源：

- 学术论文。
- 开源项目。
- 技术文档。
- 历史 Issue。
- Git Commit。
- 内部实验数据。
- 既有架构设计。

研究输出：

- Research Report。
- Technical Analysis。
- Architecture Alternatives。
- Experiment Hypothesis。
- Implementation Plan。
- Risk Analysis。

研究结果必须有来源和验证证据。

外部研究内容不能直接成为可信代码或可执行插件。

## 4.5 Evolution Planner

负责将问题转换为可执行的进化任务。

例如：

```
发现 DAG Scheduler 锁竞争
          |
          v
分析问题
          |
          v
研究优化方案
          |
          v
生成候选方案
          |
          +------ Sharded Scheduler
          |
          +------ Work Stealing
          |
          +------ Hierarchical Scheduler
          |
          v
创建实验 DAG
          |
          v
并行验证
```

Planner 负责生成 Evolution DAG，而不是直接执行修改。

---

# 5. Code Evolution

Code Evolution 是 Agent Evolver 的核心功能之一。

## 5.1 代码进化范围

| 类型                   | 能力              |
| -------------------- | --------------- |
| Bug Fix              | 自动分析和修复 Bug     |
| Performance          | 自动性能优化          |
| Refactoring          | 自动重构            |
| Reliability          | 优化超时、重试、恢复      |
| Security             | 安全问题发现和修复       |
| Architecture         | 自动提出架构改进        |
| Testing              | 自动补充测试          |
| Runtime Optimization | 优化 Runtime 执行机制 |

## 5.2 Repository Understanding

Code Agent 必须先建立代码知识索引。

索引包括：

- Symbol Index。
- Function Index。
- Struct Index。
- Call Graph。
- Dependency Graph。
- Test Mapping。
- Architecture Map。
- Git History。
- Issue Mapping。

通过 Context MMU 实现按需代码加载。

不将整个仓库一次性放入模型上下文。

## 5.3 Code Evolution 工作流

```
Repository Scan
      |
      v
Code Understanding
      |
      v
Problem Discovery
      |
      v
Root Cause Analysis
      |
      v
Research
      |
      v
Generate Patch
      |
      v
Git Worktree
      |
      v
Static Analysis
      |
      v
Compile
      |
      v
Unit Test
      |
      v
Integration Test
      |
      v
Performance Test
      |
      v
Candidate Artifact
```

所有源码修改必须在隔离 Git Worktree 中进行。

禁止直接修改生产工作目录。

## 5.4 代码修改权限

| 等级 | 修改范围                             | 权限           |
| -- | -------------------------------- | ------------ |
| C0 | 文档、测试、Benchmark                  | 自动           |
| C1 | Skill Runtime、Tool Adapter       | 自动实验、受策略发布   |
| C2 | Planner、DAG、Memory、Context MMU   | 自动实验，发布审批    |
| C3 | Kernel、Sandbox、权限系统、Trust Kernel | 自动研究和实验，人工批准 |

---

# 6. Capability Evolution

Capability Evolution 负责 Agent 能力增长。

## 6.1 能力分类

| 能力        | 形式                     |
| --------- | ---------------------- |
| Prompt    | Prompt Template        |
| Skill     | Markdown + Metadata    |
| Tool      | Executable / API       |
| Workflow  | DAG Definition         |
| Knowledge | Memory / RAG           |
| Strategy  | Agent Strategy Profile |

## 6.2 Skill Evolution

Skill 生成过程：

```
Execution Episodes
       |
       v
Experience Mining
       |
       v
Pattern Discovery
       |
       v
Procedural Memory
       |
       v
Skill Generation
       |
       v
Schema Validation
       |
       v
Skill Testing
       |
       v
Historical Replay
       |
       v
A/B Evaluation
       |
       v
Capability Registry
```

Skill 必须有明确的输入、输出、适用范围、权限和测试用例。

## 6.3 Tool Evolution

当系统发现某种工具操作反复出现时，可以自动生成 Tool Adapter。

例如：

```
多个 Linux 诊断命令
          |
          v
统一诊断逻辑
          |
          v
qemu_diagnose_tool()
          |
          v
结构化诊断结果
```

Tool 必须经过：

- Schema Validation。
- Parameter Boundary Test。
- Timeout Test。
- Error Handling Test。
- Permission Test。
- Sandbox Test。
- Historical Replay。

## 6.4 Workflow Evolution

Agent Evolver 可以自动调整：

- DAG 粒度。
- Worker 数量。
- Agent Role。
- 任务分配策略。
- Retry 策略。
- Context Loading 策略。
- Debate 轮数。
- Supervisor 调度策略。

所有策略变更必须版本化和可回滚。

---

# 7. Memory Evolution

Memory Evolution 复用 Light Agent 现有 Memory OS。

不重新建立一套与原 Memory OS 并行的长期记忆系统。

## 7.1 记忆分层

| 层级 | 用途             |
| -- | -------------- |
| L0 | 当前进化上下文        |
| L1 | 最近任务、实验和反思     |
| L2 | 长期经验、验证后的策略和知识 |

## 7.2 Evolution Memory 分类

```
Evolution Memory
|
+-- Research Memory
|
+-- Code Memory
|
+-- Capability Memory
|
+-- Experiment Memory
|
+-- Negative Memory
|
+-- Architecture Memory
```

## 7.3 记忆晋升机制

```
Episode
   |
   v
Experience
   |
   v
Lesson
   |
   v
Verified Procedure
   |
   v
Skill / Tool
```

未经验证的模型生成内容不能直接进入长期权威记忆。

记忆必须支持：

- 来源追踪。
- 去重。
- 冲突检测。
- 版本管理。
- 置信度更新。
- 失效和撤销。
- 回滚。

---

# 8. 技术栈和模块边界

Agent Evolver 使用 Go + Rust + C11 + Python。

## 8.1 Go

Go 是 Evolution Control Plane 的主要开发语言。

负责：

- Evolution Scheduler。
- Evolution Manager。
- Evolution Planner。
- Research Agent Orchestration。
- Code Evolution。
- Capability Evolution。
- Experiment Manager。
- Evaluation Coordinator。
- Candidate Selector。
- Release Manager。
- RPC。
- Database。
- Event Bus。

## 8.2 Rust

Rust 负责安全执行边界。

负责：

- Sandbox Runtime。
- Workspace Manager。
- Resource Controller。
- Command Executor。
- Artifact Collector。
- Snapshot Adapter。
- Guest Agent。
- Plugin Execution Boundary。

## 8.3 C11

C11 继续承担 Light Agent 中的稳定 Runtime 机制。

负责：

- Runtime Lifecycle。
- DAG Scheduler。
- Task State Machine。
- Event Loop。
- Context MMU。
- Memory Runtime Adapter。
- Runtime Trace。
- Candidate Runtime Instance Adapter。

不建议让 Go 或 Rust 直接修改 C11 Runtime 的运行内存。

## 8.4 Python

Python 主要用于离线实验和评测。

负责：

- Benchmark。
- Dataset Processing。
- Statistical Analysis。
- Model Evaluation。
- Experiment Analysis。
- Performance Profiling。

Python 进程也必须运行在受控环境中。

---

# 9. API 与协议设计

## 9.1 通信协议

| 通信方向              | 协议                |
| ----------------- | ----------------- |
| Go ↔ Rust         | gRPC + Protobuf   |
| Go ↔ C11          | C ABI / UDS       |
| Go ↔ Light Agent  | gRPC              |
| Guest ↔ Host      | vsock + Protobuf  |
| Agent ↔ Agent     | RPC / Event Bus   |
| Event Persistence | PostgreSQL Outbox |

所有 RPC 统一携带：

- trace_id。
- request_id。
- tenant_id。
- evolution_id。
- idempotency_key。
- deadline。
- protocol_version。

## 9.2 Evolution API

```
type EvolutionEngine interface {
    Collect(
        ctx context.Context,
        req CollectRequest,
    ) (*ExperienceSet, error)

    Analyze(
        ctx context.Context,
        input *ExperienceSet,
    ) (*Diagnosis, error)

    Research(
        ctx context.Context,
        input *Diagnosis,
    ) (*ResearchReport, error)

    Plan(
        ctx context.Context,
        input *ResearchReport,
    ) (*EvolutionPlan, error)

    Execute(
        ctx context.Context,
        plan *EvolutionPlan,
    ) (*Candidate, error)

    Evaluate(
        ctx context.Context,
        candidate *Candidate,
    ) (*EvaluationReport, error)

    Select(
        ctx context.Context,
        candidates []*Candidate,
    ) (*Candidate, error)

    Release(
        ctx context.Context,
        candidate *Candidate,
    ) error

    Rollback(
        ctx context.Context,
        releaseID string,
    ) error
}
```

以上是业务接口定义。实际执行必须由持久化 DAG 管理，不能依赖单个函数的内存状态。

## 9.3 C11 Runtime ABI

```
typedef struct cos_runtime cos_runtime_t;

typedef struct {
    uint64_t evolution_id;
    uint64_t task_id;
    uint32_t event_type;
    uint32_t status;
    uint64_t timestamp_ns;
} cos_evolution_event_t;

int cos_evolution_subscribe(
    cos_runtime_t *runtime,
    void (*callback)(
        const cos_evolution_event_t *,
        void *userdata
    ),
    void *userdata
);

int cos_candidate_create(
    cos_runtime_t *runtime,
    uint64_t candidate_id
);

int cos_candidate_get_state(
    cos_runtime_t *runtime,
    uint64_t candidate_id,
    uint32_t *state
);

int cos_candidate_rollback(
    cos_runtime_t *runtime,
    uint64_t candidate_id
);
```

最终 ABI 需要配套明确内存所有权、线程安全、回调生命周期和 ABI 版本兼容规则。

## 9.4 Rust Sandbox API

```
pub struct SandboxConfig {
    pub cpu_quota: u32,
    pub memory_limit: u64,
    pub disk_limit: u64,
    pub timeout_seconds: u64,
    pub network_policy: NetworkPolicy,
}

pub trait SandboxExecutor {
    async fn create(
        &self,
        config: SandboxConfig,
    ) -> Result<SandboxId>;

    async fn execute(
        &self,
        id: &SandboxId,
        command: ExecutionCommand,
    ) -> Result<ExecutionResult>;

    async fn collect_artifact(
        &self,
        id: &SandboxId,
    ) -> Result<CandidateArtifact>;

    async fn destroy(
        &self,
        id: &SandboxId,
    ) -> Result<()>;
}
```

---

# 10. 仓库目录结构

创建独立仓库：

`agent-evolver`

推荐结构：

```
agent-evolver/
|
+-- README.md
+-- DESIGN.md
+-- Makefile
+-- go.mod
+-- go.work
|
+-- api/
|   +-- proto/
|   |   +-- evolution.proto
|   |   +-- experiment.proto
|   |   +-- artifact.proto
|   |   +-- evaluation.proto
|   |
|   +-- openapi/
|
+-- cmd/
|   +-- evolutiond/
|   +-- evolutionctl/
|   +-- evaluator/
|
+-- internal/
|   +-- scheduler/
|   +-- supervisor/
|   +-- collector/
|   +-- analyzer/
|   +-- research/
|   +-- planner/
|   +-- code_evolution/
|   +-- capability_evolution/
|   +-- architecture_evolution/
|   +-- experiment/
|   +-- evaluator/
|   +-- selector/
|   +-- release/
|   +-- rollback/
|   +-- registry/
|   +-- policy/
|
+-- runtime-adapter/
|   +-- light-agent/
|   +-- c11/
|   +-- protocol/
|
+-- sandbox/
|   +-- rust/
|   |   +-- executor/
|   |   +-- workspace/
|   |   +-- resource/
|   |   +-- seccomp/
|   |   +-- namespace/
|   |   +-- artifact/
|   |   +-- snapshot/
|   |
|   +-- firecracker/
|   +-- images/
|
+-- evolution/
|   +-- code/
|   +-- skill/
|   +-- tool/
|   +-- prompt/
|   +-- workflow/
|   +-- dag/
|   +-- memory/
|   +-- architecture/
|   +-- research/
|
+-- evaluation/
|   +-- benchmark/
|   +-- regression/
|   +-- functional/
|   +-- security/
|   +-- performance/
|   +-- agent_behavior/
|   +-- datasets/
|
+-- migrations/
|   +-- postgres/
|
+-- policies/
|   +-- evolution.yaml
|   +-- release.yaml
|   +-- resource.yaml
|   +-- security.yaml
|
+-- schemas/
|
+-- deployments/
|   +-- docker/
|   +-- firecracker/
|   +-- systemd/
|
+-- configs/
|
+-- tests/
    +-- unit/
    +-- integration/
    +-- chaos/
    +-- security/
    +-- acceptance/
```

---

# 11. 数据库设计

第一版采用：

| 组件         | 用途                   |
| ---------- | -------------------- |
| PostgreSQL | 进化任务、实验、版本、评估和发布元数据  |
| Redis      | 调度缓存、任务租约、限流         |
| S3 / MinIO | 源码制品、日志、数据集、Snapshot |
| Memory OS  | 长期记忆、经验和知识           |

## 11.1 核心数据表

| 表                   | 作用       |
| ------------------- | -------- |
| evolution_runs      | 每日进化轮次   |
| evolution_goals     | 进化目标     |
| evolution_tasks     | DAG 任务节点 |
| evolution_edges     | DAG 依赖   |
| hypotheses          | 改进假设     |
| candidates          | 候选版本     |
| experiments         | 实验记录     |
| evaluations         | 评测指标     |
| artifacts           | 制品和签名    |
| capability_versions | 能力版本     |
| releases            | 发布记录     |
| rollback_records    | 回滚记录     |

关键约束：

1. 每轮进化必须有唯一 ID。
2. 每个任务必须支持幂等执行。
3. 每个候选版本必须关联父版本。
4. 每个 Artifact 必须保存真实 SHA-256。
5. 每次 Release 必须关联完整 Manifest。
6. 每次 Rollback 必须保存原因和恢复证据。
7. 评测结果必须能追溯到 Dataset Version 和运行配置。

PostgreSQL 保存控制面状态，不替代 Memory OS。

---

# 12. 每日 Evolution DAG

采用 Daily Scheduled Evolution 和 Event-triggered Evolution 两种机制。

## 12.1 完整 DAG

```
Daily Trigger
      |
      v
Collect Production Traces
      |
      v
Aggregate Experiences
      |
      v
Problem Discovery
      |
      v
Evolution Backlog
      |
      v
Autonomous Research
      |
      v
Generate Hypotheses
      |
      v
Prioritize Goals
      |
      v
Create Evolution DAG
      |
      +-----------------------------+
      |              |              |
      v              v              v
 Code Evolution  Capability    Architecture
                  Evolution     Evolution
      |              |              |
      +--------------+--------------+
                     |
                     v
              Candidate Integration
                     |
                     v
              Build / Static Analysis
                     |
                     v
              Functional Regression
                     |
                     v
              Agent Behavior Test
                     |
                     v
              Performance Benchmark
                     |
                     v
              Security Evaluation
                     |
                     v
               Candidate Selection
                     |
                     v
               Shadow Deployment
                     |
                     v
                Canary Release
                     |
                     v
               Production Monitor
                     |
               +-----+-----+
               |           |
             PASS         FAIL
               |           |
               v           v
            Promote      Rollback
               |           |
               +-----+-----+
                     |
                     v
              Evolution Memory
                     |
                     v
              Next Evolution
```

## 12.2 四条进化任务线

### Code Evolution DAG

源码扫描 → 缺陷分析 → 根因定位 → 研究 → Patch 生成 → 编译 → 测试 → Benchmark。

### Capability Evolution DAG

任务轨迹 → 经验提炼 → Skill/Tool 生成 → Schema 校验 → 历史回放 → A/B 测试 → 注册。

### Architecture Evolution DAG

性能分析 → 架构瓶颈发现 → 方案研究 → 多候选原型 → 对比实验 → ADR → 架构候选。

### Research Evolution DAG

研究目标 → 论文和源码分析 → 方案提取 → 实验复现 → 结果比较 → 新进化目标。

## 12.3 DAG 节点属性

```
type EvolutionTask struct {
    ID             string
    RunID          string
    Type           string
    DependsOn      []string

    Input          json.RawMessage
    Output         json.RawMessage

    Status         string
    RetryCount     int
    MaxRetries     int

    Timeout        time.Duration
    IdempotencyKey string

    Resource       ResourceBudget
}
```

必须支持：

- DAG 拓扑排序。
- 并行 Worker。
- 节点级 Checkpoint。
- 任务恢复。
- 失败补偿。
- 超时取消。
- 并发候选隔离。
- 资源预算控制。

---

# 13. Evolution Sandbox

Evolution Sandbox 是 Agent Evolver 的安全执行基础设施。

复用现有 Agent Sandbox 的技术规划：

**Go Control Plane + Rust Sandbox + Firecracker MicroVM + KVM。**

## 13.1 Sandbox 架构

```
Agent Evolver Control Plane
             |
             v
       Sandbox Manager
             |
             v
        Rust Runtime
             |
             v
        Firecracker
             |
             v
       Evolution MicroVM
             |
       +-----+------+
       |            |
       v            v
   Code Agent   Capability Agent
       |            |
       +------+-----+
              |
              v
       Build / Test / Research
              |
              v
        Candidate Artifact
              |
              v
       Artifact Registry
```

## 13.2 隔离原则

| 资源         | 策略                    |
| ---------- | --------------------- |
| CPU        | cgroup v2             |
| Memory     | memory.max            |
| Disk       | 独立 RootFS 和 Workspace |
| Network    | 默认拒绝出站                |
| Syscall    | seccomp               |
| Device     | 默认不透传                 |
| Permission | 最小权限                  |
| Secret     | 不注入生产密钥               |
| Workspace  | 每个候选版本独立              |
| Artifact   | Hash 校验和签名            |

## 13.3 Snapshot 机制

定义：

- S0：初始环境。
- S1：源码基线。
- S2：修改后。
- S3：编译完成。
- S4：测试完成。
- S5：制品生成。

区分 MicroVM Snapshot 和 Transaction Snapshot。

前者用于 Guest 状态恢复，后者用于文件、任务状态和外部副作用的一致性管理。

不可信代码不得直接在 Host 执行。

---

# 14. 自动评测系统

Evaluation Engine 必须独立于 Code Agent。

## 14.1 五层评测

| 层级 | 内容                     |
| -- | ---------------------- |
| L1 | Code Quality           |
| L2 | Functional Correctness |
| L3 | Agent Behavior         |
| L4 | System Performance     |
| L5 | Security               |

## 14.2 三类 Dataset

A. Historical Success Dataset：

保证旧版本已有能力不退化。

B. Historical Failure Dataset：

验证新版本是否解决过去的问题。

C. Novel Task Dataset：

测试新任务和未知场景的泛化能力。

## 14.3 核心指标

- Task Success Rate。
- Regression Rate。
- Recovery Rate。
- Tool Reliability。
- Capability Coverage。
- Novel Task Generalization。
- P50 / P95 / P99 Latency。
- Token Cost。
- CPU / Memory。
- Safety Violation。
- Improvement Retention。

## 14.4 候选选择

采用硬门禁 + 多目标优化。

硬门禁失败直接 Reject：

- 编译失败。
- 安全测试失败。
- 关键回归失败。
- 权限违规。
- 关键功能失败。

通过硬门禁后，采用 Pareto Frontier 进行多目标比较。

不同 Agent 类型使用不同权重。

不允许 Code Agent 修改独立评测集和评测阈值来制造虚假提升。

---

# 15. Release Manager

Release Manager 负责候选版本发布。

## 15.1 发布通道

| 通道           | 用途         |
| ------------ | ---------- |
| Experimental | 隔离实验       |
| Candidate    | 候选版本       |
| Shadow       | 不影响用户的影子运行 |
| Canary       | 小规模真实流量    |
| Stable       | 正式版本       |

## 15.2 Release Manifest

```
{
  "release_id": "release-20261202-001",
  "parent_release": "release-20261201-001",

  "runtime": {
    "version": "1.8.3",
    "commit": "actual-commit-sha"
  },

  "capabilities": {
    "skill_bundle": "2.5.0",
    "tool_bundle": "1.7.0",
    "workflow_bundle": "1.4.0"
  },

  "memory": {
    "schema_version": "3",
    "migration_id": "mem-mig-003"
  },

  "evaluation": {
    "regression_passed": true,
    "security_passed": true,
    "benchmark_passed": true
  },

  "release_status": "candidate"
}
```

正式制品必须保存真实 Hash、签名和来源证明。

## 15.3 发布原子性

采用 Immutable Release Manifest + Atomic Active Pointer。

流程：

1. 生成不可变制品。
2. 校验所有制品。
3. 创建完整 Release Manifest。
4. 签名。
5. 启动新实例。
6. 执行健康检查。
7. 切换 Active Release Pointer。
8. 旧实例 Drain。
9. 持续观察 SLO。

回滚时切换回上一版本。

不可逆外部副作用和数据库迁移必须单独处理，不能依赖版本指针回退。

## 15.4 自动回滚

触发条件：

- Runtime 启动失败。
- 关键任务成功率下降。
- P99 延迟严重恶化。
- 内存异常增长。
- 安全违规。
- 数据迁移失败。
- Skill 造成系统性错误。

支持整体回滚和单项 Capability 回滚。

---

# 16. L4 自主研究和 Evolution of Evolution

L4 与 L3 的根本区别，是 Agent Evolver 本身也能成为进化对象。

## 16.1 Autonomous Research

自主发现研究方向：

```
Production Metrics
       |
       v
Identify Bottleneck
       |
       v
Generate Research Question
       |
       v
Research Papers / Repositories
       |
       v
Generate Alternatives
       |
       v
Prototype
       |
       v
Reproduce Experiment
       |
       v
Compare Results
       |
       v
Validated Research Memory
```

## 16.2 Autonomous Architecture Design

Architecture Agent 可以自主提出：

- DAG Scheduler 改造。
- Context MMU 优化。
- Memory 检索算法优化。
- Worker 调度策略优化。
- Snapshot / Rollback 架构优化。
- Agent 通信机制优化。
- Runtime 内存管理优化。

每个架构变更都需要 ADR、原型和对照实验。

## 16.3 Evolution of Evolution

允许 Agent Evolver 自主优化：

- Problem Discovery。
- Hypothesis Ranking。
- Research Strategy。
- Candidate Generation。
- Experiment Scheduling。
- Evaluation Strategy。
- Candidate Selection。
- Resource Allocation。
- Evolution DAG。

但 Trust Kernel 不属于可自主修改范围。

## 16.4 Trust Kernel

```
Trust Kernel
|
+-- Identity Verification
|
+-- Permission Enforcement
|
+-- Artifact Hash Verification
|
+-- Signature Verification
|
+-- Immutable Test Definitions
|
+-- Release Authorization
|
+-- Rollback Control
```

Trust Kernel 负责保证：

- 进化 Agent 不能提升自身权限。
- Candidate 不能签署自己的制品。
- Evaluator 不能修改候选源码。
- Code Agent 不能修改可信评测集。
- Release Manager 不能绕过签名验证。
- 未经授权不能升级生产 Runtime。
- 回滚能力不能被候选版本关闭。

---

# 17. 每日自动进化周期

推荐初期采用以下调度：

| 时间    | 阶段         | 工作内容          |
| ----- | ---------- | ------------- |
| 00:00 | Collection | 汇总当天运行轨迹      |
| 01:00 | Analysis   | 识别问题          |
| 02:00 | Research   | 自主研究          |
| 03:00 | Planning   | 生成进化 DAG      |
| 04:00 | Evolution  | 并行修改代码和能力     |
| 05:00 | Evaluation | 回归和 Benchmark |
| 06:00 | Selection  | 选择候选版本        |
| 07:00 | Release    | 灰度或等待审批       |
| 全天    | Monitoring | 收集新版本反馈       |

这是调度示例，不是强制时间表。

对于持续运行的生产系统，允许多个 Evolution Run 并行，但必须保证实验资源预算、候选版本和数据集隔离。

没有有效改进时，保持原版本，不为了每日更新而强行提交。

---

# 18. 版本管理

建议分别管理四类版本。

| 版本                 | 内容                         |
| ------------------ | -------------------------- |
| Runtime Version    | Light Agent 代码             |
| Capability Version | Skill、Tool、Prompt、Workflow |
| Memory Version     | 记忆 Schema、知识和索引版本          |
| Evolution Version  | Agent Evolver 自身代码和策略      |

所有版本通过 Release Manifest 关联。

必须支持：

- Parent Version。
- Commit SHA。
- Artifact Digest。
- Dataset Version。
- Experiment ID。
- Evaluation Report。
- Release ID。
- Rollback Target。

---

# 19. 安全设计

安全控制贯穿所有进化阶段。

## 19.1 身份隔离

- Production Agent 身份独立。
- Evolution Agent 身份独立。
- Sandbox Guest 身份独立。
- Evaluator 身份独立。
- Release Controller 身份独立。

## 19.2 权限隔离

Code Agent 只能访问实验仓库。

Research Agent 默认只读外部资料。

Evaluator 只能访问候选制品和测试数据。

Release Controller 只能操作授权制品和发布通道。

## 19.3 供应链安全

必须实施：

- Git Commit Verification。
- Artifact Hash。
- Artifact Signing。
- Dependency Scanning。
- SBOM。
- Provenance。
- Reproducible Build。
- Registry Access Control。

## 19.4 进化预算

每次 Evolution Run 都必须定义：

- 最大 Token。
- 最大运行时间。
- 最大 CPU。
- 最大 Memory。
- 最大磁盘。
- 最大 Sandbox 数量。
- 最大候选版本数量。
- 最大并行实验数量。

防止进化任务无限循环消耗资源。

---

# 20. 研发实施路线

建议按照 8 个阶段落地。

| 阶段 | 研发内容                  | 验收目标             |
| -- | --------------------- | ---------------- |
| P1 | Evolution Foundation  | 每日任务调度和恢复        |
| P2 | Experience & Learning | 自动识别失败和经验        |
| P3 | Capability Evolution  | 自动生成并验证 Skill    |
| P4 | Code Evolution        | 自动修改、编译、测试代码     |
| P5 | Sandbox Evolution     | Firecracker 隔离执行 |
| P6 | Autonomous Evaluation | 自动评测和候选选择        |
| P7 | Release & Rollback    | 自动灰度和回滚          |
| P8 | L4 Research           | 自主研究和进化系统自身      |

建议周期：12～16 周，实际以代码复用率和现有模块成熟度为准。

## 20.1 第一阶段：Evolution Foundation

实现：

- Go Control Plane。
- PostgreSQL。
- Evolution Scheduler。
- Evolution Run。
- Evolution Task。
- DAG State Machine。
- Evolution API。

验收：

每天自动创建 Evolution Run，进程重启后能够恢复未完成任务。

## 20.2 第二阶段：Experience & Learning

实现：

- Light Agent Trace Adapter。
- Experience Collector。
- Failure Analyzer。
- Evolution Memory。
- Lesson Extraction。

验收：

从真实任务轨迹中发现重复失败模式。

## 20.3 第三阶段：Capability Evolution

实现：

- Skill Generator。
- Tool Generator。
- Prompt Evolution。
- Workflow Evolution。
- Capability Registry。

验收：

自动生成 Skill，并在历史任务集上完成验证。

## 20.4 第四阶段：Code Evolution

实现：

- Repository Analyzer。
- Code Agent。
- Git Worktree。
- Patch Generator。
- Build Pipeline。
- Unit Test。
- Integration Test。

验收：

Agent 能够在实验分支修改 Light Agent 代码，并完成编译和测试。

## 20.5 第五阶段：Sandbox

实现：

- Rust Sandbox Manager。
- Firecracker Adapter。
- Guest Agent。
- Workspace Manager。
- Resource Controller。
- Artifact Collector。

验收：

候选代码在 MicroVM 中执行，不影响 Host 和 Production Agent。

## 20.6 第六阶段：Evaluation

实现：

- Historical Replay。
- Benchmark Engine。
- Regression Test。
- Security Evaluation。
- A/B Experiment。
- Pareto Selection。

验收：

系统能够自动判断候选版本是否真正优于基线。

## 20.7 第七阶段：Release

实现：

- Artifact Registry。
- Release Manifest。
- Signature Verification。
- Shadow Deployment。
- Canary Deployment。
- Rollback。

验收：

完整版本发布和自动恢复。

## 20.8 第八阶段：L4

实现：

- Autonomous Research。
- Architecture Evolution。
- Population Evolution。
- Evolution of Evolution。
- Trust Kernel。

验收：

系统能够自主发现研究方向、形成技术方案、实现候选方案并完成独立验证。

---

# 21. 第一版验收指标

Agent Evolver 第一版必须完成一个完整的进化闭环。

| 指标                   | 验收要求            |
| -------------------- | --------------- |
| Daily Evolution      | 自动执行每日任务        |
| Trace Collection     | 可采集完整执行证据       |
| Failure Diagnosis    | 自动发现失败模式        |
| Code Evolution       | 能够生成有效 Patch    |
| Capability Evolution | 能够生成有效 Skill    |
| Sandbox Isolation    | Host 与 Guest 隔离 |
| Evaluation           | 自动回归和 Benchmark |
| Candidate Selection  | 自动选择合格候选        |
| Release              | 生成完整 Manifest   |
| Rollback             | 能够恢复上一版本        |
| Recovery             | Worker 崩溃后恢复    |
| Audit                | 进化全过程可追踪        |

最终评价指标：

**Evolution Net Gain**

衡量进化带来的实际收益是否超过进化自身消耗。

不以每日代码提交数、Skill 数量或模型生成代码量作为进化成果。

---

# 22. 最终产品定位

Agent Evolver 是一个独立于 Agent Runtime 的自主进化系统。

三个项目形成完整的 Agent 体系：

**Light Agent**

负责执行任务。

**Agent Evolver**

负责让 Agent 持续进化。

**Super Agent Platform**

负责让 Agent 规模化运行和管理。

最终架构：

```
               Super Agent Platform
                         |
                         v
                    Light Agent
                         |
                 Production Tasks
                         |
                         v
                  Agent Evolver
                         |
        +----------------+----------------+
        |                |                |
        v                v                v
   Self-Coding     Self-Learning     Self-Research
        |                |                |
        v                v                v
   Code Evolution  Capability       Architecture
                   Evolution         Evolution
        |                |                |
        +----------------+----------------+
                         |
                         v
                  Evolution Sandbox
                         |
                         v
                 Evaluation Engine
                         |
                         v
                  Release Manager
                         |
                         v
                   Light Agent
```

**核心设计原则：**

> An Agent should not only execute tasks. It should continuously improve the system that enables it to execute tasks.

> An Evolution System should also be capable of improving its own research, learning, experimentation, and evolution mechanisms.

Agent Evolver 的最终目标不是让 Agent 无限循环地修改自己，而是让整个系统形成一个可观测、可研究、可实验、可验证、可发布、可回滚的持续进化闭环。

---

# 23. 第一版开发优先级

建议第一版先完成以下核心模块：

1. Evolution Scheduler。
2. Experience Collector。
3. Evolution Analyzer。
4. Evolution Planner。
5. Code Evolution。
6. Capability Evolution。
7. Rust Sandbox。
8. Evaluation Engine。
9. Candidate Manager。
10. Release Manager。

优先接入 `light-agent`，实现从真实执行数据到代码和能力改进的闭环。

`super-agent-bot-plantform` 第一阶段只提供 Agent 分发和运行数据接口，不需要深度耦合。

第一版不需要先实现复杂的模型训练、自我修改信任根或全自动架构迁移。

先让 Agent Evolver 真正能够每天完成：

**发现问题 → 自主研究 → 修改代码 → 生成能力 → Sandbox 实验 → 自动评估 → 版本发布或回滚。**

这就是 L4 Agent Evolver 的核心基础设施。

## **设计文档更新后的关键变化**

1. 全部统一使用 `Agent Evolver` 和 `agent-evolver`。
2. `light-agent` 明确为被进化的 Agent Runtime。
3. `super-agent-bot-plantform` 负责上层多租户和 Agent 分发。
4. Agent Evolver 独立部署，不与 Light Agent Runtime 耦合。
5. 新增 Evolution of Evolution 和 Trust Kernel，明确 L4 与 L3 的区别。
6. 统一 Runtime、Capability、Memory、Evolution 四类版本管理。

**下一步建议：直接以这份文档为基础创建&#x20;**`agent-evolver`**&#x20;仓库，先实现 P1：Go Evolution Control Plane、PostgreSQL、Evolution Scheduler 和持久化 DAG。**
