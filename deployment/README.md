# 部署控制器

部署控制器在一个 PostgreSQL 数据库中管理一个发布通道。创建部署前验证候选版本和回退版本的签名。配置的平台负责变更实际流量和提供指标，控制器保存进度，支持服务重启或响应丢失后重试。

## 操作接口

在 `Authorization` 中提供操作员 Bearer token。POST 请求使用 JSON，并通过 `Idempotency-Key` 指定操作键。重放相同操作会返回同一部署的当前状态，复用键但更改内容会返回 409。

| 方法与路径 | 请求体 | 操作 |
| --- | --- | --- |
| `POST /v1/deployments` | `{"candidate":"<sha256>","baseline":"<sha256>"}` | 验证两份制品并请求影子部署。可选 `auto_promote` |
| `GET /v1/deployments/{id}` | | 查看实际阶段、目标阶段、状态版本和健康检查结果 |
| `POST /v1/deployments/{id}/advance` | `{"expected_version":2}` | 通过健康检查后，请求进入下一阶段 |
| `POST /v1/deployments/{id}/rollback` | `{"expected_version":4}` | 恢复回退版本 |
| `GET /v1/deployments/{id}/events` | | 读取最近 100 条部署事件 |

变更请求被接受后返回 202。实际阶段依次为 `pending`、`shadow`、`canary`、`stable`。候选试用期间对应 0%、5%、100% 的用户流量。`rolled_back` 表示平台已经确认恢复回退版本。等待平台确认期间，控制器会使用同一个操作 ID 重试。新变更要等当前操作收到确认。

## 平台接口

生产环境使用 HTTPS。平台与操作员使用独立 token。每个平台 URL 和 Agent Evolver 数据库对应一个发布通道。平台在使用制品前，应通过预先配置的公钥核验清单签名和摘要。签名清单可以通过 Agent Evolver 的 `GET /v1/releases/{id}` 取得。平台必须持久保存已经执行的操作和响应，以便在重启后处理重试。

### 变更请求

`POST /v1/evolver/transitions` 在 `operation_id` 和 `Idempotency-Key` 中发送同一个标识。

```json
{
  "deployment_id": 17,
  "operation_id": "17-3",
  "candidate": "<sha256>",
  "baseline": "<sha256>",
  "expected_phase": "shadow",
  "target_phase": "canary",
  "user_traffic_bps": 500
}
```

平台在应用新操作之前，需原子比较当前阶段和 `expected_phase`。在 `pending → shadow` 时，还需要将服务的实际稳定版本与 `baseline` 比较。重复请求应返回该操作先前保存的结果。影子阶段可以用复制流量采集指标，影子执行应禁用外部写入和其他副作用。回退时，平台恢复 `baseline` 并移除候选流量。应用后返回 HTTP 200 和 `{"operation_id":"17-3","phase":"canary"}`。未收到匹配的确认时，控制器重试原操作。

### 健康测量

`GET /v1/evolver/deployments/{id}/health?since=<RFC3339>` 返回 HTTP 200 和以下字段。测量窗口的起点需要大于等于 `since`。响应必须标明实际测得的候选版本和部署阶段。

```json
{
  "candidate": "<sha256>",
  "phase": "canary",
  "window_start": "2026-12-02T00:00:00Z",
  "observed_at": "2026-12-02T00:00:20Z",
  "ready": true,
  "samples": 80,
  "error_bps": 50,
  "p95_ms": 115,
  "baseline_p95_ms": 105
}
```

至少需要 20 个样本、错误率不超过 1%，且候选 p95 延迟不超过基线的 125%，操作员才可推进阶段。候选未就绪、已观测指标触发阈值、连续三次探针不可用，或影子和灰度阶段十分钟内未积累足够样本时，控制器请求自动回滚。状态变更、调用重试及自动回滚原因都会记录到审计表。

### 自动晋级

默认由操作员请求晋级。启用自动晋级时，同时给 Evolver 设置 `EVOLVER_AUTO_SHADOW_DWELL` 和 `EVOLVER_AUTO_CANARY_DWELL`。两个值均使用正的整秒 Go 时长，例如 `2m` 和 `5m`。操作员在创建部署时另行提交 `"auto_promote":true`。两个时长与部署一起持久化，重启服务或改变默认配置不会缩短已创建部署的等待时间。

控制器在当前阶段的停留时间和本阶段的健康观测均达到该时长后，使用同一套就绪、错误率、延迟和样本量门槛请求下一阶段。影子只能晋级至灰度，灰度只能晋级至稳定。自动请求以 `automatic_advance` 写入审计日志，并通过现有的签名复验、操作 ID 和平台确认应用。自动回滚仍优先。停用这两个环境变量后暂停产生新的自动晋级请求，已经提交的请求继续按原有回执协议处理。操作员仍可按现有健康门槛发起晋级或回退。

## 验证

设置 `EVOLVER_TEST_DATABASE_URL` 并运行 `go test -v ./deployment`。集成测试使用 PostgreSQL 和测试 HTTP 服务，覆盖授权、阶段校验、响应丢失后重试、自动晋级停留时长、健康门槛、自动回滚、签名校验和审计。

## 启动独立平台桥接服务

运行 `go run ./deployment/cmd/evolver-provider`。服务实现上述平台接口，在 PostgreSQL 保存通道和请求回执。先启动制品注册服务，配置平台桥接所需的环境变量，然后在 Evolver 将 `EVOLVER_PLATFORM_URL` 指向平台桥接。

| 环境变量 | 用途 |
| --- | --- |
| `EVOLVER_PROVIDER_DATABASE_URL` | 平台桥接使用的 PostgreSQL 数据库 |
| `EVOLVER_PROVIDER_INITIAL_STABLE` | 第一次初始化时，服务正在使用的稳定制品 ID |
| `EVOLVER_PLATFORM_TOKEN` | 平台桥接验证 Evolver 请求所用的 token |
| `EVOLVER_PROVIDER_RELEASE_PUBLIC_KEY` | Base64 编码的 Ed25519 发布公钥，需独立配置 |
| `EVOLVER_PROVIDER_REGISTRY_URL` | 制品注册集合 URL，以 `/v1/code-releases` 或 `/v1/releases` 结尾 |
| `EVOLVER_PROVIDER_REGISTRY_TOKEN` | 制品注册接口的读取 token |
| `EVOLVER_PROVIDER_DRIVER_URL` | 实际调整流量并提供遥测的平台驱动地址 |
| `EVOLVER_PROVIDER_DRIVER_TOKEN` | 平台驱动所用的独立 token |
| `EVOLVER_PROVIDER_LISTEN` | 默认 `127.0.0.1:8092` |
| `EVOLVER_PROVIDER_TLS_CERT`、`EVOLVER_PROVIDER_TLS_KEY` | 非环回监听所需的证书和私钥 |

内置 HTTP 驱动对实际流量后端使用两条接口。

- `POST /v1/evolver-driver/traffic` 接收 `transition`、已验签的 `baseline` 制品，以及非回退操作的 `candidate` 制品。后端需要按 `Idempotency-Key` 持久化幂等结果、按期望阶段原子变更路由，然后返回 `{"operation_id":"17-3","phase":"canary"}`。对源码制品，后端从注册表读取 `/v1/code-releases/{id}/artifact`，按已验签的 `artifact_sha256` 验证源码归档，并使用受控构建流程生成可部署产物。
- `POST /v1/evolver-driver/health` 接收 `deployment_id`、`candidate`、`baseline`、`phase` 和 `since`，返回前文的健康测量字段。数值由后端实际观测提供。

长时间构建在后端异步进行，并使用操作 ID 去重。桥接仅在后端确认实际流量状态后提交回执。

## 从已预置的运行实例切换实际流量

`go run ./deployment/cmd/evolver-traffic` 启动内置的流量驱动和反向代理。将平台桥接的 `EVOLVER_PROVIDER_DRIVER_URL` 指向流量驱动的控制监听地址，再将业务客户端接到代理的流量监听地址。稳定和候选实例由操作员预先启动，每个实例使用单独、可信且不可变的上游地址。

可使用 `evolver-origin` 校验并启动两个版本的原生可执行文件，对外提供已测量的就绪状态，再将它们注册到流量驱动。同一主机上的多个 Agent Evolver 控制面可分别设置 `EVOLVER_LISTEN`，使用不同的环回端口。 [运行实例适配器](cmd/evolver-origin/README.md)

源码发布可在签名制品之外附加独立的构建签名。签名绑定源码发布 ID、归档摘要、实际可执行文件摘要和目标平台。设置 `EVOLVER_TRAFFIC_BUILD_PUBLIC_KEY` 后，流量驱动在启动和切换源码版本前要求运行实例提供匹配的已签名构建记录。流量驱动按预置的环回或 HTTPS 地址访问可信运行实例，运行实例在本机核对实际启动的可执行文件。对于按清单 ID 注册的声明式能力，仍使用清单摘要校验。

| 环境变量 | 用途 |
| --- | --- |
| `EVOLVER_TRAFFIC_DATABASE_URL` | 保存实际路由状态和幂等回执的 PostgreSQL 数据库 |
| `EVOLVER_TRAFFIC_ROUTES` | 预置版本映射 JSON 文件路径 |
| `EVOLVER_TRAFFIC_STICKY_SEED` | 至少 32 字节的 Base64 密钥，用于验证灰度分桶 Cookie |
| `EVOLVER_PROVIDER_DRIVER_TOKEN` | 平台桥接访问流量控制端口所用的 token |
| `EVOLVER_TRAFFIC_PROBE_TOKEN` | 可选的上游只读探针 Bearer token |
| `EVOLVER_TRAFFIC_BUILD_PUBLIC_KEY` | Base64 编码的 Ed25519 构建公钥。配置后，源码版本的就绪响应必须携带此密钥验证通过的构建签名 |
| `EVOLVER_TRAFFIC_CONTROL_LISTEN` | 默认 `127.0.0.1:8093`，只允许环回地址 |
| `EVOLVER_TRAFFIC_LISTEN` | 默认 `127.0.0.1:8094`，业务流量监听 |
| `EVOLVER_TRAFFIC_TLS_CERT`、`EVOLVER_TRAFFIC_TLS_KEY` | 非环回业务监听所需的证书和私钥 |

```json
{
  "initial_stable": "<稳定版本清单 SHA-256>",
  "releases": {
    "<稳定版本清单 SHA-256>": {
      "url": "http://127.0.0.1:18080",
      "artifact_sha256": "<稳定版本制品 SHA-256>",
      "probe_path": "/ready"
    },
    "<候选版本清单 SHA-256>": {
      "url": "http://127.0.0.1:18081",
      "artifact_sha256": "<候选版本制品 SHA-256>",
      "probe_path": "/ready"
    }
  }
}
```

每个探针接收只读 GET，并在就绪时返回 HTTP 200 和 `{"artifact_sha256":"<制品 SHA-256>"}`。对源码版本，配置的制品摘要必须匹配已签名清单中的 `artifact_sha256`。对声明式能力版本，它须匹配能力清单 ID。

影子阶段只探测候选实例，业务请求继续走基线。灰度由带签名的 Cookie 稳定分配，同一个 Cookie 的用户始终落入同一个分桶。约 5% 的分桶指向候选，每个实际请求只发送到一个上游。稳定阶段全部用户流量切换到候选，回退后切回基线。

测量使用最近一分钟内、本次阶段产生的真实 HTTP 状态和响应时间。影子阶段对比两个探针。灰度阶段只比较实际代理流量的响应头延迟和 HTTP 5xx，样本不足时无法晋升。稳定阶段持续比较探针并检测业务 5xx。测量样本保存在驱动进程的有界内存中，进程重启后重新积累。路由状态、版本条件和回执由 PostgreSQL 保存。当前建议每个业务通道使用一个流量驱动实例，以完整汇总该通道的探针和业务样本。

`go test -v ./deployment -run TestIntegratedSignedCanaryAndRollback` 使用独立 PostgreSQL schema、环回服务和两份测试源码归档。它编译实际可执行文件，使用独立构建密钥签名，启动两个运行实例并测量真实代理请求，随后验证影子、灰度、稳定和自动回滚。对照探针返回相同源码摘要且缺少构建签名时被拒绝。
