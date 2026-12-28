XEHN Rust 客户端（xehnext）Windows x64 发行版
==============================================

运行方式：
  双击 xehn.exe 打开图形界面。
  core\ 目录必须与 xehn.exe 位于同一目录，包含：
    - xcore-run.exe    自研纯 Rust X-Core 核心
    - wintun.dll       TUN 模式驱动（TUN 模式需以管理员权限运行）
    - geosite.dat / geoip.dat / geoip.metadb   分流规则数据库
    - psiphon.exe / client.config / server_list.dat   赛风出口组件（暂保留）

  注：本发行版已完全移除 mihomo.exe，所有模式（WARP / 订阅 / OpenVPN 出口 / 赛风出口）
  默认均运行于自研纯 Rust X-Core 核心之上。

支持的订阅格式：
  - Clash YAML（proxies:）
  - Sing-Box JSON（outbounds:）
  - V2Ray 订阅（Base64 节点列表及明文分享链接）
  - 单条链接：ss://、ssr://、vmess://、vless://、trojan://、hysteria2://、hy2://、
    tuic://、anytls://、wireguard://、socks5://、http://、https://

支持的协议与传输层（均已通过真机或本机官方 Xray / sing-box 服务端验收）：
  - 协议：WireGuard、AmneziaWG、GOOL、MASQUE (H3 / H2 / MASQUE-in-MASQUE)、
    VLESS (含 REALITY + xtls-rprx-vision)、VMess (AEAD)、Trojan、Shadowsocks、
    Shadowsocks 2022、Hysteria2 (含 Salamander)、TUIC v5、AnyTLS v2、OpenVPN (VPN Gate)、
    SOCKS5、HTTP、Psiphon（外部侧车运行于 X-Core 之上）
  - 传输层：TCP、WebSocket、HttpUpgrade、gRPC、H2、XHTTP (H2 / H3-H1)

用户数据目录：
  %LOCALAPPDATA%\XEHN\
    settings.json              设置
    logs\shell.log             运行日志
    warpscout-account.json     自动注册的 WARP 账号（首次连接自动生成）
    warp-endpoints.json        端点缓存
    vpngate-nodes.json         VPN Gate 节点缓存
    vpngate-relay-memory.json  OpenVPN 中继测速/失败/劣化记忆

许可证与第三方声明见 THIRD_PARTY_NOTICES.md 与 GPL-3.0.txt。
