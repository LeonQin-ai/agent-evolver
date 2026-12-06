# Firecracker 实验执行器

运行器使用 Rust 启动一次性 Firecracker microVM。通过相同版本的 Jailer 启动 VMM，保留 Firecracker 的默认 seccomp 过滤并禁用虚拟网络设备。冷启动关闭管理 API，快照操作通过宿主的私有 Unix Socket 控制。Guest 只能接触只读内核、只读根文件系统、固定上限的候选输入盘和固定大小的结果盘。宿主结果进程对候选源码不执行任何命令。 [Firecracker Getting Started](https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md) [Firecracker Jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md)

## 安装到执行主机

编译需要 Rust 1.85 或更高版本。运行需要专用的 Linux x86_64 主机、可用的 `/dev/kvm` 和独立的 Firecracker/Jailer 服务身份。使用与实际安装版本匹配的 Firecracker Jailer 和 Linux guest kernel。对于实验主机的 cgroup、更新、审计及监控设置，按 Firecracker 维护文档配置。 [Production Host Setup](https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md)

```sh
cargo build --release --locked
cargo test --locked
python3 -m unittest discover -s guest
python3 -m unittest discover -s systemd
```

在可信构建系统中准备 ext4 根文件系统，在镜像中预装 Python 3.9+ 的 `/usr/bin/python3`、`/usr/bin/mount`、构建工具和离线依赖。将 `guest/evolver-guest` 以 root 所有者、模式 `0755` 安装到 `/usr/local/libexec/evolver-guest`，创建镜像内的 `/work`、`/proc` 和 `/dev` 目录。Kernel 需要内建以只读方式引导 ext4 根盘和访问 virtio 块设备所需的驱动，同时支持 devtmpfs、proc、tmpfs。把受信套件及测试数据固化到 `/opt/evolver`，在镜像的 `/etc/evolver-suite.json` 写入实际的绝对命令路径和参数。

```json
{"argv":["/opt/evolver/bin/run-suite"]}
```

套件在候选目录 `/work/source` 中以非特权账号运行。普通编译或静态检查可以直接返回进程退出码。若用于评估收益，套件应捕获候选的输出并自行发出结构化测量结果，且可信测量与候选代码应通过独立的隔离和校验保持完整性。候选自报测试结果仅适用于探索性实验。压缩包只接受目录和普通文件，包含软链接、硬链接、设备节点、绝对路径或目录穿越的包将被拒绝。

下列配置示意中，路径、用户 ID 和散列均应替换为已部署的值。用 `sha256sum` 获取实际内核和根镜像的值。备好一个目录作为工作区和候选 spool。配置、镜像、内核、两份二进制和工作区由 root 拥有，各祖先目录拒绝组和其他用户写入。候选 spool 直接存放由 `input_uid` 所有的 tar 文件并供独立执行器读取，spool 本身可以由该用户拥有。

```json
{
  "jailer": "/usr/local/bin/jailer",
  "firecracker": "/usr/local/bin/firecracker",
  "jail_base": "/srv/evolver/jails",
  "input_dir": "/srv/evolver/inbox",
  "input_uid": 1201,
  "vmm_uid": 1202,
  "vmm_gid": 1202,
  "kernel": "/srv/evolver/images/vmlinux",
  "kernel_sha256": "<kernel SHA-256>",
  "rootfs": "/srv/evolver/images/rootfs.ext4",
  "rootfs_sha256": "<rootfs SHA-256>",
  "vcpus": 2,
  "memory_mib": 1024,
  "timeout_seconds": 90
}
```

## 让控制面以非 root 身份运行

安装 `evolver-sandbox-proxy` 到 `/usr/local/libexec/evolver-sandbox-proxy`，并安装 `systemd/` 中的两份 unit。将控制面加入 `evolver-submit` 组，把 service 的 `--uid` 改成提交者 UID，并与 Rust 配置的 `input_uid` 保持一致。调整固定 spool 路径和资源限制。示例 unit 的 1280 MiB 服务内存上限对应示例中的 1024 MiB guest。为每个槽分配独立 VMM UID，再启用 `evolver-sandbox.socket`。Socket 认证调用方 UID，只接收合法 tar 文件名，服务端固定运行器、配置和 spool。服务 cgroup 负责在服务超时或退出时回收 VMM。 [systemd socket activation](https://www.freedesktop.org/software/systemd/man/latest/systemd.socket.html)

写入控制面可读的客户端配置。给控制面配置的沙箱可执行文件填写代理路径，配置参数使用该客户端 JSON 文件。控制面使用与服务一致的绝对 spool 路径。

```json
{"socket":"/run/evolver-sandbox.sock","spool":"/srv/evolver/inbox","response_timeout":150}
```

```sh
/usr/local/libexec/evolver-sandbox-proxy run --config /etc/evolver/sandbox-client.json --input /srv/evolver/inbox/candidate.tar
```

独立执行主机也可通过以下命令直接检查 Rust/Jailer 入口。该命令由信任配置的执行主机操作员运行。

```sh
evolver-sandbox run --config /etc/evolver/sandbox.json --input /srv/evolver/inbox/candidate.tar
```

输入 tar 上限 64 MiB，结果捕获套件 stdout 的前 32 KiB。执行器输出单个 JSON 对象，包含 `status`、`duration_ms` 和 `output_truncated`，成功启动并收到套件结果时还包含 `exit_code` 和 `output`。输出需为 UTF-8，结构化结果消费者应拒绝被截断的数据。退出码 0 对应 `passed`、`failed` 或 `timeout`，退出码 1 表示基础设施或协议错误，退出码 2 表示参数错误。缺少 KVM、配置散列不匹配、无完整 Guest 结果，以及 VMM 异常退出均失败关闭。

## 准备并恢复 S0 MicroVM 快照

使用包含最新版 `guest/evolver-guest` 的可信根镜像，并在宿主配置中增加 `"snapshot_dir":"/srv/evolver/snapshots"`。该目录应采用 root 所有、权限 `0700`，每个执行槽使用独立目录。准备操作只由执行主机上的 root 服务或操作员发起。

```sh
evolver-sandbox snapshot-prepare --config /etc/evolver/sandbox.json
evolver-sandbox run --config /etc/evolver/sandbox.json --input /srv/evolver/inbox/candidate.tar
```

准备阶段启动干净 Guest，等可信 init 就绪后在读取候选之前暂停，创建完整 Firecracker 状态与内存快照并原子封存。恢复前核对宿主引导 ID、Firecracker 和 Jailer 二进制、内核、根镜像、vCPU、内存配置和两个快照文件的 SHA-256。运行器为本次调用创建新的输入与结果盘，领取成功后立即消费快照，并在恢复 Guest 前移除 API Socket 的路径。每次准备只允许一次恢复，以保证不同运行从各自启动的 Guest 获取随机状态。快照目录仅供同一 Linux 主机、同一次启动周期使用，磁盘应预留所配置内存及临时副本的空间。 [Firecracker 快照和随机性要求](https://github.com/firecracker-microvm/firecracker/blob/v1.14.0/docs/snapshotting/snapshot-support.md#snapshot-security-and-uniqueness)

配置 `snapshot_dir` 的槽默认要求已准备的快照。连续执行基线和候选验证时，可显式设为 `"snapshot_prepare_on_demand":true`，让执行器在快照缺失时自动准备全新的 Guest。准备、校验和执行共用该次沙箱请求的时限。若现有快照损坏、配置不兼容或运行时退出，执行器返回错误。过期快照可由宿主操作员清理后重新准备。代码实验的 S1–S5 文件与任务恢复由控制面管理。

## 验证真实 microVM

在单独的冒烟镜像中安装 `guest/smoke-suite` 到 `/opt/evolver/smoke-suite`，设为 root 所有和 `0755`。把镜像内套件配置设置为 `{"argv":["/opt/evolver/smoke-suite"]}`，并让相应执行槽的服务端配置引用该镜像。使用已授权的提交者账号运行：

```sh
python3 smoke_kvm.py --sandbox /usr/local/libexec/evolver-sandbox-proxy \
  --config /etc/evolver/sandbox-smoke-client.json --spool /srv/evolver/inbox
```

该命令通过代理发送最小源码包，验证真实 Guest 中的输入投递、执行身份、根盘只读、数据盘权限和无虚拟网卡。`ci_kvm.sh` 还会验证两个独立快照只消费一次、在恢复的 Guest 中读取不同输入，以及不兼容配置和被篡改制品均被拒绝。只有检查全部通过才退出 0。

## Windows、Linux 和 macOS 接入

Windows、macOS 和 Linux 控制面使用同一试验配置。需要远程执行时，在 `trial.json` 中设置 `"sandbox_url":"https://sandbox.example.org"`，并省略 `sandbox_binary`、`sandbox_config`、`sandbox_input_dir`。在控制面设置 `EVOLVER_SANDBOX_TOKEN`，与执行节点的网关凭据一致。控制面向固定的 `/v1/sandbox/run` 上传归档，由 Linux 节点运行绑定的可信套件并返回测量。

在 Linux 执行节点将 `evolver-sandbox-gateway` 安装到 `/usr/local/libexec/evolver-sandbox-gateway`，并安装 `systemd/evolver-sandbox-gateway.service`。使用专用的非 root `evolver-gateway` 账号，使其 UID 与本地代理的 `--uid` 和 Rust 配置的 `input_uid` 一致。候选 spool 应属于该账号且权限为 `0700`。启用服务前，给该账号配置只读可访问的 TLS 证书和私钥，并安全写入包含 32 至 256 个 Base64URL 字符的独立令牌文件。令牌文件仅允许所有者读取。

```json
{
  "host": "0.0.0.0",
  "port": 8443,
  "certificate": "/etc/evolver/tls/fullchain.pem",
  "private_key": "/etc/evolver/tls/private-key.pem",
  "token_file": "/etc/evolver/gateway.token",
  "proxy": "/usr/local/libexec/evolver-sandbox-proxy",
  "proxy_config": "/etc/evolver/sandbox-client.json",
  "spool": "/srv/evolver/inbox",
  "max_concurrent": 1,
  "upload_timeout": 60,
  "run_timeout": 180
}
```

网关使用 TLS 1.2 或更新协议。省略证书和私钥时，仅允许绑定到回环 IP 供本地测试。网关对 `POST /v1/sandbox/run` 校验 Bearer 令牌，只接收声明了 `Content-Length` 的原始 `application/x-tar`，归档上限 64 MiB。网关为每个请求创建独立临时文件，通过固定本地代理提交，处理完成后删除临时归档。有效的本地执行结果以 HTTP 200 原样返回。执行槽用尽返回 HTTP 429，其他传输或代理错误返回相应 HTTP 错误码。远程客户端应将 `sandbox_url` 设为证书覆盖的 HTTPS 主机名和实际端口。

GitHub Actions 的 Verify 工作流在三种系统上构建和测试控制面及 Light Agent 接入。在可访问 KVM 的临时 Linux x86_64 主机上，`bash sandbox/ci_kvm.sh` 会准备测试镜像、启动真正的 Firecracker 并验证隔离。该测试也可通过手动触发 Verify 工作流运行。
