# cli-proxy-jev

**已有 CLIProxyAPI（CPA）？可以共用同一份配置和已有的客户端 token，无需重新发 key。** `cli-proxy-jev` 是独立 Go 服务，为 System One 提供 HTTP 入口。它直接读取 CPA 配置文件，不经过 CPA 进程，也不需要安装插件。

## 复用 CPA 配置和客户端 token

1. 保留现有 CPA `config.yaml` 中的 `access.api-keys`。如果还没有 Jev 配置，把 [`config.example.yaml`](config.example.yaml) 里的 `cli-proxy-jev` 段加到同一文件的根级。如果已有旧的 `cpa-jev-server` 段，只改段名，不要再加一段。
2. 在 `cli-proxy-jev` 段填入自己的上游 key。HTTP(S) 代理是可选的：不填就直连上游（并忽略环境里的代理变量），填了就只走该代理、失败也不会自动回退直连。监听端口必须与 CPA 的端口不同；`host` 建议显式写 `127.0.0.1`，省略时默认监听所有 IPv4 网口。
3. 启动时用 `--config` 或 `-c` 指向**同一份 CPA 配置**：

   ```bash
   ./cli-proxy-jev --config /path/to/cpa/config.yaml --host 127.0.0.1
   ```

4. 向 Jev 的监听地址发送 `POST /v1/systemone`（示例路径）。请求头沿用 `Authorization: Bearer <CPA 客户端 token>`。

客户端鉴权只读取 `access.api-keys`，不读取 CPA 管理密钥。每次请求都会重读配置；新增或撤销客户端 token 无需重启。上游请求使用 `cli-proxy-jev.jev-list` 中单独配置的 `api_key`，不转发客户端 token。

> [!NOTE]
> `v0.2.0` 起只读取 `cli-proxy-jev` 段。旧的 `cpa-jev-server` 段不会生效；升级前请改用新段名。

### 分开维护 CPA 和 Jev 配置

可以让 CPA 继续读取自己的 `config.yaml`，把 [`config.example.yaml`](config.example.yaml) 里的 `cli-proxy-jev` 段单独放进 `jev.yaml`。这样 Jev 复用 CPA 的客户端 token，不需要把上游凭证写进 CPA 配置。

```bash
./cli-proxy-jev -c /path/to/cpa/config.yaml -c ./jev.yaml
```

- `-c` 和 `--config` 可以混用，总共传一到两次。后面的文件优先。
- 映射按字段递归合并。后文件只写 `cli-proxy-jev.host` 时，前文件的 `port` 和 `jev-list` 保留。省略字段会继承原值，`null` 不表示删除。
- 列表整表替换。后文件写了 `access.api-keys` 或 `jev-list` 时，前文件对应的列表不会保留或追加。
- 两份文件都必须可读，且各自包含一个有效的 YAML 文档。服务在合并后校验必填字段。文件失效或合并结果不合法时，启动失败；运行中需要读取配置的请求返回 `503`，不沿用旧值。

## 独立配置

没有 CPA 也可以使用。复制 [`config.example.yaml`](config.example.yaml) 为 `config.yaml`，填入自己的客户端 token 和上游 key，代理地址按需填写。

> [!IMPORTANT]
> 不要提交包含真实凭证的 `config.yaml`。仓库只公开带占位值的 `config.example.yaml`。

- `url` 设定入站 POST 路径。服务会补开头的 `/`。上游路径固定为 `/v1/systemone`。`base_url` 只填 HTTPS 根地址。
- `host` 可选，指定 IPv4 监听地址。命令行 `--host`/`-H` 优先于 YAML 里的 `host`；两者都没有时默认监听 `0.0.0.0`（所有 IPv4 网口）。YAML 中显式写成空或非法地址会被拒绝，服务不会静默回退到默认值。
- `model-maps` 从客户端模型 `from` 映射到上游模型 `to`。精确匹配，未配置的模型返回 `400`。启用项必须声明同一个 `from` 才能成为候选。优先级数值越大越先；同值按配置顺序。每次切换使用新候选的 `to`、地址、代理和凭证。
- `retrytimes` 是每个候选首次请求之外的重试次数，取 `0–10`，省略时为 `0`。只有明确的上游 `429`，以及在连上上游（直连时）或连上代理（配置代理时）之前发生的、非超时的 TCP 拨号失败才可重试。TLS 握手失败、代理 `CONNECT` 被拒和无法判定结果的失败都不重试。当前候选用完次数后，才切到下一候选。`0` 表示不在同一候选重试，仍可切换。没有同别名的第二个候选就不能切换。
- 同一候选收到 `429` 时遵守 `Retry-After`；未提供时等待 `250ms`。整条决策共享 `30s` 上游预算。超时、断连、其他 `4xx`、`5xx`、重定向及响应体错误均停止，不重发。上游只收到自己的 Bearer，不收到客户端 key。成功时保留上游返回的 `model` 和 `answers`。
- 上游代理是可选的。省略 `proxy_url` 时，上游请求直连，并忽略环境里的代理设置。配置了 `proxy_url` 时，请求只走这个代理，代理失败不会自动回退到直连。`proxy_url` 写成空值、`null` 或非法地址会被拒绝，不会被当作未配置。
- `host`、`port`、`url` 属于启动时设置，改动后需要重启。普通 key 与上游设置在请求时重读。已经发出的决策不会因撤销 key 而撤回。

## 下载与启动

| 短选项 | 长选项 | 用途 |
| --- | --- | --- |
| `-c` | `--config` | 指定 YAML 配置。传两次时，后面的文件覆盖前面的同名字段。 |
| `-H` | `--host` | 覆盖 YAML 里的 IPv4 监听地址。两处都省略时为 `0.0.0.0`。 |
| `-h` | `--help` | 显示帮助。 |

从 [GitHub Releases](https://github.com/ccwq/cli-proxy-jev/releases) 下载与你的系统匹配的包。目前的发布目标为 Windows amd64 和 Linux amd64。将 `SHA256SUMS` 下载到同一目录。

**Windows（PowerShell）：**

```powershell
Get-FileHash -Algorithm SHA256 .\cli-proxy-jev-windows-amd64.zip
```

确认输出的哈希与 `SHA256SUMS` 中 ZIP 文件对应的值一致，再执行：

```powershell
Expand-Archive .\cli-proxy-jev-windows-amd64.zip -DestinationPath .\jev
Set-Location .\jev
Copy-Item .\config.example.yaml .\config.yaml
# 编辑 config.yaml，填入自己的 key（代理按需填写），再启动。
.\cli-proxy-jev.exe --config .\config.yaml --host 127.0.0.1
```

**Linux（Bash）：**

```bash
sha256sum --check --ignore-missing SHA256SUMS
mkdir jev
tar -xzf cli-proxy-jev-linux-amd64.tar.gz -C jev
cd jev
cp config.example.yaml config.yaml
# 编辑 config.yaml，填入自己的 key（代理按需填写），再启动。
./cli-proxy-jev --config ./config.yaml --host 127.0.0.1
```

> [!WARNING]
> 本机使用时，请显式指定 `--host 127.0.0.1`，或在 YAML 里写 `host: 127.0.0.1`。两者都不给时默认监听 `0.0.0.0`，也就是所有 IPv4 网口，同网段的其他机器可以访问到本服务。
> 服务只提供 HTTP，没有 TLS。绑定到非回环地址时，客户端 token 会以明文 `Authorization: Bearer <token>` 在网络上传输。远程访问请用 TLS 反向代理或可信加密网络保护客户端 key。

## 从源码构建

在仓库根目录使用 Go 1.23 或更新版本。构建后按上节配置并启动。

```powershell
go build -trimpath -o cli-proxy-jev.exe ./cmd/cli-proxy-jev
```

```bash
go build -trimpath -o cli-proxy-jev ./cmd/cli-proxy-jev
```

如果安装了 Node.js，可以用 `npm run help` 查看命令。`npm run dev` 从源码启动，读取仓库根目录的 `config.yaml` 并绑定回环地址。要读取其他位置的 CPA 配置，请直接运行二进制，并用 `--config` 或 `-c` 指定路径。

## 测试调用

服务显示监听地址后，在同机 Bash 中使用 `$key`。该变量必须是 `access.api-keys` 中的一个客户端 key：

```bash
(
  : "${key:?请先设置普通 CPA key}"
  curl --silent --show-error --fail-with-body \
    --noproxy 127.0.0.1 --connect-timeout 5 --max-time 45 \
    --write-out '\nHTTP %{http_code}\n' \
    -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
    --data-binary @- 'http://127.0.0.1:16231/v1/systemone' <<'JSON'
{"model":"jev-latest","state":"订单已付款，但尚未发货。","questions":{"shipped":{"type":"noul","instructions":"订单是否已经发货？"}}}
JSON
)
```

通过条件：`HTTP 200`，且 `answers.shipped.noul` 是 `0–1` 的数值。此请求使用 `jev-latest`，示例配置将它改写为 Zleap 的 `Zev-1`。最终限流返回 `429`，其他上游拒绝返回 `502`，上游超时返回 `504`。

## 验证与发布

在仓库根目录运行：

```bash
go test -count=1 -timeout=30s ./...
go vet ./...
```

测试使用本地模拟上游，不需要真实 key。分支提交和 Pull Request 触发 Windows、Linux 检查；推送 `v0.1.0` 格式的标签时，检查通过后才构建并发布两个下载包。

本地预打包需要 Bash、`zip` 和 `tar`。以下命令只写入 `dist/`，不发布：

```bash
bash scripts/package-release.sh windows-amd64
bash scripts/package-release.sh linux-amd64
```

## 来源

独立网关和 System One 协议校验参考 [hzq001/cpa-plugin-jev](https://github.com/hzq001/cpa-plugin-jev)。原作者署名和许可条款见 [`LICENSE`](LICENSE)。
