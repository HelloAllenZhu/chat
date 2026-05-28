# Ephemeral E2EE Chat

一个无数据库、无消息落盘的匿名聊天室示例。后端使用 Go WebSocket 做临时房间中继，前端使用 Vue 3 + TypeScript + WebCrypto 在浏览器端加密/解密消息。

## 特性

- 访问根路径会分配随机房间、生成房间密钥，并签发一个一次性入房 token。
- 房间内成员点击邀请时，会生成一个新的“一次性邀请链接”；链接用过即失效。
- 用户只需要填写昵称；服务端只在内存中维护在线连接和房间成员。
- 支持文本、图片、视频和常见表情消息。
- 消息内容使用 AES-GCM 端到端加密；服务端无法读取消息明文。
- 支持当前会话内的已读回执。
- 最后一个用户离开后，房间会从内存中删除。
- 聊天室名称不会放进 URL；它只在房间内通过端到端加密消息同步。

## 本地开发

安装前端依赖：

```bash
cd web
npm install
```

启动后端：

```bash
go run ./server
```

启动前端开发服务器：

```bash
cd web
npm run dev
```

打开 `http://localhost:5173`。Vite 会把 `/api` 和 `/ws` 代理到 Go 后端的 `http://localhost:8080`。

## 构建并由 Go 服务静态文件

```bash
cd web
npm run build
cd ..
go run ./server
```

然后访问 `http://localhost:8080`。

## 安全边界

房间密钥在浏览器端生成，并放在 URL hash 中。邀请链接形如 `/room/<roomId>?invite=<one-time-token>#key=<secret>`：`invite` 是服务端可见的一次性入房凭证，用过即删除；`key` 在 hash 中，不会随 HTTP 请求发送给服务端。入房成功后，当前地址栏会自动移除 `invite`，保留房间 ID 和 hash key。聊天室名称不会写入 URL 或服务端，只通过已加密的房间元信息在在线成员之间同步。服务端仍然能看到房间 ID、连接时间、在线昵称、消息大小、转发时间和一次性 invite token 等元数据，但不能解密消息内容。
