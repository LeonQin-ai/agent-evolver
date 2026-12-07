# 运行实例适配器

`evolver-origin` 在一个环回地址上启动并代理预先构建的 Light Agent 实例。启动前，它核对可执行文件的 SHA-256，并从读取到的同一份字节创建仅供当前实例使用的副本。后端地址必须空闲，由被启动的程序监听。

运行 `go run ./deployment/cmd/evolver-origin`。用 `EVOLVER_ORIGIN_CONFIG` 指向配置文件，并将流量驱动中该版本的上游 URL 指向 `listen`。

```json
{
  "executable": "/srv/light-agent/v2/light-agent",
  "executable_sha256": "<已审批的可执行文件 SHA-256>",
  "source_artifact_sha256": "<已签名版本清单中的源制品 SHA-256>",
  "build_attestation": "/srv/light-agent/v2/build.json",
  "args": ["serve", "18081"],
  "working_directory": "/srv/light-agent/v2",
  "listen": "127.0.0.1:18080",
  "backend_url": "http://127.0.0.1:18081",
  "backend_health_path": "/v1/routes",
  "environment": {},
  "inherit_environment": []
}
```

`args` 按实际运行时要求填写，子进程直接启动。忽略 `working_directory` 时使用原始可执行文件所在目录。子进程的环境来自显式 `environment` 和 `inherit_environment` 中列出的变量。Windows 进程所需的 `SYSTEMROOT` 由 Go 补齐。

流量驱动使用 `/ready`。每次探针都会实际请求 `backend_health_path`，仅在子进程存活且直接收到 2xx 时返回 `artifact_sha256` 和已校验的 `executable_sha256`。探针不跟随重定向。

### 核验构建签名

受控构建流程从已验签的源发布下载和校验归档，在隔离的构建环境中产出目标可执行文件，再运行构建签名命令。命令从注册表再次验证源发布，并核对本地源码归档的 SHA-256。构建服务保管独立的 `EVOLVER_BUILD_ATTESTATION_SEED`。`EVOLVER_PROVIDER_REGISTRY_URL`、`EVOLVER_PROVIDER_REGISTRY_TOKEN` 和 `EVOLVER_PROVIDER_RELEASE_PUBLIC_KEY` 沿用制品注册配置。

```sh
go run ./deployment/cmd/evolver-attest \
  -release "$RELEASE_ID" -source "$SOURCE_ARCHIVE" -executable "$RUNTIME_BINARY" \
  -target linux/amd64 > build.json
```

构建流程负责实际编译和来源记录，签名工具确认输入归档与签名清单一致，并签署经过构建服务确认的制品摘要。把生成的文件配置为 `build_attestation`，并在 `EVOLVER_ORIGIN_BUILD_PUBLIC_KEY` 固定构建公钥。适配器在启动之前校验签名、摘要和本机目标平台，将签名随 `/ready` 一起返回。兼容既有预置实例时，可以同时省略签名文件和构建公钥。启用了构建验证的流量驱动要求源码版本提供签名。

可用 `EVOLVER_ORIGIN_PROBE_TOKEN` 保护适配器的 `/ready`，同时将流量驱动的 `EVOLVER_TRAFFIC_PROBE_TOKEN` 配成相同值。后端探针需要认证时，使用独立的 `EVOLVER_ORIGIN_BACKEND_HEALTH_TOKEN`。可配置一个受该令牌保护的 `backend_shutdown_path` 作为后端 POST 优雅退出端点，业务代理会拦截此路径。没有 HTTP 退出端点时，适配器使用进程终止信号。Windows 的 Ctrl+Break 仅能送达与适配器共享控制台的子进程组。超过退出窗口后，适配器强制终止子进程。[Microsoft 进程组文档](https://learn.microsoft.com/en-us/windows/console/generateconsolectrlevent)

适配器和后端使用环回 IP 和不同端口。外部客户端经流量驱动接入。生产环境继续保留运行时本身的访问控制。
