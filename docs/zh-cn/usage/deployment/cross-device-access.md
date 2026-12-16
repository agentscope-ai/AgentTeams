# 从其他电脑和手机访问自部署的 AgentTeams

假设 AgentTeams 部署在电脑 A（`192.168.1.20`），你在电脑 B（`192.168.1.35`）打开 Dashboard，也可能用手机或桌面客户端登录。所有设备都连接电脑 A 的统一入口。直接用 IP 访问时，证书只需覆盖电脑 A 的入口 IP，无需加入电脑 B 或手机的 IP。

| 使用场景 | 浏览器打开 Dashboard | 原生客户端填写的统一入口 |
|---|---|---|
| 同一局域网，HTTPS 端口 443 | `https://192.168.1.20/dashboard/` | `https://192.168.1.20` |
| 同一局域网，HTTPS 端口 8443 | `https://192.168.1.20:8443/dashboard/` | `https://192.168.1.20:8443` |
| 跨网访问，使用 Cloudflare Tunnel 或独立网关 | `https://teams.example.com/dashboard/` | `https://teams.example.com` |

先在部署主机上确认 Dashboard 可以登录，再按下文配置一种访问方式。用实际地址和端口替换示例。下文以原 HTTP 端口 8080 举例，默认安装可能是 18080，请以安装输出为准。

- **另一台电脑的浏览器**可直接打开表中的 Dashboard 地址并登录，无需安装客户端。
- **iOS、Android 和 macOS 客户端**使用入口根地址，省略 `/dashboard/`。macOS 如分别显示「Matrix 地址」和「Controller 地址」，共用入口时只填「Matrix 地址」。
- 每台设备上的 `localhost` 和 `127.0.0.1` 都指向它自己。安装生成的容器内部服务名不会自动注册到局域网 DNS。直接使用部署主机的局域网 IP 时，无需配置 DNS。

## 1. 同一个局域网，直接使用部署主机的 IP

本节的证书管理需要配套的预览安装器、Controller 和 Dashboard。只有管理员可配置证书。正式安装包没有此入口时，可用第 3 节的反向代理。非本机 HTTP 仍不能用于安全输入。

### 先确定地址和端口

1. 在路由器中为部署主机设置 DHCP 地址保留，例如固定为 `192.168.1.20`。确认其他电脑或手机能访问部署主机，访客 Wi-Fi 可能隔离设备。
2. 安装或升级时启用统一入口，额外映射一个空闲的 HTTPS 端口。下面是预览安装配置示例。已有实例请保留原 HTTP 端口和数据目录。端口映射由安装器设置，上传证书不会自动打开宿主机端口。
3. 允许外部访问会扩大监听范围。先用主机和网络防火墙限制来源，只允许可信局域网访问 HTTPS，保留本机管理通道。不要向公网转发原 HTTP、控制台、内部 Controller 或存储管理端口。

```bash
export AGENTTEAMS_UNIFIED_ENTRY=1
export AGENTTEAMS_LOCAL_ONLY=0
export AGENTTEAMS_PORT_GATEWAY=8080
export AGENTTEAMS_PORT_HTTPS=443
```

然后使用与预览镜像配套的安装脚本完成安装或升级。443 被占用或无权绑定时可以选 8443，浏览器和客户端地址都要加上 `:8443`。原 HTTP 和新增 HTTPS 同时存在。客户端应主动使用 HTTPS 地址。

### 在 Dashboard 设置中配置证书

管理员从部署主机的 `http://127.0.0.1:8080/dashboard/` 或已受信任的 HTTPS 入口打开「设置 → 连接 → 局域网连接」。「本机局域网 IP」填写部署主机的局域网 IP，不带协议、端口或网段前缀。选择下列一种方式。

- **本地自签**。点击「生成并启用证书」。有效期三个月。下载公开证书并通过可信渠道核对 SHA-256 指纹。自签适合能明确指定信任证书的测试设备。
- **上传证书**。选择 PEM 证书链和匹配的未加密 PEM 私钥，合计不超过 100 KB。服务端证书放最前面，再放中间证书。证书的 SAN 必须以 IP 地址类型包含实际访问 IP。私钥只交给服务端，限制数据卷和备份的访问权限，切勿将私钥分发给访问设备。

签发和设备信任是两个步骤。请在每台访问设备上分别确认浏览器或客户端信任证书。生成的是自签服务器证书，不能当作通用根 CA 安装。当前 Android App 只信任系统证书库，手动安装用户证书通常无法满足要求。iOS 手动安装描述文件也不会自动获得 SSL 信任。需要多台设备直接使用时，建议选下文受信任的域名入口。不要关闭客户端证书校验。参见 [Apple 证书信任说明](https://support.apple.com/zh-cn/102390)和 [Android 网络安全配置](https://developer.android.com/privacy-and-security/security-config)。

### IP 改了怎么办

打开「设置 → 连接 → 局域网连接」即可检查。页面使用浏览器地址栏里的访问 IP 核对证书列出的 IP 地址。它不会扫描电脑网卡或自动替换证书。通过本机回环地址或域名访问时，请在「本机局域网 IP」里填写部署主机当前的地址。

如果其他设备已经连不上，请回到部署主机，从原 HTTP 入口的回环地址登录。不要绕过浏览器或客户端的证书警告。

1. 输入新 IP，检查是否显示「当前证书已覆盖」。如果已经覆盖，只需更新浏览器书签和客户端地址。
2. 本地自签证书未覆盖时，点击「重新自签并启用」，核对新 IP 后确认。系统会生成一份新证书，旧证书的信任不会自动转移。重新下载公开证书并核对指纹。
3. 自行上传的证书未覆盖时，页面会提示上传新证书。请向原签发方申请包含新 IP 的证书，连同匹配的私钥一起上传。上传失败时继续使用原证书。

| 变化 | 处理方式 |
|---|---|
| 部署主机从 192.168.1.20 变为 192.168.1.21 | 优先用 DHCP 地址保留恢复原 IP。否则在本机重新自签或上传包含新 IP 的证书，更新书签和客户端地址，并重新核对信任。 |
| 只把 HTTPS 从 443 换到 8443 | 更新端口映射、防火墙、书签和客户端地址，证书仍可沿用。 |
| 访问端电脑或手机的 IP 改变 | 只要仍能访问部署主机，服务端证书不用更换。 |
| 想填 192.168.0.0/24、192.168.0.0/16 或 192.168.*.* | 不支持。网段可以限制允许接入的来源。TLS 客户端会准确匹配服务端 IP。一张证书可列举多个具体 IP，预览入口一次只配置一个访问 IP。 |
| 备份了旧证书 | 恢复同一证书和匹配私钥只适用于仍有效且地址匹配的场景。备份不能扩大证书覆盖范围。 |

参见 [RFC 9525 的 IP 身份匹配规则](https://www.rfc-editor.org/rfc/rfc9525.html#section-6.4)。证书到期前请主动更新，当前预览不自动续期。

## 2. 从其他网络访问家中的电脑，使用 Cloudflare Tunnel

适合有托管域名、可以接受由 Cloudflare 终止外部 TLS 的用户。电脑须保持开机联网。无需固定公网 IP 或在家用路由器开放入站 443。

1. 保持 AgentTeams 仅本机可访问。在同一台电脑上运行 `cloudflared`。先确认它能访问 `http://127.0.0.1:8080/dashboard/`。如果它运行在独立容器中，回环地址指向该容器，需要改用该容器可达的统一入口。
2. 在发布路由前确定访问策略。公开主机名可被互联网上的任何人访问到登录入口。只供个人使用时优先考虑私有网络访问。Cloudflare Access 的浏览器登录跳转可能阻断原生 App 的接口请求，先验证客户端兼容性，避免直接关闭访问控制。
3. 参考 [Cloudflare Tunnel 配置流程](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/get-started/create-remote-tunnel/)，创建隧道并启动连接器。添加 Published application 路由，把 `teams.example.com` 指到 HTTP 服务 `http://127.0.0.1:8080`，路径留空。只映射统一入口，不单独发布各组件管理端口。
4. 确认隧道状态健康并且[边缘证书](https://developers.cloudflare.com/ssl/edge-certificates/universal-ssl/)已签发。用其他网络上的电脑打开 `https://teams.example.com/dashboard/`，或用蜂窝网络上的手机客户端连接 `https://teams.example.com`。不要在域名后加本机的 8080。

浏览器或客户端与 Cloudflare 之间使用 HTTPS，[隧道连接也经过加密](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/configure-tunnels/cipher-suites/)。同机连接器到本机服务可以走[回环 HTTP](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/routing-to-tunnel/protocols/)。这时不用给 AgentTeams 上传域名证书。电脑局域网 IP 变化不影响回环地址。若回源跨主机，请使用能验证证书的 HTTPS。

## 3. 长期部署，用现有网关或反向代理

1. 将域名解析到负载均衡、网关或反向代理。为对外 443 监听器配置匹配域名的受信任证书与完整证书链，设置续期和到期告警。
2. 将外部请求转到 AgentTeams 统一入口根路径，保留原始路径和 Host，正确传递外部 HTTPS 协议。支持长连接，避免缓存登录、同步与带用户身份的接口响应。浏览器与 App 都要用到 Dashboard 以外的服务，不能只转发 `/dashboard/`。
3. 只允许代理访问回源服务。若入口就在同一台服务器，回源可以是 `http://127.0.0.1:8080`。跨主机回源另行配置传输保护。外层已处理域名证书时，无需在 Dashboard 再上传同一份证书。

## 在另一台设备上验证

先在另一台电脑上用浏览器打开表中对应的 Dashboard 地址，确认没有证书警告，再登录并收发消息。若只有部署主机能访问，请检查端口是否仅绑定回环地址、主机防火墙和 Wi-Fi 设备隔离。

也可以在访问端电脑上执行下面的检查。使用自签证书时，把示例地址改成实际 IP，并为两条命令分别加上 `--cacert ./已核对的公开证书.crt`。

```bash
base=https://teams.example.com
curl -fsS "$base/dashboard/" -o /dev/null
curl -fsS "$base/_matrix/client/versions"
```

确认第一条成功且浏览器能看到 Dashboard，第二条返回 Matrix 版本 JSON。若出现第三方登录页或重定向，先检查访问策略。如需使用原生客户端，请在对应设备上登录、读取团队列表、收发消息，并检查安全输入入口。浏览器可访问仅能证明部分路径可用。
