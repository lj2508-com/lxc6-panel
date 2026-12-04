# lxc6-panel

> 纯 IPv6 LXC 管理面板 —— 单二进制面板 + 可替换网络插件 + 命令行工具。
> 系统监控、容器创建/配置/启停/删除、IPv6 地址分配，全部内嵌，服务器零运行时依赖。

面向 **1 核 / 1GB 内存 / 10GB 磁盘** 的小型 VPS：面板常驻约 11 MB 内存，每个 Alpine 容器约 20 MB 磁盘。

项目由三部分组成，可单独使用：

| 组成 | 文件 | 说明 |
|---|---|---|
| **面板** | `webmgr`（Go 单二进制） | Web 界面 + 全部子命令，前端内嵌 |
| **插件** | `plugins/ndp-proxy/`（Bash + Python） | 让容器 IPv6 在上游路由器看来可达，可自行替换 |
| **命令行** | `cli/lxc6.sh`（纯 Bash） | 与面板共用同一插件的 CLI，可选 |

---

## 适配哪些服务商（先看这里）

容器使用**纯公网 IPv6**，能否直接工作取决于服务商如何下发 IPv6。先跑一条命令：

```bash
ip -6 route
```

| 类型 | 特征 | 需要插件 | 说明 |
|---|---|---|---|
| **A 类** | `2400:xxxx::/48 dev eth0 proto kernel` | **需要** `ndp-proxy` | 整段 IPv6 直接挂在网卡上，上游路由器**逐地址**做 NDP 解析。容器地址必须由宿主代替应答，否则外界收不到回包 |
| **B 类** | `2400:xxxx::/64 via fe80::1 dev eth0` | 不需要 | 整段路由到本机 MAC，容器桥接后天然可达 |
| **C 类** | 无全局 IPv6 | 不适用 | 本项目的纯 IPv6 流程无法使用（面板监控仍可用） |

一行判断：

```bash
ip -6 route | grep -q "dev eth0 proto kernel" && echo "A 类：需要插件" || echo "非 A 类"
```

> 初始化向导会自动判断：检测到 A 类时**自动勾选 ndp-proxy 插件**并提示原因。

---

## 特性

- **单二进制**：8.2 MB，前端资源 `go:embed` 内嵌，服务器无需 Go/Node/Python
- **零安装脚本**：`webmgr setup` 一条命令完成初始化
- **纯 IPv6 容器**：容器只有 IPv6 地址，可指定入口/出口
- **插件化网络**：IPv6 打通方式做成插件，换服务商不用改代码
- **完整生命周期**：创建 → 改配置 → 启停 → 删除
- **资源限制可调**：内存、**虚拟内存（swap）**、**CPU 配额**、**上下行带宽**，创建时设定，运行时也能改（前两项热生效）
- **NAT4 可选**：纯 IPv6 容器按需加一条 IPv4 通道（私有 `10.99.0.0/24` + `MASQUERADE` 出口），支持宿主端口 DNAT 映射（`8080:80`、`2222:22/tcp`），默认关闭
- **CLI 与 Web 双入口**：共用同一插件与配置，两边状态一致；CLI 覆盖创建/改配/启停/删除与 NAT4，swap、CPU/带宽、WebSSH、备份为面板独有
- **轻量监控**：CPU/内存/磁盘/负载/服务状态/网络，采集耗时 ~0ms（缓存命中）
- **加载快**：首页 gzip 压缩（~431 KB → ~100 KB）+ ETag，二次打开直接 304
- **三态主题**：自适应（跟随系统）/ 白天 / 黑夜，选择本地保存，刷新不丢
- **中英双语**：中文 / English / 跟随浏览器，可随时切换，动态文案也会翻译
- **网页终端**：浏览器里直接进容器 shell，走 `lxc-attach`，不依赖容器内 sshd
- **容器 SSH**：可选安装 openssh，一键启用/停止，密码可生成、重置、复制
- **账号密码登录**：支持账号密码登录（PBKDF2 加盐），也可继续用 token 访问，二者可并存
- **登录失败限速**：同 IP 10 分钟内失败 5 次锁 60 秒，继续失败逐次翻倍（上限 15 分钟）
- **容器备份**：一键打包为 tar.gz 并可下载/删除；**运行中的容器用 `lxc-freeze` 冻结备份，不断连接**
- **告警**：服务掉线 / 磁盘或内存紧张 / 单容器内存接近上限 / 容器 OOM，阈值可配置，支持 webhook

## 界面

### 概览 —— 系统监控

CPU（含实时曲线）、内存、Swap、磁盘、负载、服务状态、网络地址。

![概览](docs/screenshots/01-overview.png)

### 容器 —— 完整生命周期

创建、启停、改配置（内存热生效 / 磁盘扩容）、删除，点开行看详情与实时资源。

![容器](docs/screenshots/02-containers.png)

### 地址分配 —— IPv6 池视图

在用 / 已注册待用 / 未注册一目了然，可看到下一个可用地址。

![地址分配](docs/screenshots/03-addresses.png)

### 主题 —— 自适应 / 白天 / 黑夜

顶栏右侧三态切换；「自适应」跟随系统深浅色。选择存在浏览器本地，刷新后保持。

| 白天 | 黑夜 |
|---|---|
| ![白天](docs/screenshots/10-overview-light.png) | ![黑夜](docs/screenshots/11-overview-dark.png) |

容器列表在两种主题下同样清晰：

![容器-白天](docs/screenshots/13-containers-light.png)

### 中英双语 —— 自动识别浏览器语言

顶栏语言选择：**自动 / 中文 / English**。选「自动」时按浏览器 `navigator.language` 决定。

- 静态文案、按钮、表头、提示全部翻译
- 动态文案也翻译：`在线 6 天 9 小时` → `up 6d 9h`、`2/2 运行中` → `2/2 running`
- 切换后立即生效，无需刷新；切回中文精确还原原文

### 容器详情 —— 密码 / SSH / 终端

每行展开后可看到 IPv6、内存、磁盘、端口，以及 **root 密码（只给复制按钮，不显示明文）**、SSH 服务状态、进入终端按钮。

---

## WebSSH 网页终端

不用装 SSH、不用开端口，在浏览器里直接操作容器 shell。

- 原理：面板（宿主）→ `lxc-attach` → 容器 `/bin/sh`，由宿主给分配一个 pty
- 前端：xterm.js（已内嵌进二进制，**离线可用**）
- 后端：手写 RFC6455 WebSocket + `script -qfec` 提供真实 TTY，零第三方 Go 依赖
- 鉴权：复用面板 token / 会话 Cookie，未登录无法连接
- 前提：容器处于 **RUNNING**（`lxc-attach` 只能进运行中的容器）

![WebSSH 终端](docs/screenshots/09-terminal.png)

> 终端里是**容器的 root**，不是宿主的 root —— 误操作只影响该容器。

## 容器 SSH（可选）

需要从外部 `ssh` 客户端连接容器时使用。

- 面板「安装 SSH」→ 容器内 `apk add openssh`，配置 `PermitRootLogin yes`、`PasswordAuthentication yes`
- 自动生成 host key，写入 `/etc/inittab` 实现容器重启后自动拉起
- 若容器还没有 root 密码，会自动生成一个并显示复制按钮

连接方式（**IPv6 必须加方括号**）：

```bash
ssh root@2001:db8:abcd::10                  # 默认 22 端口
ssh -p 22 root@[2001:db8:abcd::10]          # 指定端口要方括号
```

> ⚠️ 容器 IPv6 是公网直通的，装好 SSH 后 22 端口对全网开放。密码是 16 位随机串，但仍建议按需开启、或用密钥登录。

## 账号密码登录

首次打开面板可以只用 token 访问；设置账号密码后改用账号密码登录。

| 情况 | 行为 |
|---|---|
| 已设账号密码 | 打开页面弹登录框；顶栏显示 `账号 xxx · 修改密码 · 退出` |
| 未设账号密码 | 用 `?t=token` 访问，并提示「设置账号密码」（可稍后再说） |
| 忘记密码 | 服务器上删掉 `/etc/webmgr.conf` 里 `PASSWORD_HASH` 一行 → 重启 → 用 token 进去重设 |
| 脚本 / CLI | token 始终可用，不受账号密码影响 |

安全实现：

- 密码存 **PBKDF2-HMAC-SHA256**（12 万次迭代 + 16 字节随机盐），配置文件里没有明文
- 会话是 **HMAC-SHA256 签名 Cookie**（HttpOnly，30 天），无服务端会话表
- 登录失败延迟 400ms，降低暴力破解速度
- 删除账号密码后，旧的会话 Cookie 立即失效
- `/etc/webmgr.conf` 权限 600

![登录](docs/screenshots/15-login.png)

---

## 资源限制（内存 / 虚拟内存 / CPU / 带宽）

容器默认只限内存和磁盘。下面这几项在**创建时**和**运行中**都能调：

| 项 | 字段 | 写入位置 | 运行中生效 |
|---|---|---|---|
| 内存 | `mem_mb` | `lxc.cgroup2.memory.max` | ✅ 热生效 |
| 虚拟内存 | `swap_mb` | `lxc.cgroup2.memory.swap.max` | ✅ 热生效 |
| CPU | `cpu_pct`（100 = 1 核，0 = 不限） | `lxc.cgroup2.cpu.max` | ✅ 热生效 |
| 上行带宽 | `net_tx_kbps` | 宿主 veth 的 ingress + `police` | ✅ 即时 |
| 下行带宽 | `net_rx_kbps` | 宿主 veth 的 `root tbf` | ✅ 即时 |

### 为什么要给容器开 swap

宿主有 swap 时，容器默认是 **`memory.swap.max = 0`** —— 一点都用不了，内存一撞上限就被 **OOM kill**（进程直接被杀，不是变慢）。把这个值调大后，瞬时尖峰可以先落到宿主 swap，代理/服务不会断。

```bash
# 面板「编辑配置」里填「虚拟内存」即可，等价于：
lxc.cgroup2.memory.swap.max = 67108864   # 64 MB
```

> 注意：容器里 `free -h` 仍显示 `Swap: 0B`。这是正常的——`memory.swap.max`
> 限制的是「这个 cgroup 最多能用多少宿主 swap」，而不是给容器挂一块 swap 设备。
> 保护是真实生效的，只是 `free` 看不到。

### 带宽限制怎么做的

不是 cgroup 功能，而是用 `tc` 挂在容器对应的**宿主 veth** 上：

```bash
# 下行（外网 → 容器）：宿主 veth 的 egress
tc qdisc replace dev <veth> root tbf rate 1500kbit burst 32768 latency 50ms

# 上行（容器 → 外网）：宿主 veth 的 ingress，超速丢包
tc qdisc replace dev <veth> handle ffff: ingress
tc filter replace dev <veth> parent ffff: protocol all u32 match u32 0 0 \
  police rate 800kbit burst 32768 drop
```

- veth 名每次启动都会变（`vethXXXXXX`），面板通过容器内 `/sys/class/net/eth0/iflink`
  反查宿主侧网卡，所以重建容器也能重新找到
- 限制值存在容器的 `webmgr.meta` 里，容器启动后由启动流程自动重挂
- 需要宿主装有 `tc`（`iproute2`，Debian 默认有）；没有时面板会直接拒绝并提示

> ⚠️ 如果你绕过面板手动 `lxc-start`，带宽限制不会自动挂上 —— 用面板或 `webmgr boot` 启动即可。

> 💡 **开了 swap 之后记得调 swappiness**：默认 `100` 会优先换出匿名页，对常驻服务不友好。
> 建议 `vm.swappiness = 10`（swap 当保险，不当日常内存用）：
>
> ```bash
> echo 'vm.swappiness = 10' > /etc/sysctl.d/99-webmgr-swap.conf
> sysctl -p /etc/sysctl.d/99-webmgr-swap.conf
> ```

### 查看当前限制

```bash
lxc-cgroup -n <容器> memory.max        # 内存
lxc-cgroup -n <容器> memory.swap.max   # 虚拟内存
lxc-cgroup -n <容器> cpu.max           # CPU（"50000 100000" = 0.5 核）
```

---

## NAT4（给容器一条 IPv4 通道）

容器本身是**纯 IPv6** 的。有些软件（Docker Hub、部分 apt 源、某些 API）只认 IPv4，
或者你想让容器里的 Web 服务能被还没上 IPv6 的人访问 —— 这时可以按需给容器加一条 IPv4 通道。

**默认关闭**：没有 IPv4 就没有 IPv4 攻击面。需要时在创建或编辑里勾一下即可。

### 它是怎么工作的

宿主在 `lxcbr6` 上加一个私有网关，容器在私有网段里拿一个 IPv4，出网走 `MASQUERADE`：

```
容器 10.99.0.x  ──┐
                  ├─ lxcbr6 (10.99.0.1/24) ── MASQUERADE ── eth0 (公网 IPv4)
其他容器 10.99.0.y ┘
```

| 项 | 值 |
|---|---|
| 私有网段 | `10.99.0.0/24` |
| 网桥网关 | `10.99.0.1/24`，加在 `lxcbr6` 上 |
| 地址池 | `10.99.0.2` – `10.99.0.254`，面板自动挑空闲的 |
| 容器侧 | `lxc.net.0.ipv4.address = 10.99.0.x/24` 和 `lxc.net.0.ipv4.gateway = 10.99.0.1` |
| 出口 | `iptables -t nat -A POSTROUTING -s 10.99.0.0/24 ! -d 10.99.0.0/24 -j MASQUERADE` |
| 转发 | `FORWARD -i lxcbr6 -j ACCEPT` 和 `FORWARD -o lxcbr6 -d 10.99.0.0/24 -j ACCEPT` |

### 端口映射（外网 → 容器）

只有出口的话，容器能出去但外面进不来。需要对外提供服务时填端口映射：

```
18080:80           宿主 18080 → 容器 80（tcp + udp 都映射）
2222:22/tcp        只映射 tcp
5353:53/udp        只映射 udp
18080:80,2222:22   多条用逗号分隔
```

每个容器在 nat 表里有一条**独立链**，名字是 `WM4` + 容器名 sha256 的前 8 位
（比如 `WM4a1b2c3d4`）。这样做是因为 iptables 链名上限只有 28 字符，
容器名可能更长，直接用名字会失败。

```bash
# 等价于面板里填 18080:80
iptables -t nat -N WM4a1b2c3d4
iptables -t nat -A WM4a1b2c3d4 -p tcp --dport 18080 -j DNAT --to-destination 10.99.0.2:80
iptables -t nat -A WM4a1b2c3d4 -p udp --dport 18080 -j DNAT --to-destination 10.99.0.2:80
iptables -t nat -A PREROUTING -j WM4a1b2c3d4
```

### 生命周期

- **首次开启**：面板从地址池分配 IPv4 写进容器配置，**需要重启容器**才拿得到地址
- **之后调整端口**：iptables 规则立即重建，不用重启（容器已经在私有网段里了）
- **容器启动时**：由启动流程按 `webmgr.meta` 里的记录自动重挂规则
  （iptables 规则不持久化，重启宿主会丢，所以每次启动都重建一遍）
- **删除容器时**：自动摘掉跳转、清空并删除它的链，不会留垃圾规则

> ⚠️ 和带宽限制一样：绕过面板手动 `lxc-start` 不会重挂 NAT4 规则，用面板或 `webmgr boot` 启动。

> ⚠️ 端口映射会**抢走**宿主该端口。DNAT 在 `PREROUTING` 先命中，宿主的入向流量会被整体改指向容器，
> 宿主自己的服务反而收不到请求。最典型的是**映射 22 会导致你无法再新建 SSH 连接登录宿主**
> （已有会话还在，但一旦断开就进不来）。映射前先确认该端口宿主没在用，避开 22/80/443/8099。

### 从宿主机自己访问不通（正常现象）

端口映射挂在 `PREROUTING`，而本机发起的连接走 `OUTPUT` 链，根本不经过 `PREROUTING`。
所以在服务器上 `curl 127.0.0.1:18080` 会失败，但外部机器访问是正常的。

要验证，造一个不同网段的客户端：

```bash
ip netns add n4c
ip link add v4a type veth peer name v4b
ip link set v4b netns n4c
ip addr add 10.50.0.1/24 dev v4a && ip link set v4a up
ip netns exec n4c ip addr add 10.50.0.2/24 dev v4b
ip netns exec n4c ip link set v4b up
ip netns exec n4c ip route add default via 10.50.0.1
ip netns exec n4c wget -qO- http://<宿主公网IP>:18080/    # 应返回容器里的服务
ip netns del n4c && ip link del v4a
```

同一网段内的**另一个容器**访问也会失败：DNAT 只改目标不改源，容器的回应经二层直接回给对端、
绕过宿主 conntrack，对端看到源地址不匹配就丢弃。真实外部客户端不受影响。

### 依赖

需要宿主有 `iptables` 和 `net.ipv4.ip_forward = 1`（面板会自动写这个 sysctl）：

```bash
apt install -y iptables
sysctl -w net.ipv4.ip_forward=1
```

没有 iptables 时，创建/编辑里勾 NAT4 会被直接拒绝并提示，不会留下半配置状态。

### 手工排查

```bash
ip -4 addr show lxcbr6                                  # 应该有 10.99.0.1/24
iptables -t nat -S | grep -E 'WM4|MASQUERADE'           # 出口与各容器的链
iptables -t nat -S PREROUTING | grep WM4                # 必须有到 WM4xxx 的跳转，否则端口映射不生效
iptables -t nat -S WM4xxxxxxxx                           # 某个容器的 DNAT 规则
lxc-attach -n <容器> -- ip -4 addr show                  # 容器里应该有 10.99.0.x
lxc-attach -n <容器> -- wget -qO- http://api.ipify.org   # 拿到公网 IPv4 就说明出口通了
```

> 面板默认监听 `8099`（`/etc/webmgr.conf` 里的 `LISTEN`）。若你在 `8080` 上试 API 得到
> `Cannot POST ...`，那多半是别的服务（比如 docker-proxy）占着 8080，不是面板。

---

## 容器备份

面板「容器详情 → 备份」可以：

- **导出当前容器**为 `tar.gz`（含 config、磁盘镜像、元数据），存到 `/var/lib/webmgr/exports/`
- **下载**已有备份、**删除**备份

运行中的容器也能备份：面板会 `lxc-freeze` → 打包 → `lxc-unfreeze`。
冻结期间进程不响应请求，但**TCP 连接不会被重置**，解冻后继续跑。

> 备份**自动轮转**：只保留最近 **3** 份，且总占用不超过 **5 GB**，超出自动删最旧的。
> 面板里能看到当前占用与上限。

---

## 告警

面板每 5 秒采集一次，顺带评估告警，顶部会出现红/黄条：

| 告警 | 级别 | 条件 |
|---|---|---|
| 服务未运行 | crit | 非 `active`/`running`（未安装的跳过，`lxc-*` 容器 unit 也跳过） |
| 磁盘紧张 | crit | 使用率 ≥ 阈值（默认 90%） |
| 内存紧张 | warn | 使用率 ≥ 阈值（默认 90%） |
| 单容器内存偏高 | warn | 容器内存 ≥ 85% 的 `memory.max`（在 OOM 之前提醒你） |
| 容器 OOM | warn | cgroup `memory.events` 的 `oom_kill` > 0 |

阈值可改（默认 90）：

```ini
# /etc/webmgr.conf
ALERT_DISK_PCT=85
ALERT_MEM_PCT=85
ALERT_WEBHOOK=https://your-endpoint/hook   # 可选
```

webhook 只在**告警集合发生变化**时推送一次，避免刷屏。Payload：

```json
{"time":"2026-12-02T14:00:00+08:00","host":"myhost","count":1,
 "alerts":[{"level":"crit","code":"svc:webmgr","msg":"服务 webmgr 未运行（inactive）"}]}
```

---

## 初始化向导

**不需要任何命令行参数**：直接运行 `webmgr`，浏览器打开页面即自动检测环境并引导配置。

### 第 1 步 · 环境检查

依赖、root 权限、系统信息、IPv6 前缀自动探测；缺失项直接给出修复命令。

![初始化-环境检查](docs/screenshots/04-setup-check.png)

### 第 3 步 · 网络与插件

自动探测 IPv6 前缀；检测到「逐地址 NDP 解析」型服务商时会**自动勾选 ndp-proxy 插件**并说明原因。

![初始化-网络配置](docs/screenshots/05-setup-network.png)

> 截图使用演示数据（`2001:db8:abcd::/48`，RFC 3849 文档专用前缀），不含任何真实服务器信息。

---

## 快速开始（零参数）

**直接运行，剩下的交给网页向导：**

```bash
apt-get update && apt-get install -y lxc e2fsprogs curl tar iproute2 util-linux

curl -fsSL -o /usr/local/bin/webmgr \
  https://github.com/<you>/webmgr/releases/latest/download/webmgr-linux-amd64
chmod +x /usr/local/bin/webmgr
webmgr                      # 不加任何参数
```

浏览器打开 `http://<服务器IP>:8099/`，页面会自动检测环境并进入**初始化向导**：

| 步骤 | 内容 |
|---|---|
| 1 · 环境检查 | 依赖是否齐全、是否 root、系统信息、IPv6 前缀探测 |
| 2 · 面板设置 | 标题、监听地址、访问令牌（**留空自动生成 32 位**） |
| 3 · 网络 | IPv6 前缀、网桥、网关、**自动检测并建议网络插件**、容器默认规格 |

点「开始初始化」后自动完成：建网桥 → 开 IPv6 转发 → 写配置 → 下载 Alpine 模板 → 调用插件 setup。

完成后浏览器自动获得令牌 cookie，直接进入面板。

> 已初始化过？再次打开页面直接进面板，不会重复引导。

### 1. 安装依赖（Debian / Ubuntu）

```bash
apt-get update
apt-get install -y lxc e2fsprogs curl tar iproute2 util-linux
```

### 2. 下载并初始化

```bash
# 从 Release 下载对应架构
curl -fsSL -o /usr/local/bin/webmgr https://github.com/<you>/webmgr/releases/latest/download/webmgr-linux-amd64
chmod +x /usr/local/bin/webmgr

# 初始化：建网桥、开 IPv6 转发、写配置、下 Alpine 模板
webmgr setup

# 启动（前台）
webmgr

# 或装成系统服务
webmgr setup --systemd
```

- **先看这个** → [docs/architecture.md](docs/architecture.md)（面板与插件的关系）
- **按 VPS 类型选方案** → [docs/deployment.md](docs/deployment.md)（A/B/C 类 IPv6 场景）

---

## 命令

```bash
webmgr                      # 启动面板（读 /etc/webmgr.conf）
webmgr setup [选项]          # 初始化
webmgr service install      # 装为 systemd 服务
webmgr service remove       # 移除服务
webmgr boot                 # 启动所有 start.auto=1 的容器（开机自启用）
webmgr version
webmgr help
```

### setup 选项

| 选项 | 说明 |
|---|---|
| `--systemd` | 初始化后顺便装服务 |
| `--plugin <路径>` | 启用网络插件 |
| `--token <串>` | 设置访问令牌（**强烈建议**） |
| `--listen <地址>` | 默认 `0.0.0.0:8099` |
| `--prefix <前缀>` | IPv6 前缀，留空自动探测 |
| `--bridge <名字>` | 容器网桥，默认 `lxcbr6` |
| `--gw <地址>` | 容器网关，默认 `fe80::1` |

---

## 插件：让容器的 IPv6 真正可达

面板本身**不关心** IPv6 怎么打通。它只调用一个插件：

```
<plugin> register   <ipv6>
<plugin> unregister <ipv6>
<plugin> status
<plugin> setup
```

环境变量传入上下文：`WM_ACTION` `WM_IP` `WM_NAME` `WM_BRIDGE` `WM_PREFIX`

**是否需要插件？**

```bash
ip -6 route
# 2400:xxxx::/48 dev eth0 proto kernel  → 需要（逐地址 NDP 解析型）
# 2400:xxxx::/64 via fe80::1 dev eth0   → 不需要（整段路由到本机）
```

仓库自带 `plugins/ndp-proxy`，用于第一种情况：

```bash
cp -r plugins/ndp-proxy /usr/local/lib/webmgr/plugins/
chmod +x /usr/local/lib/webmgr/plugins/ndp-proxy/webmgr-plugin.sh
/usr/local/lib/webmgr/plugins/ndp-proxy/webmgr-plugin.sh setup
webmgr setup --systemd --plugin /usr/local/lib/webmgr/plugins/ndp-proxy/webmgr-plugin.sh
```

换成自己的实现（桥接、nftables……）只需实现这 4 个命令，配置指过去即可，**Go 代码零改动**。

---

## CLI（可选）

`cli/lxc6.sh` 是纯 Bash 的命令行工具，与面板共用同一个插件：

```bash
install -m 0755 cli/lxc6.sh /usr/local/bin/lxc6

lxc6 setup
lxc6 list
lxc6 new web1 --mem 256 --disk 800 --start --auto
lxc6 set web1 --mem 512                       # 内存热生效

# NAT4：给容器加 IPv4 出口 + 端口映射
lxc6 new web2 --nat4                          # 只开出口
lxc6 new web3 --nat4 --nat4-ports 18080:80    # 出口 + 宿主 18080 转发到容器 80
lxc6 set web3 --nat4 off                      # 关闭并摘掉规则
lxc6 set web3 --nat4-ports 2222:22/tcp        # 改端口映射（会自动启用）
lxc6 info web3                                # 查看分到的 IPv4 与端口

lxc6 del web1 --yes
```

---

## 配置

`/etc/webmgr.conf`（`webmgr setup` 自动生成）：

```ini
TITLE=webmgr 控制台
LISTEN=0.0.0.0:8099
TOKEN=                      # 留空则不鉴权，公网部署务必设置
BRIDGE=lxcbr6
CONTAINER_GATEWAY=fe80::1
IPV6_PREFIX=                # 留空自动探测
LXCDIR=/var/lib/lxc
NDPCONF=/etc/ndp-responder.conf
TEMPLATE=/var/lib/lxc/.alpine-rootfs.tar.gz
NETWORK_PLUGIN=             # 留空 = 不用插件
PLUGIN_ENABLE=1
DEFAULT_MEM_MB=192
DEFAULT_DISK_MB=500
SERVICES=docker,fail2ban,ssh
DOCKER_CONTAINERS=
# 告警（可选）
ALERT_DISK_PCT=90            # 磁盘使用率阈值 %
ALERT_MEM_PCT=90             # 内存使用率阈值 %
ALERT_WEBHOOK=               # 告警变化时 POST 到这里

# ---- 以下几项由面板自动写入，一般不用手改 ----
# 账号密码：设置后改用账号密码登录（PASSWORD_HASH 是 PBKDF2 结果，不是明文）
USERNAME=
PASSWORD_HASH=
# 会话 Cookie 的签名密钥；留空时首次启动自动生成 32 字节随机值
SESSION_SECRET=
```

> `TOKEN`、`USERNAME`/`PASSWORD_HASH` 两种登录方式可以并存：脚本和 CLI 始终用 token，
> 浏览器用账号密码。忘记密码时删掉 `PASSWORD_HASH` 那一行再重启，即可回到 token 登录重设。

完整字段见 [examples/webmgr.conf.example](examples/webmgr.conf.example)。

---

## 自行编译

```bash
# 本机
make build            # 输出 build/webmgr-$(OS)-$(ARCH)

# 交叉编译（多架构）
make release          # 一次产出 linux/darwin/windows × amd64/arm64

# 或直接用 go
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o webmgr .
```

### 用 GitHub Actions 自动构建（可选）

打 tag 时自动编译 5 个平台并发 Release 的配置放在
[`ci/release.workflow.yml`](ci/release.workflow.yml)，需要时复制到
`.github/workflows/release.yml` 即可启用：

```bash
mkdir -p .github/workflows
cp ci/release.workflow.yml .github/workflows/release.yml
git add .github/workflows/release.yml
git commit -m "ci: enable release workflow"
git push
```

---

## 安全须知

- **登录失败限速**：同一 IP 10 分钟内失败 5 次锁定 60 秒，继续失败逐次翻倍（最长 15 分钟）；
  锁定期间即使密码正确也会被拒。成功登录立即清零计数
- **接口鉴权**：除 `/api/health`（只回 `{"ok":true}`）与 `/api/auth/status`（登录页判断用）外，
  所有 `/api/*` 都要求 token 或会话 Cookie；未登录时 `/api/auth/status` 不返回用户名
- **会话 Cookie 为 HMAC-SHA256 签名**，伪造无效；改密码后旧 Cookie 立即失效

1. **务必设置 `TOKEN`**，否则任何能访问 8099 端口的人都能管理你的容器
2. 更安全：只监听 `127.0.0.1`，通过 SSH 隧道访问
   ```bash
   ssh -L 8099:127.0.0.1:8099 root@your-server
   ```
3. 面板具备启停/删除容器能力，等同于部分服务器控制权
4. systemd 单元**不要**加 `ProtectSystem=strict` / `NoNewPrivileges=true` / 过小的 `MemoryMax`
   —— LXC 需要挂载 cgroup 与 rootfs，否则容器无法启动

---

## 卸载

```bash
webmgr service remove      # 停服务并删除 webmgr.service + webmgr-boot.service
rm -f /usr/local/bin/webmgr
rm -f /etc/webmgr.conf
rm -rf /var/lib/webmgr            # 备份导出目录
rm -rf /usr/local/lib/webmgr      # 插件目录
```

**以下不会被自动删除**，按需自行处理：

| 内容 | 说明 |
|---|---|
| `/var/lib/lxc/<容器>` | 容器数据；要删先用面板或 `lxc-destroy` 逐个销毁 |
| 网桥 `lxcbr6` | 仍有容器在用时不要删；确认无容器后 `ip link del lxcbr6` |
| `ip6tables` 的 FORWARD 规则 | `ip6tables -D FORWARD -i lxcbr6 -j ACCEPT`（进、出各一条） |
| `/etc/sysctl.d/99-webmgr-ipv6.conf` | IPv6 转发持久化配置 |
| `/etc/ndp-responder.conf` 与 `ndp-responder.service` | 属于网络插件，由插件自己管理 |
| `lxcbr0` / `lxc-net.service` | 属于 LXC 自身，与本项目无关，删了也会被 LXC 重建 |

---

## 目录结构

```
.
├── main.go            HTTP 服务、采集、路由
├── settings.go        配置解析
├── plugin.go          插件调用层
├── create.go          容器创建（含 procps 自动安装）
├── config.go          容器配置读写
├── delete.go          容器删除
├── auth.go            账号密码登录（PBKDF2 + 会话 Cookie）
├── passwd.go          容器 root 密码生成/重置
├── ssh.go             容器内 openssh 安装/启停
├── term.go            WebSSH（手写 WebSocket + pty）
├── netlimit.go        带宽限制（tc 挂宿主 veth）
├── nat4.go            NAT4 出口与端口映射（iptables）
├── setup.go           setup / service 子命令
├── boot.go            开机自启
├── indexcache.go      首页 gzip + ETag
├── web/index.html     前端（内嵌，含主题/双语/xterm）
├── plugins/ndp-proxy  网络插件示例
├── cli/lxc6.sh        Bash CLI
├── examples/          配置示例
└── docs/              架构与部署文档
```

---

## 免责声明

本项目按「现状」提供，不附带任何明示或暗示的担保（详见 [LICENSE](LICENSE)）。

**请特别注意以下风险：**

- 面板可以**删除容器**、**启停服务**、**修改系统网络配置**（网桥、IPv6 转发、NDP 代理），这些操作**不可逆**
- 容器数据保存在宿主机上的镜像文件中，**删除容器会连同数据一起删除**
- 涉及网络的操作（建网桥、开启转发、NDP 代理应答）可能影响**正在运行的其他服务**，请先在测试环境验证
- 正式使用前请**自行备份**容器数据与配置文件，并准备好回滚手段
- 作者不对因使用本工具造成的任何直接或间接损失承担责任

> 建议先在测试 VPS 或快照环境完整跑通一遍，再部署到生产。

---

## License

[MIT](LICENSE)
