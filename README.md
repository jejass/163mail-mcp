# 163mail-mcp

一个最小可用的 163 邮箱 MCP 服务，使用 Go + Rod 通过真实浏览器自动化访问 [https://mail.163.com](https://mail.163.com)。

当前只实现 3 个工具：

- `login`
- `check_login_status`
- `send_mail`

## 功能说明

### 1. login

打开 `https://mail.163.com` 登录页。

这个工具不会自动输入账号密码，用户需要在浏览器里手动完成登录。

### 2. check_login_status

检查页面中是否存在 `.dvNavConatiner` 元素：

- 存在：表示登录成功
- 不存在：表示尚未登录，需要先调用 `login`

### 3. send_mail

发送邮件，要求：

- 收件人 `to` 不能为空
- 主题 `subject` 不能为空
- 内容 `content` 不能为空
- 支持多个收件人，使用分号 `;` 分隔
- 会校验邮箱格式

发送流程：

1. 确认已登录
2. 点击写信按钮
3. 填写收件人、主题、正文
4. 点击发送
5. 等待 `#sucAnimIcon.suc-anim-icon.had-finish-anim` 出现
6. 返回发送成功信息

## 运行环境

- macOS
- Windows

## 安装

### 1. 安装 Go 依赖

```bash
go mod tidy
```

依赖改成了 `rod`，不再需要 Playwright 安装步骤。

如果你想使用系统里已经安装的 Chrome 或 Edge，可以在启动时通过 `-browser-bin` 指定浏览器路径。

## 启动

```bash
go run . -addr :18061
```

可选参数：

- `-headless=false`：默认非无头，方便用户手动登录
- `-browser-bin=/path/to/browser`
- `-user-data-dir=/path/to/profile`

## HTTP 接口

服务默认提供：

- `POST /mcp`
- `GET /healthz`

## MCP 示例

### initialize

```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "initialize",
  "params": {}
}
```

### tools/list

```json
{
  "jsonrpc": "2.0",
  "id": 2,
  "method": "tools/list",
  "params": {}
}
```

### login

```json
{
  "jsonrpc": "2.0",
  "id": 3,
  "method": "tools/call",
  "params": {
    "name": "login",
    "arguments": {}
  }
}
```

### check_login_status

```json
{
  "jsonrpc": "2.0",
  "id": 4,
  "method": "tools/call",
  "params": {
    "name": "check_login_status",
    "arguments": {}
  }
}
```

### send_mail

```json
{
  "jsonrpc": "2.0",
  "id": 5,
  "method": "tools/call",
  "params": {
    "name": "send_mail",
    "arguments": {
      "to": "foo@example.com;bar@example.com",
      "subject": "测试主题",
      "content": "测试正文"
    }
  }
}
```

## 已知限制

- 163 邮箱页面结构如果变化，定位器可能需要调整
- 正文编辑器位于 iframe 中，当前实现会在所有 frame 里寻找可编辑 `body`
- 当前实现是最小版本，没有附件、抄送、草稿、收件箱查询等能力
- 由于当前环境里没有 `go` 命令，我还没有在这台机器上完成实际编译验证
