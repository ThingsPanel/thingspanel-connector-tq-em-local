# ThingsPanel TQ Energy Manager 本地只读接入插件（P062）

TP-819-v2 免费、本地专用采集。一个独立仓支持两个厂家接口模式：EM2xx/EM3xx 的 HTTP/JSON cookie 会话和 EM420 的 HTTP/JSON Bearer 访问令牌。通用 P001 HTTP GET 不支持前者登录会话及净功率差分；不替换现有 Modbus/MQTT 方案。无设备设置、继电器、控制或写入功能；旧型号 `POST /start.php` 仅用于厂家文档要求的身份认证，不是控制。

## 配置与接入

基于官方 Connector Kit service-go commit 432df3714ec7e8718b458be5a1629ce65c58633a，SDK v1.1.0。

租户安装服务插件后填写：

| 字段 | 用法 |
|---|---|
| profile | `em2xx-em3xx` 或 `em420`，必须选择 |
| scheme,host,port | http/https；主机域名或IP与端口（80/443默认） |
| password | EM2xx/EM3xx 设备Web密码（未设密码可为空；仍必须走厂家登录） |
| token | EM420 用户在 Profile/Access tokens 创建的已授权访问令牌 |
| device | EM420 JSON页面所示的数据路径，默认 local；允许 gdr/local 等受限路径，禁止路径穿越、URL、查询参数 |
| interval_seconds | 默认10秒，1..3600 |
| timeout_seconds | 默认10秒，1..30，包含完整采集，不是无限等待 |

旧模式 GET /start.php 获取真实序列、POST 同一固定端点登录、验证会话 cookie，之后 GET /mum-webservice/data.php 仅取计量数据；会话失效最多一次重新认证，凭据不同的绑定/发现均用独立 cookie jar。状态 0 才有效，异常状态、禁用数据接口/缺字段不报零。发现设备号由真实序列 hash 得出，不泄露序列。EM420 GET /api/json/<device>/values/smart-meter，要求 STATUS_OK、配置ID及有效秒/纳秒时间；配置ID是配置 hash 而非序列，身份根据目标 scheme/host/port 和明确设备路径计算，因此 token 轮换和配置ID变更不改号。替换实物或改变地址/路径需重新人工核对和发现，EM420 不能证明同样逻辑路径背后的实物未换。只支持内部三相智能电表，不擅自采集额外传感器/组。

运维设置 `TQ_EM_ALLOWED_CIDRS` 精确目标 IP/CIDR，例如设备网段的 /32，managed 模式没有 allowlist 拒绝启动；无默认宽泛私网权限、拒绝 /0、链路本地/组播/未指定和混合不安全 DNS。HTTP 不跟随重定向或使用环境代理，HTTPS 默认校验证书，HTTP 只能在可信授权的隔离局域网。租户凭据留在服务接入点，不出现在设备发现/protocol_config、安装清单、日志；平台运行身份和绑定 MQTT 用户名独立注入。

租户通过实际发现并绑定物模型：`protocol_config.remote_id` 与 `protocol_config.device_number` 均为外部原始号；后端 v1.4.10 命名空间设备号另存 `platform_device_number`。设备配置不能覆盖接入点 host/token/password。周期和平台通知对账，解绑或凭据变更及时停止旧 worker；托管身份授权失败清理绑定。MQTT QoS1 `devices/telemetry`、`devices/status/<平台设备ID>`，异常采集尝试离线、有效重新采集才恢复在线。最大128绑定、并发发现8。

## 量测字段

| 字段 | 单位/意义 |
|---|---|
| power_import_w / power_export_w | W，负荷方向取正值 |
| power_net_w | W，进口减出口，负数代表净馈电 |
| energy_import_kwh / energy_export_kwh | kWh，累计；出口计量可能缺失 |
| current_l1_a/l2_a/l3_a | A，旧固件可选 |
| voltage_l1_v/l2_v/l3_v | V，缺失则不报 |
| frequency_hz | Hz |
| power_factor | 无量纲 (-1..1) |
| observed_at | RFC3339 UTC，EM420 厂家时间，旧模型本地接收时间 |

旧版 W/Wh/A/V；EM420 mW/mWh/mA/mV，分别换算 W/kWh/A/V，PF 和频率原始单位无倍率。EM420 厂家时间超过5分钟过去或1分钟未来不认为实时；校准设备时间再试。导入/导出功率和进口累计电量必选，其他字段仅有有效数据才上报，0为正常数值，不凭空填0。厂家 API 仅提供当前值，平台历史由持续采集写入，不能追溯设备旧历史。字段初始化资料见 examples/thing-model.json，真实平台导入未验收。

## 构建与验收

```bash
go mod verify
go test -race -v ./...
go vet ./...
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o /tmp/tq-em-amd64 .
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o /tmp/tq-em-arm64 .
docker build -t tq-em-local:lab .
CONNECTOR_SERVICE_IDENTIFIER=tq-em-local CONNECTOR_INSTANCE_ID=local-demo \
 CONNECTOR_LISTEN_ADDR=127.0.0.1:9001 TQ_EM_ALLOWED_CIDRS=127.0.0.1/32 go run .
curl http://127.0.0.1:9001/health
```

平台安装需运营方确认镜像真实摘要、适用架构、正式签名目录。示例清单使用文档地址与占位 ID，非正式镜像。平台需注入 CONNECTOR_SERVICE_IDENTIFIER、CONNECTOR_INSTANCE_ID、THINGSPANEL_BACKEND_URL、TP_PLUGIN_RUNTIME_TOKEN（或官方只读文件）、TP_MQTT_BROKER。独立 Linux CI 验收须官方 Agent enabled 后实测两种模式租户发现/绑定、精确实时/历史/在线/解绑。不宣称真机、正式发布或控制支持。

查重及厂家来源见 docs/sources-and-dedup.md，测试证据见 docs/acceptance.md，许可证见 licenses/README.md。

### 许可证及验收记录
第一方 Apache-2.0 授权见 [LICENSE_SCOPE.md](LICENSE_SCOPE.md)。此前官方 v1.4.10 Linux 合成设备平台验收：[52160248767](https://github.com/ThingsPanel/thingspanel-connector-tq-em-local/actions/runs/52160248767)，源提交 `2f681952a5581c4ce7fa81cafd77e08e3478c347`；本次授权后镜像和平台需独立复核。物理设备和资源中心批准未完成。

## 1.0.1 stock compatibility test-only candidate
Approved 1.0.0 source 89f49e0d727f6a9dc2035003e0ef7193f32d1234; no functional Go source changes. Image runs UID:GID 65534:65534 for stock v1.4.10 archive metadata. Required operator-approved TQ_EM_ALLOWED_CIDRS has no fixed/default value; exact target network only, /0 rejected. Test branch only, no published marketplace listing, old image tag or production signing changed.
