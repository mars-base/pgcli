---
title: "离线镜像服务器"
description: "在联网主机导出全部容器镜像，用 pg http 提供静态 HTTP 服务，供隔离机房按 pgcli_images 清单加载"
weight: 17
---

隔离机房的安装只需要两件事：一份放在局域网上的镜像 tar 包目录，以及指向它的
`pgcli_http_url`。仓库里的 `scripts/export-images.sh` 负责第一步：从
`docs/images.md` 或 Ansible 的 `pgcli_images` 变量读取清单，逐个拉取并导出为
`docker-archive` tar 包，文件名与离线清单完全一致。`pg http` 负责第二步。

```text
联网主机                                   隔离机房
export-images.sh ──▶ /srv/offline-images ──HTTP──▶ pgcli_http_url
  （podman pull/save）      （pg http）              （load 进 podman）
```

## 导出镜像

脚本默认读取 `docs/images.md` 的镜像表，导出到仓库下的 `images/`：

```bash
./scripts/export-images.sh
```

**推荐用 Ansible 清单作为来源**，这样 tar 文件名直接取自 `pgcli_images[].archive`，
不会和 playbook 消费的文件名出现偏差：

```bash
# 有实际的 group_vars/all/main.yml 时用它，否则用 main.yml.example
./scripts/export-images.sh --ansible ansible/group_vars/all/main.yml -o /srv/offline-images
```

两种来源都解析出 55 个镜像，且镜像到文件名的映射一致。常用参数：

| 参数 | 说明 |
|------|------|
| `--manifest FILE` | 改用其它 Markdown 镜像表（与 `--ansible` 互斥） |
| `--ansible FILE` | 从 Ansible group_vars 的 `pgcli_images` 读取，使用其中的 `archive` 命名 |
| `-o, --output DIR` | 保存目录，默认仓库下的 `images/` |
| `--platform ARCH` | 拉取架构，默认 `linux/amd64`；ARM 主机用 `linux/arm64` |
| `-b, --binaries` | 同时产出 `pg` 与 `podman-launcher` 二进制（见下文） |
| `-n, --dry-run` | 只打印计划，不拉取、不写文件 |
| `-f, --force` | 重新导出已存在的 tar 包 |

导出前建议先确认清单：

```bash
./scripts/export-images.sh --ansible ansible/group_vars/all/main.yml --dry-run
```

在需要代理出网的主机上，脚本继承环境里的代理变量，`podman pull` 会走同一出口：

```bash
export HTTP_PROXY=http://192.0.2.10:8118
export HTTPS_PROXY=$HTTP_PROXY
./scripts/export-images.sh -o /srv/offline-images
```

代理本身的部署见[出网代理](./proxy/)。

### 二进制（离线引导）

加 `--binaries` 会同时产出隔离环境需要的两个非镜像文件，命名与 Ansible
角色约定一致：

```bash
./scripts/export-images.sh --ansible ansible/group_vars/all/main.yml \
  --binaries -o /srv/offline-images
```

- `pg`——用当前 checkout 按 `--platform` 交叉编译（走 `make build`，需要
  go 与 make）；把 `pgcli_install_binary_url` 指向它。
- `podman-launcher-linux_<arch>`——上游
  [podman-launcher](https://github.com/89luca89/podman-launcher) 的发布二进制
  （curl 下载；可用 `PODMAN_LAUNCHER_URL` 换镜像地址）；把
  `pgcli_podman_binary_url` 指向它。它只是引导器：静态 podman 树仍会在首次
  使用时下载，完全隔离的主机需预置 podman（见[离线安装](./offline/)）。

与 tar 包一样，目标文件已存在且未加 `--force` 时只打印 `SKIP`，不会重复
编译或下载。使用默认 `-o images/` 时，`pg_http` 角色的 `sync_binaries`
会直接取用这两个文件。

### 文件命名与行为

- 文件名规则为 `<镜像仓库名>_<tag>.tar`（`:` 替换为 `_`），例如
  `ghcr.io/mars-base/pgcli/pgcli-pg:18-2.59.3` → `pgcli-pg_18-2.59.3.tar`。
  使用 `--ansible` 时完全以清单中的 `archive` 为准。
- 已存在且未加 `--force` 的 tar 包会 `SKIP`，中断后可以直接重跑续传。
- 每个包先写成 `.tmp`，成功后原子改名，失败不会留下半个文件；单个镜像失败会
  继续处理其余镜像，最后以非零状态退出并列出失败项。
- 先按 `--platform` 拉取再 `podman save`，因为 `podman save` 无法把多架构
  manifest list 写成 `docker-archive`。
- 全部 52 个 tar 包总计数 GB，请确保保存目录所在文件系统有足够空间。

## 启动 HTTP 服务器

`pg http` 是 pgcli 自带的静态文件服务器，以脱离终端的主机进程运行（不占容器），
支持 `HEAD` 和 `Range` 请求——镜像预检和加载正依赖这两个能力。

```bash
# 提供导出目录；默认只监听 127.0.0.1:18080
pg http start --name images --listen 0.0.0.0 --port 18080 --dir /srv/offline-images

# 确认实际监听地址和端口（端口被占用时会自动顺延）
pg http status
```

需要在浏览器里直接维护镜像目录时，加上写模式参数：

```bash
pg http start --name images --listen 0.0.0.0 --port 18080 \
  --dir /srv/offline-images --allow-upload --allow-dir --allow-delete \
  --admin-ip 192.0.2.20,192.0.2.21
```

列表页会多出上传表单、新建目录表单和每文件的删除按钮，不登录 shell 也能替换或
补充 tar 包。上传上限默认 1 GiB，可用 `--max-upload` 调整。`--admin-ip` 会把
这些写操作限定到列出的来源地址：其它来源只能看到普通的只读列表，写请求返回
403。这些模式同样没有认证 —— 见 [HTTP 文件服务器](/docs/toolbox/http/)。

加上 `--auth`（或 `--auth-env`）可以让整个站点启用 HTTP Basic 认证——列表、
下载与写操作都要求登录：

```bash
pg http start --name images --listen 0.0.0.0 --port 18080 \
  --dir /srv/offline-images --allow-upload --allow-dir --allow-delete \
  --auth images:<密码> --auth-env PGCLI_HTTP_AUTH
```

账号也可以放在 htpasswd 文件里：先
`pg http htpasswd images --file /srv/offline-images.htpasswd`，然后用
`--auth-file /srv/offline-images.htpasswd` 启动。

注意：Ansible 角色内置的任务（预检用的 `ansible.builtin.uri` 与下载用的
`ansible.builtin.get_url`）不会携带凭据。若在镜像服务器上启用 Basic 认证，需要在
自己的 task 覆盖里传入 `url_username` / `url_password`，或者让这台上游服务器
保持无认证并只放在可信网络里。

需要开机自启时：

```bash
pg autostart enable --http --name images
```

以上服务器也可以完全用 Ansible 声明式管理：见 [HTTP 文件服务器](./http-server/)。
`playbooks/deploy-http.yaml` 按 `group_vars/http/main.yml` 协调 `pg http` 的全部
参数（目录、写模式、TLS、认证），同步 `pg` 与 podman 二进制，并自动注册上面这条
autostart。

注意事项：

- **不配置 `--auth` 就没有认证**。`0.0.0.0` 只应在可信网段使用，或由防火墙限制
  访问来源。`--tls` 只加密流量，不认证客户端；自签证书还需客户端信任。服务器
  离开本机时应把 `--auth` 与 `--tls` 一起启用。
- 端口被占用时 `pg http` 会自动尝试后续端口（最多 100 次）。务必用
  `pg http status` 核对实际端口，并让 `pgcli_http_url` 与之保持一致。
- 文件必须直接位于被服务目录下：所有消费者请求的是 `<base>/<basename>`，不带
  任何路径前缀。

## 配置 Ansible

在 `group_vars/all/main.yml` 中指向服务器根目录：

```yaml
pgcli_http_url: "http://192.0.2.10:18080"
```

设置后，`scripts/install.sh` 会带 `--skip-pull` 运行，安装阶段不再访问任何
registry。此时有两项要求：

1. `pgcli_images` 中每条 `archive` 必须与服务器上的文件名完全一致；用
   `--ansible` 模式导出即可自动保证。
2. 清单引用的每个 archive 都必须存在；安装 play 会先向服务器和每个 archive
   发送 `HEAD` 请求（包括之后才按需加载的条目），任一不可达就中止并报出文件名。

带 `auto_load: true` 的镜像由消费者按需加载：首次创建对应类型的 add-on 时，
或对核心条目 `pgcli-pg` / `pgcli-patroni` / `pgcli-backup` 而言，在首次
`pg create`、`ha create` / `pg backup setup` 之前。去掉条目上的 `auto_load`
则改为安装阶段加载。标 `airgap: true` 的条目（K3s 系统镜像）不进入 Podman：
设置 `pgcli_http_url` 时，`pg_addon` 在创建节点前把 tar 下载到节点的
`airgap_dir`（K3s 为 `<data-dir>/agent/images/`），containerd 启动时自动导入。
因此可以只导出实际用到的镜像，但清单中保留的每条都必须
真实存在于服务器上。清单裁剪与懒加载规则见 [离线与隔离环境安装](./offline/)。

如果同时设置了 `pgcli_proxy_url`，服务器主机名会自动加入 `NO_PROXY`，局域网
下载不会绕到代理上。

## 验证

在隔离机房的一台目标主机上：

```bash
# 服务器可达，且返回 200 与 Content-Length
curl -I http://192.0.2.10:18080/pgcli-pg_18-2.59.3.tar

# 运行 playbook
cd ansible
uv run ansible-playbook playbooks/apply.yaml
```

检查第一台主机的安装输出：核心镜像应显示从 `pgcli_http_url` 加载，而不是
从 registry 拉取。之后首次创建 add-on 时，再确认对应插件 tar 被按需下载。

## 更新镜像

镜像 tag 变更后，以 `pgcli_images` 的新清单为准重新导出；文件名随之变化，旧的
tar 包不会自动删除：

```bash
./scripts/export-images.sh --ansible ansible/group_vars/all/main.yml -o /srv/offline-images
```

同名文件已存在时会跳过；确认需要重新拉取某个包时加 `--force`。服务器目录是
平铺结构，删除不再被清单引用的旧 tar 包不会影响正在使用的镜像。
