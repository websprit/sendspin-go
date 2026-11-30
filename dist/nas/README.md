# 绿联 NAS (`sendspin-go`) 多房间同步服务端部署说明

## 1. 开放端口与局域网 QoS 清单

| 端口 / 协议 | 用途 | 防火墙/路由器建议 |
| :--- | :--- | :--- |
| `TCP 8927` | Sendspin WebSocket 音频流 + `/api/v1` 控制面 | 仅对内网开放；启用 `control_token` |
| `UDP 8928` | 40 字节 UDP 4-Timestamp 硬件校时 + 1s/3s 快速心跳 | 必须放行；服务端默认打标 `DSCP EF (0xB8)`，建议路由器保留 WMM `AC_VO` 队列优先级 |
| `UDP 5353` | mDNS (`_sendspin._tcp`) 服务发现 | 需允许局域网组播；跨网段时在音箱端直连 `--url ws://<NAS_IP>:8927/sendspin` |

## 2. 一键安装与启动

```bash
# 1) 安装服务端二进制、YAML 模板与 systemd 服务
sudo bash dist/nas/install-nas.sh --bin ./sendspin-server

# 2) 生成随机控制面令牌并写入 /etc/sendspin/server.yaml
openssl rand -hex 32
sudo nano /etc/sendspin/server.yaml

# 3) 启动并检查运行状态
sudo systemctl restart sendspin-server
sudo systemctl status sendspin-server
journalctl -u sendspin-server -f
```

## 3. 验证清单

- 健康检查：`curl -s http://127.0.0.1:8927/healthz` 返回 `{"status":"ok",...}`；
- UDP 校时监听确认：`ss -lunp | grep 8928` 应看到 `sendspin-server` 监听 UDP 8928；
- 控制面巡检：使用外层工具 `scripts/rk3308_field_diag.py --server http://<NAS_IP>:8927 --token <TOKEN> status`。
